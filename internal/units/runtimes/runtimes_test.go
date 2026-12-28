package runtimes_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin/darwintest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type revertTx struct {
	declared      map[string]bool
	backups       map[contract.BackupRef][]byte
	failWriteOnce bool
	writeCalled   bool
	runCalled     bool
}

var (
	_ contract.Tx           = (*revertTx)(nil)
	_ runtimes.BackupReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	r.writeCalled = true
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.failWriteOnce {
		r.failWriteOnce = false
		return errors.New("injected write interruption")
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Emit(contract.Event) {}
func (r *revertTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return errors.New("not implemented")
}
func (r *revertTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error {
	return errors.New("not implemented")
}
func (r *revertTx) RemoveBlock(context.Context, string, contract.BlockID) error {
	return errors.New("not implemented")
}
func (r *revertTx) Package(context.Context, contract.PackageState) error {
	return errors.New("not implemented")
}
func (r *revertTx) Service(context.Context, contract.ServiceState) error {
	return errors.New("not implemented")
}
func (r *revertTx) UserGroup(context.Context, contract.UserGroupState) error {
	return errors.New("not implemented")
}
func (r *revertTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, errors.New("not implemented")
}
func (r *revertTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return errors.New("not implemented")
}
func (r *revertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	r.runCalled = true
	return contract.CommandResult{}, nil
}

func TestPinValidationAndMiseLockfileFormat(t *testing.T) {
	t.Parallel()
	validSum := strings.Repeat("a", 64)
	validArt := []runtimes.PlatformArtifact{{
		Platform: "linux-x64",
		URL:      "https://example.com/releases/1.2.3/node.tar.xz",
		SHA256:   validSum,
	}}

	for _, badVer := range []string{"latest", "lts", "3.13", "v22.16.0", "01.2.3", ""} {
		ps := runtimes.PinSet{
			MinMiseVersion:    runtimes.DefaultMiseMinVer,
			MinimumReleaseAge: runtimes.DefaultReleaseAge,
			Pins:              []runtimes.RuntimePin{{Name: "node", Version: badVer, Platforms: validArt}},
		}
		if err := runtimes.ValidatePinSet(ps); !errors.Is(err, runtimes.ErrPinUnavailable) {
			t.Fatalf("ValidatePinSet(version=%q) = %v, want ErrPinUnavailable", badVer, err)
		}
	}

	badDigest := runtimes.PinSet{
		MinMiseVersion:    runtimes.DefaultMiseMinVer,
		MinimumReleaseAge: runtimes.DefaultReleaseAge,
		Pins: []runtimes.RuntimePin{{
			Name:    "node",
			Version: "22.16.0",
			Platforms: []runtimes.PlatformArtifact{{
				Platform: "linux-x64",
				URL:      "https://example.com/dist/node.tar.xz",
				SHA256:   "not-hex",
			}},
		}},
	}
	if err := runtimes.ValidatePinSet(badDigest); !errors.Is(err, runtimes.ErrChecksumMismatch) {
		t.Fatalf("ValidatePinSet(bad sha256) = %v, want ErrChecksumMismatch", err)
	}

	for _, badURL := range []string{"http://example.com/dist/", "https://:443/dist/", "https://user@example.com/dist/"} {
		ps := runtimes.PinSet{
			MinMiseVersion:    runtimes.DefaultMiseMinVer,
			MinimumReleaseAge: runtimes.DefaultReleaseAge,
			Pins: []runtimes.RuntimePin{{
				Name:      "node",
				Version:   "22.16.0",
				Platforms: []runtimes.PlatformArtifact{{Platform: "linux-x64", URL: badURL, SHA256: validSum}},
			}},
		}
		if err := runtimes.ValidatePinSet(ps); !errors.Is(err, runtimes.ErrInvalidConfig) {
			t.Fatalf("ValidatePinSet(url=%q) = %v, want ErrInvalidConfig", badURL, err)
		}
	}

	// Verify Mise 2026.8.0 lockfile format and official Node v24.18.0 digests.
	lockBytes, err := runtimes.RenderMiseLockfile(runtimes.DefaultPinSet())
	if err != nil {
		t.Fatalf("RenderMiseLockfile: %v", err)
	}
	lockText := string(lockBytes)
	for _, want := range []string{
		"lockfile_version = 1",
		"[tools.node.platforms.linux-arm64]",
		`url = "https://nodejs.org/dist/v24.18.0/node-v24.18.0-linux-arm64.tar.gz"`,
		`checksum = "sha256:6b4484c2190274175df9aa8f28e2d758a819cb1c1fe6ab481e2f95b463ab8508"`,
		"[tools.node.platforms.linux-x64]",
		`url = "https://nodejs.org/dist/v24.18.0/node-v24.18.0-linux-x64.tar.gz"`,
		`checksum = "sha256:783130984963db7ba9cbd01089eaf2c2efb055c7c1693c943174b967b3050cb8"`,
		"[tools.node.platforms.macos-arm64]",
		`url = "https://nodejs.org/dist/v24.18.0/node-v24.18.0-darwin-arm64.tar.gz"`,
		`checksum = "sha256:e1a97e14c99c803e96c7339403282ea05a499c32f8d83defe9ef5ec66f979ed1"`,
		"[tools.node.platforms.macos-x64]",
		`url = "https://nodejs.org/dist/v24.18.0/node-v24.18.0-darwin-x64.tar.gz"`,
		`checksum = "sha256:dfd0dbd3e721503434df7b7205e719f61b3a3a31b2bcf9729b8b91fea240f080"`,
	} {
		if !strings.Contains(lockText, want) {
			t.Fatalf("lockfile missing %q:\n%s", want, lockText)
		}
	}
}

func TestPlanAndApplyStopOnWithdrawnArtifactAndChecksumMismatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	homeDir := filepath.Join(realTmp, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	miseStub := filepath.Join(realTmp, "mise")
	if err := os.WriteFile(miseStub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // temp stub binary
		t.Fatalf("write mise stub: %v", err)
	}

	cases := []struct {
		name    string
		wantErr error
		errFn   func(pin runtimes.RuntimePin) error
	}{
		{
			name:    "withdrawn-artefact",
			wantErr: runtimes.ErrPinUnavailable,
			errFn: func(pin runtimes.RuntimePin) error {
				return fmt.Errorf("%w: 404 for %s@%s", runtimes.ErrPinUnavailable, pin.Name, pin.Version)
			},
		},
		{
			name:    "checksum-mismatch",
			wantErr: runtimes.ErrChecksumMismatch,
			errFn: func(pin runtimes.RuntimePin) error {
				return fmt.Errorf("%w: upstream digest changed for %s@%s", runtimes.ErrChecksumMismatch, pin.Name, pin.Version)
			},
		},
	}

	for _, tc := range cases {
		// 1. Fails closed at Plan time.
		hostPlan := runtimes.NewOSHost("linux", homeDir,
			runtimes.WithMiseBinary(miseStub),
			runtimes.WithPinChecker(func(_ context.Context, pin runtimes.RuntimePin) error {
				return tc.errFn(pin)
			}),
		)
		if _, err := runtimes.New(hostPlan).Plan(ctx, contract.Inputs{}); !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: Plan = %v, want %v", tc.name, err, tc.wantErr)
		}

		// 2. Passes Plan, then fails closed at Apply BEFORE any file write or mise run.
		var failNow atomic.Bool
		hostApply := runtimes.NewOSHost("linux", homeDir,
			runtimes.WithMiseBinary(miseStub),
			runtimes.WithPinChecker(func(_ context.Context, pin runtimes.RuntimePin) error {
				if failNow.Load() {
					return tc.errFn(pin)
				}
				return nil
			}),
		)
		u := runtimes.New(hostApply)
		plan, err := u.Plan(ctx, contract.Inputs{})
		if err != nil {
			t.Fatalf("%s: Plan before fault: %v", tc.name, err)
		}
		failNow.Store(true)
		rtx := &revertTx{declared: map[string]bool{}}
		if err := u.Apply(ctx, rtx, plan); !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: Apply = %v, want %v", tc.name, err, tc.wantErr)
		}
		if rtx.writeCalled || rtx.runCalled {
			t.Fatalf("%s: expected zero writes/runs on Apply failure, got write=%t run=%t", tc.name, rtx.writeCalled, rtx.runCalled)
		}
	}
}

func TestFreshHomeWithoutMiseDirAndPlanIDReflectsNeedsInstall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	osName := "linux"
	if runtime.GOOS == "darwin" {
		osName = "macos"
	}

	// Fresh home: ~/.config/mise does NOT exist yet!
	freshHome := filepath.Join(realTmp, "fresh-home")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, dir := range []string{freshHome, journalDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	miseStub := filepath.Join(realTmp, "mise")
	if err := os.WriteFile(miseStub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // temp stub binary
		t.Fatalf("write mise stub: %v", err)
	}

	ps := runtimes.DefaultPinSet()
	pinByName := map[string]string{}
	for _, p := range ps.Pins {
		pinByName[p.Name] = p.Version
	}
	var installedReady atomic.Bool
	host := runtimes.NewOSHost(osName, freshHome,
		runtimes.WithMiseBinary(miseStub),
		runtimes.WithPinChecker(func(context.Context, runtimes.RuntimePin) error { return nil }),
		runtimes.WithVersionProbe(func(_ context.Context, name string) (string, error) {
			if installedReady.Load() {
				return pinByName[name], nil
			}
			return "", nil
		}),
	)

	unit := runtimes.New(host)
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: osName}}
	planFresh, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan on fresh home: %v", err)
	}
	if len(planFresh.BlockedBy) != 0 || len(planFresh.CannotUndo) != 2 {
		t.Fatalf("a fresh home is blocked by %v, and an undo leaves %v, want the two new folders", planFresh.BlockedBy, planFresh.CannotUndo)
	}

	// The folder is made here for the empty lock file below.
	if err := os.MkdirAll(filepath.Join(freshHome, ".config", "mise"), 0o700); err != nil {
		t.Fatalf("mkdir ~/.config/mise: %v", err)
	}
	plan, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan after creating ~/.config/mise: %v", err)
	}
	if len(plan.BlockedBy) != 0 {
		t.Fatalf("unexpected blockers after creating ~/.config/mise: %v", plan.BlockedBy)
	}

	// Missing mise.lock vs existing empty mise.lock MUST produce distinct Plan.ID/Digest.
	emptyLockPath := filepath.Join(freshHome, runtimes.MiseLockfileRelPath)
	if err := os.WriteFile(emptyLockPath, nil, 0o600); err != nil {
		t.Fatalf("write empty mise.lock: %v", err)
	}
	planEmptyLock, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan with empty mise.lock: %v", err)
	}
	if plan.ID == planEmptyLock.ID || plan.Digest == planEmptyLock.Digest {
		t.Fatalf("missing vs empty mise.lock produced identical Plan.ID/Digest: %s / %s", plan.ID, plan.Digest)
	}
	if err := os.Remove(emptyLockPath); err != nil {
		t.Fatalf("remove empty mise.lock: %v", err)
	}

	table := platformtest.NewProcessTable("boot-epc013-fresh")
	cont := platformtest.NewContainment(table)
	cont.SetRun(func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
		installedReady.Store(true)
		return contract.CommandResult{ExitCode: 0}, nil
	})
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Scope:       contract.ScopeUser,
		Containment: cont,
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc013-fresh"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	seedRuntimesAccountBaseline(t, journalDir)
	if err := eng.Apply(ctx, unit, plan); err != nil {
		t.Fatalf("engine.Apply on fresh home: %v", err)
	}

	// Now files exist and runtimes are installed -> Plan has ActionNone for mise:install.
	planInstalled, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan after install: %v", err)
	}
	// Simulate a runtime being uninstalled while config+lockfile remain identical ->
	// Plan.ID and mise:install action MUST change so a later Plan cannot flip install
	// behaviour under the same Plan.ID.
	installedReady.Store(false)
	planNeedsInstall, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan when runtime missing: %v", err)
	}
	if planInstalled.ID == planNeedsInstall.ID || planInstalled.Digest == planNeedsInstall.Digest {
		t.Fatalf("expected distinct Plan.ID/Digest when needsInstall flips, both got %s / %s", planInstalled.ID, planInstalled.Digest)
	}
	if planNeedsInstall.Changes[len(planNeedsInstall.Changes)-1].Action != contract.ActionSet {
		t.Fatalf("expected mise:install ActionSet when runtime missing, got %+v", planNeedsInstall.Changes)
	}
}

func TestApplyVerifyInterruptedRevertAndBackupDigestCheckThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	osName := "linux"
	if runtime.GOOS == "darwin" {
		osName = "macos"
	}

	homeDir := filepath.Join(realTmp, "home")
	miseDir := filepath.Join(homeDir, ".config", "mise")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, dir := range []string{miseDir, journalDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	cfgPath := filepath.Join(homeDir, runtimes.MiseConfigRelPath)
	lockfilePath := filepath.Join(homeDir, runtimes.MiseLockfileRelPath)
	origCfg := []byte("# prior user mise config\n[tools]\nnode = \"20.0.0\"\n")
	if err := os.WriteFile(cfgPath, origCfg, 0o600); err != nil {
		t.Fatalf("write orig config.toml: %v", err)
	}

	miseStub := filepath.Join(realTmp, "mise")
	if err := os.WriteFile(miseStub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // temp stub binary
		t.Fatalf("write mise stub: %v", err)
	}

	ps := runtimes.DefaultPinSet()
	pinByName := map[string]string{}
	for _, p := range ps.Pins {
		pinByName[p.Name] = p.Version
	}
	var installedReady atomic.Bool
	host := runtimes.NewOSHost(osName, homeDir,
		runtimes.WithMiseBinary(miseStub),
		runtimes.WithPinChecker(func(context.Context, runtimes.RuntimePin) error { return nil }),
		runtimes.WithVersionProbe(func(_ context.Context, name string) (string, error) {
			if installedReady.Load() {
				return pinByName[name], nil
			}
			return "", nil
		}),
	)

	unit := runtimes.New(host)
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: osName}}
	plan, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	var ranArgv []string
	table := platformtest.NewProcessTable("boot-epc013")
	cont := platformtest.NewContainment(table)
	cont.SetRun(func(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		darwintest.CheckJobFile(t, spec)
		ranArgv = append([]string(nil), spec.Argv...)
		installedReady.Store(true)
		return contract.CommandResult{ExitCode: 0}, nil
	})
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Scope:       contract.ScopeUser,
		Containment: cont,
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc013"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	seedRuntimesAccountBaseline(t, journalDir)
	// Pre-existing config.toml without mise.lock is reported as drift by Status;
	// Apply refuses until the caller explicitly authorises re-apply (TSK-021).
	if err := eng.Apply(ctx, unit, plan); !errors.Is(err, engine.ErrDriftFound) {
		t.Fatalf("engine.Apply with pre-existing config.toml = %v, want ErrDriftFound", err)
	}
	if err := eng.ApplyWithDrift(ctx, unit, plan, engine.DriftReapply); err != nil {
		t.Fatalf("engine.ApplyWithDrift: %v", err)
	}
	// Without the name of the file, the tools of the part tools would stop --locked.
	wantArgv := "/usr/bin/env MISE_GLOBAL_CONFIG_FILE=" + filepath.Join(homeDir, runtimes.MiseConfigRelPath) + " " + miseStub + " install --locked"
	if got := strings.Join(ranArgv, " "); got != wantArgv {
		t.Fatalf("mise argv = %q, want %q", got, wantArgv)
	}

	// Load real engine receipt and durable backup bytes from disk.
	receiptEntries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(receiptEntries) != 1 {
		t.Fatalf("expected 1 receipt, got %v err=%v", receiptEntries, err)
	}
	rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", receiptEntries[0].Name())) //nolint:gosec // receipt under t.TempDir()
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	backupDir := filepath.Join(journalDir, "backups", string(receipt.RunID))
	rawManifest, err := os.ReadFile(filepath.Join(backupDir, "manifest.json")) //nolint:gosec // manifest under t.TempDir()
	if err != nil {
		t.Fatalf("read backup manifest: %v", err)
	}
	var manifest engine.Manifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		t.Fatalf("unmarshal backup manifest: %v", err)
	}
	copyByPath := map[string]string{}
	for _, en := range manifest.Entries {
		if en.Kind == engine.KindFile && en.Data != "" {
			copyByPath[en.Path] = en.Data
		}
	}

	desc, _ := unit.Describe(ctx)

	// 1. Corrupted BackupReader bytes MUST fail closed with ErrChecksumMismatch BEFORE mutating any file.
	badTx := &revertTx{declared: map[string]bool{}, backups: map[contract.BackupRef][]byte{}}
	for _, p := range desc.OwnedPaths {
		badTx.declared[p] = true
	}
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionReplace {
			badTx.backups[ch.Backup] = []byte("tampered backup bytes")
		}
	}
	freshUnit := runtimes.New(host)
	if err := freshUnit.Revert(ctx, badTx, receipt); !errors.Is(err, runtimes.ErrChecksumMismatch) {
		t.Fatalf("Revert with corrupted backup = %v, want ErrChecksumMismatch", err)
	}
	if _, err := os.Stat(lockfilePath); err != nil {
		t.Fatalf("mise.lock was mutated despite corrupted backup check: %v", err)
	}

	// 2. Real durable backup bytes + simulated interruption mid-revert -> retry succeeds + idempotent repeat.
	rtx := &revertTx{declared: map[string]bool{}, backups: map[contract.BackupRef][]byte{}, failWriteOnce: true}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionReplace {
			copyName, ok := copyByPath[ch.Target]
			if !ok {
				t.Fatalf("no durable backup entry in manifest for %s", ch.Target)
			}
			backupBytes, err := os.ReadFile(filepath.Join(backupDir, copyName)) //nolint:gosec // backup file under t.TempDir()
			if err != nil {
				t.Fatalf("read durable backup %s: %v", copyName, err)
			}
			rtx.backups[ch.Backup] = backupBytes
		}
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected interruption on first Revert")
	}
	if _, err := os.Stat(lockfilePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected mise.lock already removed before interruption, got err=%v", err)
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("retry Revert after interruption: %v", err)
	}
	restoredCfg, err := os.ReadFile(cfgPath) //nolint:gosec // temp file under t.TempDir()
	if err != nil {
		t.Fatalf("read restored config.toml: %v", err)
	}
	if !bytes.Equal(restoredCfg, origCfg) {
		t.Fatalf("restored config.toml mismatch:\ngot:  %q\nwant: %q", restoredCfg, origCfg)
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}

type eventSinkFunc func(contract.Event)

func (f eventSinkFunc) Deliver(ev contract.Event) { f(ev) }

func TestManualEditBeforePlanWithBothMiseFilesRefusesOverwrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	osName := "linux"
	if runtime.GOOS == "darwin" {
		osName = "macos"
	}

	setupHost := func(t *testing.T) (string, string, *runtimes.OSHost, *engine.Engine, *atomic.Bool, *[]string) {
		t.Helper()
		realTmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatalf("EvalSymlinks: %v", err)
		}
		homeDir := filepath.Join(realTmp, "home")
		miseDir := filepath.Join(homeDir, ".config", "mise")
		journalDir := filepath.Join(realTmp, "journal")
		for _, dir := range []string{miseDir, journalDir} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("mkdir %s: %v", dir, err)
			}
		}
		miseStub := filepath.Join(realTmp, "mise")
		if err := os.WriteFile(miseStub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // temp stub binary
			t.Fatalf("write mise stub: %v", err)
		}
		var installed atomic.Bool
		var currentVer atomic.Value
		currentVer.Store("24.18.0")
		host := runtimes.NewOSHost(osName, homeDir,
			runtimes.WithMiseBinary(miseStub),
			runtimes.WithPinChecker(func(context.Context, runtimes.RuntimePin) error { return nil }),
			runtimes.WithVersionProbe(func(_ context.Context, name string) (string, error) {
				if installed.Load() && name == "node" {
					v, _ := currentVer.Load().(string)
					return v, nil
				}
				return "", nil
			}),
		)
		var planWarnings []string
		table := platformtest.NewProcessTable("boot-h1")
		cont := platformtest.NewContainment(table)
		cont.SetRun(func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
			installed.Store(true)
			return contract.CommandResult{ExitCode: 0}, nil
		})
		eng, err := engine.New(engine.Options{
			JournalDir:  journalDir,
			HostLock:    filepath.Join(realTmp, "host.lock"),
			Scope:       contract.ScopeUser,
			Containment: cont,
			Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-h1"}},
			Sink: eventSinkFunc(func(ev contract.Event) {
				if ev.Step == contract.StepPlan && ev.Kind == contract.EventWarning {
					planWarnings = append(planWarnings, ev.Text)
				}
			}),
		})
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		seedRuntimesAccountBaseline(t, journalDir)
		return homeDir, journalDir, host, eng, &installed, &planWarnings
	}

	t.Run("manual config.toml edit before plan refused across restart", func(t *testing.T) {
		t.Parallel()
		homeDir, journalDir, host, eng, _, planWarnings := setupHost(t)
		unit := runtimes.New(host)
		in := contract.Inputs{Platform: contract.PlatformFacts{OS: osName}}

		// Initial apply and repeat no-op apply both succeed cleanly.
		p1, err := eng.Plan(ctx, unit, in)
		if err != nil {
			t.Fatalf("Plan initial: %v", err)
		}
		if len(*planWarnings) != 0 {
			t.Fatalf("fresh Plan emitted drift warnings: %v", *planWarnings)
		}
		if err := eng.Apply(ctx, unit, p1); err != nil {
			t.Fatalf("Apply initial: %v", err)
		}
		pNoop, err := eng.Plan(ctx, unit, in)
		if err != nil {
			t.Fatalf("Plan noop: %v", err)
		}
		if err := eng.Apply(ctx, unit, pNoop); err != nil {
			t.Fatalf("Apply noop: %v", err)
		}

		// Operator edits config.toml BEFORE planning while both files exist.
		cfgPath := filepath.Join(homeDir, runtimes.MiseConfigRelPath)
		manualCfg := []byte("# operator customisation\n[tools]\nnode = \"20.0.0\"\n")
		if err := os.WriteFile(cfgPath, manualCfg, 0o600); err != nil {
			t.Fatalf("write manual config.toml: %v", err)
		}

		// Use a fresh Unit instance to simulate a new process reading the journal.
		freshUnit := runtimes.New(host)
		*planWarnings = nil
		pDrifted, err := eng.Plan(ctx, freshUnit, in)
		if err != nil {
			t.Fatalf("Plan after manual edit: %v", err)
		}
		if len(*planWarnings) == 0 || !strings.Contains((*planWarnings)[0], cfgPath) {
			t.Fatalf("Plan did not warn about drifted %s: %v", cfgPath, *planWarnings)
		}
		if err := eng.Apply(ctx, freshUnit, pDrifted); !errors.Is(err, engine.ErrDriftFound) || engine.ExitCode(err) != contract.ExitDriftFound {
			t.Fatalf("Apply after manual edit = %v (exit %d), want ErrDriftFound", err, engine.ExitCode(err))
		}
		got, err := os.ReadFile(cfgPath) //nolint:gosec // test file under t.TempDir
		if err != nil || !bytes.Equal(got, manualCfg) {
			t.Fatalf("manual edit was overwritten: got %q (%v)", got, err)
		}
		if err := eng.ApplyWithDrift(ctx, freshUnit, pDrifted, engine.DriftAdopt); !errors.Is(err, engine.ErrAdoptPending) {
			t.Fatalf("ApplyWithDrift(adopt) = %v, want ErrAdoptPending", err)
		}
		if err := eng.ApplyWithDrift(ctx, freshUnit, pDrifted, engine.DriftIgnore); err != nil {
			t.Fatalf("ApplyWithDrift(ignore) = %v, want nil", err)
		}
		got, err = os.ReadFile(cfgPath) //nolint:gosec // test file under t.TempDir
		if err != nil || !bytes.Equal(got, manualCfg) {
			t.Fatalf("manual edit changed on ignore: got %q (%v)", got, err)
		}
		if accepted, err := filepath.Glob(filepath.Join(journalDir, "accepted-drift", "*.json")); err != nil || len(accepted) != 1 {
			t.Fatalf("accepted-drift files = %v, %v", accepted, err)
		}

		// Explicit re-apply reconciles config.toml back to managed pins.
		if err := eng.ApplyWithDrift(ctx, freshUnit, pDrifted, engine.DriftReapply); err != nil {
			t.Fatalf("ApplyWithDrift(re-apply) = %v, want nil", err)
		}
		wantCfg, err := runtimes.RenderMiseConfig(runtimes.DefaultPinSet())
		if err != nil {
			t.Fatal(err)
		}
		got, err = os.ReadFile(cfgPath) //nolint:gosec // test file under t.TempDir
		if err != nil || !bytes.Equal(got, wantCfg) {
			t.Fatalf("config.toml after re-apply = %q, want %q (%v)", got, wantCfg, err)
		}
	})

	t.Run("manual mise.lock edit before plan refused", func(t *testing.T) {
		t.Parallel()
		homeDir, _, host, eng, _, _ := setupHost(t)
		unit := runtimes.New(host)
		in := contract.Inputs{Platform: contract.PlatformFacts{OS: osName}}
		p1, err := eng.Plan(ctx, unit, in)
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(ctx, unit, p1); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(homeDir, runtimes.MiseLockfileRelPath)
		manualLock := []byte("# operator lock edit\nlockfile_version = 1\n")
		if err := os.WriteFile(lockPath, manualLock, 0o600); err != nil {
			t.Fatal(err)
		}
		pDrifted, err := eng.Plan(ctx, unit, in)
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(ctx, unit, pDrifted); !errors.Is(err, engine.ErrDriftFound) {
			t.Fatalf("Apply after manual mise.lock edit = %v, want ErrDriftFound", err)
		}
		got, err := os.ReadFile(lockPath) //nolint:gosec // test file under t.TempDir
		if err != nil || !bytes.Equal(got, manualLock) {
			t.Fatalf("manual mise.lock edit was overwritten: got %q (%v)", got, err)
		}
		if err := eng.ApplyWithDrift(ctx, unit, pDrifted, engine.DriftReapply); err != nil {
			t.Fatalf("ApplyWithDrift(re-apply) = %v", err)
		}
	})

	t.Run("pre-existing unmanaged config and lockfile refused before first receipt", func(t *testing.T) {
		t.Parallel()
		homeDir, _, host, eng, _, _ := setupHost(t)
		cfgPath := filepath.Join(homeDir, runtimes.MiseConfigRelPath)
		lockPath := filepath.Join(homeDir, runtimes.MiseLockfileRelPath)
		manualCfg := []byte("# existing user config\n[tools]\nnode = \"20.0.0\"\n")
		manualLock := []byte("# existing user lock\nlockfile_version = 1\n")
		if err := os.WriteFile(cfgPath, manualCfg, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lockPath, manualLock, 0o600); err != nil {
			t.Fatal(err)
		}
		unit := runtimes.New(host)
		in := contract.Inputs{Platform: contract.PlatformFacts{OS: osName}}
		p, err := eng.Plan(ctx, unit, in)
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(ctx, unit, p); !errors.Is(err, engine.ErrDriftFound) {
			t.Fatalf("Apply with pre-existing unmanaged mise files = %v, want ErrDriftFound", err)
		}
		gotCfg, err := os.ReadFile(cfgPath) //nolint:gosec // test file under t.TempDir
		if err != nil || !bytes.Equal(gotCfg, manualCfg) {
			t.Fatalf("pre-existing config.toml was overwritten: %q (%v)", gotCfg, err)
		}
		if err := eng.ApplyWithDrift(ctx, unit, p, engine.DriftReapply); err != nil {
			t.Fatalf("ApplyWithDrift(re-apply) = %v", err)
		}
	})

	t.Run("intentional pin upgrade on clean verified files applies without drift", func(t *testing.T) {
		t.Parallel()
		realTmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		homeDir := filepath.Join(realTmp, "home")
		for _, dir := range []string{filepath.Join(homeDir, ".config", "mise"), filepath.Join(realTmp, "journal")} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		miseStub := filepath.Join(realTmp, "mise")
		if err := os.WriteFile(miseStub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // temp stub binary
			t.Fatal(err)
		}
		var installedVer atomic.Value
		installedVer.Store("")
		nextVer := "24.18.0"
		host := runtimes.NewOSHost(osName, homeDir,
			runtimes.WithMiseBinary(miseStub),
			runtimes.WithPinChecker(func(context.Context, runtimes.RuntimePin) error { return nil }),
			runtimes.WithVersionProbe(func(_ context.Context, name string) (string, error) {
				if name == "node" {
					v, _ := installedVer.Load().(string)
					return v, nil
				}
				return "", nil
			}),
		)
		table := platformtest.NewProcessTable("boot-h1-upgrade")
		cont := platformtest.NewContainment(table)
		cont.SetRun(func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
			installedVer.Store(nextVer)
			return contract.CommandResult{ExitCode: 0}, nil
		})
		eng, err := engine.New(engine.Options{
			JournalDir:  filepath.Join(realTmp, "journal"),
			HostLock:    filepath.Join(realTmp, "host.lock"),
			Scope:       contract.ScopeUser,
			Containment: cont,
			Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-h1-upgrade"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		seedRuntimesAccountBaseline(t, filepath.Join(realTmp, "journal"))
		u1 := runtimes.New(host)
		p1, err := eng.Plan(ctx, u1, contract.Inputs{Platform: contract.PlatformFacts{OS: osName}})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(ctx, u1, p1); err != nil {
			t.Fatal(err)
		}

		// Upgrade pins in a fresh unit instance while disk still matches the verified receipt.
		nextVer = "24.19.0"
		upgraded := runtimes.DefaultPinSet()
		upgraded.Pins[0].Version = nextVer
		rawPins, err := json.Marshal(upgraded.Pins)
		if err != nil {
			t.Fatal(err)
		}
		u2 := runtimes.New(host)
		in2 := contract.Inputs{
			Platform: contract.PlatformFacts{OS: osName},
			Config:   map[contract.ConfigKey]string{runtimes.ConfigKeyPinsJSON: string(rawPins)},
		}
		p2, err := eng.Plan(ctx, u2, in2)
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(ctx, u2, p2); err != nil {
			t.Fatalf("clean pin upgrade returned error = %v, want nil", err)
		}
	})
}

func seedRuntimesAccountBaseline(t *testing.T, journalDir string) {
	t.Helper()
	view := contract.StateView{}
	dig, err := engine.StateDigest(view)
	if err != nil {
		t.Fatalf("StateDigest: %v", err)
	}
	rec := contract.BaselineRecord{
		Version:     engine.BaselineRecordVersion,
		Label:       contract.BaselineLabelPreKit,
		Scope:       contract.ScopeUser,
		CapturedAt:  time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC),
		Coverage:    contract.BaselineCoverage(),
		StateDigest: dig,
		State:       view,
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		t.Fatalf("marshal baseline: %v", err)
	}
	if err := os.WriteFile(filepath.Join(journalDir, engine.BaselineRecordFile), append(data, '\n'), 0o600); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
}

// --- TSK-1052: repository-pinned toolchains -------------------------------

const fixtureGoMod = "module example.com/fixture\n\ngo 1.26.11\n"

func osNameForTest() string {
	if runtime.GOOS == "darwin" {
		return "macos"
	}
	return "linux"
}

// repoFixture writes files into a new repository folder under root.
func repoFixture(t *testing.T, root, name string, files map[string]string) string {
	t.Helper()
	repo := filepath.Join(root, name)
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	for f, body := range files {
		if err := os.WriteFile(filepath.Join(repo, f), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}
	return repo
}

// treeDigest records every file's bytes and mode under root.
func treeDigest(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := info.Mode().String()
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path) //nolint:gosec // path under t.TempDir()
			if err != nil {
				return err
			}
			entry += ":" + string(data)
		}
		out[path] = entry
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func reposConfig(t *testing.T, repos ...string) map[contract.ConfigKey]string {
	t.Helper()
	raw, err := json.Marshal(repos)
	if err != nil {
		t.Fatalf("marshal repos: %v", err)
	}
	return map[contract.ConfigKey]string{runtimes.ConfigKeyRepos: string(raw)}
}

func TestParsePinFileFormats(t *testing.T) {
	t.Parallel()
	type want struct{ tool, version string }
	cases := []struct {
		name    string
		file    string
		body    string
		want    []want
		wantErr error
	}{
		{name: "go.mod go directive", file: runtimes.PinFileGoMod, body: fixtureGoMod, want: []want{{"go", "1.26.11"}}},
		{name: "go.mod toolchain wins", file: runtimes.PinFileGoMod, body: "module m\n\ngo 1.26.0\n\ntoolchain go1.26.12\n", want: []want{{"go", "1.26.12"}}},
		{name: "go.mod without go line", file: runtimes.PinFileGoMod, body: "module m\n", want: nil},
		{name: "go.mod minor only", file: runtimes.PinFileGoMod, body: "module m\n\ngo 1.26\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "go.mod toolchain older than go", file: runtimes.PinFileGoMod, body: "module m\n\ngo 1.26.11\n\ntoolchain go1.26.2\n", wantErr: runtimes.ErrRepoPinConflict},
		{name: "go.mod toolchain default", file: runtimes.PinFileGoMod, body: "module m\n\ngo 1.26.11\n\ntoolchain default\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "go.mod unparseable", file: runtimes.PinFileGoMod, body: "module m\n\ngo one.two\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "rust-toolchain plain", file: runtimes.PinFileRustToolchain, body: "1.83.0\n", want: []want{{"rust", "1.83.0"}}},
		{name: "rust-toolchain legacy toml", file: runtimes.PinFileRustToolchain, body: "[toolchain]\nchannel = \"1.83.0\"\n", want: []want{{"rust", "1.83.0"}}},
		{name: "rust-toolchain stable", file: runtimes.PinFileRustToolchain, body: "stable\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "rust-toolchain empty", file: runtimes.PinFileRustToolchain, body: "\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "rust-toolchain.toml", file: runtimes.PinFileRustToolchainTOML, body: "[toolchain]\nchannel = \"1.83.0\"\ncomponents = [\"clippy\"]\n", want: []want{{"rust", "1.83.0"}}},
		{name: "rust-toolchain.toml no channel", file: runtimes.PinFileRustToolchainTOML, body: "[toolchain]\ncomponents = [\"clippy\"]\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "rust-toolchain.toml bad toml", file: runtimes.PinFileRustToolchainTOML, body: "[toolchain\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: ".nvmrc v prefix", file: runtimes.PinFileNvmrc, body: "v22.16.0\n", want: []want{{"node", "22.16.0"}}},
		{name: ".nvmrc lts alias", file: runtimes.PinFileNvmrc, body: "lts/*\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: ".node-version", file: runtimes.PinFileNodeVersion, body: "22.16.0", want: []want{{"node", "22.16.0"}}},
		{name: ".node-version partial", file: runtimes.PinFileNodeVersion, body: "22\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: ".tool-versions", file: runtimes.PinFileToolVersions, body: "# comment\ngolang 1.26.11\nnodejs 22.16.0 22.16.0\npython 3.13.1 # trailing\ngo 1.26.11\n", want: []want{{"go", "1.26.11"}, {"node", "22.16.0"}, {"python", "3.13.1"}}},
		// H1: every version token is validated; a second version is a conflict.
		{name: ".tool-versions second version conflicts", file: runtimes.PinFileToolVersions, body: "nodejs 22.16.0 20.0.0\n", wantErr: runtimes.ErrRepoPinConflict},
		{name: ".tool-versions invalid later version", file: runtimes.PinFileToolVersions, body: "nodejs 22.16.0 lts\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: ".tool-versions malformed later version", file: runtimes.PinFileToolVersions, body: "golang 1.26.11 1.26.11-..\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: ".tool-versions tool pinned twice", file: runtimes.PinFileToolVersions, body: "golang 1.26.11\ngo 1.26.12\n", wantErr: runtimes.ErrRepoPinConflict},
		{name: ".tool-versions unsupported tool", file: runtimes.PinFileToolVersions, body: "terraform 1.9.0\n", wantErr: runtimes.ErrRepoPinUnsupported},
		{name: ".tool-versions missing version", file: runtimes.PinFileToolVersions, body: "golang\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: ".tool-versions system", file: runtimes.PinFileToolVersions, body: "nodejs system\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "mise.toml forms", file: runtimes.PinFileMiseTOML, body: "[tools]\ngo = \"1.26.11\"\nnode = [\"22.16.0\", { version = \"22.16.0\" }]\npython = { version = \"3.13.1\" }\n", want: []want{{"go", "1.26.11"}, {"node", "22.16.0"}, {"python", "3.13.1"}}},
		{name: "mise.toml list second version conflicts", file: runtimes.PinFileMiseTOML, body: "[tools]\nnode = [\"22.16.0\", \"20.0.0\"]\n", wantErr: runtimes.ErrRepoPinConflict},
		{name: "mise.toml list invalid later version", file: runtimes.PinFileMiseTOML, body: "[tools]\nnode = [\"22.16.0\", \"latest\"]\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "mise.toml list non-string later entry", file: runtimes.PinFileMiseTOML, body: "[tools]\nnode = [\"22.16.0\", 22]\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "mise.toml empty list", file: runtimes.PinFileMiseTOML, body: "[tools]\nnode = []\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "mise.toml alias pins twice", file: runtimes.PinFileMiseTOML, body: "[tools]\ngo = \"1.26.11\"\ngolang = \"1.26.12\"\n", wantErr: runtimes.ErrRepoPinConflict},
		{name: "go.mod go line not comparable", file: runtimes.PinFileGoMod, body: "module m\n\ngo 1.26rc1\n\ntoolchain go1.26.12\n", wantErr: runtimes.ErrRepoPinInvalid},
		// M2: malformed prerelease suffixes are refused.
		{name: ".node-version dot-only prerelease", file: runtimes.PinFileNodeVersion, body: "22.16.0-..\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: ".node-version empty prerelease identifier", file: runtimes.PinFileNodeVersion, body: "22.16.0-rc..1\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: ".node-version exact prerelease", file: runtimes.PinFileNodeVersion, body: "22.16.0-rc.1\n", want: []want{{"node", "22.16.0-rc.1"}}},
		{name: "mise.toml no tools", file: runtimes.PinFileDotMiseTOML, body: "[env]\nFOO = \"bar\"\n", want: nil},
		{name: "mise.toml latest", file: runtimes.PinFileMiseTOML, body: "[tools]\nnode = \"latest\"\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "mise.toml unsupported backend", file: runtimes.PinFileMiseTOML, body: "[tools]\n\"npm:prettier\" = \"3.0.0\"\n", wantErr: runtimes.ErrRepoPinUnsupported},
		{name: "mise.toml bad value", file: runtimes.PinFileMiseTOML, body: "[tools]\nnode = 22\n", wantErr: runtimes.ErrRepoPinInvalid},
		{name: "mise.toml bad toml", file: runtimes.PinFileMiseTOML, body: "[tools\n", wantErr: runtimes.ErrRepoPinInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := runtimes.ParsePinFile(tc.file, []byte(tc.body))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ParsePinFile(%s) error = %v, want %v", tc.file, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParsePinFile(%s): %v", tc.file, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("ParsePinFile(%s) = %+v, want %+v", tc.file, got, tc.want)
			}
			for i, w := range tc.want {
				if got[i].Tool != w.tool || got[i].Version != w.version {
					t.Fatalf("pin %d = %s@%s, want %s@%s", i, got[i].Tool, got[i].Version, w.tool, w.version)
				}
			}
		})
	}
}

func TestParseRepoRoots(t *testing.T) {
	t.Parallel()
	if repos, err := runtimes.ParseRepoRoots(nil); err != nil || repos != nil {
		t.Fatalf("unset = %v, %v; want nil, nil", repos, err)
	}
	for _, raw := range []string{"", "not json", "[]", `["relative/repo"]`, `["/a/../b"]`, `["/a","/a"]`} {
		_, err := runtimes.ParseRepoRoots(map[contract.ConfigKey]string{runtimes.ConfigKeyRepos: raw})
		if !errors.Is(err, runtimes.ErrInvalidConfig) {
			t.Fatalf("ParseRepoRoots(%q) = %v, want ErrInvalidConfig", raw, err)
		}
	}
}

func TestPlanDiscoversRepoPinsWithoutMutation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	homeDir := filepath.Join(realTmp, "home")
	if err := os.MkdirAll(filepath.Join(homeDir, ".config", "mise"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	reposRoot := filepath.Join(realTmp, "repos")
	goRepo := repoFixture(t, reposRoot, "go-repo", map[string]string{runtimes.PinFileGoMod: fixtureGoMod})
	polyRepo := repoFixture(t, reposRoot, "poly-repo", map[string]string{
		runtimes.PinFileRustToolchainTOML: "[toolchain]\nchannel = \"1.83.0\"\n",
		runtimes.PinFileNvmrc:             "v22.16.0\n",
		runtimes.PinFileToolVersions:      "nodejs 22.16.0\npython 3.13.1\n",
		runtimes.PinFileMiseTOML:          "[tools]\nnode = \"22.16.0\"\n",
	})
	emptyRepo := repoFixture(t, reposRoot, "no-pins", nil)

	// A mise stub that logs each subcommand it runs, outside home and repos,
	// and reports no active version.
	miseLog := filepath.Join(realTmp, "mise.log")
	miseStub := filepath.Join(realTmp, "mise")
	if err := os.WriteFile(miseStub, []byte("#!/bin/sh\necho \"$1\" >> "+miseLog+"\n"), 0o700); err != nil { //nolint:gosec // temp stub binary
		t.Fatalf("write mise stub: %v", err)
	}
	var checked []string
	host := runtimes.NewOSHost(osNameForTest(), homeDir,
		runtimes.WithMiseBinary(miseStub),
		runtimes.WithPinChecker(func(context.Context, runtimes.RuntimePin) error { return nil }),
		runtimes.WithToolVersionChecker(func(_ context.Context, tool, version string) error {
			checked = append(checked, tool+"@"+version)
			return nil
		}),
	)

	beforeHome, beforeRepos := treeDigest(t, homeDir), treeDigest(t, reposRoot)

	pins, err := runtimes.DiscoverRepoPins(ctx, host, []string{emptyRepo, goRepo, polyRepo})
	if err != nil {
		t.Fatalf("DiscoverRepoPins: %v", err)
	}
	gotPins := []string{}
	for _, p := range pins {
		gotPins = append(gotPins, filepath.Base(p.Repo)+":"+p.Tool+"@"+p.Version+":"+strings.Join(p.Files, ","))
	}
	wantPins := []string{
		"go-repo:go@1.26.11:go.mod",
		"poly-repo:node@22.16.0:.nvmrc,.tool-versions,mise.toml",
		"poly-repo:python@3.13.1:.tool-versions",
		"poly-repo:rust@1.83.0:rust-toolchain.toml",
	}
	if strings.Join(gotPins, "|") != strings.Join(wantPins, "|") {
		t.Fatalf("pins = %v, want %v", gotPins, wantPins)
	}

	plan, err := runtimes.New(host).Plan(ctx, contract.Inputs{Config: reposConfig(t, goRepo, polyRepo, emptyRepo)})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	planned := map[string]contract.ChangeAction{}
	for _, ch := range plan.Changes {
		planned[ch.Target] = ch.Action
	}
	for _, spec := range []string{"go@1.26.11", "node@22.16.0", "python@3.13.1", "rust@1.83.0"} {
		if planned[runtimes.RepoInstallTargetPrefix+spec] != contract.ActionSet {
			t.Fatalf("plan missing install of %s: %+v", spec, plan.Changes)
		}
	}
	if strings.Join(checked, ",") != "go@1.26.11,node@22.16.0,python@3.13.1,rust@1.83.0" {
		t.Fatalf("upstream checks = %v", checked)
	}

	// Preview leaves the home, the repositories and mise untouched.
	if got := treeDigest(t, homeDir); fmt.Sprint(got) != fmt.Sprint(beforeHome) {
		t.Fatalf("Plan changed the home folder")
	}
	if got := treeDigest(t, reposRoot); fmt.Sprint(got) != fmt.Sprint(beforeRepos) {
		t.Fatalf("Plan changed a repository")
	}
	// Plan runs only the read-only `mise current` probe, never an install.
	logged, err := os.ReadFile(miseLog) //nolint:gosec // path under t.TempDir()
	if err != nil {
		t.Fatalf("read mise log: %v", err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(logged)), "\n") {
		if line != "current" {
			t.Fatalf("Plan ran mise %q; only the read-only current probe may run", line)
		}
	}

	// The rendered config enables only idiomatic-file tools.
	cfg, err := runtimes.RenderMiseConfigWithRepoPins(runtimes.DefaultPinSet(), pins)
	if err != nil {
		t.Fatalf("RenderMiseConfigWithRepoPins: %v", err)
	}
	if !strings.Contains(string(cfg), `idiomatic_version_file_enable_tools = ["go", "node", "rust"]`) {
		t.Fatalf("config lacks idiomatic tools:\n%s", cfg)
	}
	base, err := runtimes.RenderMiseConfig(runtimes.DefaultPinSet())
	if err != nil {
		t.Fatalf("RenderMiseConfig: %v", err)
	}
	if strings.Contains(string(base), "idiomatic_version_file_enable_tools") {
		t.Fatalf("config without repository pins must not enable idiomatic files:\n%s", base)
	}
}

func TestRepoPinFailuresNameRepoFileAndVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	homeDir := filepath.Join(realTmp, "home")
	if err := os.MkdirAll(filepath.Join(homeDir, ".config", "mise"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	miseStub := filepath.Join(realTmp, "mise")
	if err := os.WriteFile(miseStub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // temp stub binary
		t.Fatalf("write mise stub: %v", err)
	}
	okChecker := func(context.Context, string, string) error { return nil }

	cases := []struct {
		name     string
		files    map[string]string
		checker  runtimes.ToolVersionChecker
		wantErr  error
		wantFile string
		wantVer  string
	}{
		{
			name:     "unparseable go.mod",
			files:    map[string]string{runtimes.PinFileGoMod: "module m\n\ngo one.two\n"},
			checker:  okChecker,
			wantErr:  runtimes.ErrRepoPinInvalid,
			wantFile: runtimes.PinFileGoMod,
		},
		{
			name:     "inexact .nvmrc",
			files:    map[string]string{runtimes.PinFileNvmrc: "lts/iron\n"},
			checker:  okChecker,
			wantErr:  runtimes.ErrRepoPinInvalid,
			wantFile: runtimes.PinFileNvmrc,
			wantVer:  "lts/iron",
		},
		{
			name: "conflicting node pins",
			files: map[string]string{
				runtimes.PinFileNvmrc:        "22.16.0\n",
				runtimes.PinFileToolVersions: "nodejs 20.11.1\n",
			},
			checker:  okChecker,
			wantErr:  runtimes.ErrRepoPinConflict,
			wantFile: runtimes.PinFileToolVersions,
			wantVer:  "20.11.1",
		},
		{
			name:     "unsupported tool",
			files:    map[string]string{runtimes.PinFileToolVersions: "terraform 1.9.0\n"},
			checker:  okChecker,
			wantErr:  runtimes.ErrRepoPinUnsupported,
			wantFile: runtimes.PinFileToolVersions,
		},
		{
			name:  "unavailable upstream version",
			files: map[string]string{runtimes.PinFileGoMod: fixtureGoMod},
			checker: func(_ context.Context, tool, version string) error {
				return fmt.Errorf("%w: no %s %s release", runtimes.ErrPinUnavailable, tool, version)
			},
			wantErr:  runtimes.ErrPinUnavailable,
			wantFile: runtimes.PinFileGoMod,
			wantVer:  "1.26.11",
		},
		{
			name:  "unverified checksum",
			files: map[string]string{runtimes.PinFileGoMod: fixtureGoMod},
			checker: func(_ context.Context, tool, version string) error {
				return fmt.Errorf("%w: %s %s digest not published", runtimes.ErrChecksumMismatch, tool, version)
			},
			wantErr:  runtimes.ErrChecksumMismatch,
			wantFile: runtimes.PinFileGoMod,
			wantVer:  "1.26.11",
		},
		{
			name:     "default mise check: upstream does not list the version",
			files:    map[string]string{runtimes.PinFileGoMod: fixtureGoMod},
			checker:  nil,
			wantErr:  runtimes.ErrPinUnavailable,
			wantFile: runtimes.PinFileGoMod,
			wantVer:  "1.26.11",
		},
	}
	for i, tc := range cases {
		repo := repoFixture(t, filepath.Join(realTmp, "repos"), fmt.Sprintf("repo-%d", i), tc.files)
		before := treeDigest(t, repo)
		var activeProbed atomic.Bool
		host := runtimes.NewOSHost(osNameForTest(), homeDir,
			runtimes.WithMiseBinary(miseStub),
			runtimes.WithPinChecker(func(context.Context, runtimes.RuntimePin) error { return nil }),
			runtimes.WithToolVersionChecker(tc.checker),
			runtimes.WithActiveVersionProbe(func(context.Context, string, string) (string, error) {
				activeProbed.Store(true)
				return "1.25.0", nil
			}),
		)
		_, err := runtimes.New(host).Plan(ctx, contract.Inputs{Config: reposConfig(t, repo)})
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: Plan = %v, want %v", tc.name, err, tc.wantErr)
		}
		var rpe *runtimes.RepoPinError
		if !errors.As(err, &rpe) {
			t.Fatalf("%s: Plan error %v is not a RepoPinError", tc.name, err)
		}
		msg := err.Error()
		for _, want := range []string{repo, tc.wantFile, tc.wantVer} {
			if !strings.Contains(msg, want) {
				t.Fatalf("%s: diagnostic %q lacks %q", tc.name, msg, want)
			}
		}
		// No fallback to the host version: the plan stops before probing it.
		if activeProbed.Load() {
			t.Fatalf("%s: Plan probed the host version after refusing the pin", tc.name)
		}
		if fmt.Sprint(treeDigest(t, repo)) != fmt.Sprint(before) {
			t.Fatalf("%s: Plan changed the repository", tc.name)
		}
	}

	// A missing repository is refused with its path named.
	host := runtimes.NewOSHost(osNameForTest(), homeDir,
		runtimes.WithMiseBinary(miseStub),
		runtimes.WithPinChecker(func(context.Context, runtimes.RuntimePin) error { return nil }),
		runtimes.WithToolVersionChecker(okChecker),
	)
	missing := filepath.Join(realTmp, "repos", "absent")
	_, err = runtimes.New(host).Plan(ctx, contract.Inputs{Config: reposConfig(t, missing)})
	if !errors.Is(err, runtimes.ErrInvalidConfig) || !strings.Contains(err.Error(), missing) {
		t.Fatalf("missing repo Plan = %v, want ErrInvalidConfig naming %s", err, missing)
	}
}

// TestJourneyApplyInstallsAndActivatesRepoPinnedGo is the TSK-1052 AC-2
// journey: a fixture repository pins go 1.26.11 in go.mod while the host Go
// is older; applying the unit through the real engine installs and activates
// exactly that version in the repository, Verify passes, and a repeat apply
// changes nothing. The upstream check and the activation probe are the
// production OSHost defaults; only the mise binary is a script. The simulated
// mise lists upstream versions, and activates a version in a directory only
// when it is installed and the managed config enables the tool's idiomatic
// version file.
func TestJourneyApplyInstallsAndActivatesRepoPinnedGo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	osName := osNameForTest()
	homeDir := filepath.Join(realTmp, "home")
	journalDir := filepath.Join(realTmp, "journal")
	for _, dir := range []string{filepath.Join(homeDir, ".config", "mise"), journalDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	repo := repoFixture(t, filepath.Join(realTmp, "repos"), "release-repo", map[string]string{runtimes.PinFileGoMod: fixtureGoMod})
	repoBefore := treeDigest(t, repo)
	stateDir := filepath.Join(realTmp, "mise-state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	const hostGo = "1.25.4"
	miseStub := writeSimulatedMise(t, realTmp, stateDir, hostGo)

	var lockedInstalled atomic.Bool
	pinByName := map[string]string{}
	for _, p := range runtimes.DefaultPinSet().Pins {
		pinByName[p.Name] = p.Version
	}

	host := runtimes.NewOSHost(osName, homeDir,
		runtimes.WithMiseBinary(miseStub),
		runtimes.WithPinChecker(func(context.Context, runtimes.RuntimePin) error { return nil }),
		runtimes.WithVersionProbe(func(_ context.Context, name string) (string, error) {
			if lockedInstalled.Load() {
				return pinByName[name], nil
			}
			return "", nil
		}),
		// No ToolVersionChecker or ActiveVersionProbe: the journey runs the
		// production OSHost probes against the simulated mise binary.
	)

	var runs [][]string
	var runDirs []string
	table := platformtest.NewProcessTable("boot-tsk1052")
	cont := platformtest.NewContainment(table)
	cont.SetRun(func(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		darwintest.CheckJobFile(t, spec)
		runs = append(runs, append([]string(nil), spec.Argv...))
		runDirs = append(runDirs, spec.Dir)
		switch {
		case spec.Argv[len(spec.Argv)-1] == "--locked":
			lockedInstalled.Store(true)
		case len(spec.Argv) == 3 && strings.HasPrefix(spec.Argv[2], "go@"):
			// The simulated install records the version for `mise where`.
			if err := os.WriteFile(filepath.Join(stateDir, "installed-"+spec.Argv[2]), nil, 0o600); err != nil {
				return contract.CommandResult{}, err
			}
		}
		return contract.CommandResult{ExitCode: 0}, nil
	})
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    filepath.Join(realTmp, "host.lock"),
		Scope:       contract.ScopeUser,
		Containment: cont,
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-tsk1052"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	unit := runtimes.New(host)
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: osName}, Config: reposConfig(t, repo)}
	plan, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var sawInstall bool
	for _, ch := range plan.Changes {
		if ch.Target == runtimes.RepoInstallTargetPrefix+"go@1.26.11" && ch.Action == contract.ActionSet {
			sawInstall = true
		}
	}
	if !sawInstall {
		t.Fatalf("plan does not install go@1.26.11: %+v", plan.Changes)
	}
	if got, _ := host.ActiveVersion(ctx, repo, runtimes.ToolGo); got != hostGo {
		t.Fatalf("before apply the repository uses %q, want host %q", got, hostGo)
	}

	seedRuntimesAccountBaseline(t, filepath.Join(realTmp, "journal"))
	if err := eng.Apply(ctx, unit, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}
	wantRun := miseStub + " install go@1.26.11"
	var ranExact bool
	for i, argv := range runs {
		if strings.Join(argv, " ") == wantRun {
			ranExact = true
			if runDirs[i] == repo {
				t.Fatalf("mise install ran inside the repository; it must not read repository config")
			}
		}
	}
	if !ranExact {
		t.Fatalf("runs = %v, want %q", runs, wantRun)
	}

	// The exact pinned version is active in the repository.
	if got, err := host.ActiveVersion(ctx, repo, runtimes.ToolGo); err != nil || got != "1.26.11" {
		t.Fatalf("active go in repo = %q, %v; want 1.26.11", got, err)
	}
	res, err := unit.Verify(ctx, plan)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify outcome = %v, checks %+v", res.Outcome, res.Checks)
	}
	var repoCheck bool
	for _, c := range res.Checks {
		if c.Name == runtimes.CheckRepoPins && c.OK {
			repoCheck = true
		}
	}
	if !repoCheck {
		t.Fatalf("Verify lacks a passing %s check: %+v", runtimes.CheckRepoPins, res.Checks)
	}
	if fmt.Sprint(treeDigest(t, repo)) != fmt.Sprint(repoBefore) {
		t.Fatal("apply changed the repository's pin files")
	}

	// A repeat apply reports no changes and runs nothing.
	again, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("repeat Plan: %v", err)
	}
	for _, ch := range again.Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("repeat plan has change %+v", ch)
		}
	}
	runsBefore := len(runs)
	if err := eng.Apply(ctx, unit, again); err != nil {
		t.Fatalf("repeat engine.Apply: %v", err)
	}
	if len(runs) != runsBefore {
		t.Fatalf("repeat apply ran %v", runs[runsBefore:])
	}

	// Pins changed after planning are drift: Apply refuses before mutating.
	stale, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan before drift: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, runtimes.PinFileGoMod), []byte("module example.com/fixture\n\ngo 1.26.12\n"), 0o600); err != nil {
		t.Fatalf("rewrite go.mod: %v", err)
	}
	rtx := &revertTx{declared: map[string]bool{}}
	if err := unit.Apply(ctx, rtx, stale); !errors.Is(err, runtimes.ErrPlanDrifted) {
		t.Fatalf("Apply after pin drift = %v, want ErrPlanDrifted", err)
	}
	if rtx.writeCalled || rtx.runCalled {
		t.Fatal("Apply wrote or ran after pin drift")
	}
}

// writeSimulatedMise writes a mise script for the journey. ls-remote lists Go
// versions; current reports the go.mod version in the working directory once
// the managed config enables Go's idiomatic file, else hostGo; where succeeds
// for hostGo and for versions the simulated install recorded in stateDir.
func writeSimulatedMise(t *testing.T, dir, stateDir, hostGo string) string {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
state='%[1]s'
case "$1" in
ls-remote)
	[ "$2" = go ] && printf '%%s\n' %[2]s 1.26.11 1.26.12
	exit 0 ;;
current)
	v=%[2]s
	if grep -qF 'idiomatic_version_file_enable_tools = ["go"]' "$HOME/.config/mise/config.toml" 2>/dev/null && [ -f go.mod ]; then
		v=$(sed -n 's/^go \([0-9][0-9.]*\)$/\1/p' go.mod)
	fi
	echo "$v"
	exit 0 ;;
where)
	[ "$2" = go@%[2]s ] && exit 0
	[ -f "$state/installed-$2" ] && exit 0
	echo "$2 is not installed" >&2
	exit 1 ;;
esac
exit 2
`, stateDir, hostGo)
	path := filepath.Join(dir, "mise")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // temp stub binary
		t.Fatalf("write simulated mise: %v", err)
	}
	return path
}

// TestOSHostDefaultProbesQueryMise is the B1 fix: with no checker or probe
// injected, OSHost verifies a repository pin with `mise ls-remote` and reads
// the active version with `mise current` in the repository plus `mise where`,
// and fails closed when mise is missing, a query fails or nothing matches.
func TestOSHostDefaultProbesQueryMise(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	homeDir := filepath.Join(realTmp, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	logPath := filepath.Join(realTmp, "mise.log")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s|%%s|%%s\n' "$(pwd -P)" "$HOME" "$*" >> '%[1]s'
case "$1 $2" in
"ls-remote go") printf '%%s\n' 1.26.1 1.26.10 1.26.110 1.26.11 ; exit 0 ;;
"ls-remote python") printf '%%s\n' 3.13.10 3.13.11 ; exit 0 ;;
"ls-remote node") echo "network unreachable" >&2 ; exit 1 ;;
"current go") cat .active-go 2>/dev/null ; exit 0 ;;
"current node") echo "config not trusted" >&2 ; exit 1 ;;
"where go@1.26.11") echo /installs/go/1.26.11 ; exit 0 ;;
"where go@"*) echo "not installed" >&2 ; exit 1 ;;
esac
exit 2
`, logPath)
	miseStub := filepath.Join(realTmp, "mise")
	if err := os.WriteFile(miseStub, []byte(script), 0o700); err != nil { //nolint:gosec // temp stub binary
		t.Fatalf("write mise stub: %v", err)
	}
	host := runtimes.NewOSHost(osNameForTest(), homeDir, runtimes.WithMiseBinary(miseStub))

	// Upstream verification.
	if err := host.VerifyToolVersion(ctx, runtimes.ToolGo, "1.26.11"); err != nil {
		t.Fatalf("VerifyToolVersion(go 1.26.11) listed upstream = %v, want nil", err)
	}
	for _, tc := range []struct {
		tool, version string
		want          error
	}{
		{runtimes.ToolGo, "1.26.12", runtimes.ErrPinUnavailable},       // not listed
		{runtimes.ToolPython, "3.13.1", runtimes.ErrPinUnavailable},    // only a prefix of listed versions
		{runtimes.ToolNode, "22.16.0", runtimes.ErrPinUnavailable},     // the query fails
		{"terraform", "1.9.0", runtimes.ErrRepoPinUnsupported},         // never passed to mise
		{runtimes.ToolGo, "1.26.11 --yes", runtimes.ErrRepoPinInvalid}, // never passed to mise
	} {
		if err := host.VerifyToolVersion(ctx, tc.tool, tc.version); !errors.Is(err, tc.want) {
			t.Fatalf("VerifyToolVersion(%s %q) = %v, want %v", tc.tool, tc.version, err, tc.want)
		}
	}

	// Activation probe.
	reposRoot := filepath.Join(realTmp, "repos")
	active := repoFixture(t, reposRoot, "active", map[string]string{".active-go": "1.26.11\n"})
	uninstalled := repoFixture(t, reposRoot, "uninstalled", map[string]string{".active-go": "1.26.12\n"})
	several := repoFixture(t, reposRoot, "several", map[string]string{".active-go": "1.26.11 1.25.0\n"})
	none := repoFixture(t, reposRoot, "none", nil)
	for _, tc := range []struct {
		dir, want string
	}{
		{active, "1.26.11"},
		{uninstalled, ""},
		{several, "1.26.11 1.25.0"},
		{none, ""},
	} {
		got, err := host.ActiveVersion(ctx, tc.dir, runtimes.ToolGo)
		if err != nil || got != tc.want {
			t.Fatalf("ActiveVersion(%s) = %q, %v; want %q", filepath.Base(tc.dir), got, err, tc.want)
		}
	}
	if _, err := host.ActiveVersion(ctx, active, runtimes.ToolNode); err == nil {
		t.Fatal("ActiveVersion with a failing mise current = nil error, want the failure")
	}
	if _, err := host.ActiveVersion(ctx, "relative/repo", runtimes.ToolGo); !errors.Is(err, runtimes.ErrInvalidConfig) {
		t.Fatalf("ActiveVersion(relative) = %v, want ErrInvalidConfig", err)
	}

	// Each query ran read-only, with the target HOME, in the right folder.
	logged, err := os.ReadFile(logPath) //nolint:gosec // path under t.TempDir()
	if err != nil {
		t.Fatalf("read mise log: %v", err)
	}
	var sawCurrentInRepo, sawWhereInHome bool
	for line := range strings.SplitSeq(strings.TrimSpace(string(logged)), "\n") {
		parts := strings.SplitN(line, "|", 3)
		if len(parts) != 3 {
			t.Fatalf("mise log line %q", line)
		}
		cwd, home, args := parts[0], parts[1], parts[2]
		if home != homeDir {
			t.Fatalf("mise ran with HOME=%q, want %q", home, homeDir)
		}
		sub, _, _ := strings.Cut(args, " ")
		switch sub {
		case "ls-remote":
			if cwd != homeDir {
				t.Fatalf("ls-remote ran in %s, want %s", cwd, homeDir)
			}
		case "current":
			if cwd == active && args == "current go" {
				sawCurrentInRepo = true
			}
		case "where":
			if cwd != homeDir {
				t.Fatalf("where ran in %s, want %s", cwd, homeDir)
			}
			sawWhereInHome = true
		default:
			t.Fatalf("probe ran mise %q; only read-only queries may run", args)
		}
		if strings.Contains(args, "terraform") || strings.Contains(args, "--yes") {
			t.Fatalf("an unvalidated token reached mise: %q", args)
		}
	}
	if !sawCurrentInRepo || !sawWhereInHome {
		t.Fatalf("mise log lacks current-in-repo or where-in-home:\n%s", logged)
	}

	// A missing mise fails the upstream check closed and activates nothing.
	missing := runtimes.NewOSHost(osNameForTest(), homeDir, runtimes.WithMiseBinary(filepath.Join(realTmp, "absent-mise")))
	err = missing.VerifyToolVersion(ctx, runtimes.ToolGo, "1.26.11")
	if !errors.Is(err, runtimes.ErrPinUnavailable) || !errors.Is(err, runtimes.ErrMiseMissing) {
		t.Fatalf("VerifyToolVersion without mise = %v, want ErrPinUnavailable and ErrMiseMissing", err)
	}
	if got, err := missing.ActiveVersion(ctx, active, runtimes.ToolGo); err != nil || got != "" {
		t.Fatalf("ActiveVersion without mise = %q, %v; want empty", got, err)
	}
}

// TestOSHostReadFileBoundsSizeBeforeReading is the M1 fix: OSHost refuses a
// file larger than the 1 MiB bound from its size, without reading it, and a
// pin file over the bound stops the plan naming the file.
func TestOSHostReadFileBoundsSizeBeforeReading(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	host := runtimes.NewOSHost(osNameForTest(), realTmp)
	const limit = 1 << 20

	atLimit := filepath.Join(realTmp, "at-limit")
	if err := os.WriteFile(atLimit, bytes.Repeat([]byte("a"), limit), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if st, err := host.ReadFile(ctx, atLimit); err != nil || len(st.Data) != limit {
		t.Fatalf("ReadFile(at limit) = %d bytes, %v; want %d bytes", len(st.Data), err, limit)
	}

	// A sparse file far past the bound: reading it whole would allocate it.
	huge := filepath.Join(realTmp, "huge")
	f, err := os.Create(huge) //nolint:gosec // path under t.TempDir()
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := f.Truncate(1 << 26); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st, err := host.ReadFile(ctx, huge)
	if err == nil || st.Data != nil {
		t.Fatalf("ReadFile(64 MiB sparse) = %d bytes, %v; want a refusal before reading", len(st.Data), err)
	}
	if !errors.Is(err, runtimes.ErrFileTooLarge) {
		t.Fatalf("ReadFile(64 MiB sparse) = %v, want ErrFileTooLarge", err)
	}

	repo := repoFixture(t, filepath.Join(realTmp, "repos"), "big-pin", map[string]string{
		runtimes.PinFileNvmrc: "22.16.0\n" + strings.Repeat("#", limit),
	})
	_, err = runtimes.DiscoverRepoPins(ctx, host, []string{repo})
	var rpe *runtimes.RepoPinError
	if !errors.Is(err, runtimes.ErrRepoPinInvalid) || !errors.As(err, &rpe) || rpe.File != runtimes.PinFileNvmrc {
		t.Fatalf("DiscoverRepoPins(oversize .nvmrc) = %v, want a RepoPinError naming %s", err, runtimes.PinFileNvmrc)
	}
}

// TestValidateExactSemVerRejectsMalformedPrerelease is the M2 fix: the
// prerelease must be dot-separated non-empty identifiers, and a numeric
// identifier has no leading zero.
func TestValidateExactSemVerRejectsMalformedPrerelease(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"1.2.3", "1.2.3-rc.1", "1.2.3-0", "1.2.3-alpha-1.x", "1.2.3--", "1.2.3-0a.1"} {
		if err := runtimes.ValidateExactSemVer(v); err != nil {
			t.Fatalf("ValidateExactSemVer(%q) = %v, want nil", v, err)
		}
	}
	for _, v := range []string{"1.2.3-..", "1.2.3-.", "1.2.3-rc..1", "1.2.3-rc.", "1.2.3-.rc", "1.2.3-01", "1.2.3-rc.01", "1.2.3-", "1.2.3+build", "01.2.3", "v1.2.3", "1.2"} {
		if err := runtimes.ValidateExactSemVer(v); err == nil {
			t.Fatalf("ValidateExactSemVer(%q) = nil, want a refusal", v)
		}
	}
}
