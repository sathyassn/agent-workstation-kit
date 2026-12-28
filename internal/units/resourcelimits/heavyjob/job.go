package heavyjob

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	stopPoll = 100 * time.Millisecond
	// firmRounds bounds how often a job that is being killed is looked for
	// again: 50 rounds of 100 ms are five seconds.
	firmRounds = 50
	// signalExitBase is the shell convention for a process ended by a
	// signal: 128 plus the signal number.
	signalExitBase = 128
)

// ErrStillRunning reports processes of a stopped job that did not end.
var ErrStillRunning = errors.New("some processes of the stopped job still run")

// ProcessTable lists processes and signals one of them after it has checked
// that the process is still the one that was listed.
type ProcessTable interface {
	Processes(ctx context.Context) ([]platform.ProcessEntry, error)
	Signal(ctx context.Context, id platform.ProcessIdentity, sig syscall.Signal) error
}

// job is the process that this runner started. It leads its own process
// group, so its children can be told apart from every other process.
type job struct {
	pid      int
	done     chan struct{}
	exitCode int // valid once done is closed
}

func startJob(path string, req Request) (*job, error) {
	// #nosec G204 -- running the caller's own command is this package's purpose; no shell is involved
	cmd := exec.Command(path, req.Argv[1:]...)
	cmd.Args = slices.Clone(req.Argv)
	cmd.Env = req.Env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = req.Stdin, req.Stdout, req.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// This only matters for streams that are not files: a child left behind
	// by the job must not keep the runner waiting for its output.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", req.Argv[0], err)
	}
	j := &job{pid: cmd.Process.Pid, done: make(chan struct{})}
	go func() {
		defer close(j.done)
		_ = cmd.Wait() // the exit code comes from the process state
		j.exitCode = exitCodeOf(cmd.ProcessState)
	}()
	return j, nil
}

func exitCodeOf(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() { //nolint:misspell // Go API name
		return signalExitBase + int(status.Signal())
	}
	return state.ExitCode()
}

// forward passes a signal that the caller sent to the runner on to the job.
func (j *job) forward(sig os.Signal) {
	if s, ok := sig.(syscall.Signal); ok {
		_ = syscall.Kill(-j.pid, s)
	}
}

// stop ends the job and its children: first SIGTERM, then, for whatever is
// left after grace, SIGKILL. firm reports that SIGKILL was needed.
func (j *job) stop(ctx context.Context, table ProcessTable, grace time.Duration) (firm bool, err error) {
	known := make(map[platform.ProcessIdentity]bool)
	left, _ := j.sweep(ctx, table, known, syscall.SIGTERM)
	for deadline := time.Now().Add(grace); left > 0 && time.Now().Before(deadline); {
		time.Sleep(min(stopPoll, grace))
		left, _ = j.sweep(ctx, table, known, 0)
	}
	if left == 0 {
		return false, nil
	}
	var last error
	for range firmRounds {
		if left, last = j.sweep(ctx, table, known, syscall.SIGKILL); left == 0 {
			return true, nil
		}
		time.Sleep(stopPoll)
	}
	return true, errors.Join(fmt.Errorf("%w: %d", ErrStillRunning, left), last)
}

// sweep finds the processes of the job that still run, sends each of them
// sig, and returns how many it found. Signal 0 only looks.
func (j *job) sweep(ctx context.Context, table ProcessTable, known map[platform.ProcessIdentity]bool, sig syscall.Signal) (int, error) {
	procs, err := table.Processes(ctx)
	if err != nil {
		return j.sweepGroup(sig), err //nolint:wrapcheck // joined with context by stop
	}
	members := jobProcesses(procs, j.pid, known)
	var failed error
	for _, id := range members {
		if sig == 0 {
			continue
		}
		if err := table.Signal(ctx, id, sig); err != nil && !errors.Is(err, platform.ErrIdentityChanged) {
			failed = errors.Join(failed, err)
		}
	}
	return len(members), failed
}

// sweepGroup reaches the job's process group when the process table cannot
// be read. A child that left the group is then not found.
func (j *job) sweepGroup(sig syscall.Signal) int {
	// macOS answers EPERM for a group in which only ended processes are
	// left, so every error means that there is nothing left to signal.
	if err := syscall.Kill(-j.pid, sig); err != nil {
		return 0
	}
	return 1
}

// jobProcesses returns the running processes that belong to the job: those
// in its process group, those seen before, and all their descendants. It
// remembers them in known, so a child that outlives its parent is still
// recognised in the next snapshot, by its start time as well as its number.
func jobProcesses(procs []platform.ProcessEntry, group int, known map[platform.ProcessIdentity]bool) []platform.ProcessIdentity {
	self := os.Getpid()
	member := make(map[int]bool)
	var found []platform.ProcessIdentity
	for grew := true; grew; {
		grew = false
		for _, p := range procs {
			pid := p.Identity.PID
			if member[pid] || p.Exited || pid <= 1 || pid == self {
				continue
			}
			if p.Group == group || known[p.Identity] || member[p.Parent] {
				member[pid] = true
				known[p.Identity] = true
				found = append(found, p.Identity)
				grew = true
			}
		}
	}
	return found
}
