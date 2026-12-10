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
	return contract.CommandResult{}, errors.New("not implemented")
}

func TestPinValidationRejectsMovingTagsAndBadDigests(t *testing.T) {
	t.Parallel()
	validSum := strings.Repeat("a", 64)
	validURL := "https://example.com/releases/1.2.3/"

	for _, badVer := range []string{"latest", "lts", "3.13", "v22.16.0", "01.2.3", ""} {
		ps := runtimes.PinSet{
			MinMiseVersion:    runtimes.DefaultMiseMinVer,
			MinimumReleaseAge: runtimes.DefaultReleaseAge,
			Pins:              []runtimes.RuntimePin{{Name: "node", Version: badVer, SHA256: validSum, SourceURL: validURL}},
		}
		if err := runtimes.ValidatePinSet(ps); !errors.Is(err, runtimes.ErrPinUnavailable) {
			t.Fatalf("ValidatePinSet(version=%q) = %v, want ErrPinUnavailable", badVer, err)
		}
	}

	badDigest := runtimes.PinSet{
		MinMiseVersion:    runtimes.DefaultMiseMinVer,
		MinimumReleaseAge: runtimes.DefaultReleaseAge,
		Pins:              []runtimes.RuntimePin{{Name: "node", Version: "22.16.0", SHA256: "not-hex", SourceURL: validURL}},
	}
	if err := runtimes.ValidatePinSet(badDigest); !errors.Is(err, runtimes.ErrChecksumMismatch) {
		t.Fatalf("ValidatePinSet(bad sha256) = %v, want ErrChecksumMismatch", err)
	}

	for _, badURL := range []string{"http://example.com/dist/", "https://:443/dist/", "https://user@example.com/dist/"} {
		ps := runtimes.PinSet{
			MinMiseVersion:    runtimes.DefaultMiseMinVer,
			MinimumReleaseAge: runtimes.DefaultReleaseAge,
			Pins:              []runtimes.RuntimePin{{Name: "node", Version: "22.16.0", SHA256: validSum, SourceURL: badURL}},
		}
		if err := runtimes.ValidatePinSet(ps); !errors.Is(err, runtimes.ErrInvalidConfig) {
			t.Fatalf("ValidatePinSet(url=%q) = %v, want ErrInvalidConfig", badURL, err)
		}
	}
}

func TestPlanAndApplyStopWhenSourceDropsPin(t *testing.T) {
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

	// 1. Source already missing the pin at Plan time -> Plan fails closed.
	hostDropPlan := runtimes.NewOSHost("linux", homeDir,
		runtimes.WithMiseBinary(miseStub),
		runtimes.WithPinChecker(func(_ context.Context, pin runtimes.RuntimePin) error {
			if pin.Name == "python" {
				return fmt.Errorf("%w: 404 for %s@%s", runtimes.ErrPinUnavailable, pin.Name, pin.Version)
			}
			return nil
		}),
	)
	unitPlan := runtimes.New(hostDropPlan)
	if _, err := unitPlan.Plan(ctx, contract.Inputs{}); !errors.Is(err, runtimes.ErrPinUnavailable) {
		t.Fatalf("Plan with dropped pin = %v, want ErrPinUnavailable", err)
	}

	// 2. Source serves pin at Plan time, then drops it before Apply -> Apply
	// fails closed BEFORE writing config.toml or mise.lock.
	var dropNow atomic.Bool
	hostDropApply := runtimes.NewOSHost("linux", homeDir,
		runtimes.WithMiseBinary(miseStub),
		runtimes.WithPinChecker(func(_ context.Context, pin runtimes.RuntimePin) error {
			if dropNow.Load() && pin.Name == "node" {
				return fmt.Errorf("%w: upstream withdrew %s@%s", runtimes.ErrPinUnavailable, pin.Name, pin.Version)
			}
			return nil
		}),
	)
	unitApply := runtimes.New(hostDropApply)
	plan, err := unitApply.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan before drop: %v", err)
	}
	dropNow.Store(true)
	rtx := &revertTx{declared: map[string]bool{}}
	if err := unitApply.Apply(ctx, rtx, plan); !errors.Is(err, runtimes.ErrPinUnavailable) {
		t.Fatalf("Apply after source dropped pin = %v, want ErrPinUnavailable", err)
	}
	if _, err := os.Stat(filepath.Join(homeDir, runtimes.MiseConfigRelPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected config.toml untouched when Apply fails on dropped pin, got err=%v", err)
	}
}

func TestApplyVerifyIdempotentReplanAndInterruptedRevertThroughRealEngine(t *testing.T) {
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

	// Pre-existing config.toml so Apply replaces config.toml and creates mise.lock.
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
	if len(plan.BlockedBy) != 0 {
		t.Fatalf("unexpected blockers: %v", plan.BlockedBy)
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
	if err := eng.Apply(ctx, unit, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}

	// Verify locked install ran via the real engine containment.
	if got := strings.Join(ranArgv, " "); got != miseStub+" install --locked" {
		t.Fatalf("mise argv = %q, want %q", got, miseStub+" install --locked")
	}

	// Verify and idempotent re-plan now that locked install has run.
	res, err := unit.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	plan2, err := unit.Plan(ctx, in)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	for _, ch := range plan2.Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("expected ActionNone on re-plan for %s, got %q", ch.Target, ch.Action)
		}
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

	// Simulate interrupted Revert (mise.lock removed, then config.toml restore
	// fails mid-way) and prove retry resumes cleanly + third call is idempotent.
	freshUnit := runtimes.New(host)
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
