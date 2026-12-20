package darwin

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestFix6_B5ApprovalBindsObservedIdentityAcrossPreviewApplyAndSignals proves
// TSK-045 B5: preview approval binds the verified live start timestamp and
// complete observed command line (never just the tracked record), and both
// apply-time validation and per-signal verification reject even a 1-second
// start-time drift or extra command arguments.
func TestFix6_B5ApprovalBindsObservedIdentityAcrossPreviewApplyAndSignals(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	tracked := TrackedJob{
		JobID:         "job-b5",
		PID:           8101,
		StartedAt:     t0,
		Command:       "go test",
		SessionID:     "sess-b5",
		ResumeCommand: "agentctl attach agent-01 sess-b5",
	}
	previewLive := ProcessIdentity{
		PID:       8101,
		StartedAt: t0,
		Command:   "/usr/local/go/bin/go test",
	}

	previewRunner := NewPressureRunner(fakePressureSource{level: PressureCritical}, SignalJobStopper{
		Lookup: fakeLookupFunc(func(_ context.Context, pid int) (ProcessIdentity, bool, error) {
			if pid == tracked.PID {
				return previewLive, true, nil
			}
			return ProcessIdentity{}, false, nil
		}),
	})
	dec, selected, err := previewRunner.SelectTarget(t.Context(), []TrackedJob{tracked})
	if err != nil || dec.Level != PressureCritical || selected == nil {
		t.Fatalf("SelectTarget(preview) = (%+v, %+v, %v), want critical selected target", dec, selected, err)
	}
	approvedDigest := JobIdentityDigest(*selected)

	driftCases := []struct {
		name  string
		drift ProcessIdentity
	}{
		{
			name:  "start_time_plus_1s",
			drift: ProcessIdentity{PID: 8101, StartedAt: t0.Add(time.Second), Command: "/usr/local/go/bin/go test"},
		},
		{
			name:  "extra_command_argument",
			drift: ProcessIdentity{PID: 8101, StartedAt: t0, Command: "/usr/local/go/bin/go test ./other"},
		},
		{
			name:  "different_executable_path_same_basename",
			drift: ProcessIdentity{PID: 8101, StartedAt: t0, Command: "/tmp/alt/go test"},
		},
	}

	// 1. Drift between preview and apply: EnforceApproved MUST refuse with zero
	//    signals and zero stop events.
	for _, tc := range driftCases {
		t.Run("between_preview_and_apply_"+tc.name, func(t *testing.T) {
			t.Parallel()
			var sigs []unix.Signal
			onStop := 0
			stopper := SignalJobStopper{
				GracePeriod: 10 * time.Millisecond,
				Lookup: fakeLookupFunc(func(_ context.Context, pid int) (ProcessIdentity, bool, error) {
					if pid == tracked.PID {
						return tc.drift, true, nil
					}
					return ProcessIdentity{}, false, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					sigs = append(sigs, sig)
					return nil
				},
			}
			runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopper)
			runner.OnStop = func(context.Context, StopEvent) error {
				onStop++
				return nil
			}
			ev, enforceErr := runner.EnforceApproved(t.Context(), []TrackedJob{tracked}, approvedDigest)
			if !errors.Is(enforceErr, ErrApprovalMismatch) {
				t.Fatalf("EnforceApproved(%s) err = %v, want ErrApprovalMismatch", tc.name, enforceErr)
			}
			if ev != nil || onStop != 0 || len(sigs) != 0 {
				t.Fatalf("EnforceApproved(%s) produced ev=%+v onStop=%d sigs=%v, want nil/0/empty", tc.name, ev, onStop, sigs)
			}
		})
	}

	// 2. Drift between apply selection and pre-SIGTERM check: EnforceApproved
	//    MUST refuse with ErrApprovalTargetStale, zero signals, and zero events.
	for _, tc := range driftCases {
		t.Run("before_sigterm_"+tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			var sigs []unix.Signal
			onStop := 0
			stopper := SignalJobStopper{
				GracePeriod: 10 * time.Millisecond,
				Lookup: fakeLookupFunc(func(_ context.Context, pid int) (ProcessIdentity, bool, error) {
					if pid != tracked.PID {
						return ProcessIdentity{}, false, nil
					}
					calls++
					if calls == 1 {
						return previewLive, true, nil
					}
					return tc.drift, true, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					sigs = append(sigs, sig)
					return nil
				},
			}
			runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopper)
			runner.OnStop = func(context.Context, StopEvent) error {
				onStop++
				return nil
			}
			ev, enforceErr := runner.EnforceApproved(t.Context(), []TrackedJob{tracked}, approvedDigest)
			if !errors.Is(enforceErr, ErrApprovalTargetStale) {
				t.Fatalf("EnforceApproved(before SIGTERM %s) err = %v, want ErrApprovalTargetStale", tc.name, enforceErr)
			}
			if ev != nil || onStop != 0 || len(sigs) != 0 {
				t.Fatalf("EnforceApproved(before SIGTERM %s) produced ev=%+v onStop=%d sigs=%v, want nil/0/empty", tc.name, ev, onStop, sigs)
			}
		})
	}

	// 3. Drift after SIGTERM and before SIGKILL escalation: MUST send only
	//    SIGTERM, NEVER escalate to SIGKILL, and surface ErrStopUnconfirmed
	//    without creating a confirmed StopEvent while the PID stays live (M15).
	for _, tc := range driftCases {
		t.Run("before_sigkill_"+tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			onStop := 0
			var sigs []unix.Signal
			stopper := SignalJobStopper{
				GracePeriod: 15 * time.Millisecond,
				Lookup: fakeLookupFunc(func(_ context.Context, pid int) (ProcessIdentity, bool, error) {
					if pid != tracked.PID {
						return ProcessIdentity{}, false, nil
					}
					calls++
					if calls <= 2 {
						// Call 1 = SelectNewestVerifiedJob, Call 2 = pre-SIGTERM check.
						return previewLive, true, nil
					}
					return tc.drift, true, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					sigs = append(sigs, sig)
					return nil
				},
			}
			runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopper)
			runner.OnStop = func(context.Context, StopEvent) error {
				onStop++
				return nil
			}
			ev, enforceErr := runner.EnforceApproved(t.Context(), []TrackedJob{tracked}, approvedDigest)
			if !errors.Is(enforceErr, ErrStopUnconfirmed) || ev != nil || onStop != 0 {
				t.Fatalf("EnforceApproved(before SIGKILL %s) = (%+v, %v, onStop=%d), want (nil, ErrStopUnconfirmed, 0)", tc.name, ev, enforceErr, onStop)
			}
			if len(sigs) != 1 || sigs[0] != unix.SIGTERM {
				t.Fatalf("EnforceApproved(before SIGKILL %s) signals = %v, want [SIGTERM] only", tc.name, sigs)
			}
		})
	}

	// 4. Positive control: identical live observation succeeds and stops once.
	t.Run("unchanged_identity_succeeds", func(t *testing.T) {
		t.Parallel()
		alive := true
		var sigs []unix.Signal
		stopper := SignalJobStopper{
			GracePeriod: 10 * time.Millisecond,
			Lookup: fakeLookupFunc(func(_ context.Context, pid int) (ProcessIdentity, bool, error) {
				if pid == tracked.PID && alive {
					return previewLive, true, nil
				}
				return ProcessIdentity{}, false, nil
			}),
			Signal: func(_ int, sig unix.Signal) error {
				sigs = append(sigs, sig)
				if sig == unix.SIGTERM {
					alive = false
				}
				return nil
			},
		}
		runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopper)
		ev, enforceErr := runner.EnforceApproved(t.Context(), []TrackedJob{tracked}, approvedDigest)
		if enforceErr != nil || ev == nil {
			t.Fatalf("EnforceApproved(unchanged) = (%+v, %v), want stop event", ev, enforceErr)
		}
		if len(sigs) != 1 || sigs[0] != unix.SIGTERM {
			t.Fatalf("EnforceApproved(unchanged) signals = %v, want [SIGTERM]", sigs)
		}
	})
}

// TestFix6_H6ExtremeStartTimeDifferencesRejectedBothDirections proves TSK-045 H6:
// Start timestamps separated by more than time.Duration's signed range (~292
// years) in either direction must never overflow negation and pass verification.
func TestFix6_H6ExtremeStartTimeDifferencesRejectedBothDirections(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		trackedAt time.Time
		liveAt    time.Time
	}{
		{
			name:      "tracked_400y_future_vs_live_present",
			trackedAt: time.Date(2426, 12, 19, 10, 0, 0, 0, time.UTC),
			liveAt:    now,
		},
		{
			name:      "tracked_400y_past_vs_live_present",
			trackedAt: time.Date(1626, 12, 19, 10, 0, 0, 0, time.UTC),
			liveAt:    now,
		},
		{
			name:      "live_400y_future_vs_tracked_present",
			trackedAt: now,
			liveAt:    time.Date(2426, 12, 19, 10, 0, 0, 0, time.UTC),
		},
		{
			name:      "live_400y_past_vs_tracked_present",
			trackedAt: now,
			liveAt:    time.Date(1626, 12, 19, 10, 0, 0, 0, time.UTC),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			job := TrackedJob{
				JobID:         "job-" + tc.name,
				PID:           8202,
				StartedAt:     tc.trackedAt,
				Command:       "go test ./...",
				SessionID:     "sess-h6",
				ResumeCommand: "agentctl attach agent-01 sess-h6",
			}
			live := ProcessIdentity{
				PID:       job.PID,
				StartedAt: tc.liveAt,
				Command:   "/usr/local/go/bin/go test ./...",
			}
			if MatchesTrackedJob(live, job) {
				t.Fatalf("MatchesTrackedJob(%s) = true, want false", tc.name)
			}

			var sigs []unix.Signal
			onStop := 0
			stopper := SignalJobStopper{
				GracePeriod: 10 * time.Millisecond,
				Lookup: fakeLookupFunc(func(_ context.Context, _ int) (ProcessIdentity, bool, error) {
					return live, true, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					sigs = append(sigs, sig)
					return nil
				},
			}
			runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, stopper)
			runner.OnStop = func(context.Context, StopEvent) error {
				onStop++
				return nil
			}
			if _, sel, err := runner.SelectTarget(t.Context(), []TrackedJob{job}); err != nil || sel != nil {
				t.Fatalf("SelectTarget(%s) = (%+v, %v), want nil target", tc.name, sel, err)
			}
			if ev, err := runner.Enforce(t.Context(), []TrackedJob{job}); err != nil || ev != nil {
				t.Fatalf("Enforce(%s) = (%+v, %v), want (nil, nil)", tc.name, ev, err)
			}
			if len(sigs) != 0 || onStop != 0 {
				t.Fatalf("Enforce(%s) sent sigs=%v onStop=%d, want 0/0", tc.name, sigs, onStop)
			}
		})
	}
}

// TestFix6_M12EnforceApprovedOutcomeSingleDecisionConsistent proves TSK-045 M12
// at the darwin package layer: EnforceApprovedOutcome reads pressure once and
// distinguishes normal/warn recovery from critical no-live-match.
func TestFix6_M12EnforceApprovedOutcomeSingleDecisionConsistent(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	job := TrackedJob{
		JobID:         "job-m12",
		PID:           8303,
		StartedAt:     t0,
		Command:       "go test",
		SessionID:     "sess-m12",
		ResumeCommand: "agentctl attach agent-01 sess-m12",
	}

	// Normal pressure -> NoLiveMatch is false and zero lookups occur.
	lookups := 0
	runnerNorm := NewPressureRunner(fakePressureSource{level: PressureNormal}, SignalJobStopper{
		Lookup: fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
			lookups++
			return ProcessIdentity{}, false, nil
		}),
	})
	outNorm, err := runnerNorm.EnforceApprovedOutcome(t.Context(), []TrackedJob{job}, "")
	if err != nil {
		t.Fatalf("EnforceApprovedOutcome(normal): %v", err)
	}
	if outNorm.Decision.Level != PressureNormal || outNorm.NoLiveMatch || outNorm.StopEvent != nil || lookups != 0 {
		t.Fatalf("EnforceApprovedOutcome(normal) = %+v lookups=%d, want normal/NoLiveMatch=false/lookups=0", outNorm, lookups)
	}

	// Critical pressure with stale job and no approval -> NoLiveMatch is true.
	runnerStale := NewPressureRunner(fakePressureSource{level: PressureCritical}, SignalJobStopper{
		Lookup: fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
			return ProcessIdentity{}, false, nil
		}),
	})
	outStale, err := runnerStale.EnforceApprovedOutcome(t.Context(), []TrackedJob{job}, "")
	if err != nil {
		t.Fatalf("EnforceApprovedOutcome(critical stale): %v", err)
	}
	if outStale.Decision.Level != PressureCritical || !outStale.NoLiveMatch || outStale.StopEvent != nil {
		t.Fatalf("EnforceApprovedOutcome(critical stale) = %+v, want critical/NoLiveMatch=true", outStale)
	}
}
