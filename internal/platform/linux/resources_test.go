package linux_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

type fakeSystemctlRunner struct {
	mu                 sync.Mutex
	version            string
	delegated          string
	desktopUnit        string
	oomdEnabled        bool
	oomdEnabledRuntime bool
	oomdActive         bool
	userMgrActive      bool
	sliceProps         map[string]string
	parentProps        map[string]string
	reloads            int
	userReloads        int
	failNextWrite      bool
	failEnableNowStart bool
	recordedCommands   [][]string
}

func newFakeSystemctlRunner() *fakeSystemctlRunner {
	return &fakeSystemctlRunner{
		version:       "systemd 255 (255.4-1ubuntu8)\n+PAM +AUDIT\n",
		delegated:     "cpu cpuset io memory pids\n",
		desktopUnit:   "graphical.target",
		oomdEnabled:   false,
		oomdActive:    false,
		userMgrActive: true,
		sliceProps:    map[string]string{},
		parentProps:   map[string]string{},
	}
}

func (f *fakeSystemctlRunner) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.recordedCommands = append(f.recordedCommands, append([]string(nil), spec.Argv...))
	args := spec.Argv[1:]
	if len(args) == 0 {
		return platform.ExecResult{ExitCode: 2, Stderr: "missing args"}, nil
	}
	if args[0] == "--version" {
		return platform.ExecResult{Stdout: f.version}, nil
	}
	if args[0] == "daemon-reload" {
		f.reloads++
		return platform.ExecResult{}, nil
	}
	if args[0] == "--user" {
		return f.handleUserLocked(args)
	}
	switch args[0] {
	case "show":
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "--property=DelegateControllers") {
				return platform.ExecResult{Stdout: f.delegated}, nil
			}
		}
	case "is-active":
		unit := args[len(args)-1]
		switch {
		case unit == "systemd-oomd.service":
			if f.oomdActive {
				return platform.ExecResult{Stdout: "active\n"}, nil
			}
			return platform.ExecResult{ExitCode: 3, Stdout: "inactive\n"}, nil
		case strings.HasPrefix(unit, "user@"):
			if f.userMgrActive {
				return platform.ExecResult{Stdout: "active\n"}, nil
			}
			return platform.ExecResult{ExitCode: 3, Stdout: "inactive\n"}, nil
		case unit == f.desktopUnit:
			return platform.ExecResult{Stdout: "active\n"}, nil
		default:
			return platform.ExecResult{ExitCode: 3, Stdout: "inactive\n"}, nil
		}
	case "is-enabled":
		if f.oomdEnabled {
			return platform.ExecResult{Stdout: "enabled\n"}, nil
		}
		if f.oomdEnabledRuntime {
			return platform.ExecResult{Stdout: "enabled-runtime\n"}, nil
		}
		return platform.ExecResult{ExitCode: 1, Stdout: "disabled\n"}, nil
	case "enable":
		if f.failNextWrite {
			f.failNextWrite = false
			return platform.ExecResult{ExitCode: 1, Stderr: "injected enable failure"}, nil
		}
		isRuntime := false
		isNow := false
		for _, a := range args[1:] {
			if a == "--runtime" {
				isRuntime = true
			}
			if a == "--now" {
				isNow = true
			}
		}
		if isRuntime {
			f.oomdEnabledRuntime = true
		} else {
			f.oomdEnabled = true
		}
		if isNow {
			if f.failEnableNowStart {
				f.failEnableNowStart = false
				return platform.ExecResult{ExitCode: 1, Stderr: "Job for systemd-oomd.service failed"}, nil
			}
			f.oomdActive = true
		}
		return platform.ExecResult{}, nil
	case "disable":
		if f.failNextWrite {
			f.failNextWrite = false
			return platform.ExecResult{ExitCode: 1, Stderr: "injected disable failure"}, nil
		}
		isRuntime := false
		for _, a := range args[1:] {
			if a == "--runtime" {
				isRuntime = true
			}
			if a == "--now" {
				f.oomdActive = false
			}
		}
		if isRuntime {
			f.oomdEnabledRuntime = false
		} else {
			f.oomdEnabled = false
		}
		return platform.ExecResult{}, nil
	case "start":
		f.oomdActive = true
		return platform.ExecResult{}, nil
	case "stop":
		f.oomdActive = false
		return platform.ExecResult{}, nil
	}
	return platform.ExecResult{ExitCode: 1, Stderr: "unhandled systemctl args"}, nil
}

func (f *fakeSystemctlRunner) handleUserLocked(args []string) (platform.ExecResult, error) {
	for _, a := range args {
		if a == "daemon-reload" {
			f.userReloads++
			return platform.ExecResult{}, nil
		}
	}
	if len(args) >= 4 && args[2] == "show" {
		unit := args[3]
		var b strings.Builder
		props := f.sliceProps
		if unit == linux.AgentParentSliceName {
			props = f.parentProps
		}
		for k, v := range props {
			b.WriteString(k + "=" + v + "\n")
		}
		return platform.ExecResult{Stdout: b.String()}, nil
	}
	return platform.ExecResult{ExitCode: 1, Stderr: "unhandled user systemctl"}, nil
}

func seedTestLinuxRoot(t *testing.T, cores int, withOOMD bool) string {
	t.Helper()
	const ramGiB uint64 = 60
	root := t.TempDir()
	mustMkdirAll(t, filepath.Join(root, "run", "systemd", "system"))
	mustMkdirAll(t, filepath.Join(root, "sys", "fs", "cgroup"))
	mustMkdirAll(t, filepath.Join(root, "proc"))
	mustMkdirAll(t, filepath.Join(root, "etc", "systemd", "user"))
	mustMkdirAll(t, filepath.Join(root, "etc", "systemd", "system"))
	mustMkdirAll(t, filepath.Join(root, "srv", "agents", "agent-01"))

	mustWriteFile(t, filepath.Join(root, "etc", "passwd"),
		"root:x:0:0:root:/root:/bin/bash\nagent-01:x:1001:1001:Agent:/srv/agents/agent-01:/bin/zsh\n", 0o644)
	mustWriteFile(t, filepath.Join(root, "sys", "fs", "cgroup", "cgroup.controllers"),
		"cpuset cpu io memory hugetlb pids\n", 0o644)
	mustWriteFile(t, filepath.Join(root, "proc", "meminfo"),
		"MemTotal:       "+strconvUint64(ramGiB*1024*1024)+" kB\nMemFree:        1048576 kB\n", 0o644)

	var cpuinfo strings.Builder
	for i := range cores {
		cpuinfo.WriteString("processor\t: " + strconvInt(i) + "\nmodel name\t: Test CPU\n\n")
	}
	mustWriteFile(t, filepath.Join(root, "proc", "cpuinfo"), cpuinfo.String(), 0o644)

	if withOOMD {
		mustMkdirAll(t, filepath.Join(root, "usr", "lib", "systemd", "system", "user@.service.d"))
		mustMkdirAll(t, filepath.Join(root, "usr", "lib", "systemd", "system", "-.slice.d"))
		mustWriteFile(t, filepath.Join(root, "usr", "lib", "systemd", "systemd-oomd"), "#!/bin/sh\n", 0o755)
		mustWriteFile(t, filepath.Join(root, "usr", "lib", "systemd", "system", "user@.service.d", "10-oomd-user-service-defaults.conf"),
			"[Service]\nManagedOOMMemoryPressure=kill\n", 0o644)
		mustWriteFile(t, filepath.Join(root, "usr", "lib", "systemd", "system", "-.slice.d", "10-oomd-root-slice-defaults.conf"),
			"[Slice]\nManagedOOMSwap=kill\n", 0o644)
	}
	return root
}

func mustMkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
}

func mustWriteFile(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	mustMkdirAll(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func strconvUint64(v uint64) string {
	return strings.TrimSpace(string(appendUint(nil, v)))
}

func strconvInt(v int) string {
	if v < 0 {
		return "0"
	}
	return strconvUint64(uint64(v))
}

func appendUint(dst []byte, v uint64) []byte {
	if v == 0 {
		return append(dst, '0')
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return append(dst, buf[i:]...)
}

func TestOomdServiceProviderSnapshotAndRestore(t *testing.T) {
	runner := newFakeSystemctlRunner()
	prov := linux.NewOomdServiceProvider(runner, "")
	ctx := t.Context()

	if prov.Name() != linux.ProviderOOMD {
		t.Fatalf("Name() = %q, want %q", prov.Name(), linux.ProviderOOMD)
	}
	snap, err := prov.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.Provider != linux.ProviderOOMD || len(snap.Data) == 0 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if err := prov.Write(ctx, linux.OomdServiceStateKey, contract.State{Value: linux.OomdStateEnabledActive}); err != nil {
		t.Fatalf("Write enabled,active: %v", err)
	}
	mid, err := prov.Read(ctx, linux.OomdServiceStateKey)
	if err != nil || mid.Value != linux.OomdStateEnabledActive {
		t.Fatalf("Read after write = %+v (err=%v), want %q", mid, err, linux.OomdStateEnabledActive)
	}
	if err := prov.Restore(ctx, snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	got, err := prov.Read(ctx, linux.OomdServiceStateKey)
	if err != nil {
		t.Fatalf("Read after restore: %v", err)
	}
	if got.Value != linux.OomdStateDisabledInactive {
		t.Fatalf("state after restore = %q, want %q", got.Value, linux.OomdStateDisabledInactive)
	}
}

func TestOomdServiceProviderValidationAndSnapshotErrors(t *testing.T) {
	runner := newFakeSystemctlRunner()
	prov := linux.NewOomdServiceProvider(runner, "")
	ctx := t.Context()

	if _, err := prov.Read(ctx, "unknown.key"); !errors.Is(err, platform.ErrStateKeyNotFound) {
		t.Fatalf("Read unknown key = %v, want ErrStateKeyNotFound", err)
	}
	if err := prov.Write(ctx, linux.OomdServiceStateKey, contract.State{Value: "bogus"}); !errors.Is(err, platform.ErrInvalidStateValue) {
		t.Fatalf("Write bogus = %v, want ErrInvalidStateValue", err)
	}
	if err := prov.Restore(ctx, contract.Snapshot{Provider: contract.ProviderHostname, Data: []byte(`{}`)}); !errors.Is(err, platform.ErrSnapshotProviderMismatch) {
		t.Fatalf("Restore wrong provider = %v, want ErrSnapshotProviderMismatch", err)
	}
	if err := prov.Restore(ctx, contract.Snapshot{Provider: linux.ProviderOOMD, Data: []byte(`{"version":99,"state":"enabled,active"}`)}); !errors.Is(err, platform.ErrCorruptSnapshot) {
		t.Fatalf("Restore bad version = %v, want ErrCorruptSnapshot", err)
	}

	// Verify all canonical states round-trip.
	for _, st := range []string{
		linux.OomdStateEnabledActive,
		linux.OomdStateEnabledInactive,
		linux.OomdStateEnabledRuntimeActive,
		linux.OomdStateEnabledRuntimeInactive,
		linux.OomdStateDisabledActive,
		linux.OomdStateDisabledInactive,
	} {
		if err := prov.Write(ctx, linux.OomdServiceStateKey, contract.State{Value: st}); err != nil {
			t.Fatalf("Write %q: %v", st, err)
		}
		got, err := prov.Read(ctx, linux.OomdServiceStateKey)
		if err != nil {
			t.Fatalf("Read %q: %v", st, err)
		}
		if got.Value != st {
			t.Fatalf("state = %q, want %q", got.Value, st)
		}
	}
}

func TestOomdRestoreKeepsRuntimeEnable(t *testing.T) {
	runner := newFakeSystemctlRunner()
	runner.oomdEnabledRuntime = true
	runner.oomdActive = false
	prov := linux.NewOomdServiceProvider(runner, "")
	ctx := t.Context()

	snap, err := prov.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := prov.Write(ctx, linux.OomdServiceStateKey, contract.State{Value: linux.OomdStateEnabledActive}); err != nil {
		t.Fatalf("Write enabled,active: %v", err)
	}
	if err := prov.Restore(ctx, snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	got, err := prov.Read(ctx, linux.OomdServiceStateKey)
	if err != nil {
		t.Fatalf("Read after restore: %v", err)
	}
	if got.Value != linux.OomdStateEnabledRuntimeInactive {
		t.Fatalf("state after restore = %q, want %q", got.Value, linux.OomdStateEnabledRuntimeInactive)
	}
	sawRuntime := false
	for _, cmd := range runner.recordedCommands {
		if len(cmd) >= 4 && cmd[1] == "enable" && cmd[2] == "--runtime" && cmd[3] == "systemd-oomd.service" {
			sawRuntime = true
		}
	}
	if !sawRuntime {
		t.Fatalf("restore never ran systemctl enable --runtime: %v", runner.recordedCommands)
	}
}

func TestOomdEnableNowStartFailRollsBack(t *testing.T) {
	runner := newFakeSystemctlRunner()
	runner.failEnableNowStart = true
	prov := linux.NewOomdServiceProvider(runner, "")
	ctx := t.Context()

	snap, err := prov.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	err = prov.Write(ctx, linux.OomdServiceStateKey, contract.State{Value: linux.OomdStateEnabledActive})
	if !errors.Is(err, platform.ErrProviderCommandFailed) {
		t.Fatalf("Write = %v, want ErrProviderCommandFailed", err)
	}
	got, err := prov.Read(ctx, linux.OomdServiceStateKey)
	if err != nil {
		t.Fatalf("Read after failed write: %v", err)
	}
	if got.Value != linux.OomdStateDisabledInactive {
		t.Fatalf("state after failed enable --now = %q, want %q", got.Value, linux.OomdStateDisabledInactive)
	}
	if err := prov.Restore(ctx, snap); err != nil {
		t.Fatalf("Restore after failed write: %v", err)
	}
}

func TestResourceAdapterProbeAndPrerequisites(t *testing.T) {
	root := seedTestLinuxRoot(t, 16, true)
	runner := newFakeSystemctlRunner()
	adapter, err := linux.NewResourceAdapter(root, runner, linux.DefaultResourceBinaries())
	if err != nil {
		t.Fatalf("NewResourceAdapter: %v", err)
	}

	info, err := adapter.Probe(t.Context(), "agent-01")
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.Account.UID != 1001 || info.Account.HomeDir != "/srv/agents/agent-01" {
		t.Fatalf("unexpected account info: %+v", info.Account)
	}
	if info.MemTotalKiB != 60*1024*1024 || info.CPUCores != 16 {
		t.Fatalf("unexpected host sizing: %+v", info)
	}
	if info.Role != linux.RoleDesktop {
		t.Fatalf("role = %q, want desktop", info.Role)
	}
	if !info.OOMD.Available || info.OOMD.Enabled || len(info.OOMD.VendorOverrides) != 2 {
		t.Fatalf("unexpected oomd info: %+v", info.OOMD)
	}

	// Headless detection when no graphical target or display manager is active.
	runner.desktopUnit = ""
	infoHeadless, err := adapter.Probe(t.Context(), "agent-01")
	if err != nil {
		t.Fatalf("Probe headless: %v", err)
	}
	if infoHeadless.Role != linux.RoleHeadless {
		t.Fatalf("role = %q, want headless", infoHeadless.Role)
	}

	// A systemd that cannot reload the managers of the users is refused.
	runner.version = "systemd 252 (252.39-1)\n"
	if _, err := adapter.Probe(t.Context(), "agent-01"); !errors.Is(err, linux.ErrSystemdTooOld) {
		t.Fatalf("old systemd err = %v, want ErrSystemdTooOld", err)
	}
	runner.version = "systemd 255 (255.4-1ubuntu8)\n"

	// Missing cpu delegation is refused.
	runner.delegated = "memory pids\n"
	if _, err := adapter.Probe(t.Context(), "agent-01"); !errors.Is(err, linux.ErrControllerNotDelegated) {
		t.Fatalf("missing cpu delegation err = %v, want ErrControllerNotDelegated", err)
	}
	runner.delegated = "cpu memory pids\n"

	// Missing memory controller in cgroup.controllers is refused.
	mustWriteFile(t, filepath.Join(root, "sys", "fs", "cgroup", "cgroup.controllers"), "cpu pids\n", 0o644)
	if _, err := adapter.Probe(t.Context(), "agent-01"); !errors.Is(err, linux.ErrCgroupControllerMissing) {
		t.Fatalf("missing memory controller err = %v, want ErrCgroupControllerMissing", err)
	}
}

func TestResourceAdapterRefusesSymlinkInsideRoot(t *testing.T) {
	root := seedTestLinuxRoot(t, 8, false)
	adapter, err := linux.NewResourceAdapter(root, newFakeSystemctlRunner(), linux.DefaultResourceBinaries())
	if err != nil {
		t.Fatalf("NewResourceAdapter: %v", err)
	}

	// Symlink directory component fails EnsureDir closed.
	dirLink := filepath.Join(root, "etc", "systemd", "user", "agent.slice.d")
	if err := os.Symlink("/tmp", dirLink); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if err := adapter.EnsureDir(t.Context(), linux.AgentParentSliceDir, 0o755); !errors.Is(err, linux.ErrUnsafePath) {
		t.Fatalf("EnsureDir symlink dir = %v, want ErrUnsafePath", err)
	}
}

// TestEnsureDirModesDoNotDependOnUmask creates the drop-in folder that each
// user's systemd manager reads without root. Every folder EnsureDir creates
// must have exactly the mode asked for, and a folder that was already there
// keeps its own. The umask is process-wide, so this test is not parallel: Go
// starts the package's parallel tests only after the sequential ones return.
func TestEnsureDirModesDoNotDependOnUmask(t *testing.T) {
	for _, mask := range []int{0o002, 0o022, 0o027, 0o077} {
		t.Run(strconv.FormatInt(int64(mask), 8), func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("eval symlinks: %v", err)
			}
			if err := os.Mkdir(filepath.Join(root, "etc"), 0o700); err != nil {
				t.Fatalf("mkdir etc: %v", err)
			}
			adapter, err := linux.NewResourceAdapter(root, newFakeSystemctlRunner(), linux.DefaultResourceBinaries())
			if err != nil {
				t.Fatalf("NewResourceAdapter: %v", err)
			}

			old := unix.Umask(mask)
			ensureErr := adapter.EnsureDir(t.Context(), linux.AgentParentSliceDir, 0o755)
			unix.Umask(old)
			if ensureErr != nil {
				t.Fatalf("EnsureDir under umask %#o: %v", mask, ensureErr)
			}
			assertDirMode(t, filepath.Join(root, "etc"), 0o700)
			for _, rel := range []string{"etc/systemd", "etc/systemd/user", "etc/systemd/user/agent.slice.d"} {
				assertDirMode(t, filepath.Join(root, rel), 0o755)
			}

			// A second call finds the folder and must not change its mode.
			dir := filepath.Join(root, linux.AgentParentSliceDir)
			if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a folder needs its search bit
				t.Fatalf("chmod %s: %v", dir, err)
			}
			if err := adapter.EnsureDir(t.Context(), linux.AgentParentSliceDir, 0o755); err != nil {
				t.Fatalf("EnsureDir on an existing folder: %v", err)
			}
			assertDirMode(t, dir, 0o700)
		})
	}
}

func assertDirMode(t *testing.T, dir string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("lstat %s: %v", dir, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("folder %s has mode %#o, want %#o", dir, got, want)
	}
}

func TestProcessesOutsideSlice(t *testing.T) {
	root := seedTestLinuxRoot(t, 8, false)
	seedProc := func(pid, uid, comm, cmdline, cgroup string) {
		dir := filepath.Join(root, "proc", pid)
		mustWriteFile(t, filepath.Join(dir, "status"), "Name:\t"+comm+"\nUid:\t"+uid+"\t"+uid+"\t"+uid+"\t"+uid+"\n", 0o644)
		mustWriteFile(t, filepath.Join(dir, "comm"), comm+"\n", 0o644)
		mustWriteFile(t, filepath.Join(dir, "cmdline"), cmdline, 0o644)
		mustWriteFile(t, filepath.Join(dir, "cgroup"), cgroup+"\n", 0o644)
	}

	// Compliant: claude inside agent-work.slice.
	seedProc("100", "1001", "claude", "/usr/local/bin/claude\x00", "0::/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/run-r1.scope")
	// Compliant: non-agent desktop browser outside agent-work.slice.
	seedProc("101", "1001", "firefox", "/usr/bin/firefox\x00", "0::/user.slice/user-1001.slice/user@1001.service/app.slice/firefox.scope")
	// Compliant: another user's claude outside agent-work.slice.
	seedProc("102", "1000", "claude", "/usr/local/bin/claude\x00", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/term.scope")

	// Non-compliant 1: codex in app.slice.
	seedProc("201", "1001", "codex", "/usr/local/bin/codex\x00", "0::/user.slice/user-1001.slice/user@1001.service/app.slice/term.scope")
	// Non-compliant 2: node-launched claude in session scope.
	seedProc("202", "1001", "node", "/usr/bin/node\x00/opt/bin/claude\x00--help\x00", "0::/user.slice/user-1001.slice/session-2.scope")
	// Non-compliant 3: shell in orca_ptys_*.slice.
	seedProc("203", "1001", "zsh", "/bin/zsh\x00-l\x00", "0::/user.slice/user-1001.slice/user@1001.service/orca_ptys_daemon.slice/pty-1.scope")
	// Non-compliant 4: grok-cli outside slice.
	seedProc("204", "1001", "grok-cli", "/usr/local/bin/grok-cli\x00", "0::/user.slice/user-1001.slice/user@1001.service/app.slice/grok.scope")

	adapter, err := linux.NewResourceAdapter(root, newFakeSystemctlRunner(), linux.DefaultResourceBinaries())
	if err != nil {
		t.Fatalf("NewResourceAdapter: %v", err)
	}
	outside, err := adapter.ProcessesOutsideSlice(t.Context(), 1001)
	if err != nil {
		t.Fatalf("ProcessesOutsideSlice: %v", err)
	}
	if len(outside) != 4 {
		t.Fatalf("got %d outside processes (%+v), want 4", len(outside), outside)
	}
	wantPIDs := []int{201, 202, 203, 204}
	for i, want := range wantPIDs {
		if outside[i].PID != want {
			t.Errorf("outside[%d].PID = %d, want %d", i, outside[i].PID, want)
		}
	}
}

func TestUserSliceOverrides(t *testing.T) {
	root := seedTestLinuxRoot(t, 8, false)
	adapter, err := linux.NewResourceAdapter(root, newFakeSystemctlRunner(), linux.DefaultResourceBinaries())
	if err != nil {
		t.Fatalf("NewResourceAdapter: %v", err)
	}

	// Clean home has zero overrides.
	clean, err := adapter.UserSliceOverrides(t.Context(), "/srv/agents/agent-01", 1001)
	if err != nil {
		t.Fatalf("UserSliceOverrides clean: %v", err)
	}
	if len(clean) != 0 {
		t.Fatalf("expected 0 overrides on clean home, got %+v", clean)
	}

	// Add persistent user override, set-property user.control drop-in, parent slice override, and runtime override.
	mustWriteFile(t, filepath.Join(root, "srv", "agents", "agent-01", ".config", "systemd", "user", "agent-work.slice"), "[Slice]\nMemoryMax=infinity\n", 0o644)
	mustWriteFile(t, filepath.Join(root, "srv", "agents", "agent-01", ".config", "systemd", "user.control", "agent-work.slice.d", "50-MemoryMax.conf"), "[Slice]\nMemoryMax=infinity\n", 0o644)
	mustWriteFile(t, filepath.Join(root, "srv", "agents", "agent-01", ".config", "systemd", "user", "agent.slice.d", "99-weight.conf"), "[Slice]\nCPUWeight=1000\n", 0o644)
	mustWriteFile(t, filepath.Join(root, "run", "user", "1001", "systemd", "user.control", "agent-work.slice.d", "50-CPUQuota.conf"), "[Slice]\nCPUQuota=\n", 0o644)

	overrides, err := adapter.UserSliceOverrides(t.Context(), "/srv/agents/agent-01", 1001)
	if err != nil {
		t.Fatalf("UserSliceOverrides populated: %v", err)
	}
	if len(overrides) != 4 {
		t.Fatalf("got %d overrides (%+v), want 4", len(overrides), overrides)
	}
}

func TestParseSystemdTimespanUSec(t *testing.T) {
	cases := []struct {
		in      string
		want    uint64
		wantErr bool
	}{
		{in: "1s", want: 1_000_000},
		{in: "14s", want: 14_000_000},
		{in: "1min", want: 60_000_000},
		{in: "2min 4s", want: 124_000_000},
		{in: "500ms", want: 500_000},
		{in: "1s 500ms", want: 1_500_000},
		{in: "250us", want: 250},
		{in: "1.5s", want: 1_500_000},
		{in: "infinity", wantErr: true},
		{in: "", wantErr: true},
		{in: "-5s", wantErr: true},
		{in: "10bogus", wantErr: true},
	}
	for _, tc := range cases {
		got, err := linux.ParseSystemdTimespanUSec(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseSystemdTimespanUSec(%q) = %d, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseSystemdTimespanUSec(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseSystemdTimespanUSec(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestResourceAdapterProbeSwapTmpAndDiskUsage(t *testing.T) {
	root := seedTestLinuxRoot(t, 8, false)
	mustWriteFile(t, filepath.Join(root, "proc", "swaps"), strings.Join([]string{
		"Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority",
		"/swapfile                               file\t\t16777216\t0\t\t-2",
		"/dev/zram0                              partition\t4194304\t\t0\t\t100",
	}, "\n")+"\n", 0o644)
	mustWriteFile(t, filepath.Join(root, "proc", "sys", "vm", "swappiness"), "60\n", 0o644)
	mustWriteFile(t, filepath.Join(root, "usr", "lib", "systemd", "system-generators", "zram-generator"), "#!/bin/sh\n", 0o755)
	mustWriteFile(t, filepath.Join(root, "proc", "mounts"), strings.Join([]string{
		"/dev/nvme0n1p2 / ext4 rw,relatime 0 0",
		"tmpfs /tmp tmpfs rw,nosuid,nodev 0 0",
	}, "\n")+"\n", 0o644)
	mustWriteFile(t, filepath.Join(root, "usr", "lib", "systemd", "system", "tmp.mount"), "[Mount]\nWhat=tmpfs\nWhere=/tmp\n", 0o644)

	runner := newFakeSystemctlRunner()
	adapter, err := linux.NewResourceAdapter(root, runner, linux.DefaultResourceBinaries())
	if err != nil {
		t.Fatalf("NewResourceAdapter: %v", err)
	}

	info, err := adapter.Probe(t.Context(), "agent-01")
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if info.Swap.DiskSwapCount != 1 || info.Swap.DiskSwapKiB != 16777216 {
		t.Fatalf("unexpected disk swap: %+v", info.Swap)
	}
	if info.Swap.ZramSwapCount != 1 || info.Swap.ZramSwapKiB != 4194304 || info.Swap.TotalSwapKiB != 20971520 {
		t.Fatalf("unexpected zram/total swap: %+v", info.Swap)
	}
	if !info.Swap.SwappinessAvailable || info.Swap.Swappiness != 60 || !info.Swap.ZramGeneratorAvail {
		t.Fatalf("unexpected swappiness/zram availability: %+v", info.Swap)
	}
	if !info.Tmp.IsTmpfs || info.Tmp.FSType != "tmpfs" || info.Tmp.Source != linux.TmpSourceTmpMount || info.Tmp.Masked {
		t.Fatalf("unexpected tmp info: %+v", info.Tmp)
	}

	// fstab takes precedence over packaged tmp.mount.
	mustWriteFile(t, filepath.Join(root, "etc", "fstab"), "tmpfs /tmp tmpfs defaults 0 0\n", 0o644)
	infoFstab, err := adapter.Probe(t.Context(), "agent-01")
	if err != nil {
		t.Fatalf("Probe fstab: %v", err)
	}
	if infoFstab.Tmp.Source != linux.TmpSourceFstab {
		t.Fatalf("tmp source with fstab = %q, want %q", infoFstab.Tmp.Source, linux.TmpSourceFstab)
	}

	// Real unix.Statfs works inside canonicalised t.TempDir() (even when /var -> /private/var on macOS).
	usages, err := adapter.DiskUsage(t.Context(), []string{"/", "/var"})
	if err != nil {
		t.Fatalf("DiskUsage real statfs: %v", err)
	}
	if len(usages) != 2 || usages[0].TotalBytes == 0 || usages[0].AvailBytes > usages[0].TotalBytes {
		t.Fatalf("unexpected real DiskUsage: %+v", usages)
	}

	// EffectiveSliceProperties parses MemorySwapMax (numeric and infinity).
	runner.sliceProps = map[string]string{
		"MemoryHigh":                    "47185920000",
		"MemoryMax":                     "54760833024",
		"MemorySwapMax":                 "4294967296",
		"TasksMax":                      "7680",
		"CPUQuotaPerSecUSec":            "6s",
		"ManagedOOMMemoryPressure":      "kill",
		"ManagedOOMMemoryPressureLimit": "60%",
	}
	runner.parentProps = map[string]string{"CPUWeight": "50"}
	props, err := adapter.EffectiveSliceProperties(t.Context(), "agent-01", 1001)
	if err != nil {
		t.Fatalf("EffectiveSliceProperties: %v", err)
	}
	if props.MemorySwapMaxBytes != 4294967296 {
		t.Fatalf("MemorySwapMaxBytes = %d, want 4294967296", props.MemorySwapMaxBytes)
	}
}

func TestResourceAdapterProbeTmpProcMountsSymlink(t *testing.T) {
	const mountsText = "/dev/nvme0n1p2 / ext4 rw,relatime 0 0\ntmpfs /tmp tmpfs rw,nosuid,nodev 0 0\n"

	t.Run("real linux layout: proc/mounts -> self/mounts and proc/self -> pid", func(t *testing.T) {
		root := seedTestLinuxRoot(t, 8, false)
		pidStr := strconvInt(os.Getpid())
		mustWriteFile(t, filepath.Join(root, "proc", pidStr, "mounts"), mountsText, 0o644)
		if err := os.Symlink(pidStr, filepath.Join(root, "proc", "self")); err != nil {
			t.Fatalf("symlink proc/self: %v", err)
		}
		if err := os.Symlink("self/mounts", filepath.Join(root, "proc", "mounts")); err != nil {
			t.Fatalf("symlink proc/mounts: %v", err)
		}
		mustWriteFile(t, filepath.Join(root, "usr", "lib", "systemd", "system", "tmp.mount"), "[Mount]\nWhat=tmpfs\nWhere=/tmp\n", 0o644)

		adapter, err := linux.NewResourceAdapter(root, newFakeSystemctlRunner(), linux.DefaultResourceBinaries())
		if err != nil {
			t.Fatalf("NewResourceAdapter: %v", err)
		}
		info, err := adapter.Probe(t.Context(), "agent-01")
		if err != nil {
			t.Fatalf("Probe with real-linux proc/mounts symlink: %v", err)
		}
		if !info.Tmp.IsTmpfs || info.Tmp.FSType != "tmpfs" || info.Tmp.Source != linux.TmpSourceTmpMount {
			t.Fatalf("unexpected tmp info: %+v", info.Tmp)
		}
	})

	t.Run("concrete proc/self/mounts with proc/mounts symlink to self/mounts", func(t *testing.T) {
		root := seedTestLinuxRoot(t, 8, false)
		mustWriteFile(t, filepath.Join(root, "proc", "self", "mounts"), mountsText, 0o644)
		if err := os.Symlink("self/mounts", filepath.Join(root, "proc", "mounts")); err != nil {
			t.Fatalf("symlink proc/mounts: %v", err)
		}
		mustWriteFile(t, filepath.Join(root, "usr", "lib", "systemd", "system", "tmp.mount"), "[Mount]\nWhat=tmpfs\nWhere=/tmp\n", 0o644)

		adapter, err := linux.NewResourceAdapter(root, newFakeSystemctlRunner(), linux.DefaultResourceBinaries())
		if err != nil {
			t.Fatalf("NewResourceAdapter: %v", err)
		}
		info, err := adapter.Probe(t.Context(), "agent-01")
		if err != nil {
			t.Fatalf("Probe with proc/self/mounts and proc/mounts symlink: %v", err)
		}
		if !info.Tmp.IsTmpfs || info.Tmp.FSType != "tmpfs" || info.Tmp.Source != linux.TmpSourceTmpMount {
			t.Fatalf("unexpected tmp info: %+v", info.Tmp)
		}
	})

	t.Run("unsafe symlink at proc/mounts without proc/self/mounts is refused", func(t *testing.T) {
		root := seedTestLinuxRoot(t, 8, false)
		if err := os.Symlink("/etc/passwd", filepath.Join(root, "proc", "mounts")); err != nil {
			t.Fatalf("symlink proc/mounts: %v", err)
		}
		adapter, err := linux.NewResourceAdapter(root, newFakeSystemctlRunner(), linux.DefaultResourceBinaries())
		if err != nil {
			t.Fatalf("NewResourceAdapter: %v", err)
		}
		if _, err := adapter.Probe(t.Context(), "agent-01"); !errors.Is(err, linux.ErrUnsafePath) {
			t.Fatalf("Probe unsafe proc/mounts symlink = %v, want ErrUnsafePath", err)
		}
	})
}

func TestSysctlProviderLifecycleAndContract(t *testing.T) {
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "proc", "sys", "vm", "swappiness"), "60\n", 0o644)

	prov, err := linux.NewSysctlProvider(root)
	if err != nil {
		t.Fatalf("NewSysctlProvider: %v", err)
	}
	ctx := t.Context()
	if prov.Name() != contract.ProviderSysctl {
		t.Fatalf("Name() = %q, want %q", prov.Name(), contract.ProviderSysctl)
	}
	snap, err := prov.Snapshot(ctx)
	if err != nil || snap.Provider != contract.ProviderSysctl || len(snap.Data) == 0 {
		t.Fatalf("Snapshot = %+v (err=%v)", snap, err)
	}
	if err := prov.Write(ctx, linux.SwappinessSysctlStateKey, contract.State{Value: "10"}); err != nil {
		t.Fatalf("Write 10: %v", err)
	}
	mid, err := prov.Read(ctx, linux.SwappinessSysctlStateKey)
	if err != nil || mid.Value != "10" {
		t.Fatalf("Read after write = %+v (err=%v), want 10", mid, err)
	}
	if err := prov.Restore(ctx, snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored, err := prov.Read(ctx, linux.SwappinessSysctlStateKey)
	if err != nil || restored.Value != "60" {
		t.Fatalf("Read after restore = %+v (err=%v), want 60", restored, err)
	}

	if _, err := prov.Read(ctx, "unknown.key"); !errors.Is(err, platform.ErrStateKeyNotFound) {
		t.Fatalf("Read unknown key = %v, want ErrStateKeyNotFound", err)
	}
	if err := prov.Write(ctx, linux.SwappinessSysctlStateKey, contract.State{Value: "201"}); !errors.Is(err, platform.ErrInvalidStateValue) {
		t.Fatalf("Write 201 = %v, want ErrInvalidStateValue", err)
	}
	if err := prov.Restore(ctx, contract.Snapshot{Provider: contract.ProviderHostname, Data: []byte(`{}`)}); !errors.Is(err, platform.ErrSnapshotProviderMismatch) {
		t.Fatalf("Restore wrong provider = %v, want ErrSnapshotProviderMismatch", err)
	}
	if err := prov.Restore(ctx, contract.Snapshot{Provider: contract.ProviderSysctl, Data: []byte(`{"version":9,"key":"sysctl.vm.swappiness","value":"10"}`)}); !errors.Is(err, platform.ErrCorruptSnapshot) {
		t.Fatalf("Restore corrupt = %v, want ErrCorruptSnapshot", err)
	}

	// Refuse symlink at /proc/sys/vm/swappiness.
	swPath := filepath.Join(root, "proc", "sys", "vm", "swappiness")
	if err := os.Remove(swPath); err != nil {
		t.Fatalf("remove swappiness: %v", err)
	}
	if err := os.Symlink("/tmp/escape", swPath); err != nil {
		t.Fatalf("symlink swappiness: %v", err)
	}
	if err := prov.Write(ctx, linux.SwappinessSysctlStateKey, contract.State{Value: "10"}); !errors.Is(err, linux.ErrUnsafePath) {
		t.Fatalf("Write symlink = %v, want ErrUnsafePath", err)
	}
}

func TestUnitMaskProviderLifecycleAndContract(t *testing.T) {
	root := t.TempDir()
	mustMkdirAll(t, filepath.Join(root, "etc", "systemd", "system"))

	prov, err := linux.NewUnitMaskProvider(root)
	if err != nil {
		t.Fatalf("NewUnitMaskProvider: %v", err)
	}
	ctx := t.Context()
	if prov.Name() != contract.ProviderUnitMasks {
		t.Fatalf("Name() = %q, want %q", prov.Name(), contract.ProviderUnitMasks)
	}
	snap, err := prov.Snapshot(ctx)
	if err != nil || snap.Provider != contract.ProviderUnitMasks || len(snap.Data) == 0 {
		t.Fatalf("Snapshot = %+v (err=%v)", snap, err)
	}
	if err := prov.Write(ctx, linux.TmpMountMaskStateKey, contract.State{Value: linux.TmpMaskStateMasked}); err != nil {
		t.Fatalf("Write masked: %v", err)
	}
	mid, err := prov.Read(ctx, linux.TmpMountMaskStateKey)
	if err != nil || mid.Value != linux.TmpMaskStateMasked {
		t.Fatalf("Read after mask = %+v (err=%v), want masked", mid, err)
	}
	if err := prov.Restore(ctx, snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored, err := prov.Read(ctx, linux.TmpMountMaskStateKey)
	if err != nil || restored.Value != linux.TmpMaskStateUnmasked {
		t.Fatalf("Read after restore = %+v (err=%v), want unmasked", restored, err)
	}

	if _, err := prov.Read(ctx, "unit-masks.other"); !errors.Is(err, platform.ErrStateKeyNotFound) {
		t.Fatalf("Read unknown key = %v, want ErrStateKeyNotFound", err)
	}
	if err := prov.Write(ctx, linux.TmpMountMaskStateKey, contract.State{Value: "bogus"}); !errors.Is(err, platform.ErrInvalidStateValue) {
		t.Fatalf("Write bogus = %v, want ErrInvalidStateValue", err)
	}
	if err := prov.Restore(ctx, contract.Snapshot{Provider: contract.ProviderHostname, Data: []byte(`{}`)}); !errors.Is(err, platform.ErrSnapshotProviderMismatch) {
		t.Fatalf("Restore wrong provider = %v, want ErrSnapshotProviderMismatch", err)
	}
	if err := prov.Restore(ctx, contract.Snapshot{Provider: contract.ProviderUnitMasks, Data: []byte(`{"version":2,"unit":"tmp.mount","state":"masked"}`)}); !errors.Is(err, platform.ErrCorruptSnapshot) {
		t.Fatalf("Restore corrupt = %v, want ErrCorruptSnapshot", err)
	}

	// Mask then verify symlink target is /dev/null, then unmask and verify absence.
	if err := prov.Write(ctx, linux.TmpMountMaskStateKey, contract.State{Value: linux.TmpMaskStateMasked}); err != nil {
		t.Fatalf("Write masked: %v", err)
	}
	linkTarget, err := os.Readlink(filepath.Join(root, "etc", "systemd", "system", "tmp.mount"))
	if err != nil || linkTarget != "/dev/null" {
		t.Fatalf("mask link target = %q (err=%v), want /dev/null", linkTarget, err)
	}
	if err := prov.Write(ctx, linux.TmpMountMaskStateKey, contract.State{Value: linux.TmpMaskStateUnmasked}); err != nil {
		t.Fatalf("Write unmasked: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "etc", "systemd", "system", "tmp.mount")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected tmp.mount removed after unmask, got err=%v", err)
	}

	// Refuse regular local unit file at /etc/systemd/system/tmp.mount.
	mustWriteFile(t, filepath.Join(root, "etc", "systemd", "system", "tmp.mount"), "[Mount]\nWhat=tmpfs\n", 0o644)
	if _, err := prov.Read(ctx, linux.TmpMountMaskStateKey); !errors.Is(err, linux.ErrUnsafePath) {
		t.Fatalf("Read local unit = %v, want ErrUnsafePath", err)
	}
	if err := prov.Write(ctx, linux.TmpMountMaskStateKey, contract.State{Value: linux.TmpMaskStateMasked}); !errors.Is(err, linux.ErrUnsafePath) {
		t.Fatalf("Write over local unit = %v, want ErrUnsafePath", err)
	}
}
