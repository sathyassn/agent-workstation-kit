//go:build faultinject

package engine_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

func TestClientResumeDrainsAcknowledgedTool(t *testing.T) {
	w := newClientWorld(t)
	if p, done := runChild(t, w.dir, modeClientApply, envKillPoint+"="+string(engine.PointLaunchAck)); done || p != engine.PointLaunchAck {
		t.Fatalf("apply stopped at %q; want %q", p, engine.PointLaunchAck)
	}
	cmd := w.record(t).Command
	if cmd == nil || cmd.Finished || !cmd.Supervisor.Valid() {
		t.Fatalf("launch acknowledgement did not persist the supervisor: %+v", cmd)
	}
	w.cont.SetBusy(cmd.Name, true)
	startClient(t, w, false, true)
	calls := w.cont.EmptyCalls()
	if len(calls) == 0 || calls[0].Name != cmd.Name || calls[0].Opts.Scope != contract.ScopeUser ||
		calls[0].Opts.Supervisor != cmd.Supervisor || !w.cont.Killed(cmd.Name) {
		t.Fatalf("resume did not drain the acknowledged user containment: %+v", calls)
	}
	assertClientRun(t, w, contract.OutcomeVerified)
}

func TestClientAbandonedRunRequiresClientRecovery(t *testing.T) {
	w := newClientWorld(t)
	if p, done := runChild(t, w.dir, modeClientApply, envKillPoint+"="+string(engine.PointMutation)); done || p != engine.PointMutation {
		t.Fatalf("apply stopped at %q; want %q", p, engine.PointMutation)
	}
	planned, _ := w.engine(t, func(o *engine.Options) {
		o.HostLock = ""
		o.AccountRunDir = clientRunDir(w)
	})
	if _, err := planned.Resume(t.Context(), nil, engine.ResumeOptions{RestoreOnly: true}); !errors.Is(err, engine.ErrRecoveryPending) {
		t.Fatalf("planned recovery = %v, want pending client recovery", err)
	}
	client := clientEngine(t, w)
	if res, err := client.Resume(t.Context(), nil, engine.ResumeOptions{}); res.Action != engine.ResumeRestored || !errors.Is(err, engine.ErrInvalidOptions) {
		t.Fatalf("recovery without resolver = %+v, %v", res, err)
	}
	// The first claimant is still alive. A different starter can finish
	// restore-only because the unsuccessful reapply released its claim.
	startClient(t, w, true, false)
	assertClientRun(t, w, contract.OutcomeFailed)
}

func startClient(t *testing.T, w *world, restoreOnly, replay bool) {
	t.Helper()
	e := clientEngine(t, w)
	u := newClientUnit(w)
	var resolve engine.Resolver
	if replay {
		resolve = func(context.Context, contract.UnitID) (contract.Unit, contract.Plan, error) {
			return u, contract.Plan{ID: "reconstructed-preview", Digest: "different-local-preview"}, nil
		}
	}
	res, err := e.Resume(t.Context(), resolve, engine.ResumeOptions{RestoreOnly: restoreOnly})
	left := errors.Is(err, engine.ErrFilesLeft) && !errors.Is(err, engine.ErrRestoreFailed)
	if left {
		w.runCommandBack(t, err, nil)
	} else if err != nil {
		t.Fatal(err)
	}
	if (left || res.Action == engine.ResumeNothing) && replay && !finished(t, w) {
		if err := e.Apply(t.Context(), u, contract.Plan{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClientFaultSweep(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		outcome contract.Outcome
		points  []engine.Point
	}{
		{
			modeClientApply, contract.OutcomeVerified,
			[]engine.Point{engine.PointAtomicTemp, engine.PointAtomicRenamed, engine.PointBackupEntry,
				engine.PointManifest, engine.PointIntent, engine.PointMutation, engine.PointLaunch,
				engine.PointLaunchAck, engine.PointCommandDone, engine.PointCommandEmptied,
				engine.PointApplied, engine.PointVerified, engine.PointReceipt, engine.PointIdle},
		},
		{
			modeClientResume, contract.OutcomeVerified,
			[]engine.Point{engine.PointClaimed, engine.PointEmptied, engine.PointRecoverLocked,
				engine.PointRestoreStart, engine.PointRestoreEntry, engine.PointRestored, engine.PointIdle},
		},
		{
			modeClientRestore, contract.OutcomeFailed,
			[]engine.Point{engine.PointClaimed, engine.PointEmptied, engine.PointRecoverLocked,
				engine.PointRestoreStart, engine.PointRestoreEntry, engine.PointRestored, engine.PointIdle},
		},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			seen := make(map[engine.Point]bool)
			for n := 1; n <= maxBoundaries; n++ {
				w := newClientWorld(t)
				if tc.mode != modeClientApply {
					if p, done := runChild(t, w.dir, modeClientApply, envKillPoint+"="+string(engine.PointCommandDone)); done || p != engine.PointCommandDone {
						t.Fatalf("apply stopped at %q; want %q", p, engine.PointCommandDone)
					}
				}
				p, complete := runChild(t, w.dir, tc.mode, envKillAt+"="+strconv.Itoa(n))
				if complete {
					assertClientRun(t, w, tc.outcome)
					for _, want := range tc.points {
						if !seen[want] {
							t.Errorf("no kill at %s", want)
						}
					}
					t.Logf("recovered from %d kills", n-1)
					return
				}
				seen[p] = true
				if p == engine.PointClaimed {
					claim := w.record(t).Claim
					if claim == nil || !claim.Expires.Equal(clientTime().Add(engine.DefaultClaimTTL)) {
						t.Fatalf("claim at kill %d: %+v", n, claim)
					}
				}
				// Restore-only survives once the claim records it. Before the
				// claim is durable, the caller repeats its request.
				restoreOnly := tc.mode == modeClientRestore && !w.record(t).RestoreOnly
				startClient(t, w, restoreOnly, tc.mode != modeClientRestore)
				assertClientRun(t, w, tc.outcome)
			}
			t.Fatalf("child did not finish within %d boundaries", maxBoundaries)
		})
	}
}
