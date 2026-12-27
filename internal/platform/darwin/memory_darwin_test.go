package darwin

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// TestMemoryReadingsOnThisHost only reads. An agent sandbox hides the
// pressure level; the memory size is readable there too.
func TestMemoryReadingsOnThisHost(t *testing.T) {
	t.Parallel()
	size, err := TotalMemoryKiB()
	if err != nil || size < 1<<20 {
		t.Errorf("memory size = %d KiB (%v), want at least 1 GiB", size, err)
	}
	level, err := MemoryPressureLevel(t.Context())
	if err != nil {
		t.Skipf("the pressure level cannot be read here, so its value is not checked: %v", err)
	}
	if !slices.Contains([]uint32{1, 2, 4}, level) {
		t.Errorf("pressure level = %d, want 1, 2 or 4", level)
	}
}

func TestProcessesHoldsAChildWithItsSignalIdentity(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	p := NewProcessInspector()
	procs, err := p.Processes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(procs, func(e platform.ProcessEntry) bool { return e.Identity.PID == cmd.Process.Pid })
	if i < 0 {
		t.Fatalf("process %d is not in the list", cmd.Process.Pid)
	}
	want, err := p.Identity(context.Background(), cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if got := procs[i]; got.Identity != want || got.Parent != os.Getpid() || got.Exited {
		t.Errorf("entry = %+v, want identity %+v and parent %d", got, want, os.Getpid())
	}
}
