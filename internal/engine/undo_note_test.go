package engine_test

import (
	"fmt"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// An undo notes the targets that it finished. These tests cover a next undo
// that finds something else there than that note says.

// cutOffStoppedUndo leaves an undo that stopped at name, because the file
// changed at that moment, and that was cut off before it closed its run.
func (w *placementWorld) cutOffStoppedUndo(t *testing.T, name string) {
	t.Helper()
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	edited := false
	w.fault = func(p engine.Point) {
		if !edited && w.noted(name) {
			edited = true
			w.edit(t, name)
		}
		if p == engine.PointReceipt {
			panic(crashSentinel{})
		}
	}
	crashed := runCrashing(func() { _, _ = undoWith(t, e) })
	w.fault = nil
	w.table.Kill(self)
	if !crashed || !edited || w.finished(t) {
		t.Fatalf("cut off: %t, edited: %t, finished: %t", crashed, edited, w.finished(t))
	}
}

// The steps by hand of resume return to the state before the undo, also for the
// files that the undo had finished. The next undo has to put those back too, and
// also after another apply.
func TestUndoPutsBackAgainWhatStepsByHandReturned(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	for _, name := range []string{".zshrc", ".bashrc", wrapper} {
		for _, applyAgain := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, apply again: %t", name, applyAgain), func(t *testing.T) {
				t.Parallel()
				w := newPlacementWorld(t)
				before := w.live(t)
				w.mustApply(t, true)
				applied := w.live(t)
				w.cutOffStoppedUndo(t, name)
				w.goBackByHand(t)
				assertFiles(t, "after the steps by hand", w.live(t), applied)
				if applyAgain {
					w.mustApply(t, false)
				}
				if _, err := w.undo(t); err != nil {
					t.Fatal(err)
				}
				assertFiles(t, "after the next undo", w.live(t), before)
				if p, err := w.open(t).PlanUndo(t.Context()); err != nil || p.Action != engine.RecoveryNothing {
					t.Errorf("a third undo = %+v, %v, want nothing to do", p, err)
				}
			})
		}
	}
}

// A file can need no change in the preview and change after it. The undo must
// not note it as finished.
func TestUndoStopsAtAFileThatWasAsBefore(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	const name = ".zshrc"
	w := newPlacementWorld(t)
	before := w.live(t)
	w.mustApply(t, true)
	w.write(t, name, ownZshrc)
	w.fault = func(p engine.Point) {
		if p == engine.PointIntent {
			w.edit(t, name)
		}
	}
	res, err := w.undo(t)
	w.fault = nil
	assertExit(t, "undo", err, contract.ExitDriftFound)
	for _, target := range res.Targets {
		if (target.Effect == engine.EffectLeave) != (target.Target == w.path(name)) {
			t.Errorf("%s is reported as %q", target.Target, target.Effect)
		}
	}
	// The next one looks at the file again, and names it.
	_, err = w.undo(t)
	assertExit(t, "the next undo", err, contract.ExitDriftFound)
	w.write(t, name, ownZshrc)
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, "after the last undo", w.live(t), before)
}

// What a person does with a file after a whole undo is theirs.
func TestUndoLeavesAnEditAfterAWholeUndo(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	w.edit(t, ".zshrc")
	mine := w.live(t)
	if p, err := w.open(t).PlanUndo(t.Context()); err != nil || p.Action != engine.RecoveryNothing {
		t.Fatalf("undo after the edit = %+v, %v, want nothing to do", p, err)
	}
	// The next circle starts from the edit.
	w.mustApply(t, true)
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, "after the next circle", w.live(t), mine)
}
