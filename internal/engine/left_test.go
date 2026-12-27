package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// These tests cover the note that a file stays as somebody left it. Without a
// saved note, a later recovery could take the file for the kit's own.

// blockNotes makes the backup folder of the newest run refuse every new file,
// as a full disk would, and returns a function that ends that.
func (w *world) blockNotes(t *testing.T) (end func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can write into every folder")
	}
	dir := filepath.Join(w.journal, "backups", string(w.record(t).RunID))
	set := func(mode os.FileMode) {
		if err := os.Chmod(dir, mode); err != nil {
			t.Error(err)
		}
	}
	set(0o500)
	t.Cleanup(func() { set(0o700) })
	return func() { set(0o700) }
}

// putBackAndEnd is putBack in a process that has ended when it returns.
func (w *placementWorld) putBackAndEnd(t *testing.T) (engine.RecoveryResult, error) {
	t.Helper()
	self := w.table.Spawn()
	defer w.table.Kill(self)
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	p, err := e.PlanPutBack(t.Context())
	if err != nil {
		return engine.RecoveryResult{}, err
	}
	return e.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
}

func TestPutBackChangesNothingWhenTheNoteCannotBeSaved(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	want := w.live(t)
	cutOffLate(t, w)
	w.edit(t, ".zshrc")
	before, record := w.live(t), readFile(t, w.journalFile(t, "record.json"))
	end := w.blockNotes(t)

	res, err := w.putBackAndEnd(t)
	assertExit(t, "put-back", err, contract.ExitRecoveryBlocks)
	if !errors.Is(err, engine.ErrRestoreFailed) || !strings.Contains(err.Error(), w.path(".zshrc")) {
		t.Fatalf("err = %v, want a failed put-back that names the file", err)
	}
	assertFiles(t, "after the stopped put-back", w.live(t), before)
	if got := readFile(t, w.journalFile(t, "record.json")); got != record {
		t.Fatalf("the open run changed: %s", got)
	}
	for _, target := range res.Targets {
		if target.Effect == engine.EffectRestore || target.Effect == engine.EffectRemove {
			t.Errorf("%s is reported as %q, and nothing was changed", target.Target, target.Effect)
		}
	}

	end()
	_, err = w.putBack(t)
	assertExit(t, "the next put-back", err, contract.ExitDriftFound)
	want[".zshrc"] = before[".zshrc"]
	assertFiles(t, "after the next put-back", w.live(t), want)
	w.assertClosed(t, "after the next put-back")
}

// The same when the file changes after the put-back began: what is done stays
// done, and nothing else is touched.
func TestPutBackStopsWhenALaterNoteCannotBeSaved(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	for _, name := range []string{".zshrc", ".bashrc", wrapper} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			original := w.live(t)
			cutOffLate(t, w)
			applied := w.live(t)
			var end func()
			w.fault = func(engine.Point) {
				if end == nil && !w.placed(t, w.path(name)) {
					w.edit(t, name)
					end = w.blockNotes(t)
				}
			}
			res, err := w.putBackAndEnd(t)
			w.fault = nil
			if end == nil {
				t.Fatal("the put-back never began with this file")
			}
			assertExit(t, "put-back", err, contract.ExitRecoveryBlocks)
			if !strings.Contains(err.Error(), w.path(name)) {
				t.Errorf("the message does not name the file: %v", err)
			}
			live := w.live(t)
			for _, target := range res.Targets {
				file, _ := filepath.Rel(w.home, target.Target)
				want := map[engine.TargetEffect]string{
					engine.EffectRestore: original[file], engine.EffectRemove: original[file],
					engine.EffectNotDone: applied[file], engine.EffectLeave: live[file],
				}[target.Effect]
				if live[file] != want || (target.Effect == engine.EffectLeave) != (file == name) {
					t.Errorf("%s is reported as %q, but is %q", file, target.Effect, live[file])
				}
			}
			if rec := w.record(t); rec.Status == engine.StatusIdle {
				t.Fatal("the run was closed without the note")
			}

			end()
			_, err = w.putBack(t)
			assertExit(t, "the next put-back", err, contract.ExitDriftFound)
			original[name] = live[name]
			assertFiles(t, "after the next put-back", w.live(t), original)
			w.assertClosed(t, "after the next put-back")
		})
	}
}

// The result lists as put back only what is really in place: nothing when the
// first note fails, and the file itself when the note for the next one does.
// The last file has no next one, see TestPutBackOfTheLastFileNeedsNoLaterNote.
func TestPutBackReportsOnlyFinishedSteps(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	for _, name := range []string{"", ".zshrc", ".bashrc"} {
		t.Run("the notes stop at "+name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			original := w.live(t)
			cutOffLate(t, w)
			applied := w.live(t)
			var end func()
			w.fault = func(p engine.Point) {
				begun := p == engine.PointRestoreStart
				if name != "" {
					begun = !w.placed(t, w.path(name))
				}
				if end == nil && begun {
					end = w.blockNotes(t)
				}
			}
			res, err := w.putBackAndEnd(t)
			w.fault = nil
			if end == nil {
				t.Fatal("the put-back never came to this file")
			}
			assertExit(t, "put-back", err, contract.ExitRecoveryBlocks)
			live, inPlace := w.live(t), name == ""
			for _, target := range res.Targets {
				file, _ := filepath.Rel(w.home, target.Target)
				want := applied[file]
				if target.Effect != engine.EffectNotDone {
					want = original[file]
				}
				if live[file] != want {
					t.Errorf("%s is reported as %q, but is %q", file, target.Effect, live[file])
				}
				if file == name {
					inPlace = target.Effect == engine.EffectRestore || target.Effect == engine.EffectRemove
				}
				if name == "" && target.Effect != engine.EffectNotDone {
					t.Errorf("%s is reported as %q, and nothing was changed", file, target.Effect)
				}
			}
			if !inPlace {
				t.Errorf("%s is in place, and the result does not say so: %+v", name, res.Targets)
			}
			if w.record(t).Status == engine.StatusIdle {
				t.Fatal("the run was closed without its notes")
			}

			end()
			if _, err := w.putBack(t); err != nil {
				t.Fatal(err)
			}
			assertFiles(t, "after the next put-back", w.live(t), original)
			w.assertClosed(t, "after the next put-back")
		})
	}
}

// A put-back goes backward through the files as the run wrote them, so the wrapper,
// which the startup files call, comes last. Its own note is saved before it changes,
// and no other note follows. When the notes stop then, everything is still put back
// and the run is closed, so the put-back succeeds.
func TestPutBackOfTheLastFileNeedsNoLaterNote(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	original := w.live(t)
	cutOffLate(t, w)
	var end func()
	w.fault = func(engine.Point) {
		if end != nil || w.placed(t, w.path(wrapper)) {
			return
		}
		end = w.blockNotes(t)
		for _, name := range []string{".zprofile", ".zshrc", ".profile", ".bashrc"} {
			if w.placed(t, w.path(name)) {
				t.Errorf("%s comes after the wrapper", name)
			}
		}
	}
	res, err := w.putBackAndEnd(t)
	w.fault = nil
	if end == nil {
		t.Fatal("the put-back never came to the wrapper")
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range res.Targets {
		if target.Effect != engine.EffectRestore && target.Effect != engine.EffectRemove {
			t.Errorf("%s is reported as %q", target.Target, target.Effect)
		}
	}
	assertFiles(t, "after the put-back", w.live(t), original)
	w.assertClosed(t, "after the put-back")
}

// Closing a run that had finished is a journal write too.
func TestCloseOfAFinishedRunWithAJournalThatTakesNoWrite(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	w.fault = func(p engine.Point) {
		if p == engine.PointReceipt {
			panic(crashSentinel{})
		}
	}
	if !runCrashing(func() { _ = w.applyWith(t, e, true) }) {
		t.Fatal("the apply wrote no result")
	}
	w.fault = nil
	w.table.Kill(self)
	applied := w.live(t)
	end := w.blockJournal(t)
	res, err := w.putBackAndEnd(t)
	end()
	assertExit(t, "put-back", err, contract.ExitRecoveryBlocks)
	if res.Action != engine.RecoveryClose || !errors.Is(err, engine.ErrJournalWrite) {
		t.Fatalf("result = %+v, %v; want a failed close", res, err)
	}
	if _, err := w.putBack(t); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, "after the close", w.live(t), applied)
	w.assertClosed(t, "after the close")
}

// blockJournal makes the journal folder refuse every new file, as a full disk
// would, and returns a function that ends that.
func (w *world) blockJournal(t *testing.T) (end func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can write into every folder")
	}
	set := func(mode os.FileMode) {
		if err := os.Chmod(w.journal, mode); err != nil {
			t.Error(err)
		}
	}
	set(0o500)
	t.Cleanup(func() { set(0o700) })
	return func() { set(0o700) }
}

// Every command that did its work and cannot note its end leaves the run open,
// and says so with status 4: apply, its rollback, the recovery and both reverts.
func TestCommandsThatCannotRecordTheirEnd(t *testing.T) {
	requireFaultInjection(t)
	const file = "/etc/wskit-test/unit.conf"
	unit := &fixtureUnit{
		id: contract.UnitShell, ownedPaths: []string{file},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, file, []byte("kit\n"), 0o600, testOwner())
		},
		revertFn: func(ctx context.Context, tx contract.Tx, _ contract.Receipt) error { return tx.Remove(ctx, file) },
	}
	units := mapResolver(map[contract.UnitID]*fixtureUnit{unit.id: unit})
	apply := func(t *testing.T, w *world, e *engine.Engine) error {
		t.Helper()
		return e.Apply(t.Context(), unit, unit.plan())
	}
	none := func(*testing.T, *world, *engine.Engine) error { return nil }
	for _, tc := range []struct {
		name    string
		point   engine.Point
		prepare func(t *testing.T, w *world, e *engine.Engine) error
		run     func(t *testing.T, w *world, e *engine.Engine) error
	}{
		{"apply", engine.PointReceipt, none, apply},
		{"rollback", engine.PointRestored, none, func(t *testing.T, w *world, e *engine.Engine) error {
			t.Helper()
			return e.Apply(t.Context(), &testUnit{root: w.root, verifyOutcome: contract.OutcomeFailed}, testPlan())
		}},
		{"rollback before its first change", engine.PointVerified, none, func(t *testing.T, w *world, e *engine.Engine) error {
			t.Helper()
			return e.Apply(t.Context(), &testUnit{root: w.root, verifyOutcome: contract.OutcomeFailed}, testPlan())
		}},
		{"recovery", engine.PointRestored, func(t *testing.T, w *world, _ *engine.Engine) error {
			t.Helper()
			w.abandon(t, engine.PointApplied, &testUnit{root: w.root})
			return nil
		}, func(t *testing.T, w *world, e *engine.Engine) error {
			t.Helper()
			_, err := e.Resume(t.Context(), resolverFor(&testUnit{root: w.root}), engine.ResumeOptions{RestoreOnly: true})
			return err
		}},
		{"revert of a result", engine.PointReceipt, apply, func(t *testing.T, w *world, e *engine.Engine) error {
			t.Helper()
			return e.Revert(t.Context(), unit, *w.receipt(t, w.record(t).RunID))
		}},
		{"revert of a unit, at its last write", engine.PointRevertReceipt, apply, func(t *testing.T, _ *world, e *engine.Engine) error {
			t.Helper()
			_, err := e.RevertUnit(t.Context(), unit.id, units, engine.RevertOptions{})
			return err
		}},
		{"revert of a unit, after its step", engine.PointRevertStepReceipt, apply, func(t *testing.T, _ *world, e *engine.Engine) error {
			t.Helper()
			_, err := e.RevertUnit(t.Context(), unit.id, units, engine.RevertOptions{})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			armed := false
			var end func()
			e, _ := w.engine(t, func(o *engine.Options) {
				o.Fault = func(p engine.Point) {
					if armed && end == nil && p == tc.point {
						end = w.blockJournal(t)
					}
				}
			})
			if err := tc.prepare(t, w, e); err != nil {
				t.Fatal(err)
			}
			armed = true
			err := tc.run(t, w, e)
			if end == nil {
				t.Fatalf("the command did not reach %s: %v", tc.point, err)
			}
			end()
			assertExit(t, tc.name, err, contract.ExitRecoveryBlocks)
			if !errors.Is(err, engine.ErrJournalWrite) && !errors.Is(err, engine.ErrRestoreFailed) {
				t.Errorf("err = %v, want it to say that the run is open", err)
			}
			if w.record(t).Status == engine.StatusIdle {
				t.Fatal("the run is closed")
			}
		})
	}
}

// When the journal itself takes no write, a put-back says so with status 4 and
// can run again, whether it had begun or not.
func TestPutBackWithAJournalThatTakesNoWrite(t *testing.T) {
	requireFaultInjection(t)
	if os.Geteuid() == 0 {
		t.Skip("root can write into every folder")
	}
	t.Parallel()
	for _, begun := range []bool{false, true} {
		w := newPlacementWorld(t)
		want := w.live(t)
		cutOffLate(t, w)
		expect := w.live(t)
		if begun {
			expect = want
		}
		done := false
		w.fault = func(p engine.Point) {
			if done || (p == engine.PointRestored) != begun {
				return
			}
			done = true
			if err := os.Chmod(w.journal, 0o500); err != nil { //nolint:gosec // the failure under test
				t.Error(err)
			}
		}
		if !begun {
			w.fault("")
		}
		res, err := w.putBackAndEnd(t)
		w.fault = nil
		if err := os.Chmod(w.journal, 0o700); err != nil { //nolint:gosec // the test's own folder
			t.Fatal(err)
		}
		assertExit(t, "put-back", err, contract.ExitRecoveryBlocks)
		assertFiles(t, "after the stopped put-back", w.live(t), expect)
		for _, target := range res.Targets {
			if (target.Effect == engine.EffectNotDone) == begun {
				t.Errorf("begun %t: %s is reported as %q", begun, target.Target, target.Effect)
			}
		}
		if _, err := w.putBack(t); err != nil {
			t.Fatal(err)
		}
		assertFiles(t, "after the next put-back", w.live(t), want)
		w.assertClosed(t, "after the next put-back")
	}
}

// An undo that cannot record its end leaves the run open and says so.
func TestUndoThatCannotRecordItsEnd(t *testing.T) {
	requireFaultInjection(t)
	if os.Geteuid() == 0 {
		t.Skip("root can write into every folder")
	}
	t.Parallel()
	w := newPlacementWorld(t)
	before := w.live(t)
	w.mustApply(t, true)
	mode := func(m os.FileMode) {
		if err := os.Chmod(w.journal, m); err != nil {
			t.Error(err)
		}
	}
	w.fault = func(p engine.Point) {
		if p == engine.PointReceipt {
			mode(0o500)
		}
	}
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	_, err := undoWith(t, e)
	w.fault = nil
	w.table.Kill(self)
	mode(0o700)
	assertExit(t, "undo", err, contract.ExitRecoveryBlocks)
	if !errors.Is(err, engine.ErrRecoveryPending) {
		t.Fatalf("err = %v, want it to say that the run is open", err)
	}
	if _, err := w.putBack(t); err != nil {
		t.Fatal(err)
	}
	w.assertClosed(t, "after the put-back")
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, "at the end", w.live(t), before)
}

// The restore after a failed apply follows the same rule.
func TestRollbackChangesNothingWhenTheNoteCannotBeSaved(t *testing.T) {
	w := newWorld(t)
	e, self := w.engine(t)
	var end func()
	u := &editUnit{testUnit: testUnit{root: w.root}, edit: func() error {
		end = w.blockNotes(t)
		return w.save(pathA, personEdit)
	}}
	err := e.Apply(t.Context(), u, testPlan())
	assertExit(t, "apply", err, contract.ExitRecoveryBlocks)
	if !errors.Is(err, engine.ErrRestoreFailed) || !strings.Contains(err.Error(), "nothing was put back") || !strings.Contains(err.Error(), pathA) {
		t.Fatalf("err = %v, want a stopped restore that names the file", err)
	}
	applied := appliedState()
	applied[pathA] = ptr(personEdit)
	w.assertState(t, applied, "after the stopped restore")
	if rec := w.record(t); rec.Status == engine.StatusIdle {
		t.Fatal("the run was closed without the note")
	}

	end()
	w.table.Kill(self)
	next, _ := w.engine(t)
	_, err = next.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true})
	want := originalState()
	want[pathA] = ptr(personEdit)
	w.assertState(t, want, "after the next restore")
	assertLeft(t, w, err, pathA)
}

// The kit's block can go into a file that somebody edited after the backup.
// Going back to the backup would lose that edit.
func TestUndoRefusesAnEditInsideOurWrite(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	u := &testUnit{root: w.root, verifyOutcome: contract.OutcomeVerified, afterRun: func(context.Context) error {
		return w.save(pathB, personEdit)
	}}
	if err := e.Apply(t.Context(), u, testPlan()); err != nil {
		t.Fatal(err)
	}
	live := w.state(t)
	if got := live[pathB]; got == nil || !strings.HasPrefix(*got, personEdit) {
		t.Fatalf("pathB = %v, want the edit kept", got)
	}
	_, err := e.PlanUndo(t.Context())
	assertExit(t, "undo", err, contract.ExitDriftFound)
	if !strings.Contains(err.Error(), pathB) || strings.Contains(err.Error(), pathA) {
		t.Fatalf("err = %v, want pathB named and no other file", err)
	}
	w.assertState(t, live, "after the refused undo")
}

// dropFromRecord turns the record of the newest run into one of alpha.1, which
// does not record a write into a file that already held somebody's edit.
func dropFromRecord(t *testing.T, w *placementWorld, name string) {
	t.Helper()
	asAlpha1(t, w)
	change(t, w.journalFile(t, "after.json"), func(doc map[string]any) {
		var kept []any
		all, _ := doc["files"].([]any)
		for _, f := range all {
			if entry, _ := f.(map[string]any); entry["path"] != w.path(name) {
				kept = append(kept, f)
			}
		}
		if len(kept) != len(all)-1 {
			t.Fatalf("the record does not hold %s once", name)
		}
		doc["files"] = kept
	})
}

func TestUndoRefusesAFileThatAlpha1DidNotRecord(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	dropFromRecord(t, w, ".zshrc")
	before := w.live(t)
	_, err := w.undo(t)
	assertExit(t, "undo", err, contract.ExitDriftFound)
	if !strings.Contains(err.Error(), w.path(".zshrc")) || strings.Contains(err.Error(), w.path(".bashrc")) {
		t.Fatalf("err = %v, want only .zshrc named", err)
	}
	assertFiles(t, "after the refused undo", w.live(t), before)
}
