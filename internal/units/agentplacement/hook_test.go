package agentplacement

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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
	stdin string // what the person types
	noBus error  // why there is no fake user bus; nothing can be placed then
	u     *Unit
}

func (j *journey) needsPlacement() {
	j.t.Helper()
	if j.noBus != nil {
		j.t.Skipf("cannot create the fake user bus here: %v", j.noBus)
	}
}

func newJourney(t *testing.T, osName string, topology contract.Topology) *journey {
	t.Helper()
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("needs bash")
	}
	home, h := setupEngine(t)
	tools := t.TempDir()
	j := &journey{t: t, home: home, log: filepath.Join(tools, "placed.log"), state: filepath.Join(tools, "state")}
	opts := Options{Home: home, OS: osName, Topology: topology}
	j.env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "TERM=dumb"}
	if osName == darwinOS {
		// taskpolicy -c utility NICE -n 5 SHELL ARGS: log, then run the shell.
		writeExec(t, filepath.Join(tools, "taskpolicy"), "#!/bin/sh\nprintf 'placed %s\\n' \"$*\" >>"+j.log+"\nFAKE_CEILING=1; export FAKE_CEILING\nshift 2\nexec \"$@\"\n")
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
		if err == nil {
			t.Cleanup(func() { _ = l.Close() })
		}
		j.noBus = err
		writeExec(t, filepath.Join(tools, "systemd-run"),
			"#!/bin/sh\nprintf 'placed %s\\n' \"$*\" >>"+j.log+"\nFAKE_CEILING=1; export FAKE_CEILING\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n")
		write(t, j.state, "0::/user.slice/user-1001.slice/session-3.scope\n")
		opts.LinuxWrapper = &linux.WrapperPaths{SystemdRun: filepath.Join(tools, "systemd-run"), CgroupFile: j.state}
		// The wrapper takes the login shell from the account database, so the test does not
		// depend on the account that runs it.
		writeExec(t, filepath.Join(tools, "getent"), "#!/bin/sh\nprintf 'agent:x:%s:1::%s:/bin/bash\\n' \"$2\" \"$HOME\"\n")
		j.env = append(j.env, "XDG_RUNTIME_DIR="+runtimeDir)
		j.env[1] = "PATH=" + tools + ":/usr/bin:/bin"
	}
	j.u = newUnit(t, opts)
	run(t, h, j.u, plan(t, h, j.u, topology))
	return j
}

// shell runs argv with argv0 as the process name and no terminal input, and
// returns the placement log and the shell's error output.
func (j *journey) shell(argv0, path string, args []string, extraEnv ...string) (string, string) {
	j.t.Helper()
	_ = os.Remove(j.log)                                         // #nosec G703 -- test file
	ctx, stop := context.WithTimeout(j.t.Context(), time.Minute) // a broken hook can start itself for ever
	defer stop()
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- test shells
	cmd.Args[0] = argv0
	cmd.Env = append(append([]string{}, j.env...), extraEnv...)
	cmd.Stdin = strings.NewReader(j.stdin)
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
	// The block first tries the wrapper with a command that only exits.
	lines = slices.DeleteFunc(lines, func(l string) bool { return strings.Contains(l, triedWord) })
	if len(lines) != 1 || lines[0] == "" {
		j.t.Fatalf("%s: placed %d times, want once: %q", name, len(lines), log)
	}
	if !strings.HasSuffix(lines[0], " "+shell+" "+args) {
		j.t.Fatalf("%s: placement %q, want the %s shell with %s", name, lines[0], shell, args)
	}
}

func (j *journey) wantPlacedLoginSameFile(name, log, shell string) {
	j.t.Helper()
	const args = "-il"
	lines := strings.Split(strings.TrimSpace(log), "\n")
	lines = slices.DeleteFunc(lines, func(l string) bool { return strings.Contains(l, triedWord) })
	if len(lines) != 1 || lines[0] == "" {
		j.t.Fatalf("%s: placed %d times, want once: %q", name, len(lines), log)
	}
	suffix := " " + args
	if !strings.HasSuffix(lines[0], suffix) {
		j.t.Fatalf("%s: placement %q, want args %s", name, lines[0], args)
	}
	before := strings.TrimSuffix(lines[0], suffix)
	idx := strings.LastIndex(before, " ")
	if idx < 0 {
		j.t.Fatalf("%s: placement %q has no shell field", name, lines[0])
	}
	gotShell := before[idx+1:]
	if gotShell == shell {
		return
	}
	fiGot, errGot := os.Stat(gotShell) // #nosec G703 -- shell path from test placement log
	fiWant, errWant := os.Stat(shell)  // #nosec G703 -- test shell path
	if errGot != nil || errWant != nil || !os.SameFile(fiGot, fiWant) {
		j.t.Fatalf("%s: placement %q ran %q, want same binary as %q with %s", name, lines[0], gotShell, shell, args)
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
	j := newJourney(t, osName, contract.TopologySeparate)
	j.needsPlacement()

	// The block leaves bash 3 alone, so the shells start as a later bash.
	// An SSH login sets SHELL to the account's shell (sshd(8), LOGIN PROCESS)
	// and invokes it with a leading dash.
	bash := modernBash(t)
	log, _ := j.shell("-bash", bash, []string{"-i"}, "SHELL="+bash, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22")
	j.wantPlacedLoginSameFile("bash login over SSH", log, bash)
	// A terminal app that starts interactive non-login shells.
	log, _ = j.shell("bash", bash, []string{"-i"})
	j.wantPlaced("bash interactive non-login", log, bashPath(t), "-i")
	log, _ = j.shell(bash, bash, []string{"-i"})
	j.wantPlaced("bash started by path", log, bash, "-i")
	// A command over SSH is not interactive and is never re-executed.
	log, _ = j.shell("bash", bash, []string{"-c", "true"}, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22")
	j.wantOutside("bash command over SSH", log)
	// bash 3 cannot show a plain shell to its startup files, so it stays as it is.
	log, _ = j.shell("bash", "/bin/bash", []string{"-i"})
	if out, err := exec.CommandContext(t.Context(), "/bin/bash", "-c", "echo ${BASH_VERSINFO[0]}").Output(); err == nil && strings.TrimSpace(string(out)) == "3" {
		j.wantOutside("bash 3", log)
	}
	// The stated gap: a shell that skips its startup files is not reached.
	log, _ = j.shell("bash", bash, []string{"--norc", "-i"})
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
	log, _ = j.shell("bash", bash, []string{"--posix", "-il"})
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
	log, _ = j.shell("bash", bash, []string{"-i"})
	j.wantOutside("bash already inside", log)
	log, _ = j.shell("zsh", zsh, []string{"-i"})
	j.wantOutside("zsh already inside", log)
}

func TestJourneyDedicatedAccountMac(t *testing.T)   { testDedicatedAccountJourney(t, darwinOS) }
func TestJourneyDedicatedAccountLinux(t *testing.T) { testDedicatedAccountJourney(t, linuxOS) }

// prependFile puts prefix in front of path's existing contents.
func prependFile(t *testing.T, path, prefix string) {
	t.Helper()
	cur, err := os.ReadFile(path) //nolint:gosec // test file
	must(t, err)
	must(t, os.WriteFile(path, append([]byte(prefix), cur...), 0o600)) // #nosec G703 -- test file in TempDir
}

// A startup file changes PATH after -bash starts so another bash comes first on
// the new PATH (placed directly above the hook block in $HOME/.profile, after any
// global /etc/profile so no global file on the host can hide the decoy). The hook
// must restart the right bash, and the restarted bash itself must run stdin to
// completion inside the ceiling. Red on b0876e8a5965, green with the repair,
// regardless of whether the test runner itself is placed.
func testLoginPathOrder(t *testing.T, osName string) {
	bash := modernBash(t)
	bashVerRaw, err := exec.CommandContext(t.Context(), bash, "-c", "echo $BASH_VERSION").Output() // #nosec G204 -- real shell binary
	must(t, err)
	wantBashVer := strings.TrimSpace(string(bashVerRaw))

	zsh := zshPath(t)

	for _, tc := range []struct {
		name     string
		prefix   string
		extraEnv []string
	}{
		{
			// Explicit BASH= prefix isolates each -bash subcase from the test
			// runner account's own passwd shell on both macOS and Linux.
			name:     "bash_both",
			prefix:   "BASH=" + shellQuote(bash) + "\n",
			extraEnv: []string{"SHELL=" + bash, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22"},
		},
		{
			name:     "bash_only_BASH",
			prefix:   "BASH=" + shellQuote(bash) + "\n",
			extraEnv: []string{"SHELL=" + zsh, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22"},
		},
		{
			name:     "bash_only_SHELL",
			prefix:   "BASH=" + shellQuote(zsh) + "\n",
			extraEnv: []string{"SHELL=" + bash, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newJourney(t, osName, contract.TopologySeparate)
			j.needsPlacement()

			decoyDir := t.TempDir()
			decoyHit := filepath.Join(t.TempDir(), "decoy-hit")
			writeExec(t, filepath.Join(decoyDir, "bash"), "#!/bin/sh\necho decoy >"+shellQuote(decoyHit)+"\nexit 99\n")
			newPath := decoyDir + ":/usr/bin:/bin"
			if osName == linuxOS {
				if toolsDir, ok := strings.CutPrefix(j.env[1], "PATH="); ok {
					newPath = decoyDir + ":" + toolsDir
				}
			}
			// Putting the PATH change directly above the hook block in $HOME/.profile
			// runs after /etc/profile, so no global startup file on the machine can
			// reorder decoyDir out of first place.
			prependFile(t, filepath.Join(j.home, ".profile"), tc.prefix+"PATH="+shellQuote(newPath)+"; export PATH\n")

			ranOut := filepath.Join(t.TempDir(), "ran.out")
			own := *j
			own.t = t
			own.stdin = "printf 'ran|%s|%s|%s\\n' \"${FAKE_CEILING:-0}\" \"${" + guardVar + ":-0}\" \"${BASH_VERSION:-}\" >" + shellQuote(ranOut) + "\nexit 0\n"
			log, stderr := own.shell("-bash", bash, []string{"-i"}, tc.extraEnv...)
			assertMissing(t, decoyHit)
			own.wantPlacedLoginSameFile(tc.name, log, bash)
			got, err := os.ReadFile(ranOut) //nolint:gosec // test file
			if err != nil {
				t.Fatalf("%s: restarted shell did not run stdin (%v; stderr=%q; log=%q)", tc.name, err, stderr, log)
			}
			want := "ran|1|1|" + wantBashVer + "\n"
			if string(got) != want {
				t.Fatalf("%s: restarted shell wrote %q, want %q (stderr=%q)", tc.name, got, want, stderr)
			}
		})
	}
}

func TestLoginPathOrderMac(t *testing.T)   { testLoginPathOrder(t, darwinOS) }
func TestLoginPathOrderLinux(t *testing.T) { testLoginPathOrder(t, linuxOS) }

// An account whose login shell is a wrapper named bash that starts the real
// bash as -bash and rejects -il must still reach the exact shell that
// b0876e8a5965 would have started: the first try tries the wrapper inside the
// ceiling, fails to confirm its start, and the second try outside the ceiling
// runs the old shell carried along from the original bash (keeping its command
// hash and $BASH fallback).
func testLoginWrapperFallback(t *testing.T, osName string) {
	bash := modernBash(t)
	bashVerRaw, err := exec.CommandContext(t.Context(), bash, "-c", "echo $BASH_VERSION").Output() // #nosec G204 -- real shell binary
	must(t, err)
	wantBashVer := strings.TrimSpace(string(bashVerRaw))
	zsh := zshPath(t)

	noBashPath := func(t *testing.T, j *journey) string {
		t.Helper()
		noBashDir := t.TempDir()
		for _, tool := range []string{"sleep", "cat", "id", "grep", "awk", "sed", "tr", "cut", "head", "mkdir", "rmdir", "rm", "uname"} {
			if p, err := exec.LookPath(tool); err == nil {
				_ = os.Symlink(p, filepath.Join(noBashDir, tool))
			}
		}
		if osName == linuxOS {
			if toolsDir, ok := strings.CutPrefix(j.env[1], "PATH="); ok {
				return strings.Split(toolsDir, ":")[0] + ":" + noBashDir
			}
		}
		return noBashDir
	}

	writeWrapper := func(t *testing.T) (string, string) {
		t.Helper()
		wrapDir := t.TempDir()
		wrapBash := filepath.Join(wrapDir, "bash")
		writeExec(t, wrapBash, "#!"+bash+"\ncase \" $* \" in\n  *\" -il \"*) exit 2 ;;\nesac\nexec -a -bash "+shellQuote(bash)+" \"$@\"\n")
		return wrapDir, wrapBash
	}

	t.Run("real_bash_on_path", func(t *testing.T) {
		j := newJourney(t, osName, contract.TopologySeparate)
		j.needsPlacement()
		_, wrapBash := writeWrapper(t)

		realDir := t.TempDir()
		must(t, os.Symlink(bash, filepath.Join(realDir, "bash")))
		newPath := realDir + ":/usr/bin:/bin"
		if osName == linuxOS {
			if toolsDir, ok := strings.CutPrefix(j.env[1], "PATH="); ok {
				newPath = realDir + ":" + toolsDir
			}
		}
		prependFile(t, filepath.Join(j.home, ".profile"), "BASH="+shellQuote(wrapBash)+"\nPATH="+shellQuote(newPath)+"; export PATH\n")

		ranOut := filepath.Join(t.TempDir(), "ran.out")
		own := *j
		own.t = t
		own.stdin = "printf 'ran|%s|%s|%s\\n' \"${FAKE_CEILING:-0}\" \"${" + guardVar + ":-0}\" \"${BASH_VERSION:-}\" >" + shellQuote(ranOut) + "\nexit 0\n"
		log, stderr := own.shell("-bash", wrapBash, []string{"-i"}, "SHELL="+wrapBash, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22")
		own.wantPlacedLoginSameFile("first try uses wrapper", log, wrapBash)
		if got := strings.Count(stderr, "outside the agent-work ceiling"); got != 1 {
			t.Fatalf("outside warning count = %d, want 1 (stderr=%q)", got, stderr)
		}
		got, err := os.ReadFile(ranOut) //nolint:gosec // test file
		if err != nil {
			t.Fatalf("fallback shell did not run stdin (%v; stderr=%q; log=%q)", err, stderr, log)
		}
		want := "ran|0|0|" + wantBashVer + "\n"
		if string(got) != want {
			t.Fatalf("fallback shell wrote %q, want %q (stderr=%q)", got, want, stderr)
		}
	})

	// Red on 7344aae7b8bb, green after: a profile that pins bash in the original
	// shell's command hash table must keep that hashed binary on the second try,
	// instead of re-resolving PATH in /bin/sh and hitting another bash first on PATH.
	t.Run("hashed", func(t *testing.T) {
		j := newJourney(t, osName, contract.TopologySeparate)
		j.needsPlacement()
		_, wrapBash := writeWrapper(t)

		decoyDir := t.TempDir()
		decoyHit := filepath.Join(t.TempDir(), "decoy-hit")
		writeExec(t, filepath.Join(decoyDir, "bash"), "#!/bin/sh\necho decoy >"+shellQuote(decoyHit)+"\nexit 99\n")
		newPath := decoyDir + ":/usr/bin:/bin"
		if osName == linuxOS {
			if toolsDir, ok := strings.CutPrefix(j.env[1], "PATH="); ok {
				newPath = decoyDir + ":" + toolsDir
			}
		}
		// Set PATH first (which clears bash's hash table), then hash -p pins the
		// real bash right before the hook runs.
		prependFile(t, filepath.Join(j.home, ".profile"),
			"BASH="+shellQuote(wrapBash)+"\nPATH="+shellQuote(newPath)+"; export PATH\nhash -p "+shellQuote(bash)+" bash\n")

		ranOut := filepath.Join(t.TempDir(), "ran.out")
		own := *j
		own.t = t
		own.stdin = "printf 'ran|%s|%s|%s\\n' \"${FAKE_CEILING:-0}\" \"${" + guardVar + ":-0}\" \"${BASH_VERSION:-}\" >" + shellQuote(ranOut) + "\nexit 0\n"
		log, stderr := own.shell("-bash", wrapBash, []string{"-i"}, "SHELL="+wrapBash, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22")
		assertMissing(t, decoyHit)
		own.wantPlacedLoginSameFile("first try uses wrapper", log, wrapBash)
		if got := strings.Count(stderr, "outside the agent-work ceiling"); got != 1 {
			t.Fatalf("outside warning count = %d, want 1 (stderr=%q)", got, stderr)
		}
		got, err := os.ReadFile(ranOut) //nolint:gosec // test file
		if err != nil {
			t.Fatalf("fallback shell did not run stdin (%v; stderr=%q; log=%q)", err, stderr, log)
		}
		want := "ran|0|0|" + wantBashVer + "\n"
		if string(got) != want {
			t.Fatalf("fallback shell wrote %q, want %q (stderr=%q)", got, want, stderr)
		}
	})

	// Red on 7344aae7b8bb, green after: when no bash is on PATH, SHELL names a
	// wrapper that rejects -il, and BASH names the account's zsh, b0876e8a5965
	// fell back to $BASH (zsh); carrying OLD along keeps that exact fallback.
	t.Run("zsh_fallback", func(t *testing.T) {
		j := newJourney(t, osName, contract.TopologySeparate)
		j.needsPlacement()
		_, wrapBash := writeWrapper(t)

		prependFile(t, filepath.Join(j.home, ".profile"),
			"BASH="+shellQuote(zsh)+"\nPATH="+shellQuote(noBashPath(t, j))+"; export PATH\n")

		ranOut := filepath.Join(t.TempDir(), "ran.out")
		own := *j
		own.t = t
		own.stdin = "printf 'ran|%s|%s|%s\\n' \"${FAKE_CEILING:-0}\" \"${" + guardVar + ":-0}\" \"${ZSH_VERSION:+zsh}\" >" + shellQuote(ranOut) + "\nexit 0\n"
		log, stderr := own.shell("-bash", wrapBash, []string{"-i"}, "SHELL="+wrapBash, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22")
		own.wantPlacedLoginSameFile("first try uses wrapper", log, wrapBash)
		if got := strings.Count(stderr, "outside the agent-work ceiling"); got != 1 {
			t.Fatalf("outside warning count = %d, want 1 (stderr=%q)", got, stderr)
		}
		got, err := os.ReadFile(ranOut) //nolint:gosec // test file
		if err != nil {
			t.Fatalf("fallback zsh did not run stdin (%v; stderr=%q; log=%q)", err, stderr, log)
		}
		const want = "ran|0|0|zsh\n"
		if string(got) != want {
			t.Fatalf("fallback zsh wrote %q, want %q (stderr=%q)", got, want, stderr)
		}
	})

	// Red on 14891cd919f8, green after: when OLD is empty or not executable,
	// b0876e8a5965 did not restart and kept the original shell open; even when
	// SHELL names a wrapper that rejects -il, tryScript checks OLD so no restart
	// happens and the original shell stays open outside the ceiling.
	for _, tc := range []struct {
		name string
		old  string // value for BASH (becomes OLD when no bash is on PATH)
	}{
		{"old_empty", ""},
		{"old_not_exec", "NONEXEC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newJourney(t, osName, contract.TopologySeparate)
			j.needsPlacement()
			_, wrapBash := writeWrapper(t)

			oldVal := tc.old
			if oldVal == "NONEXEC" {
				oldVal = filepath.Join(t.TempDir(), "removed-bash")
				write(t, oldVal, "#!/bin/sh\n") // mode 0600, not executable
			}
			prependFile(t, filepath.Join(j.home, ".profile"),
				"BASH="+shellQuote(oldVal)+"\nPATH="+shellQuote(noBashPath(t, j))+"; export PATH\n")

			ranOut := filepath.Join(t.TempDir(), "ran.out")
			own := *j
			own.t = t
			own.stdin = "printf 'ran|%s|%s|%s\\n' \"${FAKE_CEILING:-0}\" \"${" + guardVar + ":-0}\" \"${BASH_VERSION:-}\" >" + shellQuote(ranOut) + "\nexit 0\n"
			log, stderr := own.shell("-bash", wrapBash, []string{"-i"}, "SHELL="+wrapBash, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22")
			own.wantOutside(tc.name, log)
			if got := strings.Count(stderr, "outside the agent-work ceiling"); got != 1 {
				t.Fatalf("outside warning count = %d, want 1 (stderr=%q)", got, stderr)
			}
			got, err := os.ReadFile(ranOut) //nolint:gosec // test file
			if err != nil {
				t.Fatalf("original shell did not stay open (%v; stderr=%q; log=%q)", err, stderr, log)
			}
			want := "ran|0|0|" + wantBashVer + "\n"
			if string(got) != want {
				t.Fatalf("original shell wrote %q, want %q (stderr=%q)", got, want, stderr)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		sameOnBin bool
	}{
		{"same_file_on_path", true},
		{"no_bash_on_path", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newJourney(t, osName, contract.TopologySeparate)
			j.needsPlacement()
			wrapDir, wrapBash := writeWrapper(t)

			basePath := "/usr/bin:/bin"
			if osName == linuxOS {
				if toolsDir, ok := strings.CutPrefix(j.env[1], "PATH="); ok {
					basePath = toolsDir
				}
			}
			newPath := noBashPath(t, j)
			if tc.sameOnBin {
				newPath = wrapDir + ":" + basePath
			}
			prependFile(t, filepath.Join(j.home, ".profile"), "BASH="+shellQuote(wrapBash)+"\nPATH="+shellQuote(newPath)+"; export PATH\n")

			ranOut := filepath.Join(t.TempDir(), "ran.out")
			own := *j
			own.t = t
			own.stdin = "echo ran >" + shellQuote(ranOut) + "\nexit 0\n"
			log, _ := own.shell("-bash", wrapBash, []string{"-i"}, "SHELL="+wrapBash, "SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22")
			own.wantPlacedLoginSameFile("first try uses wrapper", log, wrapBash)
			assertMissing(t, ranOut)
		})
	}
}

func TestLoginWrapperFallbackMac(t *testing.T)   { testLoginWrapperFallback(t, darwinOS) }
func TestLoginWrapperFallbackLinux(t *testing.T) { testLoginWrapperFallback(t, linuxOS) }

// When $BASH or $SHELL has another base name (such as a zsh account starting -bash
// by hand), is not absolute, is not executable, is a directory, or is missing, the
// hook must fall back to the b0876e8a5965 PATH lookup.
func TestInvalidBashOrShellVarsFallBackToPathLookup(t *testing.T) {
	bash := modernBash(t)
	zsh := zshPath(t)

	nonExecDir := t.TempDir()
	nonExecBash := filepath.Join(nonExecDir, "bash")
	write(t, nonExecBash, "#!/bin/sh\n")

	dirNamedDir := t.TempDir()
	dirBash := filepath.Join(dirNamedDir, "bash")
	must(t, os.Mkdir(dirBash, 0o700))

	missingBash := filepath.Join(t.TempDir(), "missing", "bash")

	fallbackDir := t.TempDir()
	fallbackBash := filepath.Join(fallbackDir, "bash")
	fallbackZsh := filepath.Join(fallbackDir, "zsh")
	must(t, os.Symlink(bash, fallbackBash))
	must(t, os.Symlink(zsh, fallbackZsh))

	otherBashDir := t.TempDir()
	otherBash := filepath.Join(otherBashDir, "bash")
	must(t, os.Symlink(bash, otherBash))

	for _, tc := range []struct {
		name        string
		startupFile string
		argv0       string
		bin         string
		args        []string
		prefix      string
		extraEnv    []string
		wantPath    string
		wantFlags   string
	}{
		// -bash when both BASH and SHELL hold under all three checks but differ: old PATH lookup.
		{"-bash when BASH and SHELL both hold and differ", ".profile", "-bash", bash, []string{"-i"}, "BASH=" + shellQuote(bash) + "\n", []string{"SHELL=" + otherBash}, fallbackBash, "-il"},
		// -bash started by hand while account has zsh (BASH=/bin/zsh, SHELL=/bin/zsh) and other bad $SHELL values.
		{"-bash with SHELL naming zsh (account has zsh)", ".profile", "-bash", bash, []string{"-i"}, "BASH=" + shellQuote(zsh) + "\n", []string{"SHELL=" + zsh}, fallbackBash, "-il"},
		{"-bash with relative SHELL", ".profile", "-bash", bash, []string{"-i"}, "BASH=" + shellQuote(zsh) + "\n", []string{"SHELL=bash"}, fallbackBash, "-il"},
		{"-bash with non-executable SHELL", ".profile", "-bash", bash, []string{"-i"}, "BASH=" + shellQuote(zsh) + "\n", []string{"SHELL=" + nonExecBash}, fallbackBash, "-il"},
		{"-bash with directory SHELL", ".profile", "-bash", bash, []string{"-i"}, "BASH=" + shellQuote(zsh) + "\n", []string{"SHELL=" + dirBash}, fallbackBash, "-il"},
		{"-bash with missing SHELL", ".profile", "-bash", bash, []string{"-i"}, "BASH=" + shellQuote(zsh) + "\n", []string{"SHELL=" + missingBash}, fallbackBash, "-il"},
		// -bash with bad $BASH values (and SHELL naming zsh): old PATH lookup.
		{"-bash with relative BASH", ".profile", "-bash", bash, []string{"-i"}, "BASH=bash\n", []string{"SHELL=" + zsh}, fallbackBash, "-il"},
		{"-bash with non-executable BASH", ".profile", "-bash", bash, []string{"-i"}, "BASH=" + shellQuote(nonExecBash) + "\n", []string{"SHELL=" + zsh}, fallbackBash, "-il"},
		{"-bash with directory BASH", ".profile", "-bash", bash, []string{"-i"}, "BASH=" + shellQuote(dirBash) + "\n", []string{"SHELL=" + zsh}, fallbackBash, "-il"},
		{"-bash with missing BASH", ".profile", "-bash", bash, []string{"-i"}, "BASH=" + shellQuote(missingBash) + "\n", []string{"SHELL=" + zsh}, fallbackBash, "-il"},
		// Unchanged against b0876e8a5965: bash without dash and zsh still use PATH lookup.
		{"bash without dash unchanged against b0876e8a5965", ".profile", "bash", bash, []string{"-il"}, "BASH=" + shellQuote(bash) + "\n", []string{"SHELL=" + bash}, fallbackBash, "-il"},
		{"-zsh unchanged against b0876e8a5965", ".zprofile", "-zsh", zsh, []string{"-i"}, "", []string{"SHELL=" + zsh}, fallbackZsh, "-il"},
		{"zsh without dash unchanged against b0876e8a5965", ".zprofile", "zsh", zsh, []string{"-il"}, "", []string{"SHELL=" + zsh}, fallbackZsh, "-il"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newJourney(t, darwinOS, contract.TopologySeparate)
			j.needsPlacement()
			prependFile(t, filepath.Join(j.home, tc.startupFile), tc.prefix+"PATH="+shellQuote(fallbackDir+":/usr/bin:/bin")+"; export PATH\n")
			log, _ := j.shell(tc.argv0, tc.bin, tc.args, tc.extraEnv...)
			j.wantPlaced(tc.name, log, tc.wantPath, tc.wantFlags)
		})
	}
}

func testSingleAccountJourney(t *testing.T, osName string) {
	j := newJourney(t, osName, contract.TopologySingle)
	j.needsPlacement()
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

// A shell that was given a command, as editors and agent programs start one to read the
// environment, is left alone: it runs the command exactly once, in the shell the caller
// started, with its options, its output, its exit status, its $0 and its arguments. It
// stays outside the ceiling, and nothing is placed.
func testACommandRunsOnce(t *testing.T, osName string) {
	j := newJourney(t, osName, contract.TopologySeparate)
	mark := filepath.Join(j.home, "mark")
	// FAKE_CEILING is 1 in a shell that the fake taskpolicy or systemd-run started.
	const counted = `echo run >>"$HOME/mark"; `
	type form struct{ argv0, path, flags string }
	forms := []form{{"bash", "/bin/bash", "-ic"}, {"bash", "/bin/bash", "-lic"}, {"zsh", zshPath(t), "-ic"}, {"zsh", zshPath(t), "-lic"}}
	for _, tc := range forms {
		for _, c := range []struct {
			name   string
			before []string // options before the form
			args   []string // the command and what follows it
			code   int
			want   string // the whole output
			runs   string
			zshenv string // a ~/.zshenv for this case
		}{
			{name: "arguments", args: []string{counted + `echo OUT; printf '%s|' "$0" "$1" "$2"; printf 'inside=%s\n' "${FAKE_CEILING:-0}"; exit 5`, "name", "a b", "c"},
				code: 5, want: "OUT\nname|a b|c|inside=0\n", runs: "run\n"},
			{name: "no arguments", args: []string{counted + `printf '%s|%s\n' "$0" "$#"; exit 5`}, code: 5, want: tc.argv0 + "|0\n", runs: "run\n"},
			{name: "-e", before: []string{"-e"}, args: []string{counted + "false; echo after"}, code: 1, runs: "run\n"},
			{name: "a newline", args: []string{counted + "echo one\necho two"}, want: "one\ntwo\n", runs: "run\n"},
			{name: "an empty command", args: []string{""}},
			{name: ".zshenv without later files", args: []string{counted + "echo OUT"}, want: "OUT\n", runs: "run\n", zshenv: "unsetopt RCS\n"},
		} {
			if c.zshenv != "" && tc.argv0 != "zsh" {
				continue
			}
			name := tc.argv0 + " " + tc.flags + ", " + c.name
			_ = os.Remove(mark)
			_ = os.Remove(j.log)
			zshenv := filepath.Join(j.home, ".zshenv")
			_ = os.Remove(zshenv)
			if c.zshenv != "" {
				write(t, zshenv, c.zshenv)
			}
			ctx, stop := context.WithTimeout(t.Context(), time.Minute)
			cmd := exec.CommandContext(ctx, tc.path, append(append(slices.Clone(c.before), tc.flags), c.args...)...) // #nosec G204 -- test shells
			cmd.Args[0] = tc.argv0
			cmd.Env = j.env
			cmd.Stdin = strings.NewReader("")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // no terminal, as in shell
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			stop()
			code := 0
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				code = exit.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(mark) //nolint:gosec // test file
			if code != c.code || stdout.String() != c.want || string(got) != c.runs {
				t.Errorf("%s: status %d, output %q, runs %q, errors %q", name, code, stdout.String(), got, stderr.String())
			}
			log, _ := os.ReadFile(j.log) //nolint:gosec // test file
			j.wantOutside(name, string(log))
		}
	}
	_ = os.Remove(filepath.Join(j.home, ".zshenv"))
}

func TestACommandRunsOnceMac(t *testing.T)   { testACommandRunsOnce(t, darwinOS) }
func TestACommandRunsOnceLinux(t *testing.T) { testACommandRunsOnce(t, linuxOS) }

// Only a plain interactive shell starts again inside. One with another option, such
// as zsh -ie, keeps it, and one that runs a script, such as bash -i script.sh arg,
// runs the script once with its arguments. Both stay outside, and nothing is placed.
func testAShellWithMoreStaysAsItIs(t *testing.T, osName string) {
	j := newJourney(t, osName, contract.TopologySeparate)
	mark := filepath.Join(j.home, "mark")
	script := filepath.Join(j.home, "script.sh")
	write(t, script, `echo run >>"$HOME/mark"; printf 'arg=%s inside=%s\n' "$1" "${FAKE_CEILING:-0}"`+"\n")
	// bash 3 is left alone anyway; a later bash shows what the block looks at.
	for _, shell := range []struct{ argv0, path string }{{"bash", modernBash(t)}, {"zsh", zshPath(t)}} {
		for _, c := range []struct {
			name  string
			args  []string
			stdin string
			want  string // in the output
		}{
			{name: "-ie", args: []string{"-ie"}, stdin: `echo run >>"$HOME/mark"; case $- in *e*) echo errexit ;; *) echo lost ;; esac` + "\n", want: "errexit\n"},
			{name: "-i script.sh arg", args: []string{"-i", script, "x y"}, want: "arg=x y inside=0\n"},
			// An option with +, such as +H for bash or +9 for zsh, takes a default away.
			{name: "-i +option", stdin: `echo run >>"$HOME/mark"; echo kept` + "\n", want: "kept\n"},
		} {
			if c.args == nil {
				c.args = map[string][]string{"bash": {"-i", "+H"}, "zsh": {"-i", "+9"}}[shell.argv0]
			}
			name := shell.argv0 + " " + c.name
			_ = os.Remove(mark)
			_ = os.Remove(j.log)
			ctx, stop := context.WithTimeout(t.Context(), time.Minute)
			cmd := exec.CommandContext(ctx, shell.path, c.args...) // #nosec G204 -- test shells
			cmd.Args[0] = shell.argv0
			cmd.Env = j.env
			cmd.Stdin = strings.NewReader(c.stdin)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // no terminal, as in shell
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			_ = cmd.Run() // the status of an interactive shell is not part of the case
			stop()
			got, _ := os.ReadFile(mark) //nolint:gosec // test file
			if !strings.Contains(stdout.String(), c.want) || string(got) != "run\n" {
				t.Errorf("%s: output %q, runs %q, errors %q", name, stdout.String(), got, stderr.String())
			}
			log, _ := os.ReadFile(j.log) //nolint:gosec // test file
			j.wantOutside(name, string(log))
		}
	}
}

func TestAShellWithMoreStaysAsItIsMac(t *testing.T)   { testAShellWithMoreStaysAsItIs(t, darwinOS) }
func TestAShellWithMoreStaysAsItIsLinux(t *testing.T) { testAShellWithMoreStaysAsItIs(t, linuxOS) }

func TestJourneySingleAccountMac(t *testing.T)   { testSingleAccountJourney(t, darwinOS) }
func TestJourneySingleAccountLinux(t *testing.T) { testSingleAccountJourney(t, linuxOS) }

// withDash gives the block and the wrapper the sh of Ubuntu, where this machine has it
// under its own name.
func (j *journey) withDash() {
	j.t.Helper()
	if _, err := os.Stat("/bin/dash"); err != nil {
		return
	}
	for _, name := range []string{".zprofile", ".zshrc", ".bashrc", ".profile", ".local/bin/" + WrapperName} {
		path := filepath.Join(j.home, name)
		data, err := os.ReadFile(path) //nolint:gosec // test file
		must(j.t, err)
		info, err := os.Stat(path) // #nosec G703 -- test file
		must(j.t, err)
		must(j.t, os.WriteFile(path, bytes.ReplaceAll(data, []byte("/bin/sh"), []byte("/bin/dash")), info.Mode().Perm())) // #nosec G703 -- test file
	}
}

// Whatever happened to the wrapper, a terminal and a login must end in a shell
// that takes commands: the placed one, or this one outside the ceiling. The shell says
// once that it is outside, and only a placed one has the guard at 1.
func testDamagedWrapper(t *testing.T, osName string) {
	j := newJourney(t, osName, contract.TopologySeparate)
	if osName == linuxOS {
		j.withDash()
	}
	// A login shell of bash often reads both files.
	appendFile(t, filepath.Join(j.home, ".profile"), ". ~/.bashrc\n")
	good, err := os.ReadFile(j.u.WrapperPath())
	must(t, err)
	bash := modernBash(t) // the block leaves bash 3 alone
	shells := []struct{ argv0, path string }{{"-bash", bash}, {"bash", bash}, {"-zsh", zshPath(t)}, {"zsh", zshPath(t)}}

	check := func(t *testing.T, wrapper string) {
		t.Helper()
		writeExec(t, j.u.WrapperPath(), wrapper)
		for _, s := range shells {
			t.Run(s.argv0, func(t *testing.T) {
				t.Parallel()
				alive := filepath.Join(t.TempDir(), "alive")
				own := *j
				own.t, own.stdin = t, "echo \"alive $SHLVL placed=${FAKE_CEILING:-0} guard=$"+guardVar+"\" >>"+shellQuote(alive)+"\n"
				_, stderr := own.shell(s.argv0, s.path, []string{"-i"}, "SHLVL=4")
				got, err := os.ReadFile(alive) //nolint:gosec // test file
				said := strings.Count(stderr, "outside the agent-work ceiling")
				switch {
				case err != nil:
					t.Errorf("no shell that takes commands (%v): %q", err, stderr)
				case string(got) == "alive 5 placed=1 guard=1\n" && said == 0:
				case string(got) == "alive 5 placed=0 guard=0\n" && said == 1:
				default:
					t.Errorf("the shell left %q and said %d times that it is outside: %q", got, said, stderr)
				}
			})
		}
	}
	// answers lets the two probes of the block succeed, and what follows is the start.
	const answers = "#!/bin/sh\n[ \"$1\" = --inside ] && exit 1\nWSKIT_AGENT_PLACED=1; export WSKIT_AGENT_PLACED\ncase $* in *'" + triedWord + "'*) exec \"$@\" ;; esac\n"
	// hangs lasts longer than shell waits. It ends by itself, because without a time
	// limit in the block nobody else ends it.
	const hangs = "n=0; while [ $n -lt 90 ]; do sleep 1; n=$((n + 1)); done\n"
	for name, wrapper := range map[string]string{
		"as written":               string(good),
		"wrong bytes":              "\x01\x02\xffwrong bytes\n",
		"wrong bytes at the start": "\x7fELF\x00\x00" + string(good),
		"no such interpreter":      "#!/nonexistent/sh\n" + string(good),
		"ends with an error":       "#!/bin/sh\nexit 3\n",
		"ends without a shell":     "#!/bin/sh\n[ \"$1\" != --inside ]\n",
		"reads its input":          "#!/bin/sh\ncat >/dev/null\nexit 1\n",
		"loses the loop guard":     strings.ReplaceAll(string(good), "export WSKIT_AGENT_PLACED", ":"),
		"empty":                    "",
		"only exit 0":              "#!/bin/sh\nexit 0\n",
		"only exit 72":             "#!/bin/sh\nexit 72\n",
		"never answers":            "#!/bin/sh\n" + hangs,
		"never runs the command":   "#!/bin/sh\n[ \"$1\" = --inside ] && exit 1\n" + hangs,
		"the start fails":          answers + "exit 1\n",
		"the start ends with 0":    answers + "exit 0\n",
		"the start never comes":    answers + hangs,
	} {
		t.Run(name, func(t *testing.T) { check(t, wrapper) })
	}
	lines := strings.SplitAfter(string(good), "\n")
	for n := range lines {
		t.Run("cut off after line "+strconv.Itoa(n), func(t *testing.T) { check(t, strings.Join(lines[:n], "")) })
	}
}

// The status of the shell is the one that the terminal sees, and nothing of the start
// stays in the environment of the person.
func TestAPlacedShellEndsAsItself(t *testing.T) {
	j := newJourney(t, darwinOS, contract.TopologySeparate)
	left := filepath.Join(j.home, "left")
	bash := modernBash(t) // the block leaves bash 3 alone
	for i, s := range []struct{ argv0, path string }{{"-bash", bash}, {"zsh", zshPath(t)}, {"-bash", bash}, {"zsh", zshPath(t)}} {
		if i == 2 {
			j.withDash()
		}
		cmd := exec.CommandContext(t.Context(), s.path, "-i") // #nosec G204 -- test shells
		cmd.Args[0], cmd.Env = s.argv0, append(slices.Clone(j.env), "_wskit_old=/outside/exported")
		cmd.Stdin = strings.NewReader("env >" + shellQuote(left) + "; trap >>" + shellQuote(left) + "\nexit 7\n")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		out, _ := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code != 7 {
			t.Errorf("%s ended with %d, want 7: %s", s.argv0, code, out)
		}
		data, err := os.ReadFile(left) //nolint:gosec // test file
		must(t, err)
		if text := string(data); strings.Contains(text, startVar) || strings.Contains(text, levelVar) || !strings.Contains(text, guardVar+"=1") || strings.Contains(text, "begun") || (s.argv0 == "-bash" && strings.Contains(text, "_wskit_old")) {
			t.Errorf("%s left this behind:\n%s", s.argv0, text)
		}

		// A placed shell that comes after the time limit ends: the terminal belongs to
		// the shell that started instead.
		must(t, os.Remove(left))
		late := *j
		late.stdin = "echo late >" + shellQuote(left) + "\n"
		late.shell(s.argv0, s.path, []string{"-i"}, startVar+"=99999999 99999998", levelVar+"=1", guardVar+"=1")
		assertMissing(t, left)
	}
}

func TestADamagedWrapperLeavesAShellMac(t *testing.T)   { testDamagedWrapper(t, darwinOS) }
func TestADamagedWrapperLeavesAShellLinux(t *testing.T) { testDamagedWrapper(t, linuxOS) }

func writeExec(t *testing.T, path, data string) {
	t.Helper()
	must(t, os.WriteFile(path, []byte(data), 0o700)) // #nosec G306 G703 -- test script in the test's own folder
}
