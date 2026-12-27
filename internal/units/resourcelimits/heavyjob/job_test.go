package heavyjob

import (
	"context"
	"os"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func proc(pid, parent, group int) platform.ProcessEntry {
	return platform.ProcessEntry{
		Identity: platform.ProcessIdentity{BootID: "boot", PID: pid, StartTime: "s" + strconv.Itoa(pid)},
		Parent:   parent,
		Group:    group,
	}
}

func pids(ids []platform.ProcessIdentity) []int {
	var out []int
	for _, id := range ids {
		out = append(out, id.PID)
	}
	slices.Sort(out)
	return out
}

func TestJobProcessesAreTheJobAndItsDescendantsOnly(t *testing.T) {
	t.Parallel()
	// The numbers are above every real process number, so none of them can be
	// the test's own.
	const job, child, grandchild, detached, outsider, ended = 5001100, 5001101, 5001102, 5001103, 5001200, 5001104
	gone := proc(ended, job, job)
	gone.Exited = true
	table := []platform.ProcessEntry{
		proc(1, 0, 1),
		proc(grandchild, detached, detached), // listed before its parent
		proc(outsider, 1, outsider),
		proc(outsider+1, outsider, outsider),
		proc(os.Getpid(), 1, job), // the runner itself is never a target
		proc(job, os.Getpid(), job),
		proc(child, job, job),
		proc(detached, child, detached), // left the group
		gone,
	}
	known := map[platform.ProcessIdentity]bool{}
	if got, want := pids(jobProcesses(table, job, known)), []int{job, child, grandchild, detached}; !slices.Equal(got, want) {
		t.Fatalf("job processes = %v, want %v", got, want)
	}

	// The job has ended and its detached child now belongs to process 1. It
	// is still recognised. A new process with the number of the child is not.
	reused := proc(child, 1, 5001300)
	reused.Identity.StartTime = "later"
	orphan := proc(detached, 1, detached)
	table = []platform.ProcessEntry{proc(1, 0, 1), proc(outsider, 1, outsider), reused, orphan}
	if got := pids(jobProcesses(table, job, known)); !slices.Equal(got, []int{detached}) {
		t.Fatalf("job processes later = %v, want only %d", got, detached)
	}
}

// madeUpTable is a process table whose processes end as the test says.
type madeUpTable struct {
	mu       sync.Mutex
	procs    []platform.ProcessEntry
	stubborn map[int]bool // ends only on SIGKILL
	sent     map[int][]syscall.Signal
}

func (m *madeUpTable) Processes(context.Context) ([]platform.ProcessEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.procs), nil
}

func (m *madeUpTable) Signal(_ context.Context, id platform.ProcessIdentity, sig syscall.Signal) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent[id.PID] = append(m.sent[id.PID], sig)
	if sig == syscall.SIGKILL || !m.stubborn[id.PID] {
		m.procs = slices.DeleteFunc(m.procs, func(p platform.ProcessEntry) bool { return p.Identity == id })
	}
	return nil
}

func TestStopIsPoliteFirstAndNeverTouchesOthers(t *testing.T) {
	t.Parallel()
	const jobPID, child, outsider = 5001100, 5001101, 5001200
	for _, tc := range []struct {
		name     string
		stubborn map[int]bool
		firm     bool
		want     map[int][]syscall.Signal
	}{
		{name: "polite", want: map[int][]syscall.Signal{
			jobPID: {syscall.SIGTERM}, child: {syscall.SIGTERM},
		}},
		{name: "stubborn child", stubborn: map[int]bool{child: true}, firm: true, want: map[int][]syscall.Signal{
			jobPID: {syscall.SIGTERM}, child: {syscall.SIGTERM, syscall.SIGKILL},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			table := &madeUpTable{
				procs:    []platform.ProcessEntry{proc(jobPID, 10, jobPID), proc(child, jobPID, child), proc(outsider, 10, outsider)},
				stubborn: tc.stubborn,
				sent:     map[int][]syscall.Signal{},
			}
			j := &job{pid: jobPID, done: make(chan struct{})}
			firm, err := j.stop(t.Context(), table, 5*time.Millisecond)
			if err != nil || firm != tc.firm {
				t.Fatalf("stop = %v (%v), want firm %v", firm, err, tc.firm)
			}
			for _, pid := range []int{jobPID, child, outsider} {
				if !slices.Equal(table.sent[pid], tc.want[pid]) {
					t.Errorf("process %d got %v, want %v", pid, table.sent[pid], tc.want[pid])
				}
			}
		})
	}
}
