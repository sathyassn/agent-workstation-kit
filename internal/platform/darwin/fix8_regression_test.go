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

// TestFix8_M15TemporaryIdentityDriftWithholdsSIGKILL proves TSK-045 M15
// follow-up: any observed identity mismatch during the post-SIGTERM grace
// period is remembered throughout the grace window, so a drift-then-match
// sequence where the PID stays live must withhold SIGKILL, return
// ErrStopUnconfirmed, and emit zero confirmed StopEvents or OnStop calls,
// alongside persistent drift and disappearance controls.
func TestFix8_M15TemporaryIdentityDriftWithholdsSIGKILL(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	job := TrackedJob{
		JobID:         "job-m15-fix8",
		PID:           8606,
		StartedAt:     t0,
		Command:       "go test",
		SessionID:     "sess-m15-fix8",
		ResumeCommand: "agentctl attach agent-01 sess-m15-fix8",
	}
	initial := ProcessIdentity{PID: 8606, StartedAt: t0, Command: "/usr/local/go/bin/go test"}
	drifted := ProcessIdentity{PID: 8606, StartedAt: t0, Command: "/usr/local/go/bin/go test ./extra"}

	prevRunner := NewPressureRunner(fakePressureSource{level: PressureCritical}, SignalJobStopper{
		Lookup: fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
			return initial, true, nil
		}),
	})
	_, sel, err := prevRunner.SelectTarget(t.Context(), []TrackedJob{job})
	if err != nil || sel == nil {
		t.Fatalf("SelectTarget: sel=%+v err=%v", sel, err)
	}
	digest := JobIdentityDigest(*sel)

	// 1. Drift-then-match: first post-SIGTERM lookup returns extra argument,
	//    every later lookup returns the original command. Still alive at grace
	//    expiry -> SIGTERM only, 0 SIGKILL, ErrStopUnconfirmed, 0 StopEvent.
	t.Run("temporary_drift_then_match_withholds_sigkill", func(t *testing.T) {
		t.Parallel()
		sentTerm := false
		postTermLookups := 0
		var sigs []unix.Signal
		onStopCalls := 0
		runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, SignalJobStopper{
			GracePeriod: 60 * time.Millisecond,
			Lookup: fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
				if !sentTerm {
					return initial, true, nil
				}
				postTermLookups++
				if postTermLookups == 1 {
					return drifted, true, nil
				}
				return initial, true, nil
			}),
			Signal: func(_ int, sig unix.Signal) error {
				sigs = append(sigs, sig)
				if sig == unix.SIGTERM {
					sentTerm = true
				}
				return nil
			},
		})
		runner.OnStop = func(context.Context, StopEvent) error {
			onStopCalls++
			return nil
		}
		out, enforceErr := runner.EnforceApprovedOutcome(t.Context(), []TrackedJob{job}, digest)
		if !errors.Is(enforceErr, ErrStopUnconfirmed) {
			t.Fatalf("temporary drift err = %v, want ErrStopUnconfirmed (lookups=%d sigs=%v)", enforceErr, postTermLookups, sigs)
		}
		if !out.StopUnconfirmed || out.StopEvent != nil || onStopCalls != 0 {
			t.Fatalf("temporary drift outcome = %+v onStop=%d, want StopUnconfirmed=true StopEvent=nil onStop=0", out, onStopCalls)
		}
		if len(sigs) != 1 || sigs[0] != unix.SIGTERM {
			t.Fatalf("temporary drift sigs = %v, want [SIGTERM] only", sigs)
		}
		if postTermLookups < 2 {
			t.Fatalf("expected >= 2 post-TERM lookups to exercise drift-then-match, got %d", postTermLookups)
		}
	})

	// 2. Persistent drift control: SIGTERM only, ErrStopUnconfirmed, 0 StopEvent.
	t.Run("persistent_drift_control", func(t *testing.T) {
		t.Parallel()
		sentTerm := false
		var sigs []unix.Signal
		onStopCalls := 0
		runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, SignalJobStopper{
			GracePeriod: 30 * time.Millisecond,
			Lookup: fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
				if !sentTerm {
					return initial, true, nil
				}
				return drifted, true, nil
			}),
			Signal: func(_ int, sig unix.Signal) error {
				sigs = append(sigs, sig)
				if sig == unix.SIGTERM {
					sentTerm = true
				}
				return nil
			},
		})
		runner.OnStop = func(context.Context, StopEvent) error {
			onStopCalls++
			return nil
		}
		out, enforceErr := runner.EnforceApprovedOutcome(t.Context(), []TrackedJob{job}, digest)
		if !errors.Is(enforceErr, ErrStopUnconfirmed) || !out.StopUnconfirmed || out.StopEvent != nil || onStopCalls != 0 {
			t.Fatalf("persistent drift = (%+v, %v, onStop=%d), want ErrStopUnconfirmed/nil/0", out, enforceErr, onStopCalls)
		}
		if len(sigs) != 1 || sigs[0] != unix.SIGTERM {
			t.Fatalf("persistent drift sigs = %v, want [SIGTERM] only", sigs)
		}
	})

	// 3. Disappearance control (including after temporary drift): confirmed exit, 1 StopEvent.
	t.Run("disappearance_control", func(t *testing.T) {
		t.Parallel()
		sentTerm := false
		postTermLookups := 0
		var sigs []unix.Signal
		onStopCalls := 0
		runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, SignalJobStopper{
			GracePeriod: 60 * time.Millisecond,
			Lookup: fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
				if !sentTerm {
					return initial, true, nil
				}
				postTermLookups++
				if postTermLookups == 1 {
					return drifted, true, nil
				}
				return ProcessIdentity{}, false, nil
			}),
			Signal: func(_ int, sig unix.Signal) error {
				sigs = append(sigs, sig)
				if sig == unix.SIGTERM {
					sentTerm = true
				}
				return nil
			},
		})
		runner.OnStop = func(context.Context, StopEvent) error {
			onStopCalls++
			return nil
		}
		out, enforceErr := runner.EnforceApprovedOutcome(t.Context(), []TrackedJob{job}, digest)
		if enforceErr != nil || out.StopEvent == nil || out.StopUnconfirmed || onStopCalls != 1 {
			t.Fatalf("disappearance control = (%+v, %v, onStop=%d), want confirmed StopEvent", out, enforceErr, onStopCalls)
		}
		if len(sigs) != 1 || sigs[0] != unix.SIGTERM {
			t.Fatalf("disappearance control sigs = %v, want [SIGTERM] only", sigs)
		}
	})
}

type fix8PSRunnerFunc func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error)

func (f fix8PSRunnerFunc) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}

// TestFix8_H7PSLookupOmitsMalformedTimestampInput proves TSK-045 H7 follow-up:
// ParsePSIdentityLine and PSProcessLookup omit raw invalid timestamp input
// (which can carry opaque markers) while retaining ErrInvalidPSOutput, PID,
// and failure category.
func TestFix8_H7PSLookupOmitsMalformedTimestampInput(t *testing.T) {
	t.Parallel()
	const marker = "OPAQUE_REVIEW_MARKER"
	malformed := "bad date now go " + marker + " test"

	_, err := ParsePSIdentityLine(8707, malformed, time.UTC)
	if !errors.Is(err, ErrInvalidPSOutput) {
		t.Fatalf("ParsePSIdentityLine err = %v, want ErrInvalidPSOutput", err)
	}
	if strings.Contains(err.Error(), marker) {
		t.Fatalf("ParsePSIdentityLine err leaked raw input marker: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "8707") {
		t.Fatalf("ParsePSIdentityLine err missing PID 8707: %q", err.Error())
	}

	lookup := PSProcessLookup{
		Runner: fix8PSRunnerFunc(func(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
			return platform.ExecResult{ExitCode: 0, Stdout: malformed + "\n"}, nil
		}),
	}
	_, _, lookupErr := lookup.Lookup(t.Context(), 8707)
	if !errors.Is(lookupErr, ErrInvalidPSOutput) {
		t.Fatalf("PSProcessLookup.Lookup err = %v, want ErrInvalidPSOutput", lookupErr)
	}
	if strings.Contains(lookupErr.Error(), marker) {
		t.Fatalf("PSProcessLookup.Lookup err leaked raw input marker: %q", lookupErr.Error())
	}
	if !strings.Contains(lookupErr.Error(), "8707") {
		t.Fatalf("PSProcessLookup.Lookup err missing PID 8707: %q", lookupErr.Error())
	}
}
