package darwin

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestFix5_H6ZeroStartAndIncompleteCommandFailClosed proves TSK-045 H6:
//  1. Zero start timestamps (both zero time.Time{} and RFC3339 0001-01-01T00:00:00Z)
//     are rejected at ValidateTrackedJob and fail closed at MatchesTrackedJob.
//  2. Same executable basename with a different start time or missing expected
//     arguments fails closed at MatchesTrackedJob.
//  3. SignalJobStopper.Stop sends zero signals on initial mismatch for each case,
//     and never escalates to SIGKILL when revalidation before escalation detects
//     a different start time, zero start time, or incomplete live command.
//  4. PressureRunner.Enforce records zero false stop events and zero signals on
//     invalid or mismatched identities.
func TestFix5_H6ZeroStartAndIncompleteCommandFailClosed(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	rfcZero, err := time.Parse(time.RFC3339, "0001-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}

	// 1. ValidateTrackedJob must reject zero start times.
	for name, ts := range map[string]time.Time{
		"zero time value":     {},
		"RFC3339 zero time":   rfcZero,
		"non-UTC year 1 zero": time.Date(1, 1, 1, 0, 0, 0, 0, time.FixedZone("UTC+2", 2*3600)),
	} {
		job := TrackedJob{
			JobID:         "job-zero-" + name,
			PID:           7001,
			StartedAt:     ts,
			Command:       "go test ./...",
			ResumeCommand: "agentctl attach agent-01 s1",
		}
		if err := ValidateTrackedJob(job); !errors.Is(err, ErrInvalidTrackedJob) {
			t.Errorf("ValidateTrackedJob(%s) = %v, want ErrInvalidTrackedJob", name, err)
		}
	}

	// 2. MatchesTrackedJob must fail closed on zero start, different start with
	//    same executable, and bare/incomplete live commands.
	validJob := TrackedJob{
		JobID:         "job-valid",
		PID:           7002,
		StartedAt:     t0,
		Command:       "go test -race ./...",
		ResumeCommand: "agentctl attach agent-01 s1",
	}
	zeroJob := validJob
	zeroJob.StartedAt = rfcZero

	matchNegatives := []struct {
		name string
		live ProcessIdentity
		job  TrackedJob
	}{
		{
			name: "zero tracked start time with matching command",
			live: ProcessIdentity{PID: 7002, StartedAt: t0, Command: "/usr/local/go/bin/go test -race ./..."},
			job:  zeroJob,
		},
		{
			name: "zero live start time",
			live: ProcessIdentity{PID: 7002, StartedAt: time.Time{}, Command: "/usr/local/go/bin/go test -race ./..."},
			job:  validJob,
		},
		{
			name: "same executable and args with different start time",
			live: ProcessIdentity{PID: 7002, StartedAt: t0.Add(30 * time.Second), Command: "/usr/local/go/bin/go test -race ./..."},
			job:  validJob,
		},
		{
			name: "bare executable when tracked command has arguments",
			live: ProcessIdentity{PID: 7002, StartedAt: t0, Command: "/usr/local/go/bin/go"},
			job:  validJob,
		},
		{
			name: "incomplete live arguments",
			live: ProcessIdentity{PID: 7002, StartedAt: t0, Command: "/usr/local/go/bin/go test"},
			job:  validJob,
		},
	}
	for _, tc := range matchNegatives {
		t.Run("match_"+tc.name, func(t *testing.T) {
			t.Parallel()
			if MatchesTrackedJob(tc.live, tc.job) {
				t.Fatalf("MatchesTrackedJob(%+v, %+v) = true, want false", tc.live, tc.job)
			}

			// Initial mismatch in SignalJobStopper.Stop -> zero signals, ErrStaleTrackedJob.
			var sigs []unix.Signal
			stopper := SignalJobStopper{
				GracePeriod: 10 * time.Millisecond,
				Lookup: fakeLookupFunc(func(_ context.Context, _ int) (ProcessIdentity, bool, error) {
					return tc.live, true, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					sigs = append(sigs, sig)
					return nil
				},
			}
			if err := stopper.Stop(t.Context(), tc.job); !errors.Is(err, ErrStaleTrackedJob) {
				t.Fatalf("Stop(%s) = %v, want ErrStaleTrackedJob", tc.name, err)
			}
			if len(sigs) != 0 {
				t.Fatalf("Stop(%s) sent signals %v, want 0 signals", tc.name, sigs)
			}

			// PressureRunner.Enforce -> zero signals and zero stop events.
			onStop := 0
			runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopper)
			runner.OnStop = func(context.Context, StopEvent) error {
				onStop++
				return nil
			}
			ev, err := runner.Enforce(t.Context(), []TrackedJob{tc.job})
			if tc.job.StartedAt.IsZero() {
				if !errors.Is(err, ErrInvalidTrackedJob) {
					t.Fatalf("Enforce(zero start) err = %v, want ErrInvalidTrackedJob", err)
				}
			} else if err != nil {
				t.Fatalf("Enforce(%s) unexpected err = %v", tc.name, err)
			}
			if ev != nil || onStop != 0 || len(sigs) != 0 {
				t.Fatalf("Enforce(%s) produced ev=%+v onStop=%d sigs=%v, want nil/0/0", tc.name, ev, onStop, sigs)
			}
		})
	}

	// 3. Revalidation before SIGKILL escalation: starts matching on SIGTERM, then
	//    PID changes to same executable with different start (>2s recycled PID),
	//    zero start, or bare command before escalation -> MUST send ONLY SIGTERM,
	//    NEVER SIGKILL. Recycled PID (>2s) returns nil; unverified/drifted live
	//    identity returns ErrStopUnconfirmed (TSK-045 M15).
	escalationCases := []struct {
		name            string
		afterLive       ProcessIdentity
		wantUnconfirmed bool
	}{
		{
			name:            "same executable different start before SIGKILL",
			afterLive:       ProcessIdentity{PID: 7002, StartedAt: t0.Add(10 * time.Second), Command: "/usr/local/go/bin/go test -race ./..."},
			wantUnconfirmed: false,
		},
		{
			name:            "zero live start before SIGKILL",
			afterLive:       ProcessIdentity{PID: 7002, StartedAt: time.Time{}, Command: "/usr/local/go/bin/go test -race ./..."},
			wantUnconfirmed: true,
		},
		{
			name:            "bare executable before SIGKILL",
			afterLive:       ProcessIdentity{PID: 7002, StartedAt: t0, Command: "/usr/local/go/bin/go"},
			wantUnconfirmed: true,
		},
	}
	for _, tc := range escalationCases {
		t.Run("escalation_"+tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			var sigs []unix.Signal
			stopper := SignalJobStopper{
				GracePeriod: 15 * time.Millisecond,
				Lookup: fakeLookupFunc(func(_ context.Context, _ int) (ProcessIdentity, bool, error) {
					calls++
					if calls == 1 {
						return ProcessIdentity{
							PID:       7002,
							StartedAt: t0,
							Command:   "/usr/local/go/bin/go test -race ./...",
						}, true, nil
					}
					return tc.afterLive, true, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					sigs = append(sigs, sig)
					return nil
				},
			}
			err := stopper.Stop(t.Context(), validJob)
			if tc.wantUnconfirmed {
				if !errors.Is(err, ErrStopUnconfirmed) {
					t.Fatalf("Stop(%s) = %v, want ErrStopUnconfirmed", tc.name, err)
				}
			} else if err != nil {
				t.Fatalf("Stop(%s) = %v, want nil", tc.name, err)
			}
			if len(sigs) != 1 || sigs[0] != unix.SIGTERM {
				t.Fatalf("Stop(%s) signals = %v, want [SIGTERM] only (no SIGKILL)", tc.name, sigs)
			}
		})
	}
}

// TestFix5_B5SelectTargetAndEnforceApproved proves TSK-045 B5 at the darwin
// package layer: SelectTarget and EnforceApproved share read-only identity
// selection, bind enforcement to JobIdentityDigest, and never fall back to a
// different PID if the approved target becomes stale before signalling.
func TestFix5_B5SelectTargetAndEnforceApproved(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	older := TrackedJob{
		JobID:         "job-old",
		PID:           4001,
		StartedAt:     t0,
		Command:       "cargo build",
		SessionID:     "s-old",
		ResumeCommand: "agentctl attach agent-01 s-old",
	}
	newer := TrackedJob{
		JobID:         "job-new",
		PID:           4002,
		StartedAt:     t0.Add(time.Minute),
		Command:       "go test ./...",
		SessionID:     "s-new",
		ResumeCommand: "agentctl attach agent-01 s-new",
	}

	// Race between SelectNewestVerifiedJob and SignalJobStopper.Stop:
	// First lookup (select) sees newer live; second lookup (inside Stop) sees
	// newer exited while older is still live. EnforceApproved MUST return
	// ErrApprovalTargetStale and MUST NOT signal older (4001)!
	newerLookupCount := 0
	var signalled []int
	stopper := SignalJobStopper{
		GracePeriod: 10 * time.Millisecond,
		Lookup: fakeLookupFunc(func(_ context.Context, pid int) (ProcessIdentity, bool, error) {
			if pid == newer.PID {
				newerLookupCount++
				if newerLookupCount == 1 {
					return ProcessIdentity{PID: pid, StartedAt: newer.StartedAt, Command: "/usr/local/go/bin/go test ./..."}, true, nil
				}
				return ProcessIdentity{}, false, nil
			}
			if pid == older.PID {
				return ProcessIdentity{PID: pid, StartedAt: older.StartedAt, Command: "/opt/cargo/bin/cargo build"}, true, nil
			}
			return ProcessIdentity{}, false, nil
		}),
		Signal: func(pid int, _ unix.Signal) error {
			signalled = append(signalled, pid)
			return nil
		},
	}
	runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopper)
	approvedNew := newer
	approvedNew.Observed = &ProcessIdentity{
		PID:       newer.PID,
		StartedAt: newer.StartedAt,
		Command:   "/usr/local/go/bin/go test ./...",
	}
	digestNew := JobIdentityDigest(approvedNew)
	ev, err := runner.EnforceApproved(t.Context(), []TrackedJob{older, newer}, digestNew)
	if !errors.Is(err, ErrApprovalTargetStale) {
		t.Fatalf("EnforceApproved(raced stale) err = %v, want ErrApprovalTargetStale", err)
	}
	if ev != nil || len(signalled) != 0 {
		t.Fatalf("EnforceApproved(raced stale) produced ev=%+v signalled=%v, want nil/empty", ev, signalled)
	}
}
