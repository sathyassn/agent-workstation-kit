package darwin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestFix7_H7DarwinErrorMessagesOmitJobIDAndApprovalDigest proves TSK-045 H7
// at the darwin package layer: lookup errors, stale errors, approval refusals,
// and stop/report errors never echo raw job IDs or supplied approval text while
// preserving PID and actionable diagnostics.
func TestFix7_H7DarwinErrorMessagesOmitJobIDAndApprovalDigest(t *testing.T) {
	t.Parallel()
	synToken := "ghp_" + "ExampleSyntheticToken1234567890"
	altToken := "ghp_" + "SuppliedApprovalSecret99999999"
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	job := TrackedJob{
		JobID:         synToken,
		PID:           8404,
		StartedAt:     t0,
		Command:       "go test",
		SessionID:     "sess-h7",
		ResumeCommand: "agentctl attach agent-01 sess-h7",
	}
	live := ProcessIdentity{PID: 8404, StartedAt: t0, Command: "/usr/local/go/bin/go test"}

	// 1. SelectNewestVerifiedJob lookup error omits JobID, keeps PID.
	_, err := SelectNewestVerifiedJob(t.Context(), fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
		return ProcessIdentity{}, false, errors.New("ps failed")
	}), []TrackedJob{job})
	if err == nil {
		t.Fatalf("SelectNewestVerifiedJob(lookup error) = nil, want error")
	}
	if strings.Contains(err.Error(), synToken) || !strings.Contains(err.Error(), "8404") {
		t.Fatalf("SelectNewestVerifiedJob err = %q, must omit token and retain PID 8404", err.Error())
	}

	// 2. SignalJobStopper stale & lookup errors omit JobID, keep PID.
	stErr := (SignalJobStopper{
		Lookup: fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
			return ProcessIdentity{}, false, nil
		}),
	}).Stop(t.Context(), job)
	if !errors.Is(stErr, ErrStaleTrackedJob) || strings.Contains(stErr.Error(), synToken) || !strings.Contains(stErr.Error(), "8404") {
		t.Fatalf("Stop(stale) err = %q, want ErrStaleTrackedJob without token and with PID 8404", stErr)
	}

	// 3. EnforceApproved mismatch omits BOTH JobID and supplied approval digest.
	runner := NewPressureRunner(fakePressureSource{level: PressureCritical}, SignalJobStopper{
		Lookup: fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
			return live, true, nil
		}),
	})
	_, misErr := runner.EnforceApproved(t.Context(), []TrackedJob{job}, altToken)
	if !errors.Is(misErr, ErrApprovalMismatch) {
		t.Fatalf("EnforceApproved(mismatch) err = %v, want ErrApprovalMismatch", misErr)
	}
	if strings.Contains(misErr.Error(), synToken) || strings.Contains(misErr.Error(), altToken) || !strings.Contains(misErr.Error(), "8404") {
		t.Fatalf("EnforceApproved(mismatch) err = %q, must omit JobID/supplied digest and retain PID 8404", misErr.Error())
	}

	// 4. EnforceApproved stale omits supplied approval digest.
	runnerStale := NewPressureRunner(fakePressureSource{level: PressureCritical}, SignalJobStopper{
		Lookup: fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
			return ProcessIdentity{}, false, nil
		}),
	})
	_, staleErr := runnerStale.EnforceApproved(t.Context(), []TrackedJob{job}, altToken)
	if !errors.Is(staleErr, ErrApprovalTargetStale) {
		t.Fatalf("EnforceApproved(stale) err = %v, want ErrApprovalTargetStale", staleErr)
	}
	if strings.Contains(staleErr.Error(), synToken) || strings.Contains(staleErr.Error(), altToken) {
		t.Fatalf("EnforceApproved(stale) err = %q, must omit JobID and supplied digest", staleErr.Error())
	}
}

// TestFix7_M15UnconfirmedStopAfterCommandDriftVsConfirmedExit proves TSK-045
// M15: when a live process changes its command after SIGTERM and continues
// running, SIGKILL is withheld and ErrStopUnconfirmed is returned without a
// confirmed StopEvent or OnStop callback. When the process disappears after
// SIGTERM, Stop confirms exit and creates the StopEvent.
func TestFix7_M15UnconfirmedStopAfterCommandDriftVsConfirmedExit(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	job := TrackedJob{
		JobID:         "job-m15",
		PID:           8505,
		StartedAt:     t0,
		Command:       "go test",
		SessionID:     "sess-m15",
		ResumeCommand: "agentctl attach agent-01 sess-m15",
	}
	initial := ProcessIdentity{PID: 8505, StartedAt: t0, Command: "/usr/local/go/bin/go test"}
	drifted := ProcessIdentity{PID: 8505, StartedAt: t0, Command: "/usr/local/go/bin/go test ./other"}

	// Obtain approved digest from initial live state.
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

	// 1. Live process drifts command after SIGTERM and stays alive.
	sentTerm := false
	var sigs []unix.Signal
	onStopCalls := 0
	runnerDrift := NewPressureRunner(fakePressureSource{level: PressureCritical}, SignalJobStopper{
		GracePeriod: 20 * time.Millisecond,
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
	runnerDrift.OnStop = func(context.Context, StopEvent) error {
		onStopCalls++
		return nil
	}
	out, enforceErr := runnerDrift.EnforceApprovedOutcome(t.Context(), []TrackedJob{job}, digest)
	if !errors.Is(enforceErr, ErrStopUnconfirmed) {
		t.Fatalf("EnforceApprovedOutcome(command drift) err = %v, want ErrStopUnconfirmed", enforceErr)
	}
	if !out.StopUnconfirmed || out.StopEvent != nil || onStopCalls != 0 {
		t.Fatalf("EnforceApprovedOutcome(command drift) = %+v onStop=%d, want StopUnconfirmed=true StopEvent=nil onStop=0", out, onStopCalls)
	}
	if len(sigs) != 1 || sigs[0] != unix.SIGTERM {
		t.Fatalf("EnforceApprovedOutcome(command drift) sigs = %v, want [SIGTERM] only", sigs)
	}

	// 2. Process disappears after SIGTERM -> confirmed exit, StopEvent created.
	alive := true
	var goneSigs []unix.Signal
	goneOnStop := 0
	runnerGone := NewPressureRunner(fakePressureSource{level: PressureCritical}, SignalJobStopper{
		GracePeriod: 20 * time.Millisecond,
		Lookup: fakeLookupFunc(func(context.Context, int) (ProcessIdentity, bool, error) {
			if alive {
				return initial, true, nil
			}
			return ProcessIdentity{}, false, nil
		}),
		Signal: func(_ int, sig unix.Signal) error {
			goneSigs = append(goneSigs, sig)
			if sig == unix.SIGTERM {
				alive = false
			}
			return nil
		},
	})
	runnerGone.OnStop = func(context.Context, StopEvent) error {
		goneOnStop++
		return nil
	}
	goneOut, goneErr := runnerGone.EnforceApprovedOutcome(t.Context(), []TrackedJob{job}, digest)
	if goneErr != nil || goneOut.StopEvent == nil || goneOut.StopUnconfirmed || goneOnStop != 1 {
		t.Fatalf("EnforceApprovedOutcome(disappeared) = (%+v, %v, onStop=%d), want confirmed StopEvent", goneOut, goneErr, goneOnStop)
	}
	if len(goneSigs) != 1 || goneSigs[0] != unix.SIGTERM {
		t.Fatalf("EnforceApprovedOutcome(disappeared) sigs = %v, want [SIGTERM]", goneSigs)
	}
}
