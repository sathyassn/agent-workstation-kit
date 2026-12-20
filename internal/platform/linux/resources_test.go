package linux_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return dir
}

type fakeResourceSystemd struct {
	mu             sync.Mutex
	systemdVersion string
	delegated      string
	desktopActive  bool
	displayMgr     string
	oomdEnable     string
	oomdActive     bool
	userMgrActive  bool
	sliceProps     map[string]map[string]string
	calls          [][]string
}

func newFakeResourceSystemd() *fakeResourceSystemd {
	return &fakeResourceSystemd{
		systemdVersion: "systemd 255 (255.4-1ubuntu8)",
		delegated:      "cpu memory pids",
		desktopActive:  true,
		oomdEnable:     "disabled",
		oomdActive:     false,
		userMgrActive:  true,
		sliceProps: map[string]map[string]string{
			"agent-work.slice": {
				"MemoryHigh":         "49091476480",
				"MemoryMax":          "54546084864",
				"TasksMax":           "7680",
				"CPUQuotaPerSecUSec": "14s",
			},
			"agent.slice": {
				"CPUWeight": "50",
			},
		},
	}
}

func (f *fakeResourceSystemd) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, slices.Clone(spec.Argv))
	if len(spec.Argv) == 0 {
		return platform.ExecResult{ExitCode: 2}, nil
	}
	cmd := filepath.Base(spec.Argv[0])
	args := spec.Argv[1:]
	if cmd != "systemctl" {
		return platform.ExecResult{ExitCode: 127, Stderr: "unknown command"}, nil
	}
	joined := strings.Join(args, " ")
	switch {
	case joined == "--version":
		return platform.ExecResult{Stdout: f.systemdVersion + "\n"}, nil
	case strings.HasPrefix(joined, "show --property=DelegateControllers --value "):
		return platform.ExecResult{Stdout: f.delegated + "\n"}, nil
	case joined == "is-active --quiet graphical.target":
		if f.desktopActive {
			return platform.ExecResult{ExitCode: 0}, nil
		}
		return platform.ExecResult{ExitCode: 3}, nil
	case strings.HasPrefix(joined, "is-active --quiet ") && strings.HasSuffix(joined, ".service"):
		unit := strings.TrimPrefix(joined, "is-active --quiet ")
		switch {
		case unit == "systemd-oomd.service":
			if f.oomdActive {
				return platform.ExecResult{ExitCode: 0}, nil
			}
			return platform.ExecResult{ExitCode: 3}, nil
		case strings.HasPrefix(unit, "user@"):
			if f.userMgrActive {
				return platform.ExecResult{ExitCode: 0}, nil
			}
			return platform.ExecResult{ExitCode: 3}, nil
		case f.displayMgr != "" && unit == f.displayMgr:
			return platform.ExecResult{ExitCode: 0}, nil
		default:
			return platform.ExecResult{ExitCode: 3}, nil
		}
	case joined == "is-active systemd-oomd.service":
		if f.oomdActive {
			return platform.ExecResult{Stdout: "active\n"}, nil
		}
		return platform.ExecResult{ExitCode: 3, Stdout: "inactive\n"}, nil
	case joined == "is-enabled systemd-oomd.service":
		code := 0
		if f.oomdEnable == "disabled" || f.oomdEnable == "masked" {
			code = 1
		}
		return platform.ExecResult{ExitCode: code, Stdout: f.oomdEnable + "\n"}, nil
	case joined == "enable --now systemd-oomd.service":
		if f.oomdEnable != "static" {
			f.oomdEnable = "enabled"
		}
		f.oomdActive = true
		return platform.ExecResult{ExitCode: 0}, nil
	case joined == "disable --now systemd-oomd.service":
		if f.oomdEnable != "static" {
			f.oomdEnable = "disabled"
		}
		f.oomdActive = false
		return platform.ExecResult{ExitCode: 0}, nil
	case joined == "enable systemd-oomd.service":
		if f.oomdEnable != "static" {
			f.oomdEnable = "enabled"
		}
		return platform.ExecResult{ExitCode: 0}, nil
	case joined == "disable systemd-oomd.service":
		if f.oomdEnable != "static" {
			f.oomdEnable = "disabled"
		}
		return platform.ExecResult{ExitCode: 0}, nil
	case joined == "start systemd-oomd.service":
		f.oomdActive = true
		return platform.ExecResult{ExitCode: 0}, nil
	case joined == "stop systemd-oomd.service":
		f.oomdActive = false
		return platform.ExecResult{ExitCode: 0}, nil
	case joined == "daemon-reload" || strings.HasSuffix(joined, " daemon-reload"):
		return platform.ExecResult{ExitCode: 0}, nil
	case slices.Contains(args, "show"):
		var unit string
		var props []string
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "--property="); ok {
				props = strings.Split(v, ",")
			} else if !strings.HasPrefix(a, "-") && a != "show" {
				unit = a
			}
		}
		unitProps, ok := f.sliceProps[unit]
		if !ok {
			return platform.ExecResult{ExitCode: 1, Stderr: "unit not found"}, nil
		}
		var b strings.Builder
		for _, k := range props {
			b.WriteString(k + "=" + unitProps[k] + "\n")
		}
		return platform.ExecResult{Stdout: b.String()}, nil
	default:
		return platform.ExecResult{ExitCode: 1, Stderr: "unhandled systemctl args: " + joined}, nil
	}
}

func seedLinuxRoot(t *testing.T, ramGiB uint64, cores int, withOOMD bool) string {
	t.Helper()
	root := realTempDir(t)
	for _, dir := range []string{
		"proc",
		"run/systemd/system",
		"sys/fs/cgroup",
		"etc/systemd/user",
		"etc/systemd/system",
		"home/agent-01",
		"run/user/1001",
		"var/lib/systemd/linger",
	} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	meminfo := fmt.Sprintf("MemTotal:       %d kB\nMemFree:        1024 kB\n", ramGiB*1024*1024)
	if err := os.WriteFile(filepath.Join(root, "proc/meminfo"), []byte(meminfo), 0o600); err != nil {
		t.Fatal(err)
	}
	var cpu strings.Builder
	for i := range cores {
		cpu.WriteString("processor\t: " + strconv.Itoa(i) + "\n\n")
	}
	if err := os.WriteFile(filepath.Join(root, "proc/cpuinfo"), []byte(cpu.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sys/fs/cgroup/cgroup.controllers"), []byte("cpuset cpu io memory pids\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if withOOMD {
		if err := os.MkdirAll(filepath.Join(root, "usr/lib/systemd/system/user@.service.d"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "usr/lib/systemd/system/-.slice.d"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "usr/lib/systemd/systemd-oomd"), []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // test executable stub under t.TempDir()
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "usr/lib/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf"),
			[]byte("[Service]\nManagedOOMMemoryPressure=kill\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "usr/lib/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf"),
			[]byte("[Slice]\nManagedOOMSwap=kill\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestResourceAdapterHostFacts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := seedLinuxRoot(t, 60, 16, true)
	fake := newFakeResourceSystemd()

	adapter := &linux.ResourceAdapter{
		Root:   root,
		Runner: fake,
		AccountLookup: func(name string) (linux.AccountInfo, error) {
			if name != "agent-01" {
				return linux.AccountInfo{}, errors.New("unknown user")
			}
			return linux.AccountInfo{Name: "agent-01", UID: 1001, HomeDir: "/home/agent-01"}, nil
		},
	}

	facts, err := adapter.HostFacts(ctx, "agent-01")
	if err != nil {
		t.Fatalf("HostFacts: %v", err)
	}
	if facts.TotalRAMKiB != 60*1024*1024 {
		t.Errorf("TotalRAMKiB = %d, want %d", facts.TotalRAMKiB, 60*1024*1024)
	}
	if facts.CPUCores != 16 {
		t.Errorf("CPUCores = %d, want 16", facts.CPUCores)
	}
	if !facts.Desktop {
		t.Errorf("Desktop = false, want true")
	}
	if facts.SystemdVersion != 255 {
		t.Errorf("SystemdVersion = %d, want 255", facts.SystemdVersion)
	}
	if !facts.OOMDAvailable {
		t.Errorf("OOMDAvailable = false, want true")
	}
	if len(facts.OOMDVendorDropIns) != 2 {
		t.Fatalf("OOMDVendorDropIns = %+v, want 2 entries", facts.OOMDVendorDropIns)
	}
	if facts.OOMDVendorDropIns[0].OverridePath != "/etc/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf" ||
		facts.OOMDVendorDropIns[0].Section != "Slice" {
		t.Errorf("drop-in[0] = %+v", facts.OOMDVendorDropIns[0])
	}
	if facts.OOMDVendorDropIns[1].OverridePath != "/etc/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf" ||
		facts.OOMDVendorDropIns[1].Section != "Service" {
		t.Errorf("drop-in[1] = %+v", facts.OOMDVendorDropIns[1])
	}
}

func TestParseSystemdTimespanUsec(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in       string
		wantUsec int64
		wantInf  bool
		wantErr  bool
	}{
		{in: "14s", wantUsec: 14_000_000},
		{in: "2min 4s", wantUsec: 124_000_000},
		{in: "1s 500ms", wantUsec: 1_500_000},
		{in: "14000000us", wantUsec: 14_000_000},
		{in: "1.5s", wantUsec: 1_500_000},
		{in: "0", wantUsec: 0},
		{in: "infinity", wantInf: true},
		{in: "", wantErr: true},
		{in: "bad", wantErr: true},
		{in: "0.5us", wantErr: true},
	}
	for _, tc := range cases {
		got, inf, err := linux.ParseSystemdTimespanUsec(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseSystemdTimespanUsec(%q) = (%d, %v, nil), want error", tc.in, got, inf)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseSystemdTimespanUsec(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.wantUsec || inf != tc.wantInf {
			t.Errorf("ParseSystemdTimespanUsec(%q) = (%d, %v), want (%d, %v)", tc.in, got, inf, tc.wantUsec, tc.wantInf)
		}
	}
}

func writeFakeProc(t *testing.T, root string, pid, uid int, comm string, cmdline []string, cgroup string) {
	t.Helper()
	dir := filepath.Join(root, "proc", fmt.Sprintf("%d", pid))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	status := fmt.Sprintf("Name:\t%s\nUid:\t%d\t%d\t%d\t%d\n", comm, uid, uid, uid, uid)
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rawCmd := strings.Join(cmdline, "\x00")
	if rawCmd != "" {
		rawCmd += "\x00"
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(rawCmd), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte("0::"+cgroup+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResourceAdapterAgentProcessesOutsideSlice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := seedLinuxRoot(t, 60, 16, true)

	clis := platform.RegisteredAgentCLIs()
	if len(clis) < 2 {
		t.Fatalf("RegisteredAgentCLIs() = %v, want at least 2 entries", clis)
	}
	cliA, cliB := clis[0], clis[1]

	// Inside agent-work.slice (child scope) -> allowed.
	writeFakeProc(t, root, 100, 1001, cliA, []string{"/usr/local/bin/" + cliA}, "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/session.scope")
	// Inside agent-work.slice (exact slice path) -> allowed.
	writeFakeProc(t, root, 103, 1001, cliA, []string{"/usr/local/bin/" + cliA}, "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice")
	// Desktop app outside slice -> allowed.
	writeFakeProc(t, root, 101, 1001, "gnome-shell", []string{"/usr/bin/gnome-shell"}, "/user.slice/user-1001.slice/user@1001.service/session.slice/org.gnome.Shell@wayland.service")
	// Other user's agent process -> ignored for UID 1001.
	writeFakeProc(t, root, 102, 1002, cliA, []string{cliA}, "/user.slice/user-1002.slice/user@1002.service/app.slice/term.scope")
	// Outside slice by comm -> flagged.
	writeFakeProc(t, root, 201, 1001, cliA, []string{cliA}, "/user.slice/user-1001.slice/user@1001.service/app.slice/term.scope")
	// Outside slice by argv[1] (Node-launched CLI) -> flagged.
	writeFakeProc(t, root, 202, 1001, "node", []string{"/usr/bin/node", "/opt/tools/bin/" + cliB}, "/user.slice/user-1001.slice/user@1001.service/session.slice/term.scope")
	// Outside slice in agent-manager pty slice -> flagged.
	writeFakeProc(t, root, 203, 1001, "zsh", []string{"-zsh"}, "/user.slice/user-1001.slice/user@1001.service/orca_ptys_main.slice/pty-1.scope")
	// Spoofed agent-work.slice nested under app.slice -> MUST be flagged (M3).
	writeFakeProc(t, root, 204, 1001, cliA, []string{cliA}, "/user.slice/user-1001.slice/user@1001.service/app.slice/agent-work.slice/x.scope")
	// Sibling prefix collision (agent-work.slice2) -> MUST be flagged (M3).
	writeFakeProc(t, root, 205, 1001, cliA, []string{cliA}, "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice2/x.scope")
	// Wrong UID slice path -> MUST be flagged (M3).
	writeFakeProc(t, root, 206, 1001, cliA, []string{cliA}, "/user.slice/user-1002.slice/user@1002.service/agent.slice/agent-work.slice/x.scope")

	adapter := &linux.ResourceAdapter{Root: root}
	outside, err := adapter.AgentProcessesOutsideSlice(ctx, 1001)
	if err != nil {
		t.Fatalf("AgentProcessesOutsideSlice: %v", err)
	}
	wantPIDs := []int{201, 202, 203, 204, 205, 206}
	if len(outside) != len(wantPIDs) {
		t.Fatalf("got %d processes outside slice (%+v), want %d (%v)", len(outside), outside, len(wantPIDs), wantPIDs)
	}
	for i, wantPID := range wantPIDs {
		if outside[i].PID != wantPID {
			t.Errorf("outside[%d].PID = %d, want %d", i, outside[i].PID, wantPID)
		}
	}
}

func TestResourceAdapterUserSliceOverrides(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := seedLinuxRoot(t, 60, 16, true)
	adapter := &linux.ResourceAdapter{Root: root}

	overrides, err := adapter.UserSliceOverrides(ctx, "/home/agent-01", 1001)
	if err != nil {
		t.Fatalf("clean UserSliceOverrides: %v", err)
	}
	if len(overrides) != 0 {
		t.Fatalf("clean host reported overrides: %v", overrides)
	}

	paths := []string{
		"home/agent-01/.config/systemd/user/agent-work.slice.d/99-lift.conf",
		"home/agent-01/.config/systemd/user/agent-.slice.d/99-prefix.conf",
		"home/agent-01/.config/systemd/user/slice.d/99-all-slices.conf",
		"home/agent-01/.config/systemd/user.control/agent.slice.d/50-CPUWeight.conf",
		"home/agent-01/.local/share/systemd/user/agent-work.slice.d/99-data.conf",
		"run/user/1001/systemd/user/agent-work.slice",
		"run/user/1001/systemd/transient/agent-work.slice",
		"run/user/1001/systemd/generator.early/agent-work.slice.d/10-gen.conf",
	}
	for _, rel := range paths {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("[Slice]\nMemoryMax=infinity\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Unrelated user slice drop-in must not trigger a false positive.
	unrelated := filepath.Join(root, "home/agent-01/.config/systemd/user/app.slice.d/10-app.conf")
	if err := os.MkdirAll(filepath.Dir(unrelated), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelated, []byte("[Slice]\nCPUWeight=100\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const agentHome = "/home/agent-01"
	overrides, err = adapter.UserSliceOverrides(ctx, agentHome, 1001)
	if err != nil {
		t.Fatalf("UserSliceOverrides: %v", err)
	}
	want := []string{
		filepath.Join(agentHome, ".config/systemd/user.control/agent.slice.d"),
		filepath.Join(agentHome, ".config/systemd/user/agent-.slice.d"),
		filepath.Join(agentHome, ".config/systemd/user/agent-work.slice.d"),
		filepath.Join(agentHome, ".config/systemd/user/slice.d"),
		filepath.Join(agentHome, ".local/share/systemd/user/agent-work.slice.d"),
		"/run/user/1001/systemd/generator.early/agent-work.slice.d",
		"/run/user/1001/systemd/transient/agent-work.slice",
		"/run/user/1001/systemd/user/agent-work.slice",
	}
	if !slices.Equal(overrides, want) {
		t.Fatalf("UserSliceOverrides = %v, want %v", overrides, want)
	}
}

func TestOOMDProviderContractAndRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := newFakeResourceSystemd()
	p := &linux.OOMDProvider{Runner: fake}

	if p.Name() != linux.ProviderSystemdOOMD {
		t.Fatalf("Name() = %q, want %q", p.Name(), linux.ProviderSystemdOOMD)
	}
	before, err := p.Read(ctx, linux.StateKeyOOMDService)
	if err != nil || before.Value != "disabled:inactive" {
		t.Fatalf("initial Read = (%+v, %v), want disabled:inactive", before, err)
	}
	snap, err := p.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := p.Write(ctx, linux.StateKeyOOMDService, contract.State{Value: linux.OOMDStateEnabledActive}); err != nil {
		t.Fatalf("Write enabled:active: %v", err)
	}
	after, err := p.Read(ctx, linux.StateKeyOOMDService)
	if err != nil || after.Value != linux.OOMDStateEnabledActive {
		t.Fatalf("Read after Write = (%+v, %v), want %q", after, err, linux.OOMDStateEnabledActive)
	}
	if err := p.Restore(ctx, snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored, err := p.Read(ctx, linux.StateKeyOOMDService)
	if err != nil || restored != before {
		t.Fatalf("Read after Restore = (%+v, %v), want %+v", restored, err, before)
	}

	if _, err := p.Read(ctx, contract.StateKey("unknown.key")); !errors.Is(err, platform.ErrStateKeyNotFound) {
		t.Fatalf("Read unknown key = %v, want ErrStateKeyNotFound", err)
	}
	if err := p.Write(ctx, linux.StateKeyOOMDService, contract.State{Value: "bogus"}); !errors.Is(err, platform.ErrInvalidStateValue) {
		t.Fatalf("Write invalid state = %v, want ErrInvalidStateValue", err)
	}
	if err := p.Restore(ctx, contract.Snapshot{Provider: contract.ProviderHostname, Data: []byte(`{}`)}); !errors.Is(err, platform.ErrSnapshotProviderMismatch) {
		t.Fatalf("Restore wrong provider = %v, want ErrSnapshotProviderMismatch", err)
	}
	if err := p.Restore(ctx, contract.Snapshot{Provider: linux.ProviderSystemdOOMD, Data: []byte(`{"version":99}`)}); !errors.Is(err, platform.ErrCorruptSnapshot) {
		t.Fatalf("Restore bad version = %v, want ErrCorruptSnapshot", err)
	}
}

func TestResourceAdapterHostFactsEdgeCases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Display manager active without graphical.target still counts as desktop.
	root := seedLinuxRoot(t, 32, 8, false)
	fake := newFakeResourceSystemd()
	fake.desktopActive = false
	fake.displayMgr = "gdm3.service"
	adapter := &linux.ResourceAdapter{
		Root:   root,
		Runner: fake,
		AccountLookup: func(name string) (linux.AccountInfo, error) {
			return linux.AccountInfo{Name: name, UID: 1001, HomeDir: "/home/" + name}, nil
		},
	}
	facts, err := adapter.HostFacts(ctx, "agent-01")
	if err != nil {
		t.Fatalf("HostFacts with gdm3: %v", err)
	}
	if !facts.Desktop || !strings.Contains(facts.DesktopReason, "gdm3.service") {
		t.Errorf("expected desktop via gdm3.service, got desktop=%v reason=%q", facts.Desktop, facts.DesktopReason)
	}
	if facts.OOMDAvailable {
		t.Errorf("expected OOMDAvailable=false when systemd-oomd binary absent")
	}

	// Missing /proc fails closed on AgentProcessesOutsideSlice.
	emptyRoot := realTempDir(t)
	emptyAdapter := &linux.ResourceAdapter{Root: emptyRoot}
	if _, err := emptyAdapter.AgentProcessesOutsideSlice(ctx, 1001); err == nil {
		t.Fatal("expected error when /proc is unreadable")
	}
}
