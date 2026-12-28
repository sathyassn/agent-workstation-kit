package engine_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// These tests cover what a person is told about an interrupted run, and the
// steps by hand that follow from it.

func (w *placementWorld) interrupted(t *testing.T) (engine.InterruptedRun, bool, error) {
	t.Helper()
	return engine.ReadInterruptedRun(t.Context(), w.journal, engine.JournalAccess{Inspector: w.table.Inspector(w.table.Spawn())})
}

// goBackByHand does what the kit tells a person after an interruption: run the
// command of each named file, and then close the run.
func (w *placementWorld) goBackByHand(t *testing.T) {
	t.Helper()
	run, found, err := w.interrupted(t)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return
	}
	if run.Finished != w.finished(t) || run.Finished && len(run.Targets) > 0 {
		t.Fatalf("run = %+v, finished %t", run, w.finished(t))
	}
	for _, target := range run.Targets {
		if target.ByHand == "" || target.Command != "" || target.Reason == "" || target.Saved != "" && !strings.HasPrefix(target.Saved, run.Backups+"/") {
			t.Fatalf("target = %+v, want a reason, words without a command and a copy in %s", target, run.Backups)
		}
		doByHand(t, target.ByHand, "")
	}
	change(t, run.Record, func(doc map[string]any) {
		if doc["status"] != string(run.Status) {
			t.Fatalf("status = %v, want %s", doc["status"], run.Status)
		}
		doc["status"] = string(engine.StatusIdle)
	})
	if _, found, err := w.interrupted(t); found || err != nil {
		t.Fatalf("the run is still open: %t, %v", found, err)
	}
}

// Wherever an apply is cut off, the steps by hand return to the state before
// it, and the account works on.
func TestGoingBackByHandAfterAnApplyCutOffAnywhere(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	original, applied := newPlacementWorld(t).live(t), appliedHome(t)
	atEveryBoundary(t, func(*testing.T, *placementWorld) {}, func(t *testing.T, w *placementWorld, e *engine.Engine) error {
		t.Helper()
		return w.applyWith(t, e, true)
	}, func(t *testing.T, w *placementWorld) {
		want := original
		if w.finished(t) {
			want = applied(w)
		}
		w.goBackByHand(t)
		assertFiles(t, "after the steps by hand", w.live(t), want)
		w.mustApply(t, true)
		if _, err := w.undo(t); err != nil {
			t.Fatal(err)
		}
		assertFiles(t, "after the undo", w.live(t), original)
	})
}

// The same for an undo: the steps return to the state before it, and the undo
// can run again.
func TestGoingBackByHandAfterAnUndoCutOffAnywhere(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	before, applied := newPlacementWorld(t).live(t), appliedHome(t)
	atEveryBoundary(t, func(t *testing.T, w *placementWorld) { t.Helper(); w.mustApply(t, true) },
		func(t *testing.T, _ *placementWorld, e *engine.Engine) error {
			t.Helper()
			_, err := undoWith(t, e)
			return err
		}, func(t *testing.T, w *placementWorld) {
			undone := w.record(t).Op == engine.OpRevert && w.finished(t)
			w.goBackByHand(t)
			if undone {
				assertFiles(t, "after closing the finished undo", w.live(t), before)
			} else {
				assertFiles(t, "after the steps by hand", w.live(t), applied(w))
			}
			if _, err := w.undo(t); err != nil {
				t.Fatal(err)
			}
			assertFiles(t, "after the second undo", w.live(t), before)
			w.mustApply(t, true)
			if _, err := w.undo(t); err != nil {
				t.Fatal(err)
			}
			assertFiles(t, "after the next circle", w.live(t), before)
		})
}

// An undo that has not reached a file has no record of it. The file is named
// all the same when somebody deleted it.
func TestInterruptedRunNamesAFileThatTheRunNeverReached(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	const name = ".zshrc"
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	w.fault = func(p engine.Point) {
		if p == engine.PointIntent {
			panic(crashSentinel{})
		}
	}
	crashed := runCrashing(func() { _, _ = undoWith(t, e) })
	w.fault = nil
	w.table.Kill(self)
	if !crashed || w.noted(name) {
		t.Fatalf("cut off: %t, and the undo has reached %s: %t", crashed, name, w.noted(name))
	}
	if err := os.Remove(w.path(name)); err != nil {
		t.Fatal(err)
	}
	was := files(t, w.dir)
	run, found, err := w.interrupted(t)
	if err != nil || !found || len(run.Targets) != 1 || run.Targets[0].Target != w.path(name) || run.Targets[0].Saved == "" {
		t.Errorf("run = %+v, %t, %v; want the deleted file and its saved copy", run, found, err)
	}
	assertFiles(t, "after the look at the run", files(t, w.dir), was)
}

// Behind a folder that is a link now, a command would change a file in another
// place. So none is shown, and the text names the folder and the saved copy.
func TestInterruptedRunShowsNoCommandThroughALink(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	w.fault = func(p engine.Point) {
		if p == engine.PointIntent {
			panic(crashSentinel{})
		}
	}
	crashed := runCrashing(func() { _, _ = undoWith(t, e) })
	w.fault = nil
	w.table.Kill(self)
	folder, moved := filepath.Dir(w.path(wrapper)), w.path("elsewhere")
	if err := errors.Join(os.Rename(folder, moved), os.Symlink(moved, folder)); err != nil || !crashed {
		t.Fatalf("cut off: %t, %v", crashed, err)
	}
	run, found, err := w.interrupted(t)
	if err != nil || !found || len(run.Targets) != 1 {
		t.Fatalf("run = %+v, %t, %v; want the one file behind the link", run, found, err)
	}
	target := run.Targets[0]
	if target.Target != w.path(wrapper) || target.Command != "" || target.NoFolder != folder || target.Saved == "" {
		t.Errorf("target = %+v, want no command, the folder %s and the saved copy", target, folder)
	}
	text := target.WayBack()
	if strings.Contains(text, "rm ") || !strings.Contains(text, folder+" is a link now") || !strings.Contains(text, target.Saved) {
		t.Errorf("the way back = %q", text)
	}
	// With the folder back, everything is as before the undo.
	if err := errors.Join(os.Remove(folder), os.Rename(moved, folder)); err != nil {
		t.Fatal(err)
	}
	if run, _, err := w.interrupted(t); err != nil || len(run.Targets) != 0 {
		t.Errorf("run with the folder back = %+v, %v", run, err)
	}
}

// A journal that cannot be relied on is an error, never an empty list. A
// damaged record of changes does no harm, because the list does not use it.
func TestInterruptedRunWithADamagedJournal(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	for name, damage := range damages() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			cutOffLate(t, w)
			whole, _, err := w.interrupted(t)
			if err != nil {
				t.Fatal(err)
			}
			damage(t, w)
			run, found, err := w.interrupted(t)
			if errors.Is(err, engine.ErrRecordUnusable) {
				assertExit(t, "the look at the run", err, contract.ExitRecoveryBlocks)
				return
			}
			if err != nil || !strings.HasPrefix(name, "changes: ") || !found || len(run.Targets) != len(whole.Targets) {
				t.Errorf("run = %+v, %t, %v; want an error or all of %+v", run, found, err, whole.Targets)
			}
		})
	}
}

// A run that is still at work is not an interrupted one.
func TestInterruptedRunIsNotALiveOne(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	if _, found, err := w.interrupted(t); found || err != nil {
		t.Fatalf("after a finished run: %t, %v", found, err)
	}
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	cutOffLate(t, w)
	alive := w.table.Spawn()
	change(t, w.journalFile(t, "record.json"), func(d map[string]any) { d["executor"] = alive })
	_, _, err := w.interrupted(t)
	assertExit(t, "the look at a live run", err, contract.ExitRecoveryBlocks)
}
