package agentplacement

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// These cross-platform unit tests exercise the generated shell hooks and
// wrappers on real bash/zsh shells with fake placement tools so they run on
// any Unix host. See journey_live_darwin_test.go for the real macOS host
// journey (exercising real /usr/sbin/taskpolicy, /usr/bin/nice, /bin/ps and
// /usr/bin/renice without fakes). Real Linux cgroup-v2 / systemd-run host
// verification requires a Linux host with an active systemd user manager.

type journey struct {
	t     *testing.T
	home  string
	log   string
	state string // the fake nice level (macOS) or cgroup path (Linux)
	env   []string
	u     *Unit
}

func newJourney(t *testing.T, osName string, topology contract.Topology, hook *bool) *journey {
	t.Helper()
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("needs bash")
	}
	home, h := setupEngine(t)
	tools := t.TempDir()
	j := &journey{t: t, home: home, log: filepath.Join(tools, "placed.log"), state: filepath.Join(tools, "state")}
	opts := Options{Home: home, OS: osName, Topology: topology, ShellHook: hook}
	j.env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TERM=dumb"}
	if osName == darwinOS {
		// taskpolicy -c utility NICE -n 5 SHELL ARGS: log, then run the shell.
		writeExec(t, filepath.Join(tools, "taskpolicy"), "#!/bin/sh\nprintf 'placed %s\\n' \"$*\" >>"+j.log+"\nshift 2\nexec \"$@\"\n")
		writeExec(t, filepath.Join(tools, "nice"), "#!/bin/sh\nshift 2\nexec \"$@\"\n")
		writeExec(t, filepath.Join(tools, "ps"), "#!/bin/sh\ncat "+j.state+"\n")
		write(t, j.state, "  0  31\n")
		opts.DarwinWrapper = &darwin.WrapperPaths{
			Taskpolicy: filepath.Join(tools, "taskpolicy"), Nice: filepath.Join(tools, "nice"), PS: filepath.Join(tools, "ps"),
		}
	} else {
		runtimeDir := filepath.Join(tools, "run")
		must(t, os.Mkdir(runtimeDir, 0o700))
		l, err := net.Listen("unix", filepath.Join(runtimeDir, "bus"))
		if err != nil {
			t.Skipf("cannot create the fake user bus here: %v", err)
		}
		t.Cleanup(func() { _ = l.Close() })
		writeExec(t, filepath.Join(tools, "systemd-run"),
			"#!/bin/sh\nprintf 'placed %s\\n' \"$*\" >>"+j.log+"\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n")
		write(t, j.state, "0::/user.slice/user-1001.slice/session-3.scope\n")
		opts.LinuxWrapper = &linux.WrapperPaths{SystemdRun: filepath.Join(tools, "systemd-run"), CgroupFile: j.state}
		j.env = append(j.env, "XDG_RUNTIME_DIR="+runtimeDir)
	}
	j.u = newUnit(t, opts)
	run(t, h, j.u, plan(t, h, j.u, topology))
	return j
}

// shell runs argv with argv0 as the process name and no terminal input, and
// returns the placement log and the shell's error output.
func (j *journey) shell(argv0, path string, args []string, extraEnv ...string) (string, string) {
	j.t.Helper()
	_ = os.Remove(j.log)
	cmd := exec.CommandContext(j.t.Context(), path, args...) // #nosec G204 -- test shells
	cmd.Args[0] = argv0
	cmd.Env = append(append([]string{}, j.env...), extraEnv...)
	cmd.Stdin = strings.NewReader("")
	// Detach from any controlling terminal so interactive shells (such as
	// zsh -i) read EOF from stdin instead of opening /dev/tty and hanging.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			j.t.Fatal(err)
		}
	}
	data, err := os.ReadFile(j.log) //nolint:gosec // test file
	if errors.Is(err, os.ErrNotExist) {
		return "", stderr.String()
	}
	must(j.t, err)
	return string(data), stderr.String()
}

func (j *journey) wantPlaced(name, log, shell, args string) {
	j.t.Helper()
	lines := strings.Split(strings.TrimSpace(log), "\n")
	if len(lines) != 1 || lines[0] == "" {
		j.t.Fatalf("%s: placed %d times, want once: %q", name, len(lines), log)
	}
	if !strings.HasSuffix(lines[0], " "+shell+" "+args) {
		j.t.Fatalf("%s: placement %q, want the %s shell with %s", name, lines[0], shell, args)
	}
}

func (j *journey) wantOutside(name, log string) {
	j.t.Helper()
	if log != "" {
		j.t.Fatalf("%s: placed but should stay outside: %q", name, log)
	}
}

// bashPath is the bash a shell started as "bash" finds on the test PATH.
func bashPath(t *testing.T) string {
	t.Helper()
	for _, p := range []string{"/usr/bin/bash", "/bin/bash"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Skip("needs bash")
	return ""
}

func zshPath(t *testing.T) string {
	t.Helper()
	for _, p := range []string{"/usr/bin/zsh", "/bin/zsh"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Skip("needs zsh")
	return ""
}

func testDedicatedAccountJourney(t *testing.T, osName string) {
	j := newJourney(t, osName, contract.TopologySeparate, nil)

	// An SSH login or a terminal app that starts login shells.
	log, _ := j.shell("-bash", "/bin/bash", []string{"-i"}, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22")
	j.wantPlaced("bash login over SSH", log, bashPath(t), "-il")
	// A terminal app that starts interactive non-login shells.
	log, _ = j.shell("bash", "/bin/bash", []string{"-i"})
	j.wantPlaced("bash interactive non-login", log, bashPath(t), "-i")
	log, _ = j.shell("/bin/bash", "/bin/bash", []string{"-i"})
	j.wantPlaced("bash started by path", log, "/bin/bash", "-i")
	// A command over SSH is not interactive and is never re-executed.
	log, _ = j.shell("bash", "/bin/bash", []string{"-c", "true"}, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22")
	j.wantOutside("bash command over SSH", log)
	// The stated gap: a shell that skips its startup files is not reached.
	log, _ = j.shell("bash", "/bin/bash", []string{"--norc", "-i"})
	j.wantOutside("bash --norc", log)
	// .profile also runs under sh (including macOS /bin/sh, which is bash in
	// POSIX mode), which skips the bash block cleanly.
	if _, err := os.Stat("/bin/sh"); err == nil {
		for _, tc := range []struct {
			name  string
			argv0 string
			args  []string
		}{
			{"sh login", "-sh", []string{"-i"}},
			{"sh -il", "/bin/sh", []string{"-il"}},
		} {
			log, stderr := j.shell(tc.argv0, "/bin/sh", tc.args)
			j.wantOutside(tc.name, log)
			if strings.Contains(stderr, "rror") {
				t.Fatalf("%s could not parse .profile: %s", tc.name, stderr)
			}
		}
	}
	log, _ = j.shell("bash", "/bin/bash", []string{"--posix", "-il"})
	j.wantOutside("bash --posix", log)

	zsh := zshPath(t)
	log, _ = j.shell("-zsh", zsh, []string{"-i"})
	j.wantPlaced("zsh login", log, zsh, "-il")
	log, _ = j.shell("zsh", zsh, []string{"-i"})
	j.wantPlaced("zsh interactive non-login", log, zsh, "-i")
	log, _ = j.shell("zsh", zsh, []string{"-c", "true"})
	j.wantOutside("zsh command", log)

	// A shell already inside the ceiling is not re-executed.
	if osName == darwinOS {
		write(t, j.state, "  5  20\n")
	} else {
		write(t, j.state, "0::/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/run-u3.scope\n")
	}
	log, _ = j.shell("bash", "/bin/bash", []string{"-i"})
	j.wantOutside("bash already inside", log)
	log, _ = j.shell("zsh", zsh, []string{"-i"})
	j.wantOutside("zsh already inside", log)
}

func TestJourneyDedicatedAccountMac(t *testing.T)   { testDedicatedAccountJourney(t, darwinOS) }
func TestJourneyDedicatedAccountLinux(t *testing.T) { testDedicatedAccountJourney(t, linuxOS) }

func testSingleAccountJourney(t *testing.T, osName string) {
	j := newJourney(t, osName, contract.TopologySingle, nil)
	for _, name := range []string{".bashrc", ".zshrc", ".zprofile", ".profile"} {
		assertMissing(t, filepath.Join(j.home, name))
	}
	// The person's own terminal stays outside the ceiling.
	log, _ := j.shell("bash", "/bin/bash", []string{"-i"})
	j.wantOutside("person's bash", log)
	log, _ = j.shell("-bash", "/bin/bash", []string{"-i"})
	j.wantOutside("person's login bash", log)
	zsh := zshPath(t)
	log, _ = j.shell("zsh", zsh, []string{"-i"})
	j.wantOutside("person's zsh", log)
	// The agent manager's terminals, started through the wrapper, are placed.
	log, _ = j.shell(j.u.WrapperPath(), j.u.WrapperPath(), nil, "SHELL=/bin/bash")
	j.wantPlaced("agent manager terminal", log, "/bin/bash", "-l")
}

func TestJourneySingleAccountMac(t *testing.T)   { testSingleAccountJourney(t, darwinOS) }
func TestJourneySingleAccountLinux(t *testing.T) { testSingleAccountJourney(t, linuxOS) }

func writeExec(t *testing.T, path, data string) {
	t.Helper()
	must(t, os.WriteFile(path, []byte(data), 0o700)) // #nosec G306 -- test script
}
