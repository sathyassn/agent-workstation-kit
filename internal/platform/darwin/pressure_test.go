package darwin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

type fakePressureSource struct {
	level MemoryPressureLevel
	err   error
}

func (f fakePressureSource) Level(context.Context) (MemoryPressureLevel, error) {
	return f.level, f.err
}

type recordingStopper struct {
	stopped []TrackedJob
	err     error
}

func (r *recordingStopper) Stop(_ context.Context, job TrackedJob) error {
	if r.err != nil {
		return r.err
	}
	r.stopped = append(r.stopped, job)
	return nil
}

func TestPressureRunnerAdmitAndStopPolicy(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	older := TrackedJob{
		JobID:         "dev.agent-workstation-kit.job.old",
		Command:       "cargo build",
		PID:           1001,
		StartedAt:     t0,
		SessionID:     "sess-1",
		ResumeCommand: "orca resume sess-1",
	}
	newest := TrackedJob{
		JobID:         "dev.agent-workstation-kit.job.new",
		Command:       "go test -race ./...",
		PID:           2002,
		StartedAt:     t0.Add(2 * time.Minute),
		SessionID:     "sess-2",
		ResumeCommand: "orca resume sess-2",
	}

	// Normal: admits heavy jobs, stops nothing.
	stopper := &recordingStopper{}
	runner := NewPressureRunner(fakePressureSource{level: PressureNormal}, stopper)
	dec, err := runner.Admit(t.Context())
	if err != nil || !dec.Admitted || dec.Level != PressureNormal {
		t.Fatalf("Normal admit = %+v (%v)", dec, err)
	}
	if ev, err := runner.Enforce(t.Context(), []TrackedJob{older, newest}); err != nil || ev != nil || len(stopper.stopped) != 0 {
		t.Fatalf("Normal enforce stopped something: ev=%+v err=%v stopped=%v", ev, err, stopper.stopped)
	}

	// Warn: stops admitting new heavy jobs, stops nothing running.
	runner = NewPressureRunner(fakePressureSource{level: PressureWarn}, stopper)
	dec, err = runner.Admit(t.Context())
	if err != nil || dec.Admitted || dec.Level != PressureWarn {
		t.Fatalf("Warn admit = %+v (%v)", dec, err)
	}
	if ev, err := runner.Enforce(t.Context(), []TrackedJob{older, newest}); err != nil || ev != nil || len(stopper.stopped) != 0 {
		t.Fatalf("Warn enforce stopped something: ev=%+v err=%v stopped=%v", ev, err, stopper.stopped)
	}

	// Critical: refuses admission and stops the NEWEST heavy job, returning a StopEvent with resume command.
	runner = NewPressureRunner(fakePressureSource{level: PressureCritical}, stopper)
	runner.Now = func() time.Time { return t0.Add(5 * time.Minute) }
	dec, err = runner.Admit(t.Context())
	if err != nil || dec.Admitted || dec.Level != PressureCritical {
		t.Fatalf("Critical admit = %+v (%v)", dec, err)
	}
	ev, err := runner.Enforce(t.Context(), []TrackedJob{older, newest})
	if err != nil {
		t.Fatalf("Critical enforce err: %v", err)
	}
	if ev == nil {
		t.Fatalf("Critical enforce returned nil StopEvent")
	}
	if len(stopper.stopped) != 1 || stopper.stopped[0].JobID != newest.JobID {
		t.Fatalf("stopped = %+v, want newest job %q", stopper.stopped, newest.JobID)
	}
	if ev.JobID != newest.JobID || ev.Command != newest.Command || ev.ResumeCommand != newest.ResumeCommand || !strings.Contains(ev.Reason, "critical") {
		t.Fatalf("unexpected StopEvent: %+v", ev)
	}
}

func TestParsePSRSSBytesApproximate(t *testing.T) {
	t.Parallel()
	// ps -axo rss= reports KiB per process.
	raw := "  102400\n  204800\n  51200\n"
	got, err := ParsePSRSSBytes(raw)
	if err != nil {
		t.Fatalf("ParsePSRSSBytes: %v", err)
	}
	want := uint64((102400 + 204800 + 51200) * 1024)
	if got != want {
		t.Fatalf("ParsePSRSSBytes = %d, want %d", got, want)
	}
	reading := ApproximateBaseline([]uint64{got})
	if !reading.Approximate || len(reading.Samples) != 1 || reading.Samples[0] != want {
		t.Fatalf("unexpected ApproximateBaseline: %+v", reading)
	}
}

func TestParseNonAgentPSRSSBytesFiltersAgentTree(t *testing.T) {
	t.Parallel()
	// Mixed macOS workload: WindowServer + browser + editor (non-agent),
	// plus an agent CLI (pid 500) spawning a compiler (pid 501) and test
	// runner (pid 502), plus a separate-UID agent worker (uid 502, pid 600).
	clis := platform.RegisteredAgentCLIs()
	if len(clis) == 0 {
		t.Fatal("RegisteredAgentCLIs returned empty list")
	}
	cliA := clis[0]
	raw := strings.Join([]string{
		"100 1 501 524288 WindowServer /System/Library/PrivateFrameworks/SkyLight.framework/Resources/WindowServer",
		"200 1 501 1048576 Safari /Applications/Safari.app/Contents/MacOS/Safari",
		"300 1 501 524288 Terminal /System/Applications/Utilities/Terminal.app/Contents/MacOS/Terminal",
		"500 300 501 262144 " + cliA + " /opt/homebrew/bin/" + cliA,
		"501 500 501 2097152 go go test -race ./...",
		"502 501 501 4194304 compile /usr/local/go/pkg/tool/darwin_arm64/compile",
		"600 1 502 1048576 node /srv/work/worker.js",
	}, "\n")

	agentUID := 502
	got, err := ParseNonAgentPSRSSBytes(raw, NonAgentPSFilter{AgentUID: &agentUID})
	if err != nil {
		t.Fatalf("ParseNonAgentPSRSSBytes: %v", err)
	}
	// Only WindowServer (524288) + Safari (1048576) + Terminal (524288) = 2097152 KiB = 2 GiB.
	const want uint64 = (524288 + 1048576 + 524288) * 1024
	if got != want {
		t.Fatalf("ParseNonAgentPSRSSBytes = %d, want %d (must exclude agent CLI, child jobs, and agent UID)", got, want)
	}
}

func TestPressureRunnerOnStopHookInvokedAtCritical(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	stopper := &recordingStopper{}
	var reported []StopEvent
	runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopper)
	runner.Now = func() time.Time { return t0 }
	runner.OnStop = func(_ context.Context, ev StopEvent) error {
		reported = append(reported, ev)
		return nil
	}
	jobs := []TrackedJob{{
		JobID:         "dev.agent-workstation-kit.job.1",
		Command:       "go test ./...",
		PID:           4444,
		StartedAt:     t0,
		SessionID:     "sess-mac-1",
		ResumeCommand: "orca resume sess-mac-1",
	}}
	ev, err := runner.Enforce(t.Context(), jobs)
	if err != nil || ev == nil {
		t.Fatalf("Enforce = %+v (%v)", ev, err)
	}
	if len(reported) != 1 || reported[0].JobID != ev.JobID || reported[0].ResumeCommand != "orca resume sess-mac-1" {
		t.Fatalf("OnStop reported = %+v, want 1 event matching %+v", reported, ev)
	}
}

type fakeLookupFunc func(ctx context.Context, pid int) (ProcessIdentity, bool, error)

func (f fakeLookupFunc) Lookup(ctx context.Context, pid int) (ProcessIdentity, bool, error) {
	return f(ctx, pid)
}

type fakeRunnerFunc func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error)

func (f fakeRunnerFunc) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}

// TestFix4_H6SignalJobStopperIdentityAndReuseSafety proves TSK-045 H6:
// SignalJobStopper verifies PID identity before SIGTERM and again before SIGKILL
// escalation, refuses absent or reused PIDs without signalling an unrelated
// process, and PressureRunner.Enforce records zero false stop events when all
// tracked PIDs are stale.
func TestFix4_H6SignalJobStopperIdentityAndReuseSafety(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	job := TrackedJob{
		JobID:         "job-1",
		Command:       "go test ./...",
		PID:           5555,
		StartedAt:     t0,
		SessionID:     "sess-1",
		ResumeCommand: "orca resume sess-1",
	}

	// 1. Absent PID before SIGTERM -> zero signals, ErrStaleTrackedJob.
	var sigsAbsent []unix.Signal
	stopperAbsent := SignalJobStopper{
		GracePeriod: 10 * time.Millisecond,
		Lookup: fakeLookupFunc(func(_ context.Context, _ int) (ProcessIdentity, bool, error) {
			return ProcessIdentity{}, false, nil
		}),
		Signal: func(_ int, sig unix.Signal) error {
			sigsAbsent = append(sigsAbsent, sig)
			return nil
		},
	}
	if err := stopperAbsent.Stop(t.Context(), job); !errors.Is(err, ErrStaleTrackedJob) {
		t.Fatalf("Stop(absent pid) = %v, want ErrStaleTrackedJob", err)
	}
	if len(sigsAbsent) != 0 {
		t.Fatalf("Stop(absent pid) sent signals %v, want none", sigsAbsent)
	}

	// 2. Reused PID (different start time / unrelated command) before SIGTERM -> zero signals.
	var sigsReused []unix.Signal
	stopperReused := SignalJobStopper{
		GracePeriod: 10 * time.Millisecond,
		Lookup: fakeLookupFunc(func(_ context.Context, pid int) (ProcessIdentity, bool, error) {
			return ProcessIdentity{
				PID:       pid,
				StartedAt: t0.Add(5 * time.Minute),
				Command:   "/Applications/Safari.app/Contents/MacOS/Safari",
			}, true, nil
		}),
		Signal: func(_ int, sig unix.Signal) error {
			sigsReused = append(sigsReused, sig)
			return nil
		},
	}
	if err := stopperReused.Stop(t.Context(), job); !errors.Is(err, ErrStaleTrackedJob) {
		t.Fatalf("Stop(reused pid) = %v, want ErrStaleTrackedJob", err)
	}
	if len(sigsReused) != 0 {
		t.Fatalf("Stop(reused pid) sent signals %v, want none", sigsReused)
	}

	// 3. Valid PID at SIGTERM, then PID is replaced by an unrelated process during
	//    the grace period -> receives ONLY SIGTERM, NEVER escalates SIGKILL!
	var sigsGrace []unix.Signal
	lookupCalls := 0
	stopperGrace := SignalJobStopper{
		GracePeriod: 15 * time.Millisecond,
		Lookup: fakeLookupFunc(func(_ context.Context, pid int) (ProcessIdentity, bool, error) {
			lookupCalls++
			if lookupCalls == 1 {
				return ProcessIdentity{
					PID:       pid,
					StartedAt: t0,
					Command:   "/usr/local/go/bin/go test ./...",
				}, true, nil
			}
			// PID was recycled by an unrelated process before SIGKILL escalation.
			return ProcessIdentity{
				PID:       pid,
				StartedAt: t0.Add(30 * time.Second),
				Command:   "/usr/bin/python3 unrelated.py",
			}, true, nil
		}),
		Signal: func(_ int, sig unix.Signal) error {
			sigsGrace = append(sigsGrace, sig)
			return nil
		},
	}
	if err := stopperGrace.Stop(t.Context(), job); err != nil {
		t.Fatalf("Stop(reused during grace) = %v, want nil", err)
	}
	if len(sigsGrace) != 1 || sigsGrace[0] != unix.SIGTERM {
		t.Fatalf("Stop(reused during grace) signals = %v, want [SIGTERM] only (no SIGKILL)", sigsGrace)
	}

	// 4. PressureRunner.Enforce with all stale tracked jobs -> returns (nil, nil)
	//    and invokes OnStop zero times (no false stop event!).
	var onStopCalls int
	runnerAllStale := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopperReused)
	runnerAllStale.OnStop = func(context.Context, StopEvent) error {
		onStopCalls++
		return nil
	}
	if ev, err := runnerAllStale.Enforce(t.Context(), []TrackedJob{job}); err != nil || ev != nil || onStopCalls != 0 {
		t.Fatalf("Enforce(all stale) = (%+v, %v, onStop=%d), want (nil, nil, 0)", ev, err, onStopCalls)
	}

	// 5. PressureRunner.Enforce skips stale newest job and stops live older job.
	older := TrackedJob{
		JobID:         "job-older",
		Command:       "cargo build",
		PID:           4444,
		StartedAt:     t0.Add(-2 * time.Minute),
		SessionID:     "sess-old",
		ResumeCommand: "orca resume sess-old",
	}
	olderAlive := true
	var sigsMixed []unix.Signal
	stopperMixed := SignalJobStopper{
		GracePeriod: 10 * time.Millisecond,
		Lookup: fakeLookupFunc(func(_ context.Context, pid int) (ProcessIdentity, bool, error) {
			if pid == older.PID && olderAlive {
				return ProcessIdentity{PID: pid, StartedAt: older.StartedAt, Command: "/opt/cargo/bin/cargo build"}, true, nil
			}
			return ProcessIdentity{}, false, nil
		}),
		Signal: func(_ int, sig unix.Signal) error {
			sigsMixed = append(sigsMixed, sig)
			if sig == unix.SIGTERM {
				olderAlive = false
			}
			return nil
		},
	}
	runnerMixed := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopperMixed)
	ev, err := runnerMixed.Enforce(t.Context(), []TrackedJob{older, job})
	if err != nil || ev == nil || ev.JobID != older.JobID || len(sigsMixed) != 1 || sigsMixed[0] != unix.SIGTERM {
		t.Fatalf("Enforce(stale newest + live older) = (%+v, %v, sigs=%v), want job-older stopped", ev, err, sigsMixed)
	}

	// 6. ParsePSIdentityLine parses LC_ALL=C ps lstart + command line cleanly.
	ident, err := ParsePSIdentityLine(5555, "Sat Dec 19 10:00:00 2026 /usr/local/go/bin/go test ./...", time.UTC)
	if err != nil {
		t.Fatalf("ParsePSIdentityLine: %v", err)
	}
	if !MatchesTrackedJob(ident, job) {
		t.Fatalf("MatchesTrackedJob(%+v, %+v) = false, want true", ident, job)
	}
}

// TestFix4_M5ValidateTrackedJobRequiresResumeAndIdentity proves TSK-045 M5 on macOS.
func TestFix4_M5ValidateTrackedJobRequiresResumeAndIdentity(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		job  TrackedJob
	}{
		{"empty resume", TrackedJob{JobID: "j1", PID: 10, StartedAt: t0, Command: "go test"}},
		{"whitespace resume", TrackedJob{JobID: "j1", PID: 10, StartedAt: t0, Command: "go test", ResumeCommand: "   "}},
		{"empty job id", TrackedJob{PID: 10, StartedAt: t0, Command: "go test", ResumeCommand: "orca resume s1"}},
		{"empty command", TrackedJob{JobID: "j1", PID: 10, StartedAt: t0, ResumeCommand: "orca resume s1"}},
		{"zero pid", TrackedJob{JobID: "j1", PID: 0, StartedAt: t0, Command: "go test", ResumeCommand: "orca resume s1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := ValidateTrackedJob(tc.job); !errors.Is(err, ErrInvalidTrackedJob) {
				t.Fatalf("ValidateTrackedJob(%+v) = %v, want ErrInvalidTrackedJob", tc.job, err)
			}
			stopper := &recordingStopper{}
			runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopper)
			if _, err := runner.Enforce(t.Context(), []TrackedJob{tc.job}); !errors.Is(err, ErrInvalidTrackedJob) {
				t.Fatalf("Enforce(%+v) = %v, want ErrInvalidTrackedJob", tc.job, err)
			}
			if len(stopper.stopped) != 0 {
				t.Fatalf("Enforce stopped invalid job %+v", stopper.stopped)
			}
		})
	}
}

// TestFix4_M2ReadTotalRAMBytesFromSysctl proves TSK-045 M2 macOS RAM detection.
func TestFix4_M2ReadTotalRAMBytesFromSysctl(t *testing.T) {
	t.Parallel()
	const want64GiB uint64 = 64 * 1024 * 1024 * 1024
	got, err := ReadTotalRAMBytes(t.Context(), fakeRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		if len(spec.Argv) != 3 || spec.Argv[1] != "-n" || spec.Argv[2] != "hw.memsize" {
			t.Fatalf("unexpected sysctl argv: %v", spec.Argv)
		}
		return platform.ExecResult{ExitCode: 0, Stdout: "68719476736\n"}, nil
	}), "/usr/sbin/sysctl")
	if err != nil || got != want64GiB {
		t.Fatalf("ReadTotalRAMBytes = (%d, %v), want (%d, nil)", got, err, want64GiB)
	}

	if _, err := ReadTotalRAMBytes(t.Context(), fakeRunnerFunc(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
		return platform.ExecResult{ExitCode: 1, Stderr: "sysctl failed"}, nil
	}), "/usr/sbin/sysctl"); !errors.Is(err, ErrInvalidRAMReading) {
		t.Fatalf("ReadTotalRAMBytes(error) = %v, want ErrInvalidRAMReading", err)
	}
}
