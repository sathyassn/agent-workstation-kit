package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// TestUndoNamesAnEditDuringACommand: the run writes into the file after the
// command, so the edit is in what the run left, and the undo replaces it.
func TestUndoNamesAnEditDuringACommand(t *testing.T) {
	w := newWorld(t)
	w.cont.SetRun(func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
		return contract.CommandResult{}, w.save(pathB, personEdit)
	})
	e, _ := w.engine(t)
	u := &fileApplyUnit{apply: func(ctx context.Context, files contract.FileTx) error {
		tx := files.(contract.Tx)
		_, err := tx.Run(ctx, contract.Command{Argv: []string{"/usr/bin/true"}})
		return errors.Join(err, tx.EnsureBlock(ctx, pathB, contract.ManagedBlock{
			ID: "wskit-b", Begin: "# BEGIN wskit-b", End: "# END wskit-b", Body: "managed",
		}))
	}}
	if err := e.Apply(t.Context(), u, testPlan()); err != nil {
		t.Fatal(err)
	}
	p, err := e.PlanUndo(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.Undo(t.Context(), engine.ApprovalPhrase(p.Digest))
	if err != nil {
		t.Fatal(err)
	}
	w.assertState(t, originalState(), "after the undo")
	for what, targets := range map[string][]engine.RecoveryTarget{"preview": p.Targets, "result": res.Targets} {
		if len(targets) != 1 || targets[0].Target != pathB || len(targets[0].Kept) != 1 || targets[0].KeptNote() == "" {
			t.Fatalf("%s = %+v, want one copy of %s", what, targets, pathB)
		}
		if got := readFile(t, targets[0].Kept[0]); got != personEdit {
			t.Fatalf("%s: the copy holds %q, want %q", what, got, personEdit)
		}
	}
	if info, err := os.Stat(res.Backups); err != nil || !info.IsDir() || filepath.Base(res.Backups) != string(res.RunID) {
		t.Fatalf("the folder of what was there before the undo = %q, %v", res.Backups, err)
	}
}

// TestACopyThatCannotBeSaved: without the copy the change does not count as the
// run's own, so the rollback leaves the file and names it.
func TestACopyThatCannotBeSaved(t *testing.T) {
	w := newWorld(t)
	var end func()
	w.cont.SetRun(func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
		end = w.blockNotes(t)
		return contract.CommandResult{}, w.save(pathB, personEdit)
	})
	e, _ := w.engine(t)
	u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
		_, err := tx.(contract.Tx).Run(ctx, contract.Command{Argv: []string{"/usr/bin/true"}})
		end()
		return err
	}}
	err := e.Apply(t.Context(), u, testPlan())
	want := originalState()
	want[pathB] = ptr(personEdit)
	w.assertState(t, want, "after the rollback")
	assertLeft(t, w, err, pathB)
}
