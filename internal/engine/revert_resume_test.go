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
	requireFaultInjection(t)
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
	requireFaultInjection(t)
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
	requireFaultInjection(t)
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

// TestResumedRevertToBaselineEnforcesVerifyBaselineMatch covers M4: resuming an
// interrupted revert to baseline runs verifyBaselineMatch before closing the
// revert as OutcomeVerified; an unexplained difference fails closed with
// ErrMatchFailed without writing a verified RevertReceipt, and once resolved a
// subsequent Resume verifies and closes cleanly.
func TestResumedRevertToBaselineEnforcesVerifyBaselineMatch(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	ctx := context.Background()
	w := worldAt(t.TempDir())
	if err := os.MkdirAll(filepath.Join(w.root, "etc", "wskit-test"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.root, revertShellPath), []byte(revertOriginalShell), 0o600); err != nil {
		t.Fatal(err)
	}

	unexplainedPkg := false
	collectState := func(_ context.Context) (contract.StateView, error) {
		var files []contract.FileEntry
		for _, p := range []string{revertShellPath, revertRuntimesPath, revertToolsPath} {
			data, rerr := os.ReadFile(filepath.Join(w.root, p)) //nolint:gosec // test temp root
			if errors.Is(rerr, os.ErrNotExist) {
				files = append(files, contract.FileEntry{Path: p, Kind: contract.StateFileAbsent})
				continue
			}
			if rerr != nil {
				return contract.StateView{}, rerr
			}
			files = append(files, contract.FileEntry{
				Path:   p,
				Kind:   contract.StateFileRegular,
				Mode:   0o600,
				Digest: sha256Hex(data),
			})
		}
		var pkgs []contract.PackageEntry
		if unexplainedPkg {
			pkgs = append(pkgs, contract.PackageEntry{Manager: contract.PackageManagerAPT, Name: "stray-pkg", Version: "1.0", Mark: contract.PackageMarkManual})
		}
		return contract.StateView{Files: files, Packages: pkgs}, nil
	}

	eng, _ := w.engine(t)
	if err := os.Remove(filepath.Join(w.journal, engine.BaselineRecordFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	baseState, err := collectState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
		Record:     &contract.BaselineRecord{Label: contract.BaselineLabelPreKit, Scope: contract.ScopeUser, State: baseState},
		KitVersion: "1.0.0",
	}); err != nil {
		t.Fatalf("RecordBaselinePoint: %v", err)
	}
	units := threeStepUnits()
	for _, id := range []contract.UnitID{contract.UnitShell, contract.UnitRuntimes, contract.UnitTools} {
		u := units[id]
		if err := eng.Apply(ctx, u, u.plan()); err != nil {
			t.Fatalf("Apply %s: %v", id, err)
		}
	}

	// Crash mid-revert after step 1 finishes.
	killEng, killSelf := w.engine(t, func(o *engine.Options) {
		o.Fault = func(p engine.Point) {
			if p == engine.PointRevertStepDone {
				panic(panicKill{point: p})
			}
		}
	})
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(panicKill); !ok {
					panic(r)
				}
			}
		}()
		_, _ = killEng.RevertTo(ctx, engine.PointBaseline, mapResolver(threeStepUnits()), engine.RevertOptions{CollectState: collectState})
	}()
	w.table.Kill(killSelf)

	// Introduce an unexplained post-revert difference before resuming.
	unexplainedPkg = true
	resumeEng1, _ := w.engine(t)
	res1, err := resumeEng1.Resume(ctx, mapResolver(threeStepUnits()), engine.ResumeOptions{CollectState: collectState})
	if !errors.Is(err, engine.ErrMatchFailed) {
		t.Fatalf("Resume with unexplained baseline diff err = %v, want ErrMatchFailed", err)
	}
	if res1.MatchReport == nil || res1.MatchReport.Matched || len(res1.MatchReport.Unexplained) != 1 {
		t.Fatalf("Resume MatchReport = %+v, want unmatched with 1 unexplained diff", res1.MatchReport)
	}
	// Must NOT have closed the revert as OutcomeVerified or written a RevertReceipt.
	if rr, rerr := resumeEng1.ReadRevertReceipt(res1.RunID); rerr != nil || rr != nil {
		t.Fatalf("RevertReceipt should not exist after failed baseline match: (%+v, %v)", rr, rerr)
	}
	if rec := w.record(t); rec == nil || rec.Status != engine.StatusReverting {
		t.Fatalf("record after failed baseline match = %+v, want StatusReverting", rec)
	}

	// Resolve the unexplained difference and resume again -> verifies and closes cleanly.
	unexplainedPkg = false
	resumeEng2, _ := w.engine(t)
	res2, err := resumeEng2.Resume(ctx, mapResolver(threeStepUnits()), engine.ResumeOptions{CollectState: collectState})
	if err != nil {
		t.Fatalf("second Resume after fixing diff: %v", err)
	}
	if res2.Action != engine.ResumeReverted || res2.MatchReport == nil || !res2.MatchReport.Matched {
		t.Fatalf("second Resume result = %+v, want ResumeReverted with matched report", res2)
	}
	assertRevertedToBaseline(t, w, "resumed baseline match verified")
}

// TestResumedRevertMergesStaleMarkedIntoRevertReceipt covers M4: when a
// multi-step revert crashes after marking dependants stale in an earlier step,
// resuming merges previously-recorded and newly-marked stale units into the
// final RevertReceipt.StaleMarked.
func TestResumedRevertMergesStaleMarkedIntoRevertReceipt(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	ctx := context.Background()
	w := worldAt(t.TempDir())
	if err := os.MkdirAll(filepath.Join(w.root, "etc", "wskit-test"), 0o750); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 21, 16, 0, 0, 0, time.UTC)
	advance := func() time.Time {
		now = now.Add(time.Minute)
		return now
	}
	eng, _ := w.engine(t, func(o *engine.Options) { o.Now = advance })
	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{KitVersion: "1.0.0"}); err != nil {
		t.Fatalf("RecordBaselinePoint: %v", err)
	}

	const (
		toolsF    = "/etc/wskit-test/m4-tools.conf"
		settingsF = "/etc/wskit-test/m4-settings.conf"
		tunnelF   = "/etc/wskit-test/m4-tunnel.conf"
		doctorF   = "/etc/wskit-test/m4-doctor.conf"
	)
	owner := testOwner()
	toolsVer := "v1\n"
	tunnelVer := "v1\n"

	makeUnits := func() map[contract.UnitID]*fixtureUnit {
		return map[contract.UnitID]*fixtureUnit{
			contract.UnitTools: {
				id: contract.UnitTools, ownedPaths: []string{toolsF},
				applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
					return tx.WriteFile(ctx, toolsF, []byte(toolsVer), 0o600, owner)
				},
			},
			contract.UnitAgentSettings: {
				id: contract.UnitAgentSettings, deps: []contract.UnitID{contract.UnitTools}, ownedPaths: []string{settingsF},
				applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
					return tx.WriteFile(ctx, settingsF, []byte("settings\n"), 0o600, owner)
				},
			},
			contract.UnitBrowserTunnel: {
				id: contract.UnitBrowserTunnel, ownedPaths: []string{tunnelF},
				applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
					return tx.WriteFile(ctx, tunnelF, []byte(tunnelVer), 0o600, owner)
				},
			},
			contract.UnitDoctor: {
				id: contract.UnitDoctor, deps: []contract.UnitID{contract.UnitBrowserTunnel}, ownedPaths: []string{doctorF},
				applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
					return tx.WriteFile(ctx, doctorF, []byte("doctor\n"), 0o600, owner)
				},
			},
		}
	}

	units := makeUnits()
	for _, id := range []contract.UnitID{contract.UnitTools, contract.UnitAgentSettings, contract.UnitBrowserTunnel, contract.UnitDoctor} {
		u := units[id]
		if err := eng.Apply(ctx, u, u.plan()); err != nil {
			t.Fatalf("Apply %s: %v", id, err)
		}
	}
	pt1, err := eng.RecordPoint(ctx, engine.PointSpec{ID: "sp-agent-m4", Stage: contract.StageAgent, Stable: true})
	if err != nil {
		t.Fatalf("RecordPoint: %v", err)
	}

	// Apply v2 to tools first, then v2 to browser-tunnel (newer, so browser-tunnel undoes in step 0, tools in step 1).
	toolsVer = "v2\n"
	if err := eng.Apply(ctx, units[contract.UnitTools], units[contract.UnitTools].plan()); err != nil {
		t.Fatalf("Apply tools v2: %v", err)
	}
	tunnelVer = "v2\n"
	if err := eng.Apply(ctx, units[contract.UnitBrowserTunnel], units[contract.UnitBrowserTunnel].plan()); err != nil {
		t.Fatalf("Apply browser-tunnel v2: %v", err)
	}

	// Crash right after step 0 completes (marking doctor stale).
	killEng, killSelf := w.engine(t, func(o *engine.Options) {
		o.Now = advance
		o.Fault = func(p engine.Point) {
			if p == engine.PointRevertStepDone {
				panic(panicKill{point: p})
			}
		}
	})
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(panicKill); !ok {
					panic(r)
				}
			}
		}()
		_, _ = killEng.RevertTo(ctx, pt1.ID, mapResolver(makeUnits()), engine.RevertOptions{})
	}()
	w.table.Kill(killSelf)

	// Fresh Engine resumes and executes step 1 (marking agent-settings stale).
	resumeEng, _ := w.engine(t, func(o *engine.Options) { o.Now = advance })
	res, err := resumeEng.Resume(ctx, mapResolver(makeUnits()), engine.ResumeOptions{})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res.Action != engine.ResumeReverted {
		t.Fatalf("Resume action = %s, want reverted", res.Action)
	}

	rr, err := resumeEng.ReadRevertReceipt(res.RunID)
	if err != nil || rr == nil || rr.Outcome != contract.OutcomeVerified {
		t.Fatalf("ReadRevertReceipt = (%+v, %v), want verified", rr, err)
	}
	wantStale := []contract.UnitID{contract.UnitAgentSettings, contract.UnitDoctor}
	if !slices.Equal(rr.StaleMarked, wantStale) {
		t.Fatalf("RevertReceipt.StaleMarked = %v, want %v", rr.StaleMarked, wantStale)
	}
}
