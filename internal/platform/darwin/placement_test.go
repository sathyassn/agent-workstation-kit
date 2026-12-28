package darwin_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

func TestParsePS(t *testing.T) {
	out := "    1     0     0   0  31 /sbin/launchd\n" +
		"  501   400   501   0  31 -zsh\n" +
		"  502   501   501   5  31 /opt/tools/bin/claude\n" +
		"  503   501   501   5  20 /bin/zsh\n" +
		"  504   501   501   5   4 /opt/tools/bin/codex\n" +
		// ps writes no arguments, but a path or a name can hold blanks.
		"  505   501   501   0  31 /Library/Agent  Tools/bin/claude\n" +
		"  506     1     0   0  31 /System/Library/CoreServices/Software Update.app/Contents/MacOS/Software Update\n" +
		"  507     1     0   0  31 sshd-session: kit [priv]\n"
	got, err := darwin.ParsePS(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []darwin.NiceProcess{
		{PID: 1, PPID: 0, UID: 0, Nice: 0, Priority: 31, Command: "launchd"},
		{PID: 501, PPID: 400, UID: 501, Nice: 0, Priority: 31, Command: "zsh"},
		{PID: 502, PPID: 501, UID: 501, Nice: 5, Priority: 31, Command: "claude"},
		{PID: 503, PPID: 501, UID: 501, Nice: 5, Priority: 20, Command: "zsh"},
		{PID: 504, PPID: 501, UID: 501, Nice: 5, Priority: 4, Command: "codex"},
		{PID: 505, PPID: 501, UID: 501, Nice: 0, Priority: 31, Command: "claude"},
		{PID: 506, PPID: 1, UID: 0, Nice: 0, Priority: 31, Command: "Software Update"},
		{PID: 507, PPID: 1, UID: 0, Nice: 0, Priority: 31, Command: "sshd-session: kit [priv]"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if _, err := darwin.ParsePS("x y\n"); !errors.Is(err, darwin.ErrPlacement) {
		t.Fatalf("bad line: %v", err)
	}
	// Placed requires BOTH nice >= 5 and Mach priority <= 20 (utility or bg).
	if !darwin.Placed(5, 20) || !darwin.Placed(10, 4) || darwin.Placed(4, 20) || darwin.Placed(5, 31) || darwin.Placed(0, 4) {
		t.Fatal("Placed threshold")
	}
}

type fakeRunner struct {
	argvs [][]string
	out   string
	fail  string
}

func (f *fakeRunner) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	f.argvs = append(f.argvs, spec.Argv)
	if f.fail != "" && slices.Contains(spec.Argv, f.fail) {
		return platform.ExecResult{ExitCode: 1, Stderr: "Operation not permitted\n"}, nil
	}
	if spec.Stdout != nil {
		_, _ = spec.Stdout.Write([]byte(f.out))
	}
	return platform.ExecResult{Stdout: f.out}, nil
}

// Unit test with a fake command runner (see placement_live_darwin_test.go for
// live macOS process verification).
func TestProcessListerAndMoverUnit(t *testing.T) {
	r := &fakeRunner{out: "  502   501   501   0  31 claude\n"}
	got, err := darwin.ProcessLister{Runner: r}.Processes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].PID != 502 || got[0].Priority != 31 {
		t.Fatalf("processes %+v", got)
	}
	if !slices.Equal(r.argvs[0], []string{"/bin/ps", "-axo", "pid=,ppid=,uid=,nice=,pri=,comm="}) {
		t.Fatalf("ps argv %q", r.argvs[0])
	}
	r.argvs = nil
	m := darwin.QoSMover{Runner: r}
	if err := m.Move(t.Context(), 502); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"/usr/sbin/taskpolicy", "-b", "-p", "502"},
		{"/usr/bin/renice", "5", "-p", "502"},
	}
	if len(r.argvs) != 2 || !slices.Equal(r.argvs[0], want[0]) || !slices.Equal(r.argvs[1], want[1]) {
		t.Fatalf("move argv %q", r.argvs)
	}
	r.fail = "/usr/bin/renice"
	if err := m.Move(t.Context(), 502); !errors.Is(err, darwin.ErrPlacement) || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("failed move: %v", err)
	}
	if err := m.Move(t.Context(), 0); !errors.Is(err, darwin.ErrPlacement) {
		t.Fatalf("invalid pid: %v", err)
	}
}

func TestRenderLaunchAgent(t *testing.T) {
	got, err := darwin.RenderLaunchAgent("wskit.agent-placement.editor", "/Applications/Editor.app/Contents/MacOS/Editor")
	if err != nil {
		t.Fatal(err)
	}
	want := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
<key>Label</key><string>wskit.agent-placement.editor</string>
<key>ProgramArguments</key>
<array>
<string>/usr/sbin/taskpolicy</string>
<string>-c</string>
<string>utility</string>
<string>/usr/bin/nice</string>
<string>-n</string>
<string>5</string>
<string>/Applications/Editor.app/Contents/MacOS/Editor</string>
</array>
<key>EnvironmentVariables</key>
<dict>
<key>WSKIT_AGENT_PLACED</key><string>1</string>
</dict>
<key>LimitLoadToSessionType</key><string>Aqua</string>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><false/>
</dict>
</plist>
`
	if string(got) != want {
		t.Fatalf("plist:\n%s", got)
	}
	if _, err := darwin.RenderLaunchAgent("bad label", "/Applications/Editor.app/Contents/MacOS/Editor"); !errors.Is(err, darwin.ErrPlacement) {
		t.Fatalf("bad label: %v", err)
	}
}

func TestLauncherLabel(t *testing.T) {
	for _, tc := range []struct{ exe, want string }{
		{"/Applications/Code Editor.app/Contents/MacOS/Electron", "wskit.agent-placement.code-editor"},
		{"/Applications/Utilities/Term.app/Contents/MacOS/term", "wskit.agent-placement.term"},
	} {
		got, err := darwin.LauncherLabel(tc.exe)
		if err != nil || got != tc.want {
			t.Errorf("LauncherLabel(%q) = %q, %v; want %q", tc.exe, got, err, tc.want)
		}
	}
	for _, bad := range []string{"relative/X.app/Contents/MacOS/X", "/Applications/X.app", "/usr/bin/x", "/Applications/../X.app/Contents/MacOS/X"} {
		if _, err := darwin.LauncherLabel(bad); !errors.Is(err, darwin.ErrPlacement) {
			t.Errorf("LauncherLabel(%q) = %v, want ErrPlacement", bad, err)
		}
	}
}

// Unit test running the wrapper under /bin/sh with fake macOS tools so it
// runs on any Unix (see placement_live_darwin_test.go for real macOS tools).
func TestShellWrapperUnit(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	psOut := filepath.Join(dir, "ps-out")
	writeExec(t, filepath.Join(dir, "taskpolicy"), "#!/bin/sh\nprintf 'taskpolicy %s\\n' \"$*\" >>"+log+"\n")
	writeExec(t, filepath.Join(dir, "nice"), "#!/bin/sh\nprintf 'nice %s\\n' \"$*\" >>"+log+"\n")
	writeExec(t, filepath.Join(dir, "ps"), "#!/bin/sh\ncat "+psOut+"\n")
	wrapper := filepath.Join(dir, "agent-work-shell")
	writeExec(t, wrapper, string(darwin.RenderShellWrapper(darwin.WrapperPaths{
		Taskpolicy: filepath.Join(dir, "taskpolicy"), Nice: filepath.Join(dir, "nice"), PS: filepath.Join(dir, "ps"),
	})))
	shell := filepath.Join(dir, "fake-shell")
	writeExec(t, shell, "#!/bin/sh\nprintf 'shell %s placed=%s\\n' \"$*\" \"$WSKIT_AGENT_PLACED\" >>"+log+"\n")
	run := func(args ...string) (string, int) {
		t.Helper()
		_ = os.Remove(log)
		cmd := exec.CommandContext(t.Context(), wrapper, args...) // #nosec G204 -- test-owned script
		cmd.Env = []string{"PATH=/usr/bin:/bin", "SHELL=" + shell}
		err := cmd.Run()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(log) //nolint:gosec // test file
		return string(data), code
	}
	writeFile(t, psOut, "  0  31\n")
	if _, code := run("--inside"); code == 0 {
		t.Fatal("--inside reported nice 0, pri 31 as inside")
	}
	// Nice 5 alone without QoS clamping (pri 31) must NOT count as inside,
	// and launching through the wrapper keeps nice 5 (delta 0) while clamping QoS.
	writeFile(t, psOut, "  5  31\n")
	if _, code := run("--inside"); code == 0 {
		t.Fatal("--inside accepted unclamped nice 5, pri 31 as inside")
	}
	if out, _ := run(shell, "-il"); out != "taskpolicy -c utility "+filepath.Join(dir, "nice")+" -n 0 "+shell+" -il\n" {
		t.Fatalf("already-niced unclamped placement: %q", out)
	}
	// Negative parent nice (e.g. -10 on a CI runner or elevated launchd job)
	// computes a relative increment of 15 so the child reaches nice 5.
	writeFile(t, psOut, " -10  20\n")
	if _, code := run("--inside"); code == 0 {
		t.Fatal("--inside accepted nice -10, pri 20 as inside")
	}
	if out, _ := run(shell, "-il"); out != "taskpolicy -c utility "+filepath.Join(dir, "nice")+" -n 15 "+shell+" -il\n" {
		t.Fatalf("negative-nice placement: %q", out)
	}
	writeFile(t, psOut, "  0  31\n")
	if out, _ := run(shell, "-il"); out != "taskpolicy -c utility "+filepath.Join(dir, "nice")+" -n 5 "+shell+" -il\n" {
		t.Fatalf("placement: %q", out)
	}
	if out, _ := run(); out != "taskpolicy -c utility "+filepath.Join(dir, "nice")+" -n 5 "+shell+" -l\n" {
		t.Fatalf("default shell: %q", out)
	}
	// A terminal app that uses the wrapper as its shell passes options only.
	// They go to the login shell, never to nice as a program name.
	for _, opts := range [][]string{{"-l"}, {"-l", "-i"}, {"-lc", "echo hello"}} {
		want := "taskpolicy -c utility " + filepath.Join(dir, "nice") + " -n 5 " + shell + " " + strings.Join(opts, " ") + "\n"
		if out, _ := run(opts...); out != want {
			t.Fatalf("options %q: %q, want %q", opts, out, want)
		}
	}
	// SHELL can name the wrapper itself; it then starts zsh, not itself.
	loginShell := shell
	shell = wrapper
	if out, _ := run("-l"); out != "taskpolicy -c utility "+filepath.Join(dir, "nice")+" -n 5 /bin/zsh -l\n" {
		t.Fatalf("SHELL names the wrapper: %q", out)
	}
	shell = loginShell
	// Utility QoS (pri 20) + nice 5 counts as inside.
	writeFile(t, psOut, "  5  20\n")
	if _, code := run("--inside"); code != 0 {
		t.Fatal("--inside missed nice 5, pri 20")
	}
	if out, _ := run(shell, "-i"); out != "shell -i placed=1\n" {
		t.Fatalf("already inside: %q", out)
	}
	// Darwin background (pri 4) + nice 5 also counts as inside.
	writeFile(t, psOut, "  5   4\n")
	if _, code := run("--inside"); code != 0 {
		t.Fatal("--inside missed nice 5, pri 4")
	}
	writeFile(t, psOut, "garbage\n")
	if _, code := run("--inside"); code == 0 {
		t.Fatal("--inside accepted unreadable ps output")
	}
	writeFile(t, psOut, " -  31\n")
	if _, code := run("--inside"); code == 0 {
		t.Fatal("--inside accepted bare dash as nice")
	}
	if out, _ := run(shell, "-i"); out != "taskpolicy -c utility "+filepath.Join(dir, "nice")+" -n 5 "+shell+" -i\n" {
		t.Fatalf("fallback delta on unreadable ps: %q", out)
	}
	// Without taskpolicy the shell still starts, and the wrapper does not call it placed.
	if err := os.Remove(filepath.Join(dir, "taskpolicy")); err != nil {
		t.Fatal(err)
	}
	if out, code := run(shell, "-i"); code != 0 || out != "shell -i placed=0\n" {
		t.Fatalf("no taskpolicy: code=%d out=%q", code, out)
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
