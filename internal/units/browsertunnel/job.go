package browsertunnel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// SSHProgram is the ssh of the system, on Ubuntu and on a Mac.
const SSHProgram = "/usr/bin/ssh"

// sshStop is how long ssh has to end by itself before it is killed.
const sshStop = 2 * time.Second

// EnvForSSH are the variables that ssh gets, also in the job.
func EnvForSSH(getenv func(string) string) []string {
	var env []string
	for _, key := range []string{"HOME", "USER", "LOGNAME", "PATH", "LANG", "SSH_AUTH_SOCK", "XDG_RUNTIME_DIR"} {
		if value := getenv(key); value != "" && validateNoControlChars(value) == nil {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// Job is the program that systemd or launchd runs for one tunnel. It owns ssh: it
// ends ssh at the time limit, when the command of the person is dead, and when the
// service manager stops it. When the job itself is killed, the service manager ends the
// rest of its processes.
type Job struct {
	// SSH is the program. Empty is SSHProgram.
	SSH    string
	Runner platform.CommandRunner
	// Processes names the ssh that the job starts.
	Processes Processes
	Now       func() time.Time
	// Tick is how often the job looks at the clock of the machine. A timer alone
	// stands still while a Mac sleeps. Zero is one second.
	Tick time.Duration
}

// Run serves the tunnel of recordFile until ssh ends, the time is over or ctx ends.
func (j Job) Run(ctx context.Context, recordFile string) error {
	now := j.Now
	if now == nil {
		now = time.Now
	}
	if j.Processes == nil {
		return fmt.Errorf("%w: the job of a tunnel needs Processes", ErrInvalidConfig)
	}
	rec, files, err := readRecord(recordFile, now())
	if err != nil {
		return err
	}
	args, err := BuildSSHArgs(rec.Forward, rec.Alias, files.log)
	if err != nil {
		return err
	}
	// The one who waits must know the time limit before ssh starts.
	ack := AckRecord{SchemaVersion: tunnelSchemaVersion, JobName: rec.JobName, Deadline: rec.Deadline}
	if err := writeJSONSynced(files.ack, ack); err != nil {
		return err
	}
	end := EndRecord{SchemaVersion: tunnelSchemaVersion, JobName: rec.JobName}
	end.Reason, err = j.serve(ctx, rec, files, args, now)
	if err != nil {
		end.Detail = "The job of the tunnel failed: " + err.Error()
	} else if log, readErr := os.ReadFile(files.log); readErr == nil {
		if words := lastWords(log); words != "" {
			end.Detail = "ssh said: " + words
		}
	}
	return errors.Join(err, writeJSONSynced(files.end, end))
}

// serve runs ssh and returns why it ended.
func (j Job) serve(ctx context.Context, rec TunnelRecord, files tunnelFiles, args []string, now func() time.Time) (string, error) {
	run, stop := context.WithTimeout(ctx, rec.Deadline.Sub(now()))
	defer stop()
	over := make(chan struct{})
	var gone atomic.Bool
	go func() {
		ticker := time.NewTicker(orDefault(j.Tick, time.Second))
		defer ticker.Stop()
		for {
			select {
			case <-over:
				return
			case <-ticker.C:
				if clientGone(files.lock) {
					gone.Store(true)
				}
				if gone.Load() || !now().Before(rec.Deadline) {
					stop()
				}
			}
		}
	}()
	runner := j.Runner
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	program := j.SSH
	if program == "" {
		program = SSHProgram
	}
	var reported error
	_, err := runner.Run(run, platform.ExecSpec{
		Argv: append([]string{program}, args...), Env: rec.Env, Dir: "/", NoCapture: true, KillAfter: sshStop,
		OnStart: func(pid int) {
			// Without this file nobody can prove that the port is ours, and the
			// browser stays closed.
			var ssh platform.ProcessIdentity
			if ssh, reported = j.Processes.Identity(context.WithoutCancel(ctx), pid); reported == nil {
				reported = writeJSONSynced(files.pid, PIDRecord{SchemaVersion: tunnelSchemaVersion, JobName: rec.JobName, SSH: ssh})
			}
			if reported != nil {
				stop()
			}
		},
	})
	close(over)
	switch {
	case reported != nil:
		return ReasonSSHExit, reported
	case !now().Before(rec.Deadline) || errors.Is(run.Err(), context.DeadlineExceeded):
		return ReasonDeadline, nil
	case ctx.Err() != nil:
		return ReasonClose, nil
	case gone.Load():
		return ReasonClientGone, nil
	case err != nil:
		return ReasonSSHExit, fmt.Errorf("run ssh: %w", err)
	}
	return ReasonSSHExit, nil
}

// clientGone reports whether the command that opened the tunnel is dead. It holds the
// lock of the port as long as it lives, and the system frees that lock when it is
// killed. A lock that cannot be read counts as gone, because nobody would close the
// tunnel before its time limit.
func clientGone(lock string) bool {
	f, err := os.Open(lock) //nolint:gosec // the lock in the private folder of the tunnels
	if err != nil {
		return true
	}
	defer func() { _ = f.Close() }() // this frees the lock again
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	return !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR)
}

// readRecord accepts only a record that Client wrote into its private folder, and
// that has a time limit within the bounds.
func readRecord(path string, now time.Time) (TunnelRecord, tunnelFiles, error) {
	fail := func(what string) (TunnelRecord, tunnelFiles, error) {
		return TunnelRecord{}, tunnelFiles{}, fmt.Errorf("%w: the record of the tunnel %s", ErrInvalidConfig, what)
	}
	dir := filepath.Dir(path)
	if !filepath.IsAbs(path) {
		return fail("needs an absolute path")
	}
	if err := checkRunDir(dir); err != nil {
		return TunnelRecord{}, tunnelFiles{}, err
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return fail("is not a plain file")
	}
	var rec TunnelRecord
	if !readJSON(path, &rec) || rec.SchemaVersion != tunnelSchemaVersion {
		return fail("is damaged")
	}
	files := filesOf(dir, rec.Port)
	switch {
	case ValidatePort(rec.Port) != nil || files.record != filepath.Clean(path):
		return fail("belongs to another port")
	case rec.JobName != systemdJobName(rec.Port) && rec.JobName != launchdJobName(rec.Port):
		return fail("belongs to another job")
	case !rec.Deadline.After(now):
		return fail("has a time limit that is over")
	case rec.Deadline.Sub(now) > MaxTimeoutSeconds*time.Second:
		return fail("has a time limit that is too long")
	case slices.ContainsFunc(rec.Env, func(v string) bool { return !strings.Contains(v, "=") || validateNoControlChars(v) != nil }):
		return fail("has a damaged environment")
	}
	return rec, files, nil
}

func systemdJobName(port int) string { return "wskit-tunnel-" + strconv.Itoa(port) }
func launchdJobName(port int) string { return "wskit.tunnel." + strconv.Itoa(port) }
