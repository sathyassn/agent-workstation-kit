//go:build darwin

package darwin_test

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

func lookupLiveProc(t *testing.T, pid int) darwin.NiceProcess {
	t.Helper()
	procs, err := darwin.ProcessLister{Runner: platform.OSCommandRunner{}}.Processes(t.Context())
	if err != nil {
		t.Fatalf("list live processes: %v", err)
	}
	for _, p := range procs {
		if p.PID == pid {
			return p
		}
	}
	t.Fatalf("live process %d not found in ps output", pid)
	return darwin.NiceProcess{}
}

// TestLiveQoSMoverAppliesDarwinPolicy verifies against real macOS taskpolicy,
// renice and ps that QoSMover lowers an already-running child process into
// Darwin background policy (PRIO_DARWIN_BG, pri <= 20) and nice >= 5, and
// also handles a process that was only reniced without QoS clamping.
func TestLiveQoSMoverAppliesDarwinPolicy(t *testing.T) {
	mover := darwin.QoSMover{Runner: platform.OSCommandRunner{}}

	t.Run("default priority child", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "/bin/sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		pid := cmd.Process.Pid
		before := lookupLiveProc(t, pid)
		if darwin.Placed(before.Nice, before.Priority) {
			t.Fatalf("fresh child already looks placed: %+v", before)
		}
		if err := mover.Move(t.Context(), pid); err != nil {
			t.Fatalf("Move(%d): %v", pid, err)
		}
		after := lookupLiveProc(t, pid)
		if after.Nice < darwin.AgentNice || after.Priority > darwin.AgentMaxPriority || !darwin.Placed(after.Nice, after.Priority) {
			t.Fatalf("child after Move not placed: before=%+v after=%+v", before, after)
		}
	})

	t.Run("reniced without QoS clamp", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "/usr/bin/nice", "-n", "10", "/bin/sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		pid := cmd.Process.Pid
		// Give nice a moment to exec /bin/sleep and settle at nice 10.
		var before darwin.NiceProcess
		for range 20 {
			before = lookupLiveProc(t, pid)
			if before.Nice >= 10 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if before.Nice < 10 {
			t.Fatalf("expected nice >= 10, got %+v", before)
		}
		if darwin.Placed(before.Nice, before.Priority) {
			t.Fatalf("renice-only child should not count as Placed: %+v", before)
		}
		if err := mover.Move(t.Context(), pid); err != nil {
			t.Fatalf("Move(%d) on already-niced child: %v", pid, err)
		}
		after := lookupLiveProc(t, pid)
		if after.Nice < 10 || after.Priority > darwin.AgentMaxPriority || !darwin.Placed(after.Nice, after.Priority) {
			t.Fatalf("child after Move not placed: before=%+v after=%+v", before, after)
		}
	})
}

// TestLiveShellWrapperAppliesUtilityQoSAndNice runs the real rendered
// agent-work-shell against macOS /usr/sbin/taskpolicy, /usr/bin/nice and
// /bin/ps (no fake tools) and verifies utility QoS (pri <= 20) and nice 5.
func TestLiveShellWrapperAppliesUtilityQoSAndNice(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "agent-work-shell")
	writeExec(t, wrapper, string(darwin.RenderShellWrapper(darwin.DefaultWrapperPaths())))

	// Outside placement: --inside must fail.
	if err := exec.CommandContext(t.Context(), wrapper, "--inside").Run(); err == nil { // #nosec G204 -- test wrapper
		t.Fatal("--inside succeeded outside placement")
	}

	// nice -n 5 alone (without taskpolicy): --inside must still fail.
	if err := exec.CommandContext(t.Context(), "/usr/bin/nice", "-n", "5", wrapper, "--inside").Run(); err == nil { // #nosec G204 -- test wrapper
		t.Fatal("--inside accepted nice 5 without QoS clamp")
	}

	// Launching through the wrapper sets nice 5, utility QoS (pri <= 20),
	// WSKIT_AGENT_PLACED=1, and makes --inside succeed inside the child.
	script := `printf '%s %s\n' "$(/bin/ps -o nice=,pri= -p $$)" "$WSKIT_AGENT_PLACED"; "$1" --inside`
	out, err := exec.CommandContext(t.Context(), wrapper, "/bin/sh", "-c", script, "_", wrapper).CombinedOutput() // #nosec G204 -- test wrapper
	if err != nil {
		t.Fatalf("wrapper run failed: %v (output=%q)", err, string(out))
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) != 3 {
		t.Fatalf("unexpected wrapper output %q", string(out))
	}
	niceVal, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatalf("parse nice %q: %v", fields[0], err)
	}
	priVal, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("parse pri %q: %v", fields[1], err)
	}
	if niceVal < darwin.AgentNice || priVal > darwin.AgentMaxPriority || fields[2] != "1" {
		t.Fatalf("live wrapper did not establish utility QoS and nice 5: nice=%d pri=%d placed=%q", niceVal, priVal, fields[2])
	}
}
