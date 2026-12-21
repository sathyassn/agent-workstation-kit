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

	// Verify Mise 2026.8.0 lockfile format and official Node v22.16.0 digests.
	lockBytes, err := runtimes.RenderMiseLockfile(runtimes.DefaultPinSet())
	if err != nil {
		t.Fatalf("RenderMiseLockfile: %v", err)
	}
	lockText := string(lockBytes)
	for _, want := range []string{
		"lockfile_version = 1",
		"[tools.node.platforms.linux-arm64]",
		`url = "https://nodejs.org/dist/v22.16.0/node-v22.16.0-linux-arm64.tar.gz"`,
		`checksum = "sha256:1725602e9fb150eb8b8220a899085190e1c04d1a5f3862b01c3dc1dfce0157f9"`,
		"[tools.node.platforms.linux-x64]",
		`url = "https://nodejs.org/dist/v22.16.0/node-v22.16.0-linux-x64.tar.gz"`,
		`checksum = "sha256:fb870226119d47378fa9c92c4535389c72dae14fcc7b47e6fdcc82c43de5a547"`,
		"[tools.node.platforms.macos-arm64]",
		`url = "https://nodejs.org/dist/v22.16.0/node-v22.16.0-darwin-arm64.tar.gz"`,
		`checksum = "sha256:1d7f34ec4c03e12d8b33481e5c4560432d7dc31a0ef3ff5a4d9a8ada7cf6ecc9"`,
		"[tools.node.platforms.macos-x64]",
		`url = "https://nodejs.org/dist/v22.16.0/node-v22.16.0-darwin-x64.tar.gz"`,
		`checksum = "sha256:838d400f7e66c804e5d11e2ecb61d6e9e878611146baff69d6a2def3cc23f4ac"`,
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
	if len(planFresh.BlockedBy) == 0 || !strings.Contains(planFresh.BlockedBy[0], ".config/mise") {
		t.Fatalf("expected missing ~/.config/mise prerequisite blocker on fresh home, got %v", planFresh.BlockedBy)
	}

	// Satisfy the prerequisite directory, re-plan, and run through the real engine.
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
	if got := strings.Join(ranArgv, " "); got != miseStub+" install --locked" {
		t.Fatalf("mise argv = %q, want %q", got, miseStub+" install --locked")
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
		currentVer.Store("22.16.0")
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
		nextVer := "22.16.0"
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
		nextVer = "22.17.0"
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
