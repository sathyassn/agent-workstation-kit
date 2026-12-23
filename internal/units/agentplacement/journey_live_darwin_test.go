//go:build darwin

package agentplacement

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

// TestLiveHostJourneyMacOS is AC-7 / M2 on a real macOS host: it uses real
// /usr/sbin/taskpolicy, /usr/bin/nice, /usr/bin/renice, /bin/ps, /bin/bash
// and /bin/zsh with NO fake placement tools.
//
// Linux real-cgroup host verification (real systemd-run --user --scope into
// agent-work.slice and /proc/self/cgroup inspection) requires an Ubuntu host
// with an active systemd user manager and is not mocked here.
func TestLiveHostJourneyMacOS(t *testing.T) {
	bash := bashPath(t)
	zsh := zshPath(t)

	// probe runs a real shell (with no mocked placement tools) and captures
	// the live process nice, Mach priority, WSKIT_AGENT_PLACED, and --inside
	// exit code from inside the running shell.
	probe := func(t *testing.T, home, wrapper, argv0, bin string, args []string, extraEnv ...string) (nice, pri int, placed string, insideOK bool) {
		t.Helper()
		outFile := filepath.Join(t.TempDir(), "probe.out")
		// Write a command to stdin so the interactive shell runs it after
		// sourcing its startup files (and after any hook exec).
		stdinScript := "out=$(/bin/ps -o nice=,pri= -p $$)\n" +
			"if " + shellQuote(wrapper) + " --inside; then in_ok=1; else in_ok=0; fi\n" +
			"printf '%s|%s|%s\\n' \"$out\" \"${WSKIT_AGENT_PLACED:-}\" \"$in_ok\" > " + shellQuote(outFile) + "\n" +
			"exit 0\n"
		cmd := exec.CommandContext(t.Context(), bin, args...) // #nosec G204 -- real shell binaries
		cmd.Args[0] = argv0
		cmd.Env = append([]string{"HOME=" + home, "PATH=/usr/bin:/bin", "TERM=dumb", "SHELL=" + zsh}, extraEnv...)
		cmd.Stdin = strings.NewReader(stdinScript)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("run %s %v: %v (stderr=%q)", argv0, args, err, stderr.String())
			}
		}
		raw, err := os.ReadFile(outFile) //nolint:gosec // test output
		if err != nil {
			t.Fatalf("read probe output for %s %v: %v (stderr=%q)", argv0, args, err, stderr.String())
		}
		parts := strings.Split(strings.TrimSpace(string(raw)), "|")
		if len(parts) != 3 {
			t.Fatalf("unexpected probe output %q", string(raw))
		}
		nums := strings.Fields(parts[0])
		if len(nums) != 2 {
			t.Fatalf("unexpected ps output %q", parts[0])
		}
		nice, err = strconv.Atoi(nums[0])
		must(t, err)
		pri, err = strconv.Atoi(nums[1])
		must(t, err)
		return nice, pri, parts[1], parts[2] == "1"
	}

	t.Run("dedicated agent account places login, interactive, SSH and wrapper shells", func(t *testing.T) {
		home, h := setupEngine(t)
		u, err := New(Options{Home: home, OS: darwinOS, Topology: contract.TopologySeparate})
		must(t, err)
		run(t, h, u, plan(t, h, u, contract.TopologySeparate))

		for _, tc := range []struct {
			name  string
			argv0 string
			bin   string
			args  []string
			env   []string
		}{
			{"bash SSH login", "-bash", bash, []string{"-i"}, []string{"SSH_CONNECTION=192.0.2.1 50000 192.0.2.2 22"}},
			{"bash interactive non-login", "bash", bash, []string{"-i"}, nil},
			{"zsh login", "-zsh", zsh, []string{"-i"}, nil},
			{"zsh interactive non-login", "zsh", zsh, []string{"-i"}, nil},
			{"agent-manager wrapper", u.WrapperPath(), u.WrapperPath(), []string{zsh, "-i"}, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				nice, pri, placed, insideOK := probe(t, home, u.WrapperPath(), tc.argv0, tc.bin, tc.args, tc.env...)
				if nice < darwin.AgentNice || pri > darwin.AgentMaxPriority || placed != "1" || !insideOK {
					t.Fatalf("%s not placed on live macOS: nice=%d pri=%d WSKIT_AGENT_PLACED=%q inside=%v",
						tc.name, nice, pri, placed, insideOK)
				}
			})
		}
	})

	t.Run("single account keeps person terminals outside and places agent-manager wrapper", func(t *testing.T) {
		home, h := setupEngine(t)
		u, err := New(Options{Home: home, OS: darwinOS, Topology: contract.TopologySingle})
		must(t, err)
		run(t, h, u, plan(t, h, u, contract.TopologySingle))

		runnerNice, runnerPri := livePlacement(t, os.Getpid())
		runnerPlaced := darwin.Placed(runnerNice, runnerPri)
		for _, tc := range []struct {
			name  string
			argv0 string
			bin   string
			args  []string
		}{
			{"person bash", "bash", bash, []string{"-i"}},
			{"person zsh", "zsh", zsh, []string{"-i"}},
		} {
			nice, pri, placed, insideOK := probe(t, home, u.WrapperPath(), tc.argv0, tc.bin, tc.args)
			// The wrapper exports WSKIT_AGENT_PLACED=1 before it execs, so an
			// empty value proves the startup hook never ran it.
			if placed != "" {
				t.Fatalf("%s ran the wrapper in single topology: nice=%d pri=%d placed=%q", tc.name, nice, pri, placed)
			}
			// --inside always reports the live state that ps shows.
			if insideOK != darwin.Placed(nice, pri) {
				t.Fatalf("%s: --inside=%v disagrees with live nice=%d pri=%d", tc.name, insideOK, nice, pri)
			}
			if runnerPlaced {
				// The runner is already placed, so the shell inherits that
				// state and cannot be outside. The hook must leave it as
				// inherited: no extra renice.
				if nice != runnerNice {
					t.Fatalf("%s changed the inherited nice %d to %d in single topology", tc.name, runnerNice, nice)
				}
				continue
			}
			if darwin.Placed(nice, pri) || insideOK {
				t.Fatalf("%s should stay outside in single topology: nice=%d pri=%d placed=%q inside=%v",
					tc.name, nice, pri, placed, insideOK)
			}
		}

		// Agent-manager terminal started through agent-work-shell lands inside.
		nice, pri, placed, insideOK := probe(t, home, u.WrapperPath(), u.WrapperPath(), u.WrapperPath(), []string{zsh, "-i"})
		if !darwin.Placed(nice, pri) || placed != "1" || !insideOK {
			t.Fatalf("agent-manager terminal not placed: nice=%d pri=%d placed=%q inside=%v", nice, pri, placed, insideOK)
		}
	})

	t.Run("live outside detection and explicit move on real macOS process", func(t *testing.T) {
		home, h := setupEngine(t)
		// Create a uniquely named symlink to /bin/sleep so we only touch our
		// test child process and never any unrelated process on the host.
		markerName := "wskit-test-agent-" + strconv.Itoa(os.Getpid())
		binPath := filepath.Join(t.TempDir(), markerName)
		must(t, os.Symlink("/bin/sleep", binPath))

		child := exec.CommandContext(t.Context(), binPath, "30") // #nosec G204 -- test symlink to /bin/sleep
		must(t, child.Start())
		t.Cleanup(func() {
			_ = child.Process.Kill()
			_ = child.Wait()
		})
		pid := child.Process.Pid

		u, err := New(Options{
			Home:          home,
			OS:            darwinOS,
			Topology:      contract.TopologySingle,
			AgentCommands: []string{markerName},
		})
		must(t, err)
		p := plan(t, h, u, contract.TopologySingle)
		must(t, h.apply(u, p))

		// The child inherits the runner's nice value and QoS clamp, and an
		// unprivileged process can lift neither. Under a runner that is
		// already placed (for example an agent terminal) the child is inside
		// placement, and detection must report it so.
		childNice, childPri := livePlacement(t, pid)
		res, err := u.Verify(t.Context(), p)
		must(t, err)
		outsideCheck := res.Checks[len(res.Checks)-1]
		if darwin.Placed(childNice, childPri) {
			if !outsideCheck.OK || strings.Contains(outsideCheck.Detail, strconv.Itoa(pid)) {
				t.Fatalf("verify listed child %d that is inside placement (nice=%d pri=%d): %+v",
					pid, childNice, childPri, outsideCheck)
			}
			report, err := u.Outside(t.Context())
			must(t, err)
			if len(report.Groups) != 0 {
				t.Fatalf("outside report lists processes for child %d that is inside placement: %+v", pid, report)
			}
			t.Logf("runner is already placed (child nice=%d pri=%d), so no unprivileged child can be outside; "+
				"checked that detection reports it inside. The outside-and-move path needs an unplaced runner.",
				childNice, childPri)
			return
		}

		// Verify lists the running child process outside placement without moving it.
		if outsideCheck.OK || !strings.Contains(outsideCheck.Detail, strconv.Itoa(pid)) {
			t.Fatalf("verify did not list live outside child %d: %+v", pid, outsideCheck)
		}

		report, err := u.Outside(t.Context())
		must(t, err)
		if len(report.Groups) != 1 || len(report.Groups[0].PIDs) != 1 || report.Groups[0].PIDs[0] != pid {
			t.Fatalf("expected live child %d in outside report, got %+v", pid, report)
		}

		// Explicit Move applies real taskpolicy -b -p + renice 5.
		results, err := u.Move(t.Context(), report)
		must(t, err)
		if len(results) != 1 || results[0].Err != nil {
			t.Fatalf("move failed: %+v", results)
		}

		// Confirm via real ps that the process is now placed and Outside is empty.
		afterReport, err := u.Outside(t.Context())
		must(t, err)
		if len(afterReport.Groups) != 0 {
			t.Fatalf("live child still reported outside after Move: %+v", afterReport)
		}
		procs, err := darwin.ProcessLister{Runner: platform.OSCommandRunner{}}.Processes(t.Context())
		must(t, err)
		found := false
		for _, proc := range procs {
			if proc.PID == pid {
				found = true
				if !darwin.Placed(proc.Nice, proc.Priority) {
					t.Fatalf("live child %d not placed after Move: %+v", pid, proc)
				}
			}
		}
		if !found {
			t.Fatalf("live child %d disappeared before check", pid)
		}
	})
}

// livePlacement reads the live nice value and Mach priority of pid with the
// real /bin/ps, the same values the wrapper's --inside check reads.
func livePlacement(t *testing.T, pid int) (nice, pri int) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "/bin/ps", "-o", "nice=,pri=", "-p", strconv.Itoa(pid)).Output() // #nosec G204 -- fixed /bin/ps, the only variable is an integer pid
	if err != nil {
		t.Fatalf("ps for pid %d: %v", pid, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 {
		t.Fatalf("unexpected ps output for pid %d: %q", pid, out)
	}
	nice, err = strconv.Atoi(fields[0])
	must(t, err)
	pri, err = strconv.Atoi(fields[1])
	must(t, err)
	return nice, pri
}
