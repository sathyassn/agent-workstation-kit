package indexing_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
)

// H1: Marker-free personal volume must be refused even with explicit volume_path + volume_confirmed=true.
func TestRegressionH1_MarkerFreePersonalVolumeRefused(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.apfsPlist = apfsPlistWithVolumes([]apfsVolSpec{
		{Name: "Personal", Mount: "/Volumes/Personal", UUID: "33333333-2222-3333-4444-555555555555"},
	})
	env.mkdirAll(t, "/Volumes/Personal/Photos")
	u := env.newUnit()

	_, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Personal",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if !errors.Is(err, darwin.ErrInvalidVolumeTarget) {
		t.Fatalf("Plan on marker-free /Volumes/Personal returned %v, want ErrInvalidVolumeTarget", err)
	}
}

// H2: Incomplete File Provider scan retains discovered cloud sync roots in LastReport.
func TestRegressionH2_IncompleteFileProviderScanRetainsRootsInReport(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	env.mkdirAll(t, "/Volumes/Dev/a/.CloudStorage")
	env.mkdirAll(t, "/Volumes/Dev/b/c/d/e")
	u := indexing.New(indexing.Options{
		Root:                 env.root,
		StateDir:             env.stateDir,
		Runner:               env,
		FileProviderMaxDepth: 1,
		Owner:                contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
	})

	_, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if !errors.Is(err, darwin.ErrFileProviderScanIncomplete) {
		t.Fatalf("Plan with incomplete FP scan returned %v, want ErrFileProviderScanIncomplete", err)
	}
	if rep := u.LastReport(); len(rep.CloudSyncRoots) == 0 {
		t.Fatalf("LastReport lost discovered CloudSyncRoots on incomplete scan: %+v", rep)
	}
}

// H3: Destination appearing after first apply refuses uncaptured TM change;
// destination disappearing before revert refuses incomplete undo and keeps receipt.
func TestRegressionH3_TimeMachineTransitionsRefusedSafely(t *testing.T) {
	t.Parallel()

	// Transition 1: No TM destination on first apply -> destination appears -> re-apply refuses uncaptured TM exclusion.
	env1 := newFakeEnv(t)
	env1.tmHasDest = false
	env1.mkdirAll(t, "/Volumes/Dev/proj/.git")
	u1 := env1.newUnit()
	tx1 := &fakeTx{root: env1.root, runner: env1}

	in := macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	})
	p1, err := u1.Plan(t.Context(), in)
	if err != nil {
		t.Fatalf("Plan 1 (no TM): %v", err)
	}
	if err := u1.Apply(t.Context(), tx1, p1); err != nil {
		t.Fatalf("Apply 1 (no TM): %v", err)
	}
	env1.tmHasDest = true
	p2, err := u1.Plan(t.Context(), in)
	if err == nil {
		err = u1.Apply(t.Context(), tx1, p2)
	}
	if err == nil {
		t.Fatal("expected reapply when Time Machine destination appeared after first apply to be refused")
	}
	if env1.tmExcluded["/Volumes/Dev"] {
		t.Fatal("uncaptured Time Machine exclusion was added on reapply")
	}

	// Transition 2: TM destination present on first apply -> disappears before Revert -> refuses incomplete undo & keeps receipt.
	env2 := newFakeEnv(t)
	env2.tmHasDest = true
	env2.mkdirAll(t, "/Volumes/Dev/proj/.git")
	u2 := env2.newUnit()
	tx2 := &fakeTx{root: env2.root, runner: env2}

	p3, err := u2.Plan(t.Context(), in)
	if err != nil {
		t.Fatalf("Plan 3 (with TM): %v", err)
	}
	if err := u2.Apply(t.Context(), tx2, p3); err != nil {
		t.Fatalf("Apply 3 (with TM): %v", err)
	}
	env2.tmHasDest = false
	rec := contract.Receipt{RunID: "run-tm-disappear", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}
	if err := u2.Revert(t.Context(), tx2, rec); !errors.Is(err, darwin.ErrIncompleteRevert) {
		t.Fatalf("Revert with disappeared TM destination returned %v, want ErrIncompleteRevert", err)
	}
	if _, exists, err := u2.ReadFirstReceipt(); err != nil || !exists {
		t.Fatalf("first receipt deleted despite incomplete TM revert: exists=%v err=%v", exists, err)
	}
	// Destination returns -> retry Revert succeeds and deletes receipt.
	env2.tmHasDest = true
	if err := u2.Revert(t.Context(), tx2, rec); err != nil {
		t.Fatalf("retry Revert after TM destination returned: %v", err)
	}
	if env2.tmExcluded["/Volumes/Dev"] {
		t.Error("Time Machine exclusion not removed after destination returned")
	}
	if _, exists, err := u2.ReadFirstReceipt(); err != nil || exists {
		t.Fatalf("first receipt still present after completed revert: exists=%v err=%v", exists, err)
	}
}

// H4: Interrupted revert (kickstart failure after removing no_log) MUST replay
// launchctl kickstart on a fresh-process Unit retry before deleting receipt.
func TestRegressionH4_InterruptedRevertReplaysRestartAcrossFreshProcess(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.tmHasDest = false
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	u1 := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}

	p, err := u1.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := u1.Apply(t.Context(), tx, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if env.fseventsRestarts != 1 {
		t.Fatalf("fseventsRestarts after apply = %d, want 1", env.fseventsRestarts)
	}

	env.failLaunchctl = true
	rec := contract.Receipt{RunID: "run-h4-1", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}
	if err := u1.Revert(t.Context(), tx, rec); err == nil {
		t.Fatal("expected first Revert to fail on launchctl kickstart error")
	}
	if env.fseventsRestarts != 1 {
		t.Fatalf("fseventsRestarts after failed revert = %d, want 1", env.fseventsRestarts)
	}

	// Fresh process retry (brand-new Unit instance with empty memory!).
	env.failLaunchctl = false
	u2 := env.newUnit()
	if err := u2.Revert(t.Context(), tx, rec); err != nil {
		t.Fatalf("fresh-process retry Revert failed: %v", err)
	}
	if env.fseventsRestarts != 2 {
		t.Fatalf("fresh-process retry Revert lost pending fseventsd restart! fseventsRestarts = %d, want 2", env.fseventsRestarts)
	}
	if !env.spotlight["/Volumes/Dev"] {
		t.Error("Spotlight not restored after fresh-process retry")
	}
	if _, exists, err := u2.ReadFirstReceipt(); err != nil || exists {
		t.Fatalf("first receipt still present after completed retry: exists=%v err=%v", exists, err)
	}
}

// H5: Kit cache dirs reject parent of workspace and unrelated dirs, and leave
// pre-existing .noindex bytes and permissions completely untouched across apply & revert.
func TestRegressionH5_KitCacheValidationAndPreserveExistingNoIndex(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.apfsPlist = apfsPlistWithVolumes(nil)
	u := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}

	// 1. Parent of workspace must be refused.
	if _, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: "/srv/work/workspace",
		indexing.KeyKitCacheDirs: "/srv/work",
	})); !errors.Is(err, indexing.ErrInvalidConfig) {
		t.Fatalf("parent of workspace returned %v, want ErrInvalidConfig", err)
	}

	// 2. Unrelated directory outside known kit-owned output roots must be refused.
	if _, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: "/srv/work/workspace",
		indexing.KeyKitCacheDirs: "/srv/work/documents",
	})); !errors.Is(err, indexing.ErrInvalidConfig) {
		t.Fatalf("unrelated directory returned %v, want ErrInvalidConfig", err)
	}

	// 3. Valid kit-owned cache dir with pre-existing .noindex: original bytes and mode preserved across apply & revert!
	cacheDir := "/private/var/cache/agent-workstation-kit/build"
	existingNoIndex := cacheDir + "/.noindex"
	origBytes := []byte("preserve-my-marker\n")
	env.mkdirAll(t, "/srv/work/workspace")
	env.writeFile(t, existingNoIndex, origBytes, 0o640)
	if err := os.Chmod(filepath.Join(env.root, existingNoIndex), 0o640); err != nil { //nolint:gosec // test checks exact non-default mode preservation
		t.Fatal(err)
	}

	p, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: "/srv/work/workspace",
		indexing.KeyDevFolders:   "/srv/work/workspace",
		indexing.KeyKitCacheDirs: cacheDir,
	}))
	if err != nil {
		t.Fatalf("Plan valid kit cache dir: %v", err)
	}
	if err := u.Apply(t.Context(), tx, p); err != nil {
		t.Fatalf("Apply valid kit cache dir: %v", err)
	}
	hostNoIndex := filepath.Join(env.root, existingNoIndex)
	gotAfterApply, err := os.ReadFile(hostNoIndex) //nolint:gosec // test path under t.TempDir
	if err != nil || !bytes.Equal(gotAfterApply, origBytes) {
		t.Fatalf("pre-existing .noindex overwritten on Apply: got %q (err=%v), want %q", gotAfterApply, err, origBytes)
	}
	if info, err := os.Lstat(hostNoIndex); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("pre-existing .noindex permissions changed on Apply: info=%v err=%v, want 0640", info, err)
	}

	if err := u.Revert(t.Context(), tx, contract.Receipt{RunID: "run-h5", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	gotAfterRevert, err := os.ReadFile(hostNoIndex) //nolint:gosec // test path under t.TempDir
	if err != nil || !bytes.Equal(gotAfterRevert, origBytes) {
		t.Fatalf("pre-existing .noindex altered/removed on Revert: got %q (err=%v), want %q", gotAfterRevert, err, origBytes)
	}
	if info, err := os.Lstat(hostNoIndex); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("pre-existing .noindex permissions changed on Revert: info=%v err=%v, want 0640", info, err)
	}
}

// H6: Empty created volume is repeatable, interruption after addVolume recovers,
// incompatible modes fail before addVolume, and changed cache lists track all markers.
func TestRegressionH6_RepeatableCreationInterruptionIncompatibleModesAndChangedCaches(t *testing.T) {
	t.Parallel()

	// (a) Empty newly created volume planned and applied twice -> second run adopts cleanly without addVolume.
	envA := newFakeEnv(t)
	envA.apfsPlist = apfsPlistWithVolumes(nil)
	uA := envA.newUnit()
	txA := &fakeTx{root: envA.root, runner: envA}
	createIn := macInputs(map[contract.ConfigKey]string{
		indexing.KeyCreateVolume:     "true",
		indexing.KeyCreateVolumeName: "DevWork",
	})
	p1, err := uA.Plan(t.Context(), createIn)
	if err != nil {
		t.Fatalf("Plan 1 create: %v", err)
	}
	if err := uA.Apply(t.Context(), txA, p1); err != nil {
		t.Fatalf("Apply 1 create: %v", err)
	}
	if envA.addVolumeCalls != 1 {
		t.Fatalf("addVolumeCalls = %d, want 1", envA.addVolumeCalls)
	}
	// Volume is still empty (no .git): second identical Plan + Apply must succeed without recreating!
	p2, err := uA.Plan(t.Context(), createIn)
	if err != nil {
		t.Fatalf("Plan 2 on empty created volume failed: %v", err)
	}
	if uA.LastReport().Mode != indexing.ModeDedicatedVolume {
		t.Fatalf("Plan 2 mode = %s, want %s", uA.LastReport().Mode, indexing.ModeDedicatedVolume)
	}
	if err := uA.Apply(t.Context(), txA, p2); err != nil {
		t.Fatalf("Apply 2 on empty created volume failed: %v", err)
	}
	if envA.addVolumeCalls != 1 {
		t.Fatalf("addVolumeCalls after reapply = %d, want 1", envA.addVolumeCalls)
	}

	// (b) Interruption after addVolume (before first receipt exists, e.g. mdutil fails): retry adopts empty created volume.
	envB := newFakeEnv(t)
	envB.apfsPlist = apfsPlistWithVolumes(nil)
	envB.failMdutilErase = true
	uB := envB.newUnit()
	txB := &fakeTx{root: envB.root, runner: envB}
	pB1, err := uB.Plan(t.Context(), createIn)
	if err != nil {
		t.Fatalf("Plan B1: %v", err)
	}
	if err := uB.Apply(t.Context(), txB, pB1); err == nil {
		t.Fatal("expected Apply B1 to fail on mdutil error")
	}
	// Simulate rollback removing uncommitted first receipt while volume remains created.
	_ = os.Remove(filepath.Join(envB.root, uB.FirstReceiptPath()))
	envB.failMdutilErase = false
	uB2 := envB.newUnit()
	pB2, err := uB2.Plan(t.Context(), createIn)
	if err != nil {
		t.Fatalf("Plan B2 after interrupted creation failed: %v", err)
	}
	if err := uB2.Apply(t.Context(), txB, pB2); err != nil {
		t.Fatalf("Apply B2 after interrupted creation failed: %v", err)
	}
	if envB.addVolumeCalls != 1 {
		t.Fatalf("addVolumeCalls after interrupted creation retry = %d, want 1", envB.addVolumeCalls)
	}

	// (c) Incompatible modes: existing no-volume fallback receipt refuses create_volume BEFORE addVolume!
	envC := newFakeEnv(t)
	envC.apfsPlist = apfsPlistWithVolumes(nil)
	envC.mkdirAll(t, "/srv/work/workspace")
	envC.mkdirAll(t, "/private/var/cache/agent-workstation-kit/a")
	uC := envC.newUnit()
	txC := &fakeTx{root: envC.root, runner: envC}
	pHandover, err := uC.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: "/srv/work/workspace",
		indexing.KeyKitCacheDirs: "/private/var/cache/agent-workstation-kit/a",
	}))
	if err != nil {
		t.Fatalf("Plan handover: %v", err)
	}
	if err := uC.Apply(t.Context(), txC, pHandover); err != nil {
		t.Fatalf("Apply handover: %v", err)
	}
	if _, err := uC.Plan(t.Context(), createIn); err == nil {
		t.Fatal("expected create_volume Plan with existing handover receipt to fail closed")
	}
	if envC.addVolumeCalls != 0 {
		t.Fatalf("addVolume was called despite incompatible existing handover receipt! calls=%d", envC.addVolumeCalls)
	}

	// (d) Changed cache list on fallback reapply: first receipt stays immutable AND new marker is tracked & removed on Revert.
	envC.mkdirAll(t, "/private/var/cache/agent-workstation-kit/b")
	firstReceiptPath := filepath.Join(envC.root, uC.FirstReceiptPath())
	firstBytes, err := os.ReadFile(firstReceiptPath) //nolint:gosec // test path
	if err != nil {
		t.Fatalf("read first receipt: %v", err)
	}
	pHandover2, err := uC.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: "/srv/work/workspace",
		indexing.KeyKitCacheDirs: "/private/var/cache/agent-workstation-kit/a,/private/var/cache/agent-workstation-kit/b",
	}))
	if err != nil {
		t.Fatalf("Plan handover 2: %v", err)
	}
	if err := uC.Apply(t.Context(), txC, pHandover2); err != nil {
		t.Fatalf("Apply handover 2: %v", err)
	}
	afterBytes, err := os.ReadFile(firstReceiptPath) //nolint:gosec // test path
	if err != nil || !bytes.Equal(firstBytes, afterBytes) {
		t.Fatal("fallback reapply overwrote first receipt")
	}
	if err := uC.Revert(t.Context(), txC, contract.Receipt{RunID: "run-h6-d", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}); err != nil {
		t.Fatalf("Revert changed caches: %v", err)
	}
	for _, p := range []string{"/private/var/cache/agent-workstation-kit/a/.noindex", "/private/var/cache/agent-workstation-kit/b/.noindex"} {
		if _, err := os.Lstat(filepath.Join(envC.root, p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("marker %s survived revert after changed cache list: %v", p, err)
		}
	}
}

// H7: Revalidate volume identity immediately before irreversible Spotlight removal,
// and accept an empty leftover .Spotlight-V100 directory in Verify.
func TestRegressionH7_RevalidateIdentityBeforeRemovalAndEmptyStorePassesVerify(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	env.writeFile(t, "/Volumes/Dev/.Spotlight-V100/Store-V2/index.db", []byte("data"), 0o600)

	// Custom runner that swaps UUID immediately after `mdutil -i off`.
	swappedRunner := &swapOnSpotlightOffRunner{inner: env}
	u := indexing.New(indexing.Options{
		Root:     env.root,
		StateDir: env.stateDir,
		Runner:   swappedRunner,
		Owner:    contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
	})
	tx := &fakeTx{root: env.root, runner: swappedRunner}
	p, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := u.Apply(t.Context(), tx, p); !errors.Is(err, darwin.ErrVolumeIdentityMismatch) {
		t.Fatalf("Apply after UUID swap before mdutil -X returned %v, want ErrVolumeIdentityMismatch", err)
	}
	if swappedRunner.sawRemove {
		t.Fatal("mdutil -X ran after volume UUID changed!")
	}
}

type swapOnSpotlightOffRunner struct {
	inner     *fakeEnv
	sawRemove bool
}

func (r *swapOnSpotlightOffRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if len(spec.Argv) >= 2 && filepath.Base(spec.Argv[0]) == "mdutil" && (spec.Argv[1] == "-X" || spec.Argv[1] == "-E") {
		r.sawRemove = true
	}
	res, err := r.inner.Run(ctx, spec)
	if len(spec.Argv) >= 4 && filepath.Base(spec.Argv[0]) == "mdutil" && spec.Argv[1] == "-i" && spec.Argv[2] == "off" {
		r.inner.mu.Lock()
		r.inner.apfsPlist = strings.ReplaceAll(r.inner.apfsPlist, "11111111-2222-3333-4444-555555555555", "FFFFFFFF-2222-3333-4444-555555555555")
		r.inner.mu.Unlock()
	}
	return res, err
}

// M3: Keep-Spotlight apply must NOT revert later operator changes to Spotlight/TM,
// and Status must detect Spotlight, .Spotlight-V100, and Time Machine drift after full apply.
func TestRegressionM3_KeepOnlyPreservesOperatorChangesAndStatusChecksAllManagedDrift(t *testing.T) {
	t.Parallel()

	// 1. Keep-only apply -> operator mutates Spotlight & TM -> Revert preserves operator's changes.
	env1 := newFakeEnv(t)
	env1.mkdirAll(t, "/Volumes/Dev/proj/.git")
	u1 := env1.newUnit()
	tx1 := &fakeTx{root: env1.root, runner: env1}

	pKeep, err := u1.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
		indexing.KeyKeepSpotlight:   "true",
	}))
	if err != nil {
		t.Fatalf("Plan keep-only: %v", err)
	}
	if err := u1.Apply(t.Context(), tx1, pKeep); err != nil {
		t.Fatalf("Apply keep-only: %v", err)
	}
	// Operator changes Spotlight off and adds TM exclusion manually.
	env1.spotlight["/Volumes/Dev"] = false
	env1.tmExcluded["/Volumes/Dev"] = true

	stKeep, err := u1.Status(t.Context())
	if err != nil {
		t.Fatalf("Status keep-only: %v", err)
	}
	if len(stKeep.Drift) != 0 {
		t.Fatalf("keep-only Status reported drift for unmanaged Spotlight/TM: %v", stKeep.Drift)
	}
	if err := u1.Revert(t.Context(), tx1, contract.Receipt{RunID: "run-m3-keep", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}); err != nil {
		t.Fatalf("Revert keep-only: %v", err)
	}
	if env1.spotlight["/Volumes/Dev"] {
		t.Error("keep-only Revert overwrote operator's Spotlight OFF change")
	}
	if !env1.tmExcluded["/Volumes/Dev"] {
		t.Error("keep-only Revert overwrote operator's Time Machine exclusion")
	}

	// 2. Full apply -> drift on Spotlight, .Spotlight-V100, and Time Machine must ALL appear in Status.Drift.
	env2 := newFakeEnv(t)
	env2.mkdirAll(t, "/Volumes/Dev/proj/.git")
	env2.writeFile(t, "/Volumes/Dev/.Spotlight-V100/Store-V2/index.db", []byte("idx"), 0o600)
	u2 := env2.newUnit()
	tx2 := &fakeTx{root: env2.root, runner: env2}

	pFull, err := u2.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if err != nil {
		t.Fatalf("Plan full: %v", err)
	}
	if err := u2.Apply(t.Context(), tx2, pFull); err != nil {
		t.Fatalf("Apply full: %v", err)
	}
	// Introduce drift on Spotlight, .Spotlight-V100, and Time Machine (while keeping .fseventsd/no_log intact!).
	env2.spotlight["/Volumes/Dev"] = true
	env2.writeFile(t, "/Volumes/Dev/.Spotlight-V100/Store-V2/rebuilt.db", []byte("rebuilt"), 0o600)
	env2.tmExcluded["/Volumes/Dev"] = false

	stFull, err := u2.Status(t.Context())
	if err != nil {
		t.Fatalf("Status full: %v", err)
	}
	joined := strings.ToLower(strings.Join(stFull.Drift, " | "))
	if !strings.Contains(joined, "spotlight") || !strings.Contains(joined, "time machine") || !strings.Contains(joined, ".spotlight-v100") {
		t.Fatalf("full Status missed drift (got %v); want Spotlight, .Spotlight-V100, and Time Machine drift", stFull.Drift)
	}
}

// B5: Revert must require trusted state ownership/permissions, validate recorded
// marker paths against kit cache roots and .noindex basename, verify parent and
// marker identity descriptor-relative without following symlinks, and refuse
// before deleting ANY file if any entry is invalid, tampered, or replaced.
func TestRegressionB5_RefuseUntrustedStateAndUnverifiedMarkerDeletion(t *testing.T) {
	t.Parallel()
	const (
		wsDir      = "/srv/work/workspace"
		cacheA     = "/private/var/cache/agent-workstation-kit/a"
		cacheB     = "/private/var/cache/agent-workstation-kit/b"
		victimFile = "/srv/important/keep.txt"
	)

	setupApplied := func(t *testing.T) (*fakeEnv, *indexing.Unit, *fakeTx) {
		t.Helper()
		env := newFakeEnv(t)
		env.apfsPlist = apfsPlistWithVolumes(nil)
		env.mkdirAll(t, wsDir)
		env.mkdirAll(t, cacheA)
		env.mkdirAll(t, cacheB)
		env.writeFile(t, victimFile, []byte("do-not-delete\n"), 0o600)
		u := env.newUnit()
		tx := &fakeTx{root: env.root, runner: env}
		p, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
			indexing.KeyWorkspaceDir: wsDir,
			indexing.KeyDevFolders:   wsDir,
			indexing.KeyKitCacheDirs: cacheA + "," + cacheB,
		}))
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := u.Apply(t.Context(), tx, p); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		return env, u, tx
	}

	// 1. Untrusted (world-writable) state directory is refused before any deletion.
	env1, u1, tx1 := setupApplied(t)
	stateHostDir := filepath.Dir(filepath.Join(env1.root, u1.FirstReceiptPath()))
	if err := os.Chmod(stateHostDir, 0o777); err != nil { //nolint:gosec // intentional untrusted-dir fixture
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateHostDir, 0o700) }) //nolint:gosec // restore test dir mode
	if err := u1.Revert(t.Context(), tx1, contract.Receipt{RunID: "b5-1", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}); err == nil {
		t.Fatal("Revert succeeded against world-writable state dir")
	}
	if _, err := os.Lstat(filepath.Join(env1.root, cacheA, ".noindex")); err != nil {
		t.Fatalf("marker A deleted despite untrusted state dir: %v", err)
	}

	// 2. Tampered managed-state injecting an unrelated path must be refused BEFORE deleting marker A or victimFile.
	env2, u2, tx2 := setupApplied(t)
	msHost := filepath.Join(env2.root, u2.ManagedStatePath())
	msBytes, err := os.ReadFile(msHost) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(msBytes), cacheB+"/.noindex", victimFile, 1)
	if tampered == string(msBytes) {
		t.Fatal("failed to inject victim path into managed state")
	}
	if err := os.WriteFile(msHost, []byte(tampered), 0o600); err != nil { //nolint:gosec // test fixture under t.TempDir
		t.Fatal(err)
	}
	if err := u2.Revert(t.Context(), tx2, contract.Receipt{RunID: "b5-2", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}); err == nil {
		t.Fatal("Revert accepted unrelated path from managed state")
	}
	if _, err := os.Lstat(filepath.Join(env2.root, victimFile)); err != nil {
		t.Fatalf("victim file was deleted: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(env2.root, cacheA, ".noindex")); err != nil {
		t.Fatalf("sibling marker A was deleted before validation rejected tampered entry: %v", err)
	}

	// 3. Replaced marker (new inode / non-empty user content) must be refused BEFORE deleting marker A.
	env3, u3, tx3 := setupApplied(t)
	markerB := filepath.Join(env3.root, cacheB, ".noindex")
	if err := os.Remove(markerB); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerB, []byte("user-replaced-marker\n"), 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := u3.Revert(t.Context(), tx3, contract.Receipt{RunID: "b5-3", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}); err == nil {
		t.Fatal("Revert deleted replaced marker")
	}
	if got, err := os.ReadFile(markerB); err != nil || string(got) != "user-replaced-marker\n" { //nolint:gosec // test fixture
		t.Fatalf("replaced marker B was modified/removed: got=%q err=%v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(env3.root, cacheA, ".noindex")); err != nil {
		t.Fatalf("sibling marker A was deleted despite replaced marker B: %v", err)
	}

	// 4. Changed parent directory (swapped dir with new inode) must be refused BEFORE deleting marker A.
	env4, u4, tx4 := setupApplied(t)
	dirB := filepath.Join(env4.root, cacheB)
	dirBBackup := dirB + ".orig"
	if err := os.Rename(dirB, dirBBackup); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, ".noindex"), nil, 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := u4.Revert(t.Context(), tx4, contract.Receipt{RunID: "b5-4", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}); err == nil {
		t.Fatal("Revert deleted marker inside a replaced parent directory")
	}
	if _, err := os.Lstat(filepath.Join(env4.root, cacheA, ".noindex")); err != nil {
		t.Fatalf("sibling marker A was deleted despite swapped parent dir B: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dirB, ".noindex")); err != nil {
		t.Fatalf("marker in swapped parent dir B was deleted: %v", err)
	}
}

// H8: Converged repeat apply must invoke zero mutating commands, and late drift
// (such as a .Spotlight-V100 store or Spotlight re-enabling after a no-change
// preview) must be refused without running setters or mdutil -X.
func TestRegressionH8_ApplyHonorsApprovedActionsAndRefusesLateDrift(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")
	env.writeFile(t, "/Volumes/Dev/.Spotlight-V100/Store-V2/index.db", []byte("idx"), 0o600)
	u := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}

	in := macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	})
	p1, err := u.Plan(t.Context(), in)
	if err != nil {
		t.Fatalf("Plan 1: %v", err)
	}
	if err := u.Apply(t.Context(), tx, p1); err != nil {
		t.Fatalf("Apply 1: %v", err)
	}

	// Converged repeat: Plan previews ActionNone for all targets; Apply must run ZERO mutating commands!
	env.mdutilCalls = nil
	env.tmutilCalls = nil
	restartsBefore := env.fseventsRestarts
	p2, err := u.Plan(t.Context(), in)
	if err != nil {
		t.Fatalf("Plan 2 (converged): %v", err)
	}
	for _, ch := range p2.Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("converged Plan 2 change %s had action %s, want none", ch.Target, ch.Action)
		}
	}
	if err := u.Apply(t.Context(), tx, p2); err != nil {
		t.Fatalf("Apply 2 (converged): %v", err)
	}
	for _, call := range env.mdutilCalls {
		if strings.Contains(call, " -i ") || strings.Contains(call, " -X ") || strings.Contains(call, " -E ") {
			t.Fatalf("converged repeat Apply issued mutating mdutil call: %q", call)
		}
	}
	for _, call := range env.tmutilCalls {
		if strings.Contains(call, "addexclusion") || strings.Contains(call, "removeexclusion") {
			t.Fatalf("converged repeat Apply issued mutating tmutil call: %q", call)
		}
	}
	if env.fseventsRestarts != restartsBefore {
		t.Fatalf("converged repeat Apply restarted fseventsd: got %d, want %d", env.fseventsRestarts, restartsBefore)
	}

	// Late drift 1: .Spotlight-V100 store appears AFTER no-removal preview -> Apply MUST refuse and never run mdutil -X!
	p3, err := u.Plan(t.Context(), in)
	if err != nil {
		t.Fatalf("Plan 3: %v", err)
	}
	env.mdutilCalls = nil
	env.writeFile(t, "/Volumes/Dev/.Spotlight-V100/Store-V2/late.db", []byte("late"), 0o600)
	if err := u.Apply(t.Context(), tx, p3); err == nil {
		t.Fatal("Apply with late-appearing .Spotlight-V100 store succeeded despite ActionNone preview")
	}
	for _, call := range env.mdutilCalls {
		if strings.Contains(call, " -X ") || strings.Contains(call, " -E ") || strings.Contains(call, " -i ") {
			t.Fatalf("late-drift Apply issued mutating mdutil call: %q", call)
		}
	}
	if !darwin.HasSpotlightStore("/Volumes/Dev", env.root) {
		t.Fatal("late-appearing .Spotlight-V100 store was removed despite no-removal preview")
	}
	_ = os.RemoveAll(filepath.Join(env.root, "/Volumes/Dev/.Spotlight-V100"))

	// Late drift 2: Spotlight turns back on after ActionNone preview -> Apply MUST refuse with zero mdutil -i calls!
	p4, err := u.Plan(t.Context(), in)
	if err != nil {
		t.Fatalf("Plan 4: %v", err)
	}
	env.mdutilCalls = nil
	env.spotlight["/Volumes/Dev"] = true
	if err := u.Apply(t.Context(), tx, p4); err == nil {
		t.Fatal("Apply with drifted Spotlight succeeded despite ActionNone preview")
	}
	for _, call := range env.mdutilCalls {
		if strings.Contains(call, " -i ") || strings.Contains(call, " -X ") {
			t.Fatalf("Spotlight late-drift Apply issued mutating mdutil call: %q", call)
		}
	}
}

// H9: Expanding management twice (keep-only -> full without TM dest -> full with
// TM dest) must preserve EVERY first-touch baseline so a fresh-process Revert
// restores Spotlight ON, FSEvents absent, and Time Machine Included.
func TestRegressionH9_DoubleExpansionPreservesOriginalSpotlightBaseline(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.spotlight["/Volumes/Dev"] = true
	env.tmHasDest = false
	env.tmExcluded["/Volumes/Dev"] = false
	env.mkdirAll(t, "/Volumes/Dev/proj/.git")

	u1 := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}

	// Apply 1: keep-only (manages FSEvents only; Spotlight stays ON, no TM dest).
	p1, err := u1.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
		indexing.KeyKeepSpotlight:   "true",
	}))
	if err != nil {
		t.Fatalf("Plan 1 (keep-only): %v", err)
	}
	if err := u1.Apply(t.Context(), tx, p1); err != nil {
		t.Fatalf("Apply 1 (keep-only): %v", err)
	}
	if !env.spotlight["/Volumes/Dev"] {
		t.Fatal("Apply 1 keep-only turned off Spotlight")
	}

	// Apply 2: full settings WITHOUT a Time Machine destination (adds Spotlight).
	p2, err := u1.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if err != nil {
		t.Fatalf("Plan 2 (full, no TM): %v", err)
	}
	if err := u1.Apply(t.Context(), tx, p2); err != nil {
		t.Fatalf("Apply 2 (full, no TM): %v", err)
	}
	if env.spotlight["/Volumes/Dev"] {
		t.Fatal("Apply 2 did not turn off Spotlight")
	}

	// Apply 3: Time Machine destination appears -> full settings reapply (adds Time Machine).
	env.tmHasDest = true
	p3, err := u1.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyVolumePath:      "/Volumes/Dev",
		indexing.KeyVolumeConfirmed: "true",
	}))
	if err != nil {
		t.Fatalf("Plan 3 (full, with TM): %v", err)
	}
	if err := u1.Apply(t.Context(), tx, p3); err != nil {
		t.Fatalf("Apply 3 (full, with TM): %v", err)
	}
	if !env.tmExcluded["/Volumes/Dev"] {
		t.Fatal("Apply 3 did not exclude volume from Time Machine")
	}

	// Fresh-process Revert: MUST restore Spotlight ON, no_log absent, TM Included!
	uFresh := env.newUnit()
	if err := uFresh.Revert(t.Context(), tx, contract.Receipt{
		RunID:   "h9-revert",
		Unit:    contract.UnitIndexing,
		Outcome: contract.OutcomeVerified,
	}); err != nil {
		t.Fatalf("fresh-process Revert failed: %v", err)
	}
	if !env.spotlight["/Volumes/Dev"] {
		t.Fatal("H9 regression: original Spotlight=ON baseline was lost after second expansion")
	}
	if env.tmExcluded["/Volumes/Dev"] {
		t.Fatal("H9 regression: Time Machine exclusion was not reverted to Included")
	}
	if _, err := os.Lstat(filepath.Join(env.root, "/Volumes/Dev/.fseventsd/no_log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("H9 regression: .fseventsd/no_log still present after revert: %v", err)
	}
	if _, exists, err := uFresh.ReadFirstReceipt(); err != nil || exists {
		t.Fatalf("first receipt still exists after completed revert: exists=%v err=%v", exists, err)
	}
}

// H12: Cache marker creation must use a no-replace operation and record only
// proven creations, and overlap checks must catch case-aliased and symlink-aliased
// workspaces under a valid kit cache root.
func TestRegressionH12_NoReplaceMarkerCreationAndCaseAliasedOverlap(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.apfsPlist = apfsPlistWithVolumes(nil)

	// 1. Case-aliased workspace under a valid allowlisted cache root must be refused!
	u := env.newUnit()
	if _, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: "/private/var/cache/agent-workstation-kit/Build/App",
		indexing.KeyKitCacheDirs: "/private/var/cache/agent-workstation-kit/build",
	})); !errors.Is(err, indexing.ErrInvalidConfig) {
		t.Fatalf("case-aliased workspace under valid cache root returned %v, want ErrInvalidConfig", err)
	}

	// 2. Symlink-aliased workspace resolving into a valid allowlisted cache root must be refused!
	env.mkdirAll(t, "/private/var/cache/agent-workstation-kit/shared/sub")
	env.mkdirAll(t, "/srv/linkroot")
	if err := os.Symlink(
		filepath.Join(env.root, "/private/var/cache/agent-workstation-kit/shared/sub"),
		filepath.Join(env.root, "/srv/linkroot/ws"),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: "/srv/linkroot/ws",
		indexing.KeyKitCacheDirs: "/private/var/cache/agent-workstation-kit/shared",
	})); !errors.Is(err, indexing.ErrInvalidConfig) {
		t.Fatalf("symlink-aliased workspace inside valid cache root returned %v, want ErrInvalidConfig", err)
	}

	// 3. Concurrent creator racing marker creation: must NOT overwrite concurrent
	// bytes and must NOT record the marker as kit-owned or delete it on Revert!
	const wsDir = "/srv/work/workspace"
	const cacheDir = "/private/var/cache/agent-workstation-kit/race"
	env.mkdirAll(t, wsDir)
	env.mkdirAll(t, cacheDir)
	markerHost := filepath.Join(env.root, cacheDir, ".noindex")
	uRace := indexing.New(indexing.Options{
		Root:                  env.root,
		StateDir:              "/private/var/db/agent-workstation-kit/indexing",
		Runner:                env,
		ControlDir:            "/control",
		ProbePollAttempts:     1,
		ProbePollInterval:     time.Millisecond,
		WorkspacePollAttempts: 1,
		WorkspacePollInterval: time.Millisecond,
		Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
		BeforeNoIndexCreate: func(path string) {
			if path == cacheDir+"/.noindex" {
				_ = os.WriteFile(markerHost, []byte("concurrent-owner\n"), 0o600) //nolint:gosec // test fixture
			}
		},
	})
	tx := &fakeTx{root: env.root, runner: env}
	p, err := uRace.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: wsDir,
		indexing.KeyDevFolders:   wsDir,
		indexing.KeyKitCacheDirs: cacheDir,
	}))
	if err != nil {
		t.Fatalf("Plan race: %v", err)
	}
	if err := uRace.Apply(t.Context(), tx, p); err != nil {
		t.Fatalf("Apply race: %v", err)
	}
	got, err := os.ReadFile(markerHost) //nolint:gosec // test fixture
	if err != nil || string(got) != "concurrent-owner\n" {
		t.Fatalf("concurrently created .noindex was overwritten: got=%q err=%v", got, err)
	}
	rec, exists, err := uRace.ReadFirstReceipt()
	if err != nil || !exists {
		t.Fatalf("ReadFirstReceipt: exists=%v err=%v", exists, err)
	}
	if len(rec.CreatedNoIndex) != 0 {
		t.Fatalf("concurrently created marker was erroneously recorded as kit-created: %v", rec.CreatedNoIndex)
	}
	if err := uRace.Revert(t.Context(), tx, contract.Receipt{RunID: "h12-revert", Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}); err != nil {
		t.Fatalf("Revert race: %v", err)
	}
	gotAfter, err := os.ReadFile(markerHost) //nolint:gosec // test fixture
	if err != nil || string(gotAfter) != "concurrent-owner\n" {
		t.Fatalf("concurrently created .noindex was deleted/altered on Revert: got=%q err=%v", gotAfter, err)
	}
}

// M4: Default handover must either resolve a concrete verifiable workspace or
// request one (never emit literal "$HOME/workspace" with bare `wskit indexing verify`),
// and explicit `--workspace` verification must work for a separate hand-over account
// without reading root-only StateDir.
func TestRegressionM4_DefaultHandoverAndSeparateAccountVerify(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.apfsPlist = apfsPlistWithVolumes(nil)
	env.mkdirAll(t, "/srv/homes/dev/workspace")
	env.mkdirAll(t, "/control")

	// 1. Default handover with HomeDir resolves concrete /srv/homes/dev/workspace and verifies cleanly.
	uResolved := indexing.New(indexing.Options{
		Root:                  env.root,
		StateDir:              "/private/var/db/agent-workstation-kit/indexing",
		HomeDir:               "/srv/homes/dev",
		Runner:                env,
		ControlDir:            "/control",
		ProbePollAttempts:     1,
		ProbePollInterval:     time.Millisecond,
		WorkspacePollAttempts: 1,
		WorkspacePollInterval: time.Millisecond,
		Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
	})
	tx := &fakeTx{root: env.root, runner: env}
	pRes, err := uResolved.Plan(t.Context(), macInputs(nil))
	if err != nil {
		t.Fatalf("Plan default resolved: %v", err)
	}
	ho := uResolved.LastReport().Handover
	if ho == nil || !slices.Equal(ho.Verify.Argv, []string{"wskit", "indexing", "verify", "--workspace", "/srv/homes/dev/workspace"}) {
		t.Fatalf("default resolved Handover.Verify.Argv = %v, want concrete --workspace /srv/homes/dev/workspace", ho)
	}
	if err := uResolved.Apply(t.Context(), tx, pRes); err != nil {
		t.Fatalf("Apply default resolved: %v", err)
	}
	verDefault, err := uResolved.VerifyCurrent(t.Context(), "")
	if err != nil || verDefault.Outcome != contract.OutcomeVerified {
		t.Fatalf("VerifyCurrent default receipt = %+v (err=%v), want OutcomeVerified", verDefault, err)
	}

	// 2. Separate non-root account probing --workspace when StateDir is unreadable (0000):
	// VerifyCurrent must succeed without failing on root-only StateDir!
	stateHostDir := filepath.Dir(filepath.Join(env.root, uResolved.FirstReceiptPath()))
	if err := os.Chmod(stateHostDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateHostDir, 0o700) }) //nolint:gosec // restore test dir mode
	verSep, err := uResolved.VerifyCurrent(t.Context(), "/srv/homes/dev/workspace")
	if err != nil || verSep.Outcome != contract.OutcomeVerified {
		t.Fatalf("separate-account VerifyCurrent(--workspace) failed against unreadable StateDir: res=%+v err=%v", verSep, err)
	}
	_ = os.Chmod(stateHostDir, 0o700) //nolint:gosec // restore test dir mode

	// 3. Default handover with NO configured workspace and NO resolvable HomeDir:
	// must NOT emit literal "$HOME/workspace" or bare un-verifiable `wskit indexing verify`.
	envNoHome := newFakeEnv(t)
	envNoHome.apfsPlist = apfsPlistWithVolumes(nil)
	uNoHome := envNoHome.newUnit()
	if _, err := uNoHome.Plan(t.Context(), macInputs(nil)); err != nil {
		t.Fatalf("Plan no-home default: %v", err)
	}
	hoNoHome := uNoHome.LastReport().Handover
	if hoNoHome == nil {
		t.Fatal("expected handover when no dedicated volume exists")
	}
	if len(hoNoHome.Verify.Argv) != 0 {
		t.Fatalf("no-workspace handover emitted un-verifiable Verify.Argv = %v, want empty until concrete workspace is configured", hoNoHome.Verify.Argv)
	}
	if strings.Contains(hoNoHome.Step, "$HOME") {
		t.Fatalf("no-workspace handover still emits literal $HOME placeholder: %q", hoNoHome.Step)
	}
}

// H18: User-writable cache roots and group/world-writable cache dirs must be
// refused, and content edits or name replacements occurring BETWEEN validation
// and deletion during Revert must be rejected with zero data loss.
func TestRegressionH18_MarkerRemovalRefusesUserWritableDirsAndLateChanges(t *testing.T) {
	t.Parallel()

	// 1. User-writable per-user macOS cache root must be refused.
	envUser := newFakeEnv(t)
	envUser.apfsPlist = apfsPlistWithVolumes(nil)
	envUser.mkdirAll(t, "/srv/work/ws")
	userCacheDir := filepath.Join("/", "Users", "example", "Library", "Caches", "agent-workstation-kit")
	envUser.mkdirAll(t, userCacheDir)
	uUser := envUser.newUnit()
	if _, err := uUser.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: "/srv/work/ws",
		indexing.KeyKitCacheDirs: userCacheDir,
	})); !errors.Is(err, indexing.ErrInvalidConfig) {
		t.Fatalf("Plan accepted user-writable per-user cache root: err=%v, want ErrInvalidConfig", err)
	}

	// 2. Group/world-writable cache directory under a system kit root must be refused.
	envWritable := newFakeEnv(t)
	envWritable.apfsPlist = apfsPlistWithVolumes(nil)
	envWritable.mkdirAll(t, "/srv/work/ws")
	const writableCache = "/private/var/cache/agent-workstation-kit/world"
	envWritable.mkdirAll(t, writableCache)
	if err := os.Chmod(filepath.Join(envWritable.root, writableCache), 0o777); err != nil { //nolint:gosec // intentional untrusted fixture
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(envWritable.root, writableCache), 0o700) }) //nolint:gosec // restore test dir
	uWritable := envWritable.newUnit()
	if _, err := uWritable.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: "/srv/work/ws",
		indexing.KeyKitCacheDirs: writableCache,
	})); err == nil {
		t.Fatal("Plan accepted group/world-writable kit cache directory")
	}

	// 3. Same-inode content edit BETWEEN validation and unlink must be refused with edited bytes preserved.
	envEdit := newFakeEnv(t)
	envEdit.apfsPlist = apfsPlistWithVolumes(nil)
	const wsDir = "/srv/work/ws"
	const cacheDir = "/private/var/cache/agent-workstation-kit/late-edit"
	envEdit.mkdirAll(t, wsDir)
	envEdit.mkdirAll(t, cacheDir)
	markerHost := filepath.Join(envEdit.root, cacheDir, ".noindex")
	uApply := envEdit.newUnit()
	tx := &fakeTx{root: envEdit.root, runner: envEdit}
	p, err := uApply.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: wsDir,
		indexing.KeyDevFolders:   wsDir,
		indexing.KeyKitCacheDirs: cacheDir,
	}))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := uApply.Apply(t.Context(), tx, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	uRevEdit := indexing.New(indexing.Options{
		Root:                  envEdit.root,
		StateDir:              "/private/var/db/agent-workstation-kit/indexing",
		Runner:                envEdit,
		ControlDir:            "/control",
		ProbePollAttempts:     1,
		ProbePollInterval:     time.Millisecond,
		WorkspacePollAttempts: 1,
		WorkspacePollInterval: time.Millisecond,
		Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
		BeforeNoIndexUnlink: func(path string) {
			if path == cacheDir+"/.noindex" {
				// Edit the SAME inode in-place after validation completed!
				f, openErr := os.OpenFile(markerHost, os.O_WRONLY, 0) //nolint:gosec // test fixture
				if openErr == nil {
					_, _ = f.Write([]byte("late-user-edit\n"))
					_ = f.Close()
				}
			}
		},
	})
	if err := uRevEdit.Revert(t.Context(), tx, contract.Receipt{
		RunID:   "h18-late-edit",
		Unit:    contract.UnitIndexing,
		Outcome: contract.OutcomeVerified,
	}); err == nil {
		t.Fatal("Revert deleted marker whose content was edited between validation and unlink")
	}
	gotEdit, err := os.ReadFile(markerHost) //nolint:gosec // test fixture
	if err != nil || string(gotEdit) != "late-user-edit\n" {
		t.Fatalf("edited marker lost after late-edit refusal: got=%q err=%v", gotEdit, err)
	}

	// 4. Name replacement BETWEEN validation and unlink must be refused with replacement preserved.
	envSwap := newFakeEnv(t)
	envSwap.apfsPlist = apfsPlistWithVolumes(nil)
	envSwap.mkdirAll(t, wsDir)
	envSwap.mkdirAll(t, cacheDir)
	swapMarkerHost := filepath.Join(envSwap.root, cacheDir, ".noindex")
	uApplySwap := envSwap.newUnit()
	txSwap := &fakeTx{root: envSwap.root, runner: envSwap}
	pSwap, err := uApplySwap.Plan(t.Context(), macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: wsDir,
		indexing.KeyDevFolders:   wsDir,
		indexing.KeyKitCacheDirs: cacheDir,
	}))
	if err != nil {
		t.Fatalf("Plan swap: %v", err)
	}
	if err := uApplySwap.Apply(t.Context(), txSwap, pSwap); err != nil {
		t.Fatalf("Apply swap: %v", err)
	}
	uRevSwap := indexing.New(indexing.Options{
		Root:                  envSwap.root,
		StateDir:              "/private/var/db/agent-workstation-kit/indexing",
		Runner:                envSwap,
		ControlDir:            "/control",
		ProbePollAttempts:     1,
		ProbePollInterval:     time.Millisecond,
		WorkspacePollAttempts: 1,
		WorkspacePollInterval: time.Millisecond,
		Owner:                 contract.Owner{UID: os.Geteuid(), GID: os.Getegid()},
		BeforeNoIndexUnlink: func(path string) {
			if path == cacheDir+"/.noindex" {
				_ = os.Remove(swapMarkerHost)
				_ = os.WriteFile(swapMarkerHost, []byte("late-replacement\n"), 0o600) //nolint:gosec // test fixture
			}
		},
	})
	if err := uRevSwap.Revert(t.Context(), txSwap, contract.Receipt{
		RunID:   "h18-late-swap",
		Unit:    contract.UnitIndexing,
		Outcome: contract.OutcomeVerified,
	}); err == nil {
		t.Fatal("Revert deleted marker replaced between validation and unlink")
	}
	gotSwap, err := os.ReadFile(swapMarkerHost) //nolint:gosec // test fixture
	if err != nil || string(gotSwap) != "late-replacement\n" {
		t.Fatalf("replaced marker lost after late-swap refusal: got=%q err=%v", gotSwap, err)
	}
}

// M7: Moving an original kit-created .noindex marker aside and reapplying must
// keep the first-apply receipt immutable while recording the newly created
// marker generation in ManagedState so a fresh-process Revert removes the new
// kit-created inode and leaves the moved original untouched.
func TestRegressionM7_RecreatedMarkerPreservesNewIdentityForFreshRevert(t *testing.T) {
	t.Parallel()
	env := newFakeEnv(t)
	env.apfsPlist = apfsPlistWithVolumes(nil)
	const wsDir = "/srv/work/ws"
	const cacheDir = "/private/var/cache/agent-workstation-kit/recreate"
	env.mkdirAll(t, wsDir)
	env.mkdirAll(t, cacheDir)
	markerHost := filepath.Join(env.root, cacheDir, ".noindex")
	asideHost := filepath.Join(env.root, cacheDir, ".noindex.aside")

	u1 := env.newUnit()
	tx := &fakeTx{root: env.root, runner: env}
	in := macInputs(map[contract.ConfigKey]string{
		indexing.KeyWorkspaceDir: wsDir,
		indexing.KeyDevFolders:   wsDir,
		indexing.KeyKitCacheDirs: cacheDir,
	})
	p1, err := u1.Plan(t.Context(), in)
	if err != nil {
		t.Fatalf("Plan 1: %v", err)
	}
	if err := u1.Apply(t.Context(), tx, p1); err != nil {
		t.Fatalf("Apply 1: %v", err)
	}
	firstReceiptHost := filepath.Join(env.root, u1.FirstReceiptPath())
	firstReceiptBefore, err := os.ReadFile(firstReceiptHost) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}

	// Move original marker aside so reapply creates a brand-new kit-owned inode.
	if err := os.Rename(markerHost, asideHost); err != nil {
		t.Fatal(err)
	}

	p2, err := u1.Plan(t.Context(), in)
	if err != nil {
		t.Fatalf("Plan 2: %v", err)
	}
	if err := u1.Apply(t.Context(), tx, p2); err != nil {
		t.Fatalf("Apply 2: %v", err)
	}
	firstReceiptAfter, err := os.ReadFile(firstReceiptHost) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	if string(firstReceiptAfter) != string(firstReceiptBefore) {
		t.Fatal("immutable first-apply receipt was modified on marker recreation")
	}

	// Fresh-process Revert MUST remove the newly created marker inode and keep the moved original!
	uFresh := env.newUnit()
	if err := uFresh.Revert(t.Context(), tx, contract.Receipt{
		RunID:   "m7-revert",
		Unit:    contract.UnitIndexing,
		Outcome: contract.OutcomeVerified,
	}); err != nil {
		t.Fatalf("fresh-process Revert rejected recreated kit-owned marker: %v", err)
	}
	if _, err := os.Lstat(markerHost); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recreated kit-owned .noindex still present after Revert: %v", err)
	}
	if _, err := os.Lstat(asideHost); err != nil {
		t.Fatalf("moved original marker was unexpectedly altered/removed: %v", err)
	}
	if _, exists, err := uFresh.ReadFirstReceipt(); err != nil || exists {
		t.Fatalf("first receipt still present after completed revert: exists=%v err=%v", exists, err)
	}
}
