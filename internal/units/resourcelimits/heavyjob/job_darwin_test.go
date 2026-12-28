package heavyjob

import (
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

// With the real process table, a child that left the job's process group and
// ignores the polite stop is ended too, while a process that the test itself
// started next to the job lives on. The pressure is made up.
func TestStopReachesAChildOutsideTheGroup(t *testing.T) {
	t.Parallel()
	inspector := darwin.NewProcessInspector()
	if _, err := inspector.Processes(t.Context()); err != nil {
		t.Skipf("the process table cannot be read here, so nothing is checked: %v", err)
	}
	dir, source := stateDir(t), pressure(LevelNormal)
	bystander := start(t, testRunner(filepath.Join(t.TempDir(), "other"), pressure(LevelNormal)), Request{}, `echo up; `+runForever)
	bystander.waitOutput(t, "up")

	r := testRunner(dir, source)
	r.Processes = inspector
	// "set -m" gives the background child its own process group.
	c := start(t, r, Request{Name: "family"},
		`set -m; /bin/sh -c 'trap "" TERM; echo "child $$ "; while :; do sleep 0.02; done' & `+runForever)
	c.waitOutput(t, "child ")
	_, after, _ := strings.Cut(c.output(t), "child ")
	child, err := strconv.Atoi(strings.Fields(after)[0])
	if err != nil {
		t.Fatal(err)
	}
	if group, err := syscall.Getpgid(child); err != nil || group != child {
		t.Fatalf("the child is in group %d (%v), want its own group %d", group, err, child)
	}

	source.set(LevelCritical)
	if res := c.wait(t); res.ExitCode != ExitStopped {
		t.Fatalf("result %+v, want %d", res, ExitStopped)
	}
	eventually(t, "end of the child", func() bool { return syscall.Kill(child, 0) != nil })

	bystander.signals <- syscall.SIGTERM
	if res := bystander.wait(t); res.ExitCode != signalExitBase+int(syscall.SIGTERM) {
		t.Errorf("the other job ended with %+v, want only the test's own signal", res)
	}
}
