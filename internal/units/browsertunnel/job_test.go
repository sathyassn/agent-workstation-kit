package browsertunnel_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/units/browsertunnel"
)

const (
	jobPort = 8420
	// busyStart is a time limit after which the stand-in has started, also on a machine
	// under load.
	busyStart = 3 * time.Second

	// sshStandIn writes down who it is and what it was given, and then does what MODE
	// says. Its log file is the third argument.
	sshStandIn = `#!/bin/sh
[ -f "$DIR/tunnel-8420.ack.json" ] && : > "$DIR/acknowledged"
printf '%s\n' "$@" > "$DIR/arguments"
echo "$$" > "$DIR/started"
case $MODE in
stay) exec /bin/sleep 60 ;;
stubborn) trap '' TERM; while :; do /bin/sleep 0.05; done ;;
end) printf 'debug1: Connecting\r\nssh: connect to host lab port 22: Connection refused\r\n' > "$3"; exit 255 ;;
esac
`
)

// jobHome is the private folder of the tunnels with one record, and with the lock that
// the command of the person holds.
type jobHome struct {
	dir  string
	lock *os.File
	job  browsertunnel.Job
}

func newJobHome(t *testing.T, mode string, limit time.Duration) (*jobHome, browsertunnel.TunnelRecord) {
	t.Helper()
	h := &jobHome{dir: filepath.Join(t.TempDir(), "run")}
	if err := os.Mkdir(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var err error
	if h.lock, err = os.OpenFile(filepath.Join(h.dir, strconv.Itoa(jobPort)+".lock"), os.O_RDWR|os.O_CREATE, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.lock.Close() })
	if err := syscall.Flock(int(h.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	ssh := filepath.Join(filepath.Dir(h.dir), "ssh")
	if err := os.WriteFile(ssh, []byte(sshStandIn), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	h.job = browsertunnel.Job{SSH: ssh, Processes: &fakeProcesses{}, Tick: 10 * time.Millisecond}
	return h, browsertunnel.TunnelRecord{
		SchemaVersion: 1, Forward: jobForward(), Alias: "lab", JobName: "wskit-tunnel-8420",
		Deadline: time.Now().Add(limit).UTC(), Env: []string{"MODE=" + mode, "DIR=" + h.dir},
	}
}

func jobForward() browsertunnel.Forward {
	return browsertunnel.Forward{Listen: []string{"127.0.0.1", "::1"}, Target: "localhost", Port: jobPort}
}

func (h *jobHome) path(name string) string { return filepath.Join(h.dir, name) }

func (h *jobHome) write(rec browsertunnel.TunnelRecord) string {
	file := h.path("tunnel-8420.json")
	writeRecord(file, rec)
	return file
}

// started waits for the stand-in and returns its process.
func (h *jobHome) started(t *testing.T) int {
	t.Helper()
	for range 500 {
		if data, err := os.ReadFile(h.path("started")); err == nil && strings.HasSuffix(string(data), "\n") {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("ssh was not started")
	return 0
}

func (h *jobHome) end(t *testing.T) browsertunnel.EndRecord {
	t.Helper()
	var end browsertunnel.EndRecord
	raw, err := os.ReadFile(h.path("tunnel-8420.end.json"))
	if err == nil {
		err = json.Unmarshal(raw, &end)
	}
	if err != nil {
		t.Fatalf("what the job left: %v", err)
	}
	return end
}

// However the tunnel ends, its ssh is gone afterwards, and the job says why.
func TestJobEndsSSH(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mode   string
		limit  time.Duration
		after  func(h *jobHome, stop func(), jump *atomic.Bool)
		reason string
	}{
		"at the time limit":                   {"stay", busyStart, nil, browsertunnel.ReasonDeadline},
		"at the time limit against its will":  {"stubborn", busyStart, nil, browsertunnel.ReasonDeadline},
		"when the machine slept in between":   {"stay", time.Minute, func(_ *jobHome, _ func(), jump *atomic.Bool) { jump.Store(true) }, browsertunnel.ReasonDeadline},
		"when the service manager stops it":   {"stay", time.Minute, func(_ *jobHome, stop func(), _ *atomic.Bool) { stop() }, browsertunnel.ReasonClose},
		"when the command of the person died": {"stay", time.Minute, func(h *jobHome, _ func(), _ *atomic.Bool) { _ = h.lock.Close() }, browsertunnel.ReasonClientGone},
	} {
		check := func(t *testing.T, page bool) {
			t.Helper()
			t.Parallel()
			h, rec := newJobHome(t, tc.mode, tc.limit)
			rec.Page = page
			ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
			defer stop()
			var jump atomic.Bool
			h.job.Now = func() time.Time {
				if jump.Load() {
					return time.Now().Add(time.Hour)
				}
				return time.Now()
			}
			done := make(chan error, 1)
			go func() { done <- h.job.Run(ctx, h.write(rec)) }()
			pid := h.started(t)
			if tc.after != nil {
				tc.after(h, stop, &jump)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if end := h.end(t); end.Reason != tc.reason || end.JobName != rec.JobName {
				t.Errorf("the job left %+v, want %q", end, tc.reason)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Errorf("ssh still runs: %v", err)
			}
			if _, err := os.Stat(h.path("acknowledged")); err != nil {
				t.Errorf("ssh started before the job had confirmed its time limit: %v", err)
			}
			// The number alone can belong to another program later.
			var named browsertunnel.PIDRecord
			raw, err := os.ReadFile(h.path("tunnel-8420.pid.json"))
			if err == nil {
				err = json.Unmarshal(raw, &named)
			}
			if err != nil || named.SSH.PID != pid || !named.SSH.Valid() {
				t.Errorf("the job names its ssh %+v, %v, want process %d with its start", named, err, pid)
			}
		}
		t.Run("a sign-in "+name, func(t *testing.T) { check(t, false) })
		t.Run("a page "+name, func(t *testing.T) { check(t, true) })
	}
}

func TestJobSaysWhatSSHSaid(t *testing.T) {
	t.Parallel()
	h, rec := newJobHome(t, "end", time.Minute)
	if err := h.job.Run(t.Context(), h.write(rec)); err != nil {
		t.Fatal(err)
	}
	if end := h.end(t); end.Reason != browsertunnel.ReasonSSHExit || end.Detail != "ssh said: ssh: connect to host lab port 22: Connection refused" {
		t.Errorf("the job left %+v", end)
	}
	args, err := os.ReadFile(h.path("arguments"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := browsertunnel.BuildSSHArgs(jobForward(), "lab", h.path("tunnel-8420.log"))
	if err != nil || string(args) != strings.Join(want, "\n")+"\n" {
		t.Errorf("ssh got %q, want %q, %v", args, want, err)
	}
	if text := strings.Join(want, " "); !strings.HasSuffix(text, " -L 127.0.0.1:8420:localhost:8420 -L [::1]:8420:localhost:8420 lab") {
		t.Errorf("ssh opens %s", text)
	}
}

// Without the start of its ssh nobody could tell it from a later program, so the job
// ends it again.
func TestJobEndsAnSSHThatItCannotName(t *testing.T) {
	t.Parallel()
	h, rec := newJobHome(t, "stay", time.Minute)
	h.job.Processes = &fakeProcesses{err: errRepair}
	began := time.Now()
	if err := h.job.Run(t.Context(), h.write(rec)); !errors.Is(err, errRepair) {
		t.Errorf("the job ended with %v", err)
	}
	if end := h.end(t); end.Reason != browsertunnel.ReasonSSHExit || end.Detail != "The job of the tunnel failed: "+errRepair.Error() || time.Since(began) > 30*time.Second || exists(h.path("tunnel-8420.pid.json")) {
		t.Errorf("the job left %+v after %v", end, time.Since(began))
	}
	h.job.Processes = nil
	if err := h.job.Run(t.Context(), h.write(rec)); !errors.Is(err, browsertunnel.ErrInvalidConfig) {
		t.Errorf("a job without a way to name its ssh: %v", err)
	}
}

func TestJobReportsAProgramThatCannotStart(t *testing.T) {
	t.Parallel()
	h, rec := newJobHome(t, "stay", time.Minute)
	h.job.SSH = h.path("nothing")
	if err := h.job.Run(t.Context(), h.write(rec)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing ssh: %v", err)
	}
	if end := h.end(t); end.Reason != browsertunnel.ReasonSSHExit || end.Detail == "" {
		t.Errorf("the job left %+v", end)
	}
}

// The record says what ssh opens and for how long, so the job takes only one that the
// command itself could have written.
func TestJobRefusesAnotherRecord(t *testing.T) {
	t.Parallel()
	type record = browsertunnel.TunnelRecord
	for name, tc := range map[string]struct {
		edit   func(r *record)
		change func(t *testing.T, h *jobHome, file string)
	}{
		"for everybody":           {edit: func(r *record) { r.Listen = []string{"*"} }},
		"for everybody as well":   {edit: func(r *record) { r.Listen = append(r.Listen, "::") }},
		"for another machine":     {edit: func(r *record) { r.Listen = []string{"192.0.2.1"} }},
		"for nobody":              {edit: func(r *record) { r.Listen = nil }},
		"to another machine":      {edit: func(r *record) { r.Target = "192.0.2.1" }},
		"with an option":          {edit: func(r *record) { r.Alias = "-oProxyCommand=id" }},
		"of another port":         {edit: func(r *record) { r.Port++ }},
		"of a port of the system": {edit: func(r *record) { r.Port = 22 }},
		"of another job":          {edit: func(r *record) { r.JobName = "wskit-tunnel-1" }},
		"of another version":      {edit: func(r *record) { r.SchemaVersion = 2 }},
		"without a time limit":    {edit: func(r *record) { r.Deadline = time.Time{} }},
		"after its time limit":    {edit: func(r *record) { r.Deadline = time.Now().Add(-time.Second) }},
		"for more than an hour":   {edit: func(r *record) { r.Deadline = time.Now().Add(2 * time.Hour) }},
		"with a damaged variable": {edit: func(r *record) { r.Env = append(r.Env, "PATH") }},
		"that is damaged":         {change: func(_ *testing.T, _ *jobHome, file string) { writeRecord(file, "no") }},
		"that is not there":       {change: func(_ *testing.T, _ *jobHome, file string) { _ = os.Remove(file) }},
		"that is a link": {change: func(_ *testing.T, h *jobHome, file string) {
			_ = os.Rename(file, h.path("x"))
			_ = os.Symlink("x", file)
		}},
		"in a folder for everyone": {change: func(_ *testing.T, h *jobHome, _ string) { _ = os.Chmod(h.dir, 0o755) }}, //nolint:gosec // that is the fault
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, rec := newJobHome(t, "end", time.Minute)
			if tc.edit != nil {
				tc.edit(&rec)
			}
			file := h.write(rec)
			if tc.change != nil {
				tc.change(t, h, file)
			}
			if err := h.job.Run(t.Context(), file); err == nil {
				t.Error("the job accepted it")
			}
			if exists(h.path("started")) || exists(h.path("tunnel-8420.ack.json")) {
				t.Error("the job started ssh or confirmed the tunnel")
			}
		})
	}
	h, _ := newJobHome(t, "end", time.Minute)
	if err := h.job.Run(t.Context(), "tunnel-8420.json"); !errors.Is(err, browsertunnel.ErrInvalidConfig) {
		t.Errorf("a path that is not absolute: %v", err)
	}
}

func TestEnvForSSHHoldsOnlyWhatSSHNeeds(t *testing.T) {
	t.Parallel()
	got := browsertunnel.EnvForSSH(func(key string) string {
		return map[string]string{"HOME": "/home/lab", "SSH_AUTH_SOCK": "/run/agent", "TOKEN": "secret", "LANG": "C\nX=1"}[key]
	})
	if strings.Join(got, " ") != "HOME=/home/lab SSH_AUTH_SOCK=/run/agent" {
		t.Errorf("ssh gets %q", got)
	}
}
