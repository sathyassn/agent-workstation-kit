package engine_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

const (
	envRevertChildDir   = "WSKIT_TEST_REVERT_CHILD_DIR"
	envRevertKillPoint  = "WSKIT_TEST_REVERT_KILL_POINT"
	envRevertKillCount  = "WSKIT_TEST_REVERT_KILL_COUNT"
	revertKilledMarker  = "revert-killed"
	revertDoneMarker    = "revert-done"
	revertShellPath     = "/etc/wskit-test/rr-shell.conf"
	revertRuntimesPath  = "/etc/wskit-test/rr-runtimes.conf"
	revertToolsPath     = "/etc/wskit-test/rr-tools.conf"
	revertOriginalShell = "orig-shell\n"
)

type panicKill struct{ point engine.Point }

func buildThreeStepRevertFixture(t *testing.T, w *world) {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(filepath.Join(w.root, "etc", "wskit-test"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.root, revertShellPath), []byte(revertOriginalShell), 0o600); err != nil {
		t.Fatal(err)
	}
	eng, _ := w.engine(t)
	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{KitVersion: "1.0.0"}); err != nil {
		t.Fatalf("RecordBaselinePoint: %v", err)
	}
	units := threeStepUnits()
	for _, id := range []contract.UnitID{contract.UnitShell, contract.UnitRuntimes, contract.UnitTools} {
		u := units[id]
		if err := eng.Apply(ctx, u, u.plan()); err != nil {
			t.Fatalf("Apply %s: %v", id, err)
		}
	}
}

func threeStepUnits() map[contract.UnitID]*fixtureUnit {
	owner := testOwner()
	return map[contract.UnitID]*fixtureUnit{
		contract.UnitShell: {
			id: contract.UnitShell, ownedPaths: []string{revertShellPath},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, revertShellPath, []byte("applied-shell\n"), 0o600, owner)
			},
		},
		contract.UnitRuntimes: {
			id: contract.UnitRuntimes, deps: []contract.UnitID{contract.UnitShell}, ownedPaths: []string{revertRuntimesPath},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, revertRuntimesPath, []byte("applied-runtimes\n"), 0o600, owner)
			},
		},
		contract.UnitTools: {
			id: contract.UnitTools, deps: []contract.UnitID{contract.UnitRuntimes}, ownedPaths: []string{revertToolsPath},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, revertToolsPath, []byte("applied-tools\n"), 0o600, owner)
			},
		},
	}
}

func assertRevertedToBaseline(t *testing.T, w *world, label string) {
	t.Helper()
	gotShell, err := os.ReadFile(filepath.Join(w.root, revertShellPath))
	if err != nil || string(gotShell) != revertOriginalShell {
		t.Fatalf("%s: shell file = (%q, %v), want %q", label, string(gotShell), err, revertOriginalShell)
	}
	for _, p := range []string{revertRuntimesPath, revertToolsPath} {
		if _, err := os.Stat(filepath.Join(w.root, p)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: %s still exists after revert: %v", label, p, err)
		}
	}
	rec := w.record(t)
	if rec == nil || rec.Status != engine.StatusIdle || rec.Op != engine.OpRevert {
		t.Fatalf("%s: record = %+v, want idle OpRevert", label, rec)
	}
	freshEng, _ := w.engine(t)
	applied, err := freshEng.AppliedUnits(context.Background())
	if err != nil || len(applied) != 0 {
		t.Fatalf("%s: AppliedUnits = (%+v, %v), want empty", label, applied, err)
	}
	rr, err := freshEng.ReadRevertReceipt(rec.RunID)
	if err != nil || rr == nil || rr.Outcome != contract.OutcomeVerified {
		t.Fatalf("%s: RevertReceipt = (%+v, %v), want verified", label, rr, err)
	}
}

// TestInterruptedRevertResumesTowardTargetNeverReapplies covers TSK-020 AC-2:
// interrupting a multi-step revert at EVERY revert boundary (including mid-step
// on step 1 and step 2, after undo receipt, after step done, and after revert
// receipt) resumes toward the persisted target point, NEVER reapplies, and
// preserves an already-written RevertReceipt without rewriting it.
func TestInterruptedRevertResumesTowardTargetNeverReapplies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name      string
		killPoint engine.Point
		hitNum    int
		wantAct   engine.ResumeAction
	}{
		{name: "after intent", killPoint: engine.PointRevertIntent, hitNum: 1, wantAct: engine.ResumeReverted},
		{name: "step 1 start", killPoint: engine.PointRevertStepStart, hitNum: 1, wantAct: engine.ResumeReverted},
		{name: "step 1 undo done before receipt", killPoint: engine.PointRevertStepUndo, hitNum: 1, wantAct: engine.ResumeReverted},
		{name: "step 1 undo receipt before completed", killPoint: engine.PointRevertStepReceipt, hitNum: 1, wantAct: engine.ResumeReverted},
		{name: "step 1 completed", killPoint: engine.PointRevertStepDone, hitNum: 1, wantAct: engine.ResumeReverted},
		{name: "step 2 start", killPoint: engine.PointRevertStepStart, hitNum: 2, wantAct: engine.ResumeReverted},
		{name: "step 2 undo receipt", killPoint: engine.PointRevertStepReceipt, hitNum: 2, wantAct: engine.ResumeReverted},
		{name: "step 2 completed", killPoint: engine.PointRevertStepDone, hitNum: 2, wantAct: engine.ResumeReverted},
		{name: "step 3 undo done", killPoint: engine.PointRevertStepUndo, hitNum: 3, wantAct: engine.ResumeReverted},
		{name: "after revert receipt before idle", killPoint: engine.PointRevertReceipt, hitNum: 1, wantAct: engine.ResumeCompleted},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := worldAt(t.TempDir())
			buildThreeStepRevertFixture(t, w)

			// Run RevertTo with an executor that crashes at tc.killPoint hit tc.hitNum.
			origClock := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
			hits := 0
			killEng, killSelf := w.engine(t, func(o *engine.Options) {
				o.Now = func() time.Time { return origClock }
				o.Fault = func(p engine.Point) {
					if p == tc.killPoint {
						hits++
						if hits == tc.hitNum {
							panic(panicKill{point: p})
						}
					}
				}
			})
			killUnits := threeStepUnits()
			var killed bool
			func() {
				defer func() {
					if r := recover(); r != nil {
						if _, ok := r.(panicKill); ok {
							killed = true
							return
						}
						panic(r)
					}
				}()
				_, _ = killEng.RevertTo(ctx, engine.PointBaseline, mapResolver(killUnits), engine.RevertOptions{})
			}()
			if !killed {
				t.Fatalf("did not hit fault point %s (hit %d)", tc.killPoint, tc.hitNum)
			}
			// Mark crashed executor dead in ProcessTable so Resume takes over.
			w.table.Kill(killSelf)

			// Record original RevertReceipt time if the kill was after PointRevertReceipt.
			var origReceiptTime time.Time
			if tc.killPoint == engine.PointRevertReceipt {
				rec := w.record(t)
				if rec == nil {
					t.Fatal("expected unfinished revert record")
				}
				rr, err := killEng.ReadRevertReceipt(rec.RunID)
				if err != nil || rr == nil {
					t.Fatalf("expected existing RevertReceipt before kill: %v", err)
				}
				origReceiptTime = rr.Time
			}

			// Brand-new Engine resumes with a later clock and spy units that fail if Apply is EVER called.
			laterClock := origClock.Add(2 * time.Hour)
			resumeEng, _ := w.engine(t, func(o *engine.Options) {
				o.Now = func() time.Time { return laterClock }
			})
			resumeUnits := threeStepUnits()
			for _, u := range resumeUnits {
				u.applyFn = func(_ context.Context, _ contract.Tx, _ contract.Plan) error {
					t.Errorf("Apply called on %s during revert resume — interrupted revert MUST NEVER reapply", u.id)
					return errors.New("forbidden reapply during revert")
				}
			}

			res, err := resumeEng.Resume(ctx, mapResolver(resumeUnits), engine.ResumeOptions{})
			if err != nil {
				t.Fatalf("Resume after %s: %v", tc.name, err)
			}
			if res.Action != tc.wantAct {
				t.Fatalf("Resume action = %s, want %s", res.Action, tc.wantAct)
			}
			if res.Target != engine.PointBaseline {
				t.Fatalf("Resume target = %s, want baseline", res.Target)
			}
			for id, u := range resumeUnits {
				if u.applyCalls != 0 {
					t.Errorf("unit %s Apply called %d times during revert resume", id, u.applyCalls)
				}
			}
			// If step 1 already had an UndoReceipt before the crash, step 1 (tools) must NOT be re-reverted!
			if tc.killPoint == engine.PointRevertStepReceipt && tc.hitNum == 1 {
				if resumeUnits[contract.UnitTools].revertCalls != 0 {
					t.Errorf("tools Revert re-executed %d times despite existing UndoReceipt", resumeUnits[contract.UnitTools].revertCalls)
				}
			}
			if tc.killPoint == engine.PointRevertReceipt {
				rr, err := resumeEng.ReadRevertReceipt(res.RunID)
				if err != nil || rr == nil {
					t.Fatalf("ReadRevertReceipt: (%+v, %v)", rr, err)
				}
				if !rr.Time.Equal(origReceiptTime) {
					t.Fatalf("RevertReceipt rewritten: time=%s, want original %s", rr.Time, origReceiptTime)
				}
			}
			assertRevertedToBaseline(t, w, tc.name)
		})
	}
}

// TestInterruptedRevertRestoreOnly checks that `resume --restore-only` stops an
// interrupted revert cleanly without reapplying, and closes an already-receipted
// revert once without rewriting its verified RevertReceipt.
func TestInterruptedRevertRestoreOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("mid-revert restores partial step and closes failed without reapply", func(t *testing.T) {
		t.Parallel()
		w := worldAt(t.TempDir())
		buildThreeStepRevertFixture(t, w)

		hits := 0
		killEng, killSelf := w.engine(t, func(o *engine.Options) {
			o.Fault = func(p engine.Point) {
				if p == engine.PointRevertStepStart {
					hits++
					if hits == 2 {
						panic(panicKill{point: p})
					}
				}
			}
		})
		func() {
			defer func() { _ = recover() }()
			_, _ = killEng.RevertTo(ctx, engine.PointBaseline, mapResolver(threeStepUnits()), engine.RevertOptions{})
		}()
		w.table.Kill(killSelf)

		resumeEng, _ := w.engine(t)
		spyUnits := threeStepUnits()
		res, err := resumeEng.Resume(ctx, mapResolver(spyUnits), engine.ResumeOptions{RestoreOnly: true})
		if err != nil {
			t.Fatalf("Resume(RestoreOnly): %v", err)
		}
		if res.Action != engine.ResumeRestored || res.Target != engine.PointBaseline {
			t.Fatalf("Resume(RestoreOnly) = %+v, want action=restored target=baseline", res)
		}
		for id, u := range spyUnits {
			if u.applyCalls != 0 {
				t.Errorf("unit %s Apply called %d times under RestoreOnly", id, u.applyCalls)
			}
		}
		rr, err := resumeEng.ReadRevertReceipt(res.RunID)
		if err != nil || rr == nil || rr.Outcome != contract.OutcomeFailed || !slices.Equal(rr.Completed, []int{0}) {
			t.Fatalf("RevertReceipt = (%+v, %v), want failed with step 0 completed", rr, err)
		}
		// Step 0 (tools) stays reverted; step 1 (runtimes) was not undone.
		if _, err := os.Stat(filepath.Join(w.root, revertToolsPath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("tools should stay reverted: %v", err)
		}
		if _, err := os.Stat(filepath.Join(w.root, revertRuntimesPath)); err != nil {
			t.Fatalf("runtimes should remain present after RestoreOnly: %v", err)
		}
	})

	t.Run("after revert receipt preserves verified receipt even with RestoreOnly", func(t *testing.T) {
		t.Parallel()
		w := worldAt(t.TempDir())
		buildThreeStepRevertFixture(t, w)

		origTime := time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC)
		killEng, killSelf := w.engine(t, func(o *engine.Options) {
			o.Now = func() time.Time { return origTime }
			o.Fault = func(p engine.Point) {
				if p == engine.PointRevertReceipt {
					panic(panicKill{point: p})
				}
			}
		})
		func() {
			defer func() { _ = recover() }()
			_, _ = killEng.RevertTo(ctx, engine.PointBaseline, mapResolver(threeStepUnits()), engine.RevertOptions{})
		}()
		w.table.Kill(killSelf)

		resumeEng, _ := w.engine(t, func(o *engine.Options) {
			o.Now = func() time.Time { return origTime.Add(time.Hour) }
		})
		res, err := resumeEng.Resume(ctx, mapResolver(threeStepUnits()), engine.ResumeOptions{RestoreOnly: true})
		if err != nil {
			t.Fatalf("Resume(RestoreOnly after receipt): %v", err)
		}
		if res.Action != engine.ResumeCompleted {
			t.Fatalf("action = %s, want completed", res.Action)
		}
		rr, err := resumeEng.ReadRevertReceipt(res.RunID)
		if err != nil || rr == nil || rr.Outcome != contract.OutcomeVerified || !rr.Time.Equal(origTime) {
			t.Fatalf("RevertReceipt overwritten: (%+v, %v), want verified at %s", rr, err, origTime)
		}
	})
}

// TestHelperRevertFaultChild is the subprocess child for real SIGKILL revert
// crash tests.
func TestHelperRevertFaultChild(t *testing.T) {
	dir := os.Getenv(envRevertChildDir)
	if dir == "" {
		t.Skip("child process of the revert SIGKILL harness")
	}
	killPt := engine.Point(os.Getenv(envRevertKillPoint))
	wantHit, _ := strconv.Atoi(os.Getenv(envRevertKillCount))
	if wantHit <= 0 {
		wantHit = 1
	}
	hits := 0
	fault := func(p engine.Point) {
		if p == killPt {
			hits++
			if hits == wantHit {
				_ = os.WriteFile(filepath.Join(dir, revertKilledMarker), []byte(p), 0o600) //nolint:gosec // test temp dir
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				select {}
			}
		}
	}
	w := worldAt(dir)
	eng, _ := w.engine(t, func(o *engine.Options) {
		o.Fault = fault
	})
	if _, err := eng.RevertTo(context.Background(), engine.PointBaseline, mapResolver(threeStepUnits()), engine.RevertOptions{}); err != nil {
		t.Fatalf("child RevertTo: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, revertDoneMarker), nil, 0o600); err != nil { //nolint:gosec // test temp dir
		t.Fatal(err)
	}
}

// TestFaultKillRevertEveryBoundary exercises real OS SIGKILL at each revert
// state-machine boundary in a child process, then verifies a fresh parent
// Engine resumes cleanly toward baseline and never reapplies (TSK-020 AC-2).
func TestFaultKillRevertEveryBoundary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	points := []struct {
		pt  engine.Point
		hit int
	}{
		{pt: engine.PointRevertIntent, hit: 1},
		{pt: engine.PointRevertStepStart, hit: 1},
		{pt: engine.PointRevertStepUndo, hit: 2},
		{pt: engine.PointRevertStepReceipt, hit: 2},
		{pt: engine.PointRevertStepDone, hit: 2},
		{pt: engine.PointRevertReceipt, hit: 1},
	}

	for _, tc := range points {
		t.Run(string(tc.pt), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			w := worldAt(dir)
			buildThreeStepRevertFixture(t, w)

			// #nosec G204,G702 -- re-runs this test binary in isolated temp dir.
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperRevertFaultChild$", "-test.count=1")
			cmd.Env = append(os.Environ(),
				envRevertChildDir+"="+dir,
				envRevertKillPoint+"="+string(tc.pt),
				envRevertKillCount+"="+strconv.Itoa(tc.hit),
			)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("expected SIGKILL exit, got err=%v\n%s", err, out)
			}
			ws, ok := exitErr.Sys().(syscall.WaitStatus)
			if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL { //nolint:misspell // Go stdlib method
				t.Fatalf("child did not exit via SIGKILL: %v\n%s", err, out)
			}
			killedAt, rerr := os.ReadFile(filepath.Join(dir, revertKilledMarker)) //nolint:gosec // test temp dir
			if rerr != nil || engine.Point(killedAt) != tc.pt {
				t.Fatalf("killed marker = (%q, %v), want %q", string(killedAt), rerr, tc.pt)
			}

			// Fresh parent Engine resumes after real SIGKILL.
			parentWorld := worldAt(dir)
			parentEng, _ := parentWorld.engine(t)
			spyUnits := threeStepUnits()
			for _, u := range spyUnits {
				u.applyFn = func(_ context.Context, _ contract.Tx, _ contract.Plan) error {
					t.Errorf("Apply called on %s after SIGKILL revert resume", u.id)
					return errors.New("forbidden reapply")
				}
			}
			res, err := parentEng.Resume(ctx, mapResolver(spyUnits), engine.ResumeOptions{})
			if err != nil {
				t.Fatalf("parent Resume after SIGKILL at %s: %v", tc.pt, err)
			}
			if res.Action != engine.ResumeReverted && res.Action != engine.ResumeCompleted {
				t.Fatalf("unexpected Resume action %s after SIGKILL at %s", res.Action, tc.pt)
			}
			assertRevertedToBaseline(t, parentWorld, "SIGKILL "+string(tc.pt))
		})
	}
}
