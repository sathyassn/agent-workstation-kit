package workloads_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/workloads"
)

var _ engine.RootUnit = (*workloads.Unit)(nil)

const testRootFleetCommit = "test-fleet-commit"

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type recordingSink struct {
	events []contract.Event
}

func (s *recordingSink) Deliver(e contract.Event) { s.events = append(s.events, e) }

type fakeHost struct {
	*workloads.OSHost
	root          string
	groups        []string
	hasSubIDs     bool
	subIDErr      error
	runtimeReady  bool
	readyCalls    int
	lastReadyPath string
}

func (f *fakeHost) realPath(p string) string {
	if f.root == "" {
		return p
	}
	return filepath.Join(f.root, p)
}

func (f *fakeHost) ReadFile(ctx context.Context, path string) (workloads.FileState, error) {
	return f.OSHost.ReadFile(ctx, f.realPath(path))
}

func (f *fakeHost) Owner(context.Context) (contract.Owner, error) {
	return contract.Owner{UID: os.Getuid(), GID: os.Getgid()}, nil
}

func (f *fakeHost) AccountGroups(context.Context, string) ([]string, error) { return f.groups, nil }
func (f *fakeHost) HasSubordinateIDs(context.Context, string) (bool, error) {
	if f.subIDErr != nil {
		return false, f.subIDErr
	}
	return f.hasSubIDs, nil
}
func (f *fakeHost) VerifyRuntimeBinary(_ context.Context, rt workloads.Runtime, explicit string) (string, error) {
	if rt == workloads.RuntimeNone {
		return "", nil
	}
	if explicit != "" {
		return explicit, nil
	}
	return "/usr/bin/" + string(rt), nil
}
func (f *fakeHost) RuntimeReady(_ context.Context, _ workloads.Runtime, resolvedBin string) (bool, error) {
	f.readyCalls++
	f.lastReadyPath = resolvedBin
	return f.runtimeReady, nil
}

type backupMetaEntry struct {
	mode  fs.FileMode
	owner contract.Owner
}

// revertTx is a unit-local revert harness exercising Unit.Revert directly until
// EPC-005 wires full engine-driven revert transactions.
type revertTx struct {
	root       string
	declared   map[string]bool
	backups    map[contract.BackupRef][]byte
	backupMeta map[contract.BackupRef]backupMetaEntry
	failPath   string
	failedOnce map[string]bool
	events     []contract.Event
}

var (
	_ contract.Tx                = (*revertTx)(nil)
	_ workloads.BackupReader     = (*revertTx)(nil)
	_ workloads.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMeta(ref contract.BackupRef) (fs.FileMode, contract.Owner, bool) {
	m, ok := r.backupMeta[ref]
	return m.mode, m.owner, ok
}

func (r *revertTx) shouldFail(path string) bool {
	if r.failPath == "" || r.failPath != path {
		return false
	}
	if r.failedOnce == nil {
		r.failedOnce = map[string]bool{}
	}
	if r.failedOnce[path] {
		return false
	}
	r.failedOnce[path] = true
	return true
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert write interruption")
	}
	target := path
	if r.root != "" {
		target = filepath.Join(r.root, path)
	}
	tmp := target + ".revert-tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return os.Rename(tmp, target)
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert remove interruption")
	}
	target := path
	if r.root != "" {
		target = filepath.Join(r.root, path)
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Emit(e contract.Event) { r.events = append(r.events, e) }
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

func TestConfigSecurityGuardsOSHostResolutionAndBinaryTrust(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Reject unknown keys, root/ask accounts, docker-daemon, and colima on Linux.
	for _, tc := range []struct {
		name string
		goos string
		in   map[contract.ConfigKey]string
	}{
		{"unknown_key", "linux", map[contract.ConfigKey]string{workloads.ConfigKeyAgentAccount: "agent-01", contract.ConfigKey("workloads.extra"): "1"}},
		{"root_account", "linux", map[contract.ConfigKey]string{workloads.ConfigKeyAgentAccount: "root"}},
		{"ask_account", "linux", map[contract.ConfigKey]string{workloads.ConfigKeyAgentAccount: "ask"}},
		{"docker_daemon", "linux", map[contract.ConfigKey]string{workloads.ConfigKeyAgentAccount: "agent-01", workloads.ConfigKeyRuntime: "docker"}},
		{"colima_on_linux", "linux", map[contract.ConfigKey]string{workloads.ConfigKeyAgentAccount: "agent-01", workloads.ConfigKeyRuntime: "colima"}},
	} {
		if _, _, err := workloads.ParseConfig(tc.goos, tc.in); !errors.Is(err, workloads.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	// Real OSHost binary resolution tests:
	// - Linux ScopeRoot rejects non-root binary.
	// - macOS ScopeUser accepts current-user non-writable binary (e.g. Homebrew) and rejects group/world-writable binary.
	// Use the home directory so a shared temp directory is never an ancestor.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatalf("resolve home directory: %v", err)
	}
	realTmp, err := os.MkdirTemp(home, ".wskit-workloads-test-*")
	if err != nil {
		t.Fatalf("create workloads test directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(realTmp); err != nil {
			t.Errorf("remove workloads test directory: %v", err)
		}
	})
	userBinDir := filepath.Join(realTmp, "bin")
	if err := os.MkdirAll(userBinDir, 0o755); err != nil { //nolint:gosec // test bin dir
		t.Fatalf("mkdir userBinDir: %v", err)
	}
	helperBin := filepath.Join(userBinDir, "limactl")
	if err := os.WriteFile(helperBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // test helper
		t.Fatalf("write helperBin: %v", err)
	}
	userBin := filepath.Join(userBinDir, "colima")
	stubScript := "#!/bin/sh\n" +
		"[ \"$1\" = \"status\" ] || exit 2\n" +
		"[ -n \"$HOME\" ] || exit 3\n" +
		"command -v limactl >/dev/null 2>&1 || exit 4\n" +
		"exit 0\n"
	if err := os.WriteFile(userBin, []byte(stubScript), 0o755); err != nil { //nolint:gosec // test binary
		t.Fatalf("write userBin: %v", err)
	}
	unreadyBin := filepath.Join(userBinDir, "colima-down")
	if err := os.WriteFile(unreadyBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { //nolint:gosec // test binary
		t.Fatalf("write unreadyBin: %v", err)
	}

	linuxHost, err := workloads.NewOSHost(workloads.WithOS("linux"), workloads.WithConfigPath(filepath.Join(realTmp, "w.toml")))
	if err != nil {
		t.Fatalf("NewOSHost(linux): %v", err)
	}
	if _, err := linuxHost.VerifyRuntimeBinary(ctx, workloads.RuntimePodman, userBin); !errors.Is(err, workloads.ErrUntrustedBinary) {
		t.Fatalf("Linux VerifyRuntimeBinary(non-root) = %v, want ErrUntrustedBinary", err)
	}

	macHost, err := workloads.NewOSHost(workloads.WithOS("darwin"), workloads.WithConfigPath(filepath.Join(realTmp, "w.toml")))
	if err != nil {
		t.Fatalf("NewOSHost(darwin): %v", err)
	}
	resolved, err := macHost.VerifyRuntimeBinary(ctx, workloads.RuntimeColima, userBin)
	if err != nil || resolved != userBin {
		t.Fatalf("macOS VerifyRuntimeBinary(current-user) = (%q, %v), want %q", resolved, err, userBin)
	}
	// Real stub-script probe on macOS ScopeUser MUST pass HOME and trusted binDir in PATH.
	ready, err := macHost.RuntimeReady(ctx, workloads.RuntimeColima, resolved)
	if err != nil || !ready {
		t.Fatalf("macOS RuntimeReady(stub script) = (%v, %v), want (true, nil)", ready, err)
	}
	// Homebrew Cellar symlink layout: bin/colima -> Cellar/colima/1.0/bin/colima while
	// limactl sits only in bin/. RuntimeReady MUST include the verified pre-symlink bin/ in PATH!
	brewBinDir := filepath.Join(realTmp, "homebrew-bin")
	kegBinDir := filepath.Join(realTmp, "Cellar", "colima", "1.0", "bin")
	for _, d := range []string{brewBinDir, kegBinDir} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // test dir
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(brewBinDir, "limactl"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // test helper
		t.Fatalf("write brew limactl: %v", err)
	}
	kegColima := filepath.Join(kegBinDir, "colima")
	if err := os.WriteFile(kegColima, []byte(stubScript), 0o755); err != nil { //nolint:gosec // test binary
		t.Fatalf("write kegColima: %v", err)
	}
	brewColimaLink := filepath.Join(brewBinDir, "colima")
	if err := os.Symlink(kegColima, brewColimaLink); err != nil {
		t.Fatalf("symlink brewColimaLink: %v", err)
	}
	resolvedKeg, err := macHost.VerifyRuntimeBinary(ctx, workloads.RuntimeColima, brewColimaLink)
	if err != nil || resolvedKeg != kegColima {
		t.Fatalf("macOS VerifyRuntimeBinary(Cellar symlink) = (%q, %v), want %q", resolvedKeg, err, kegColima)
	}
	ready, err = macHost.RuntimeReady(ctx, workloads.RuntimeColima, resolvedKeg)
	if err != nil || !ready {
		t.Fatalf("macOS RuntimeReady(Cellar symlink with limactl in bin/) = (%v, %v), want (true, nil)", ready, err)
	}
	ready, err = macHost.RuntimeReady(ctx, workloads.RuntimeColima, unreadyBin)
	if err != nil || ready {
		t.Fatalf("macOS RuntimeReady(exit 1 stub) = (%v, %v), want (false, nil)", ready, err)
	}
	// Context cancellation MUST propagate from OSHost.RuntimeReady.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := macHost.RuntimeReady(cancelCtx, workloads.RuntimeColima, resolved); !errors.Is(err, context.Canceled) {
		t.Fatalf("RuntimeReady(cancelled) = %v, want context.Canceled", err)
	}
	// Group/world-writable binary MUST be refused even on macOS ScopeUser.
	writableBin := filepath.Join(userBinDir, "bad-colima")
	if err := os.WriteFile(writableBin, []byte("#!/bin/sh\n"), 0o777); err != nil { //nolint:gosec // intentionally writable test binary
		t.Fatalf("write writableBin: %v", err)
	}
	_ = os.Chmod(writableBin, 0o777) //nolint:gosec // intentionally writable test binary
	if _, err := macHost.VerifyRuntimeBinary(ctx, workloads.RuntimeColima, writableBin); !errors.Is(err, workloads.ErrUntrustedBinary) {
		t.Fatalf("macOS VerifyRuntimeBinary(0777) = %v, want ErrUntrustedBinary", err)
	}
	// Group-writable parent directory MUST be refused even when the binary itself is 0755.
	gwDir := filepath.Join(realTmp, "gw-bin")
	if err := os.MkdirAll(gwDir, 0o755); err != nil { //nolint:gosec // test dir
		t.Fatalf("mkdir gwDir: %v", err)
	}
	if err := os.Chmod(gwDir, 0o775); err != nil { //nolint:gosec // intentionally group-writable parent dir
		t.Fatalf("chmod gwDir: %v", err)
	}
	gwBin := filepath.Join(gwDir, "colima")
	if err := os.WriteFile(gwBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // test binary
		t.Fatalf("write gwBin: %v", err)
	}
	if _, err := macHost.VerifyRuntimeBinary(ctx, workloads.RuntimeColima, gwBin); !errors.Is(err, workloads.ErrUntrustedBinary) {
		t.Fatalf("macOS VerifyRuntimeBinary(group-writable parent dir) = %v, want ErrUntrustedBinary", err)
	}

	// Linux Plan MUST refuse docker group membership, missing subids, and subid read errors!
	cfgPath := filepath.Join(realTmp, "workloads.toml")
	osLinuxHost, _ := workloads.NewOSHost(workloads.WithOS("linux"), workloads.WithConfigPath(cfgPath))
	dockerHost := &fakeHost{OSHost: osLinuxHost, groups: []string{"agent-01", "docker"}, hasSubIDs: true}
	if _, err := workloads.New(dockerHost).Plan(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{workloads.ConfigKeyAgentAccount: "agent-01"},
	}); !errors.Is(err, workloads.ErrDockerGroupForbidden) {
		t.Fatalf("Plan(docker group) = %v, want ErrDockerGroupForbidden", err)
	}
	noSubIDHost := &fakeHost{OSHost: osLinuxHost, groups: []string{"agent-01"}, hasSubIDs: false}
	if _, err := workloads.New(noSubIDHost).Plan(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{workloads.ConfigKeyAgentAccount: "agent-01"},
	}); !errors.Is(err, workloads.ErrSubordinateIDsMissing) {
		t.Fatalf("Plan(missing subids) = %v, want ErrSubordinateIDsMissing", err)
	}
	subReadErr := errors.New("subuid permission denied")
	errSubIDHost := &fakeHost{OSHost: osLinuxHost, groups: []string{"agent-01"}, subIDErr: subReadErr}
	if _, err := workloads.New(errSubIDHost).Plan(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{workloads.ConfigKeyAgentAccount: "agent-01"},
	}); !errors.Is(err, subReadErr) {
		t.Fatalf("Plan(subid read err) = %v, want %v", err, subReadErr)
	}
}

func TestLinuxRootAndMacOSUserPlanSideEffectFreeHandoverVerifyAndInterruptedRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name      string
		goos      string
		wantScope contract.Scope
		wantDep   contract.UnitID
		runtime   string
		binPath   string
	}{
		{"linux_root_podman", "linux", contract.ScopeRoot, contract.UnitAgentctl, "podman", "/usr/bin/podman"},
		{"macos_user_colima", "darwin", contract.ScopeUser, contract.UnitAccounts, "colima", "/opt/homebrew/bin/colima"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			realTmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			journalDir := filepath.Join(realTmp, "journal")
			lockPath := filepath.Join(realTmp, "host.lock")
			var fsRoot, configPath, realConfigPath string
			if tc.wantScope == contract.ScopeRoot {
				fsRoot = filepath.Join(realTmp, "fsroot")
				configPath = "/etc/agent-workstation-kit/workloads.toml"
				realConfigPath = filepath.Join(fsRoot, configPath)
			} else {
				configPath = filepath.Join(realTmp, "cfg", "workloads.toml")
				realConfigPath = configPath
			}
			for _, d := range []string{filepath.Dir(realConfigPath), journalDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatalf("mkdir %s: %v", d, err)
				}
			}
			osHost, err := workloads.NewOSHost(workloads.WithOS(tc.goos), workloads.WithConfigPath(configPath))
			if err != nil {
				t.Fatalf("NewOSHost: %v", err)
			}
			fh := &fakeHost{
				OSHost:       osHost,
				root:         fsRoot,
				groups:       []string{"agent-01"},
				hasSubIDs:    true,
				runtimeReady: true,
			}
			u := workloads.New(fh)
			desc, err := u.Describe(ctx)
			if err != nil || desc.Scope != tc.wantScope || len(desc.DependsOn) != 1 || desc.DependsOn[0] != tc.wantDep || len(desc.OwnedStateKeys) != 0 {
				t.Fatalf("Describe = (%+v, %v), want scope=%s dep=%s empty state keys", desc, err, tc.wantScope, tc.wantDep)
			}

			sink := &recordingSink{}
			opts := engine.Options{
				JournalDir:      journalDir,
				HostLock:        lockPath,
				Root:            fsRoot,
				PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
				Scope:           tc.wantScope,
				Sink:            sink,
				Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc019-" + tc.name)),
				Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc019-" + tc.name}},
			}
			var eng *engine.Engine
			if tc.wantScope == contract.ScopeRoot {
				eng, err = enginetest.NewRootEngine(t, opts)
				if err != nil {
					t.Fatalf("enginetest.NewRootEngine: %v", err)
				}
			} else {
				eng, err = engine.New(opts)
				if err != nil {
					t.Fatalf("engine.New: %v", err)
				}
			}

			in := contract.Inputs{Config: map[contract.ConfigKey]string{
				workloads.ConfigKeyAgentAccount: "agent-01",
				workloads.ConfigKeyRuntime:      tc.runtime,
				workloads.ConfigKeyBinaryPath:   tc.binPath,
			}}
			var plan contract.Plan
			if tc.wantScope == contract.ScopeRoot {
				plan, err = eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
				if err != nil {
					t.Fatalf("engine.StageRootPlan: %v", err)
				}
			} else {
				plan, err = eng.Plan(ctx, u, in)
				if err != nil {
					t.Fatalf("engine.Plan: %v", err)
				}
			}
			// Plan MUST be side-effect-free (never calls RuntimeReady).
			if fh.readyCalls != 0 {
				t.Fatalf("Plan called RuntimeReady %d times, want 0", fh.readyCalls)
			}

			if tc.goos == "linux" {
				// Linux ScopeRoot MUST NOT call RuntimeReady as root during Plan, Apply, or Verify!
				// Apply emits EventHandover and Verify reports readiness as not-checked from root scope.
				fh.runtimeReady = false
				if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
					t.Fatalf("Linux engine.ApplyRoot: %v", err)
				}
				if fh.readyCalls != 0 {
					t.Fatalf("Linux Apply/Verify called RuntimeReady %d times, want 0", fh.readyCalls)
				}
				sawHandover := false
				for _, ev := range sink.events {
					if ev.Kind == contract.EventHandover && strings.Contains(ev.Text, tc.runtime) {
						sawHandover = true
					}
				}
				if !sawHandover {
					t.Fatalf("expected EventHandover on Linux ScopeRoot apply, got events=%+v", sink.events)
				}
				verRes, err := u.Verify(ctx, plan)
				if err != nil || verRes.Outcome != contract.OutcomeVerified {
					t.Fatalf("Linux Verify = (%+v, %v), want OutcomeVerified", verRes, err)
				}
				if fh.readyCalls != 0 {
					t.Fatalf("Linux Verify called RuntimeReady %d times, want 0", fh.readyCalls)
				}
				sawNotChecked := false
				for _, ch := range verRes.Checks {
					if ch.Name == workloads.CheckRuntime && ch.OK && strings.Contains(ch.Detail, "not checked") {
						sawNotChecked = true
					}
				}
				if !sawNotChecked {
					t.Fatalf("expected CheckRuntime to report not checked on Linux, got checks=%+v", verRes.Checks)
				}
			} else {
				// macOS ScopeUser: when runtime is not ready, Apply emits EventHandover and Verify fails CheckRuntime.
				fh.runtimeReady = false
				if err := eng.Apply(ctx, u, plan); err == nil {
					t.Fatalf("expected Verify failure when runtime is not ready")
				}
				sawHandover := false
				for _, ev := range sink.events {
					if ev.Kind == contract.EventHandover && strings.Contains(ev.Text, tc.runtime) {
						sawHandover = true
					}
				}
				if !sawHandover {
					t.Fatalf("expected EventHandover when runtime is not ready, got events=%+v", sink.events)
				}

				// When runtime is ready, Apply writes workloads.toml and passes Verify using resolved binPath!
				fh.runtimeReady = true
				if err := eng.Apply(ctx, u, plan); err != nil {
					t.Fatalf("engine.Apply: %v", err)
				}
				if fh.lastReadyPath != tc.binPath {
					t.Fatalf("RuntimeReady used %q, want resolved %q", fh.lastReadyPath, tc.binPath)
				}
			}

			// Interrupted Revert on configPath + idempotent repeat Revert.
			entries, _ := os.ReadDir(filepath.Join(journalDir, "receipts"))
			var receipt contract.Receipt
			for _, en := range entries {
				raw, _ := os.ReadFile(filepath.Join(journalDir, "receipts", en.Name())) //nolint:gosec // temp receipt
				var cand contract.Receipt
				if err := json.Unmarshal(raw, &cand); err == nil && cand.Outcome == contract.OutcomeVerified {
					receipt = cand
				}
			}
			if receipt.RunID == "" {
				t.Fatalf("did not find verified receipt")
			}
			rtx := &revertTx{root: fsRoot, declared: map[string]bool{configPath: true}, failPath: configPath}
			if err := workloads.New(fh).Revert(ctx, rtx, receipt); err == nil {
				t.Fatalf("expected injected revert interruption")
			}
			rtx.failPath = ""
			if err := workloads.New(fh).Revert(ctx, rtx, receipt); err != nil {
				t.Fatalf("resumed Revert: %v", err)
			}
			if _, err := os.Stat(realConfigPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected configPath removed on Revert, got err=%v", err)
			}
			if err := workloads.New(fh).Revert(ctx, rtx, receipt); err != nil {
				t.Fatalf("idempotent repeat Revert: %v", err)
			}
		})
	}
}

func TestLinuxRootApprovalGateRefusesUnapprovedApplyAndDriftedPreconditions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	configPath := "/etc/agent-workstation-kit/workloads.toml"
	realConfigPath := filepath.Join(fsRoot, configPath)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Dir(realConfigPath), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	origCfg := []byte("# prior workloads config\nschema_version = 1\n")
	if err := os.WriteFile(realConfigPath, origCfg, 0o600); err != nil {
		t.Fatalf("write origCfg: %v", err)
	}

	osHost, err := workloads.NewOSHost(workloads.WithOS("linux"), workloads.WithConfigPath(configPath))
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	fh := &fakeHost{
		OSHost:       osHost,
		root:         fsRoot,
		groups:       []string{"agent-01"},
		hasSubIDs:    true,
		runtimeReady: true,
	}
	u := workloads.New(fh)
	in := contract.Inputs{Config: map[contract.ConfigKey]string{
		workloads.ConfigKeyAgentAccount: "agent-01",
		workloads.ConfigKeyRuntime:      "podman",
		workloads.ConfigKeyBinaryPath:   "/usr/bin/podman",
	}}
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-approval-gate")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-approval-gate"}},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// 1. Direct Apply without root approval must fail with ErrRootApprovalRequired
	// and not mutate workloads.toml.
	if err := eng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Fatalf("eng.Apply(root workloads without approval) = %v, want ErrRootApprovalRequired", err)
	}
	if got, _ := os.ReadFile(realConfigPath); !bytes.Equal(got, origCfg) { //nolint:gosec // temp file
		t.Fatalf("config modified on unapproved Apply: %q", got)
	}

	// 2. ApplyRoot with a wrong approval phrase must fail closed with ExitPersonMustAct.
	if err := eng.ApplyRoot(ctx, u, plan, "wrong-phrase"); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("eng.ApplyRoot(wrong phrase) = %v (exit %d), want ErrRootApprovalRequired (exit %d)", err, engine.ExitCode(err), contract.ExitPersonMustAct)
	}
	if got, _ := os.ReadFile(realConfigPath); !bytes.Equal(got, origCfg) { //nolint:gosec // temp file
		t.Fatalf("config modified on declined ApplyRoot: %q", got)
	}

	// 3. Real non-root engine (os.Geteuid() != 0) refuses StageRootPlan, Apply, and ApplyRoot.
	if os.Geteuid() != 0 {
		nonRootJournal := filepath.Join(realTmp, "journal-nonroot")
		if err := os.MkdirAll(nonRootJournal, 0o700); err != nil {
			t.Fatalf("mkdir nonRootJournal: %v", err)
		}
		nonRootEng, err := engine.New(engine.Options{
			JournalDir:      nonRootJournal,
			HostLock:        filepath.Join(realTmp, "host-nonroot.lock"),
			Root:            fsRoot,
			PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
			Scope:           contract.ScopeRoot,
			Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-approval-gate")),
			Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-approval-gate"}},
		})
		if err != nil {
			t.Fatalf("engine.New(non-root): %v", err)
		}
		if _, err := nonRootEng.StageRootPlan(ctx, u, in, testRootFleetCommit); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.StageRootPlan = %v, want ErrRootApprovalRequired", err)
		}
		if err := nonRootEng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.Apply = %v, want ErrRootApprovalRequired", err)
		}
		if err := nonRootEng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.ApplyRoot = %v, want ErrRootApprovalRequired", err)
		}
	}

	// 4. Live drift between StageRootPlan and ApplyRoot is caught by
	// CheckPreconditions under both locks and refused with ErrRootInputsChanged.
	driftedCfg := []byte("# drifted after staging\nschema_version = 2\n")
	if err := os.WriteFile(realConfigPath, driftedCfg, 0o600); err != nil {
		t.Fatalf("write drifted config: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootInputsChanged) || !errors.Is(err, workloads.ErrPlanDrifted) {
		t.Fatalf("eng.ApplyRoot(drifted target) = %v, want ErrRootInputsChanged wrapping ErrPlanDrifted", err)
	}
	if err := os.WriteFile(realConfigPath, origCfg, 0o600); err != nil {
		t.Fatalf("restore orig config: %v", err)
	}

	// 5. Control: the exact same staged plan succeeds when supplied with the valid
	// approval phrase through ApplyRoot, proving step 1 failed solely because of
	// the root-approval gate.
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("eng.ApplyRoot(valid phrase) = %v, want nil", err)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify after approved ApplyRoot: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}
}
