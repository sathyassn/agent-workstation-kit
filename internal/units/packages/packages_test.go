package packages_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/packages"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

// rootedHost reads declared paths under the test root, as the engine does.
type rootedHost struct {
	*packages.OSHost
	root string
}

func (h *rootedHost) ReadFile(ctx context.Context, path string) (packages.FileState, error) {
	return h.OSHost.ReadFile(ctx, filepath.Join(h.root, path))
}

type revertTx struct {
	root          string
	declared      map[string]bool
	backups       map[contract.BackupRef][]byte
	failWriteOnce bool
	runCalled     bool
	runFunc       func(context.Context, contract.Command) (contract.CommandResult, error)
}

var (
	_ contract.Tx           = (*revertTx)(nil)
	_ packages.BackupReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) resolve(path string) string {
	if r.root == "" {
		return path
	}
	return filepath.Join(r.root, path)
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.failWriteOnce {
		r.failWriteOnce = false
		return errors.New("injected write interruption")
	}
	if err := os.WriteFile(r.resolve(path), data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if err := os.Remove(r.resolve(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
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
func (r *revertTx) Run(ctx context.Context, cmd contract.Command) (contract.CommandResult, error) {
	r.runCalled = true
	if r.runFunc != nil {
		return r.runFunc(ctx, cmd)
	}
	return contract.CommandResult{}, nil
}

type failingMasker struct{ err error }

func (f failingMasker) IsMasked(context.Context, string) (bool, error) { return false, nil }
func (f failingMasker) Mask(context.Context, string) error             { return f.err }

func TestPinValidationAndDroppedSourceStopsInstall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, badVer := range []string{"", "*", "1.2.*", "latest", "stable", "lts", "1.0;rm -rf /"} {
		err := packages.ValidatePackageSpecs(packages.OSLinux, []packages.PackageSpec{
			{Name: "curl", Version: badVer, Kind: packages.KindAPT},
		})
		if !errors.Is(err, packages.ErrPinUnavailable) {
			t.Fatalf("ValidatePackageSpecs(%q) = %v, want ErrPinUnavailable", badVer, err)
		}
	}

	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	stateDir := filepath.Join(realTmp, "state")
	aptDir := filepath.Join(realTmp, "apt")
	systemdDir := filepath.Join(realTmp, "systemd")
	for _, d := range []string{stateDir, aptDir, systemdDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	aptStub := filepath.Join(realTmp, "apt-get")
	if err := os.WriteFile(aptStub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // temp stub
		t.Fatalf("write apt stub: %v", err)
	}

	// 1. Source missing pin at Plan time -> fails closed.
	hostPlanDrop := packages.NewOSHost(packages.OSLinux,
		packages.WithStateDir(stateDir),
		packages.WithAPTPrefsDir(aptDir),
		packages.WithSystemdDir(systemdDir),
		packages.WithPackageManagerBinary(aptStub),
		packages.WithPinChecker(func(_ context.Context, pkg packages.PackageSpec) error {
			if pkg.Name == "openssh-server" {
				return fmt.Errorf("%w: mirror dropped %s=%s", packages.ErrPinUnavailable, pkg.Name, pkg.Version)
			}
			return nil
		}),
	)
	if _, err := packages.New(hostPlanDrop).Plan(ctx, contract.Inputs{}); !errors.Is(err, packages.ErrPinUnavailable) {
		t.Fatalf("Plan with dropped pin = %v, want ErrPinUnavailable", err)
	}

	// 2. Source drops pin between Plan and Apply -> Apply fails closed before touching disk or running apt-get.
	var dropped atomic.Bool
	hostApplyDrop := packages.NewOSHost(packages.OSLinux,
		packages.WithStateDir(stateDir),
		packages.WithAPTPrefsDir(aptDir),
		packages.WithSystemdDir(systemdDir),
		packages.WithPackageManagerBinary(aptStub),
		packages.WithPinChecker(func(_ context.Context, pkg packages.PackageSpec) error {
			if dropped.Load() && pkg.Name == "nomachine" {
				return fmt.Errorf("%w: mirror dropped %s=%s", packages.ErrPinUnavailable, pkg.Name, pkg.Version)
			}
			return nil
		}),
	)
	u := packages.New(hostApplyDrop)
	plan, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan before drop: %v", err)
	}
	dropped.Store(true)
	rtx := &revertTx{declared: map[string]bool{}}
	if err := u.Apply(ctx, rtx, plan); !errors.Is(err, packages.ErrPinUnavailable) {
		t.Fatalf("Apply after dropped pin = %v, want ErrPinUnavailable", err)
	}
	if rtx.runCalled {
		t.Fatal("apt-get was invoked despite dropped pin")
	}
}

func TestLinuxMasksSSHAndNoMachineBeforeInstallAndRefusesUnmasked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	stateDir := filepath.Join(realTmp, "state")
	aptDir := filepath.Join(realTmp, "apt")
	systemdDir := filepath.Join(realTmp, "systemd")
	for _, d := range []string{stateDir, aptDir, systemdDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	aptStub := filepath.Join(realTmp, "apt-get")
	if err := os.WriteFile(aptStub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // temp stub
		t.Fatalf("write apt stub: %v", err)
	}

	// Confirm S5GuardedServices includes both SSH and NoMachine units.
	wantMasked := []string{"nxserver.service", "ssh.service", "ssh.socket"}
	gotMasked := packages.S5GuardedServices(packages.OSLinux, packages.DefaultLinuxPackages())
	if !slices.Equal(gotMasked, wantMasked) {
		t.Fatalf("S5GuardedServices = %v, want %v", gotMasked, wantMasked)
	}

	// If masking fails, Apply MUST fail closed with ErrMaskFailed and NEVER invoke apt-get.
	hostFailMask := packages.NewOSHost(packages.OSLinux,
		packages.WithStateDir(stateDir),
		packages.WithAPTPrefsDir(aptDir),
		packages.WithSystemdDir(systemdDir),
		packages.WithPackageManagerBinary(aptStub),
		packages.WithPinChecker(func(context.Context, packages.PackageSpec) error { return nil }),
		packages.WithServiceMasker(failingMasker{err: errors.New("permission denied")}),
	)
	u := packages.New(hostFailMask)
	plan, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	rtx := &revertTx{declared: map[string]bool{}}
	if err := u.Apply(ctx, rtx, plan); !errors.Is(err, packages.ErrMaskFailed) {
		t.Fatalf("Apply with failing mask = %v, want ErrMaskFailed", err)
	}
	if rtx.runCalled {
		t.Fatal("apt-get was invoked despite failed S5 mask guard")
	}

	// H2: Even when apt-get install FAILS (non-zero exit), post-install mask
	// check MUST still run and report ErrMaskFailed if a service became unmasked.
	hostPostFail := packages.NewOSHost(packages.OSLinux,
		packages.WithStateDir(stateDir),
		packages.WithAPTPrefsDir(aptDir),
		packages.WithSystemdDir(systemdDir),
		packages.WithPackageManagerBinary(aptStub),
		packages.WithPinChecker(func(context.Context, packages.PackageSpec) error { return nil }),
	)
	uPost := packages.New(hostPostFail)
	planPost, err := uPost.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan post-fail: %v", err)
	}
	// M2: Verify Plan surfaces lasting mask + apt:install changes and CannotUndo.
	if len(planPost.CannotUndo) < 2 {
		t.Fatalf("expected CannotUndo to list lasting masks and packages, got %v", planPost.CannotUndo)
	}
	descPost, _ := uPost.Describe(ctx)
	rtxPost := &revertTx{
		declared: map[string]bool{},
		runFunc: func(context.Context, contract.Command) (contract.CommandResult, error) {
			// Simulate a broken package postinst unmasking ssh.service before failing.
			_ = os.Remove(filepath.Join(systemdDir, "ssh.service"))
			return contract.CommandResult{ExitCode: 100}, nil
		},
	}
	for _, p := range descPost.OwnedPaths {
		rtxPost.declared[p] = true
	}
	applyErr := uPost.Apply(ctx, rtxPost, planPost)
	if !errors.Is(applyErr, packages.ErrInstallFailed) || !errors.Is(applyErr, packages.ErrMaskFailed) {
		t.Fatalf("expected BOTH ErrInstallFailed and ErrMaskFailed when failed install unmasks ssh.service, got: %v", applyErr)
	}
}

func TestMacOSRootPackagesRefusesUnpinnedRootBrewAndPlanTracksNeedsInstall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	stateDir := filepath.Join(realTmp, "state")
	aptDir := filepath.Join(realTmp, "apt")
	systemdDir := filepath.Join(realTmp, "systemd")
	for _, d := range []string{stateDir, aptDir, systemdDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// H1: macOS root packages unit MUST NOT invoke unpinned brew as root.
	macHost := packages.NewOSHost(packages.OSMacOS,
		packages.WithStateDir(stateDir),
		packages.WithPinChecker(func(context.Context, packages.PackageSpec) error { return nil }),
	)
	macUnit := packages.New(macHost)
	macPlan, err := macUnit.Plan(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: packages.OSMacOS}})
	if err != nil {
		t.Fatalf("macOS Plan: %v", err)
	}
	if len(macPlan.BlockedBy) == 0 || !strings.Contains(macPlan.BlockedBy[0], "packages-user") {
		t.Fatalf("expected macOS blocker directing to packages-user, got %v", macPlan.BlockedBy)
	}
	rtxMac := &revertTx{declared: map[string]bool{}}
	if err := macUnit.Apply(ctx, rtxMac, macPlan); !errors.Is(err, packages.ErrUnsupportedMacOSRootBrew) {
		t.Fatalf("macOS Apply = %v, want ErrUnsupportedMacOSRootBrew", err)
	}
	if rtxMac.runCalled {
		t.Fatal("brew was invoked as root on macOS")
	}

	// M1: Flipping installed versions changes Plan.ID/Digest and triggers ErrPlanDrifted at Apply.
	aptStub := filepath.Join(realTmp, "apt-get")
	if err := os.WriteFile(aptStub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // temp stub
		t.Fatalf("write apt stub: %v", err)
	}
	verByName := map[string]string{}
	for _, p := range packages.DefaultLinuxPackages() {
		verByName[p.Name] = p.Version
	}
	var allInstalled atomic.Bool
	linuxHost := packages.NewOSHost(packages.OSLinux,
		packages.WithStateDir(stateDir),
		packages.WithAPTPrefsDir(aptDir),
		packages.WithSystemdDir(systemdDir),
		packages.WithPackageManagerBinary(aptStub),
		packages.WithPinChecker(func(context.Context, packages.PackageSpec) error { return nil }),
		packages.WithVersionProbe(func(_ context.Context, pkg packages.PackageSpec) (string, error) {
			if allInstalled.Load() {
				return verByName[pkg.Name], nil
			}
			return "", nil
		}),
	)
	u := packages.New(linuxHost)
	planNeed, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("planNeed: %v", err)
	}
	allInstalled.Store(true)
	planDone, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("planDone: %v", err)
	}
	if planNeed.ID == planDone.ID || planNeed.Digest == planDone.Digest {
		t.Fatalf("expected distinct Plan.ID/Digest when needsInstall flips, both got %s / %s", planNeed.ID, planNeed.Digest)
	}
	if err := u.Apply(ctx, &revertTx{declared: map[string]bool{}}, planNeed); !errors.Is(err, packages.ErrPlanDrifted) {
		t.Fatalf("Apply after installed state drifted = %v, want ErrPlanDrifted", err)
	}

	// M2: Mask-state change between Plan and Apply changes Plan.ID and returns ErrPlanDrifted.
	allInstalled.Store(false)
	planUnmasked, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("planUnmasked: %v", err)
	}
	if err := linuxHost.MaskService(ctx, "ssh.service"); err != nil {
		t.Fatalf("MaskService(ssh.service): %v", err)
	}
	planOneMasked, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("planOneMasked: %v", err)
	}
	if planUnmasked.ID == planOneMasked.ID || planUnmasked.Digest == planOneMasked.Digest {
		t.Fatalf("expected distinct Plan.ID/Digest when mask state changed, both got %s / %s", planUnmasked.ID, planUnmasked.Digest)
	}
	if err := u.Apply(ctx, &revertTx{declared: map[string]bool{}}, planUnmasked); !errors.Is(err, packages.ErrPlanDrifted) {
		t.Fatalf("Apply after mask state drifted = %v, want ErrPlanDrifted", err)
	}

	// H2: Positive systemctl probe MUST reject enabled or failed is-active,
	// and pass ONLY when both masked AND inactive.
	for _, tc := range []struct {
		name     string
		script   string
		wantOK   bool
		wantFail bool
	}{
		{
			name:   "enabled-rejected",
			script: "#!/bin/sh\nif [ \"$1\" = \"is-enabled\" ]; then echo enabled; exit 0; fi\necho inactive; exit 3\n",
			wantOK: false,
		},
		{
			name:   "active-rejected",
			script: "#!/bin/sh\nif [ \"$1\" = \"is-enabled\" ]; then echo masked; exit 1; fi\necho active; exit 0\n",
			wantOK: false,
		},
		{
			name:     "failed-is-active-rejected",
			script:   "#!/bin/sh\nif [ \"$1\" = \"is-enabled\" ]; then echo masked; exit 1; fi\nexit 1\n",
			wantOK:   false,
			wantFail: true,
		},
		{
			name:   "inactive-status-4-not-found-rejected",
			script: "#!/bin/sh\nif [ \"$1\" = \"is-enabled\" ]; then echo masked; exit 1; fi\necho inactive; exit 4\n",
			wantOK: false,
		},
		{
			name:   "masked-and-inactive-accepted",
			script: "#!/bin/sh\nif [ \"$1\" = \"is-enabled\" ]; then echo masked; exit 1; fi\necho inactive; exit 3\n",
			wantOK: true,
		},
	} {
		stubPath := filepath.Join(realTmp, "systemctl-"+tc.name)
		if err := os.WriteFile(stubPath, []byte(tc.script), 0o700); err != nil { //nolint:gosec // temp stub
			t.Fatalf("write %s: %v", stubPath, err)
		}
		hProbe := packages.NewOSHost(packages.OSLinux,
			packages.WithSystemdDir(systemdDir),
			packages.WithSystemctlBinary(stubPath),
		)
		got, err := hProbe.IsServiceMasked(ctx, "ssh.service")
		if tc.wantFail {
			if !errors.Is(err, packages.ErrMaskFailed) {
				t.Fatalf("%s: IsServiceMasked = (%t, %v), want ErrMaskFailed", tc.name, got, err)
			}
			continue
		}
		if err != nil || got != tc.wantOK {
			t.Fatalf("%s: IsServiceMasked = (%t, %v), want (%t, nil)", tc.name, got, err, tc.wantOK)
		}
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
	fsRoot := filepath.Join(realTmp, "fsroot")
	stateRel := packages.DefaultStateDir
	aptRel := packages.DefaultAPTPrefsDir
	systemdDir := filepath.Join(realTmp, "systemd")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Join(fsRoot, stateRel), filepath.Join(fsRoot, aptRel), systemdDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Pre-existing guard manifest so Apply replaces it and creates APT pins file.
	manifestPath := filepath.Join(fsRoot, stateRel, packages.GuardManifestFilename)
	aptPinsPath := filepath.Join(fsRoot, aptRel, packages.APTPinsFilename)
	origManifest := []byte("{\"prior\":true}\n")
	if err := os.WriteFile(manifestPath, origManifest, 0o600); err != nil {
		t.Fatalf("write orig manifest: %v", err)
	}
	aptStub := filepath.Join(realTmp, "apt-get")
	if err := os.WriteFile(aptStub, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // temp stub
		t.Fatalf("write apt stub: %v", err)
	}

	verByName := map[string]string{}
	for _, p := range packages.DefaultLinuxPackages() {
		verByName[p.Name] = p.Version
	}
	var installedReady atomic.Bool

	host := &rootedHost{root: fsRoot, OSHost: packages.NewOSHost(packages.OSLinux,
		packages.WithStateDir(stateRel),
		packages.WithAPTPrefsDir(aptRel),
		packages.WithSystemdDir(systemdDir),
		packages.WithPackageManagerBinary(aptStub),
		packages.WithPinChecker(func(context.Context, packages.PackageSpec) error { return nil }),
		packages.WithVersionProbe(func(_ context.Context, pkg packages.PackageSpec) (string, error) {
			if installedReady.Load() {
				return verByName[pkg.Name], nil
			}
			return "", nil
		}),
	)}

	unit := packages.New(host)
	plan, err := unit.Plan(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: packages.OSLinux}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	var ranArgv []string
	var maskedAtInstallTime bool
	table := platformtest.NewProcessTable("boot-epc013-pkg")
	cont := platformtest.NewContainment(table)
	cont.SetRun(func(runCtx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		ranArgv = append([]string(nil), spec.Argv...)
		// AC-2: Confirm ssh.service, ssh.socket, and nxserver.service are ALL
		// already masked to /dev/null BEFORE apt-get install executes.
		allMasked := true
		for _, svc := range []string{"ssh.service", "ssh.socket", "nxserver.service"} {
			ok, mErr := host.IsServiceMasked(runCtx, svc)
			if mErr != nil || !ok {
				allMasked = false
			}
		}
		maskedAtInstallTime = allMasked
		installedReady.Store(true)
		return contract.CommandResult{ExitCode: 0}, nil
	})

	// A test Root with ScopeUser passes the Wave 1 root admission check; the
	// unit still describes its own scope.
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeUser,
		Containment:     cont,
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc013-pkg"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	// Pre-existing guard manifest without APT pins is reported as drift by
	// Status; Apply refuses until the caller explicitly authorises re-apply
	// (TSK-021).
	if err := eng.Apply(ctx, unit, plan); !errors.Is(err, engine.ErrDriftFound) {
		t.Fatalf("engine.Apply with pre-existing manifest = %v, want ErrDriftFound", err)
	}
	if err := eng.ApplyWithDrift(ctx, unit, plan, engine.DriftReapply); err != nil {
		t.Fatalf("engine.ApplyWithDrift: %v", err)
	}
	if !maskedAtInstallTime {
		t.Fatal("SSH and NoMachine services were NOT masked before apt-get install ran")
	}
	if !strings.Contains(strings.Join(ranArgv, " "), "openssh-server=1:9.6p1-3ubuntu13.9") {
		t.Fatalf("expected pinned openssh-server in apt-get argv, got %v", ranArgv)
	}

	// Verify fails if an S5-guarded service is unmasked prematurely.
	if err := os.Remove(filepath.Join(systemdDir, "nxserver.service")); err != nil {
		t.Fatalf("remove nxserver mask: %v", err)
	}
	resUnmasked, err := unit.Verify(ctx, plan)
	if err != nil || resUnmasked.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify with unmasked nxserver = (%q, %v), want OutcomeFailed", resUnmasked.Outcome, err)
	}
	if err := host.MaskService(ctx, "nxserver.service"); err != nil {
		t.Fatalf("re-mask nxserver: %v", err)
	}
	resOK, err := unit.Verify(ctx, plan)
	if err != nil || resOK.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify after re-mask = (%q, %v), want OutcomeVerified", resOK.Outcome, err)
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
	rtx := &revertTx{root: fsRoot, declared: map[string]bool{}, backups: map[contract.BackupRef][]byte{}, failWriteOnce: true}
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

	// Simulate interrupted Revert (APT pins removed, then guard manifest restore fails)
	// and verify retry succeeds + repeat Revert is idempotent.
	freshUnit := packages.New(host)
	if err := freshUnit.Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected interruption on first Revert")
	}
	if _, err := os.Stat(aptPinsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected APT pins file already removed before interruption, got err=%v", err)
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("retry Revert after interruption: %v", err)
	}
	restored, err := os.ReadFile(manifestPath) //nolint:gosec // temp file under t.TempDir()
	if err != nil {
		t.Fatalf("read restored manifest: %v", err)
	}
	if !bytes.Equal(restored, origManifest) {
		t.Fatalf("restored manifest mismatch:\ngot:  %q\nwant: %q", restored, origManifest)
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}
