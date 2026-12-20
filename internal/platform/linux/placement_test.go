package linux_test

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

func TestInAgentWork(t *testing.T) {
	for _, tc := range []struct {
		cgroup string
		want   bool
	}{
		{"/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/run-u7.scope", true},
		{"/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice", true},
		{"/user.slice/user-1001.slice/session-3.scope", false},
		{"/user.slice/user-1001.slice/user@1001.service/app.slice/app-term.scope", false},
		{"/user.slice/not-agent-work.slice/x.scope", false},
		{"", false},
	} {
		if got := linux.InAgentWork(tc.cgroup); got != tc.want {
			t.Errorf("InAgentWork(%q) = %v, want %v", tc.cgroup, got, tc.want)
		}
	}
}

func TestProcReaderListsProcesses(t *testing.T) {
	root := t.TempDir()
	proc := func(pid, status, cgroup string) {
		dir := filepath.Join(root, pid)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "status"), status)
		writeFile(t, filepath.Join(dir, "cgroup"), cgroup)
	}
	proc("41", "Name:\tzsh\nPPid:\t1\nUid:\t1001\t1001\t1001\t1001\n",
		"0::/user.slice/user-1001.slice/session-3.scope\n")
	proc("42", "Name:\tclaude\nPPid:\t41\nUid:\t1001\t1001\t1001\t1001\n",
		"0::/user.slice/user-1001.slice/session-3.scope\n")
	proc("50", "Name:\tbash\nPPid:\t1\nUid:\t0\t0\t0\t0\n", "12:pids:/x\n0::/system.slice/cron.service\n")
	// A process that ended between the directory read and the file read.
	if err := os.Mkdir(filepath.Join(root, "60"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "self"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := linux.ProcReader{ProcRoot: root}.Processes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []linux.CgroupProcess{
		{PID: 41, PPID: 1, UID: 1001, Command: "zsh", Cgroup: "/user.slice/user-1001.slice/session-3.scope"},
		{PID: 42, PPID: 41, UID: 1001, Command: "claude", Cgroup: "/user.slice/user-1001.slice/session-3.scope"},
		{PID: 50, PPID: 1, UID: 0, Command: "bash", Cgroup: "/system.slice/cron.service"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("processes:\ngot  %+v\nwant %+v", got, want)
	}
}

func TestStartTransientUnitArgv(t *testing.T) {
	got, err := linux.StartTransientUnitArgv("/usr/bin/busctl", "wskit-agent-placed-41.scope", []int{41, 42})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/usr/bin/busctl", "--user", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
		"org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
		"wskit-agent-placed-41.scope", "fail", "3",
		"PIDs", "au", "2", "41", "42",
		"Slice", "s", "agent-work.slice",
		"Description", "s", "Agent work moved into the agent-work ceiling",
		"0",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("argv:\ngot  %q\nwant %q", got, want)
	}
	for _, bad := range []struct {
		name string
		pids []int
	}{
		{"wskit-agent-placed-41.scope", nil},
		{"wskit-agent-placed-41.scope", []int{0}},
		{"../evil.scope", []int{41}},
		{"x.service", []int{41}},
	} {
		if _, err := linux.StartTransientUnitArgv("/usr/bin/busctl", bad.name, bad.pids); !errors.Is(err, linux.ErrPlacement) {
			t.Errorf("StartTransientUnitArgv(%q, %v) = %v, want ErrPlacement", bad.name, bad.pids, err)
		}
	}
	if name := linux.MoveScopeName(41); name != "wskit-agent-placed-41.scope" {
		t.Fatalf("MoveScopeName = %q", name)
	}
}

type recordingRunner struct {
	specs []platform.ExecSpec
	exit  int
}

func (r *recordingRunner) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	r.specs = append(r.specs, spec)
	if r.exit != 0 {
		return platform.ExecResult{ExitCode: r.exit, Stderr: "Access denied\n"}, nil
	}
	return platform.ExecResult{}, nil
}

func TestScopeMoverRunsStartTransientUnit(t *testing.T) {
	r := &recordingRunner{}
	m := linux.ScopeMover{Busctl: "/usr/bin/busctl", Runner: r, RuntimeDir: "/run/user/1001"}
	if err := m.Move(t.Context(), []int{41, 42}); err != nil {
		t.Fatal(err)
	}
	if len(r.specs) != 1 {
		t.Fatalf("runs = %d", len(r.specs))
	}
	spec := r.specs[0]
	if spec.Argv[0] != "/usr/bin/busctl" || !slices.Contains(spec.Argv, "wskit-agent-placed-41.scope") {
		t.Fatalf("argv %q", spec.Argv)
	}
	if !slices.Contains(spec.Env, "XDG_RUNTIME_DIR=/run/user/1001") ||
		!slices.Contains(spec.Env, "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus") {
		t.Fatalf("env %q", spec.Env)
	}
	r.exit = 1
	if err := m.Move(t.Context(), []int{50}); !errors.Is(err, linux.ErrPlacement) || !strings.Contains(err.Error(), "Access denied") {
		t.Fatalf("failed move: %v", err)
	}
}

func TestRenderServiceDropIn(t *testing.T) {
	want := "# Written by wskit agent-placement; revert removes it.\n[Service]\nSlice=agent-work.slice\n"
	if got := string(linux.RenderServiceDropIn()); got != want {
		t.Fatalf("drop-in:\n%s", got)
	}
}

func TestRenderDesktopOverride(t *testing.T) {
	src := "[Desktop Entry]\nName=Term\nExec=term --new-window %U\nTryExec=term\nDBusActivatable=true\n\n" +
		"[Desktop Action new]\nName=New\nExec=term --tab\n"
	got, err := linux.RenderDesktopOverride([]byte(src), "/usr/bin/systemd-run")
	if err != nil {
		t.Fatal(err)
	}
	const run = "/usr/bin/systemd-run --user --scope --quiet --slice=agent-work.slice -- "
	want := "[Desktop Entry]\n" + linux.DesktopMarker + "\nName=Term\nExec=" + run + "term --new-window %U\n" +
		"TryExec=term\nDBusActivatable=false\n\n[Desktop Action new]\nName=New\nExec=" + run + "term --tab\n"
	if string(got) != want {
		t.Fatalf("override:\ngot  %q\nwant %q", got, want)
	}
	if !linux.IsDesktopOverride(got) || linux.IsDesktopOverride([]byte(src)) {
		t.Fatal("override marker not detected")
	}
	again, err := linux.RenderDesktopOverride(got, "/usr/bin/systemd-run")
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != want {
		t.Fatal("rendering an override again changed it")
	}
	for _, bad := range []string{"Name=x\n", "[Desktop Entry]\nName=x\n", "[Desktop Entry]\nExec=\n"} {
		if _, err := linux.RenderDesktopOverride([]byte(bad), "/usr/bin/systemd-run"); !errors.Is(err, linux.ErrPlacement) {
			t.Errorf("RenderDesktopOverride(%q) = %v", bad, err)
		}
	}
}

// The wrapper is run by the real /bin/sh with fake tools, so these tests
// exercise the script itself rather than its text.
func TestShellWrapper(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	callsFile := filepath.Join(dir, "calls")
	fakeRun := filepath.Join(dir, "systemd-run")
	writeExec(t, fakeRun, "#!/bin/sh\n"+
		"count=0\n"+
		"if [ -f "+callsFile+" ]; then count=$(cat "+callsFile+"); fi\n"+
		"count=$((count + 1))\n"+
		"printf '%s\\n' \"$count\" >"+callsFile+"\n"+
		"printf 'systemd-run %s\\n' \"$*\" >>"+log+"\n"+
		"if [ \"${FAKE_SYSTEMD_FAIL:-}\" = 1 ]; then echo 'Failed to connect to bus' >&2; exit 1; fi\n"+
		"if [ -n \"${FAKE_SYSTEMD_FAIL_AFTER:-}\" ] && [ \"$count\" -gt \"$FAKE_SYSTEMD_FAIL_AFTER\" ]; then echo 'Transient scope failure' >&2; exit 1; fi\n"+
		"while [ \"$1\" != -- ]; do shift; done\n"+
		"shift\n"+
		"exec \"$@\"\n")
	cgroup := filepath.Join(dir, "cgroup")
	runtimeDir := filepath.Join(dir, "run")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(dir, "agent-work-shell")
	writeExec(t, wrapper, string(linux.RenderShellWrapper(linux.WrapperPaths{SystemdRun: fakeRun, CgroupFile: cgroup})))
	shell := filepath.Join(dir, "fake-shell")
	writeExec(t, shell, "#!/bin/sh\n"+
		"printf 'shell %s placed=%s\\n' \"$*\" \"$WSKIT_AGENT_PLACED\" >>"+log+"\n"+
		"exit \"${FAKE_SHELL_EXIT:-0}\"\n")

	run := func(extraEnv []string, args ...string) (string, string, int) {
		t.Helper()
		_ = os.Remove(log)
		_ = os.Remove(callsFile)
		cmd := exec.CommandContext(t.Context(), wrapper, args...) // #nosec G204 -- test-owned script
		cmd.Env = append([]string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=" + runtimeDir, "SHELL=" + shell}, extraEnv...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(log) //nolint:gosec // test file
		return string(data), stderr.String(), code
	}

	writeFile(t, cgroup, "0::/user.slice/user-1001.slice/session-3.scope\n")
	if _, _, code := run(nil, "--inside"); code == 0 {
		t.Fatal("--inside reported a session scope as inside")
	}
	// Without a user bus the wrapper must still start the shell.
	if out, stderr, code := run(nil, shell, "-il"); code != 0 || out != "shell -il placed=1\n" || !strings.Contains(stderr, "outside the agent-work ceiling") {
		t.Fatalf("no bus: code=%d out=%q stderr=%q", code, out, stderr)
	}
	writeFile(t, cgroup, "0::/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/run-u9.scope\n")
	if _, _, code := run(nil, "--inside"); code != 0 {
		t.Fatal("--inside missed the agent-work slice")
	}
	if out, _, code := run(nil, shell, "-i"); code != 0 || out != "shell -i placed=1\n" {
		t.Fatalf("already inside: code=%d out=%q", code, out)
	}
	writeFile(t, cgroup, "0::/user.slice/user-1001.slice/session-3.scope\n")
	// The sandbox used for local runs refuses unix sockets; CI creates one.
	l, err := net.Listen("unix", filepath.Join(runtimeDir, "bus"))
	if err != nil {
		t.Skipf("unix socket: %v", err)
	}
	defer func() { _ = l.Close() }()

	// Successful placement starts systemd-run once and runs the target shell once.
	out, stderr, code := run(nil, shell, "-il")
	if code != 0 || stderr != "" || !strings.Contains(out, "systemd-run --user --scope --quiet --slice=agent-work.slice -- ") ||
		!strings.Contains(out, "shell -il placed=1\n") {
		t.Fatalf("placement: code=%d out=%q stderr=%q", code, out, stderr)
	}
	out, stderr, code = run(nil)
	if code != 0 || stderr != "" || !strings.Contains(out, "systemd-run --user --scope --quiet --slice=agent-work.slice -- ") ||
		!strings.Contains(out, "shell -l placed=1\n") {
		t.Fatalf("default shell: code=%d out=%q stderr=%q", code, out, stderr)
	}

	// H3: if the placed shell already started and exited non-zero, it must NOT
	// be relaunched and its exit code must be preserved.
	out, stderr, code = run([]string{"FAKE_SHELL_EXIT=7"}, shell, "-il")
	if code != 7 || stderr != "" || strings.Count(out, "shell -il placed=1\n") != 1 {
		t.Fatalf("non-zero placed shell: code=%d out=%q stderr=%q", code, out, stderr)
	}

	// H3: if the bus socket exists but systemd-run fails before starting the
	// shell, the wrapper must fall back to a usable shell and clean up its marker.
	out, stderr, code = run([]string{"FAKE_SYSTEMD_FAIL=1"}, shell, "-il")
	if code != 0 || !strings.Contains(stderr, "outside the agent-work ceiling") ||
		strings.Count(out, "shell -il placed=1\n") != 1 {
		t.Fatalf("failed systemd-run fallback: code=%d out=%q stderr=%q", code, out, stderr)
	}
	// Ensure no marker directory leaked in runtimeDir.
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".wskit-place.") {
			t.Fatalf("leaked marker directory %s", e.Name())
		}
	}

	// H3/M3: when runtimeDir is read-only (primary marker cannot be created),
	// the wrapper falls back to a marker in TMPDIR without probing and still
	// recovers safely on scope failure or preserves single-call placement.
	if err := os.Chmod(runtimeDir, 0o500); err != nil { // #nosec G302 -- test directory permissions
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(runtimeDir, 0o700) }) // #nosec G302 -- restore test directory permissions

	tmpFallback := filepath.Join(dir, "tmp-writable")
	if err := os.Mkdir(tmpFallback, 0o700); err != nil {
		t.Fatal(err)
	}
	out, stderr, code = run([]string{"TMPDIR=" + tmpFallback, "FAKE_SYSTEMD_FAIL=1"}, shell, "-il")
	if code != 0 || !strings.Contains(stderr, "outside the agent-work ceiling") ||
		strings.Count(out, "shell -il placed=1\n") != 1 {
		t.Fatalf("read-only runtimeDir fallback: code=%d out=%q stderr=%q", code, out, stderr)
	}
	// Ensure no marker leaked in TMPDIR either.
	tmpEntries, err := os.ReadDir(tmpFallback)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range tmpEntries {
		if strings.HasPrefix(e.Name(), ".wskit-place.") {
			t.Fatalf("leaked TMPDIR marker %s", e.Name())
		}
	}

	// M3 two-call regression: fake systemd-run succeeds on call 1 and fails on
	// call 2. With read-only runtimeDir + writable TMPDIR, only ONE systemd-run
	// call is made (no probe), placing the shell and preserving its exit code.
	out, stderr, code = run([]string{"TMPDIR=" + tmpFallback, "FAKE_SYSTEMD_FAIL_AFTER=1", "FAKE_SHELL_EXIT=9"}, shell, "-il")
	if code != 9 || stderr != "" || strings.Count(out, "systemd-run ") != 1 ||
		strings.Count(out, "shell -il placed=1\n") != 1 {
		t.Fatalf("two-call read-only runtimeDir with writable TMPDIR: code=%d out=%q stderr=%q", code, out, stderr)
	}

	// M3 two-call regression: when BOTH runtimeDir and TMPDIR are read-only
	// (marker creation fails completely), there must be no probe followed by an
	// unprotected exec systemd-run; the wrapper falls back safely to the shell.
	tmpReadOnly := filepath.Join(dir, "tmp-ro")
	if err := os.Mkdir(tmpReadOnly, 0o500); err != nil { // #nosec G302 -- test read-only directory
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(tmpReadOnly, 0o700) }) // #nosec G302 -- restore test directory permissions
	out, stderr, code = run([]string{"TMPDIR=" + tmpReadOnly, "FAKE_SYSTEMD_FAIL_AFTER=1"}, shell, "-il")
	if code != 0 || !strings.Contains(stderr, "outside the agent-work ceiling") ||
		strings.Count(out, "systemd-run ") != 0 || strings.Count(out, "shell -il placed=1\n") != 1 {
		t.Fatalf("two-call all-markers-unwritable fallback: code=%d out=%q stderr=%q", code, out, stderr)
	}
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeExec(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o700); err != nil { // #nosec G306 -- test script
		t.Fatal(err)
	}
}
