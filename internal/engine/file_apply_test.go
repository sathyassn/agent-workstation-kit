package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func TestApplyPreflightAfterWriteRollsBack(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	u := &testUnit{root: w.root, afterRun: func(context.Context) error {
		return fmt.Errorf("refused after writing: %w", contract.ErrApplyPreflight)
	}}

	err := e.Apply(t.Context(), u, testPlan())
	w.assertState(t, originalState(), "after preflight error following a write")
	if !errors.Is(err, engine.ErrApplyFailed) || !errors.Is(err, contract.ErrApplyPreflight) {
		t.Fatalf("apply error = %v, want ErrApplyFailed wrapping ErrApplyPreflight", err)
	}
	assertFailedFileApply(t, w)
}

func TestApplyPreflightAfterCommandRollsBack(t *testing.T) {
	w := newWorld(t)
	w.cont.SetRun(func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
		// Model a command changing a declared file without using a Tx write.
		// #nosec G703 -- this path is under the test's temporary root.
		err := os.WriteFile(filepath.Join(w.root, pathA), []byte("changed by command\n"), 0o600)
		return contract.CommandResult{}, err
	})
	e, _ := w.engine(t)
	err := e.Apply(t.Context(), &commandPreflightUnit{}, testPlan())
	w.assertState(t, originalState(), "after preflight error following a command")
	if !errors.Is(err, engine.ErrApplyFailed) || !errors.Is(err, contract.ErrApplyPreflight) {
		t.Fatalf("apply error = %v, want ErrApplyFailed wrapping ErrApplyPreflight", err)
	}
	assertFailedFileApply(t, w)
}

type commandPreflightUnit struct{ testUnit }

func (*commandPreflightUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	if _, err := tx.Run(ctx, contract.Command{Argv: []string{"/usr/bin/true"}}); err != nil {
		return err
	}
	return fmt.Errorf("refused after running a command: %w", contract.ErrApplyPreflight)
}

func TestApplyPreflightWithoutChangesKeepsNewerBytes(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	const newer = "operator edit after backup\n"
	u := &fileApplyUnit{apply: func(_ context.Context, _ contract.FileTx) error {
		// Simulate an operator edit arriving after backup. The unit itself
		// returns a preflight error without invoking any transaction writes.
		// #nosec G703 -- this path is under the test's temporary root.
		if err := os.WriteFile(filepath.Join(w.root, pathA), []byte(newer), 0o600); err != nil {
			return err
		}
		return fmt.Errorf("stale file: %w", contract.ErrApplyPreflight)
	}}

	err := e.Apply(t.Context(), u, testPlan())
	if !errors.Is(err, contract.ErrApplyPreflight) || errors.Is(err, engine.ErrApplyFailed) {
		t.Fatalf("apply error = %v, want a preflight refusal without rollback", err)
	}
	want := originalState()
	want[pathA] = ptr(newer)
	w.assertState(t, want, "after preflight refusal")
	assertFailedFileApply(t, w)
}

func TestApplySkippedPlanDoesNotStartRun(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	u := &fileApplyUnit{apply: func(context.Context, contract.FileTx) error {
		return errors.New("skipped plan entered the unit's Apply")
	}}
	p := testPlan()
	outcome := contract.OutcomeSkipped
	p.Outcome = &outcome

	if err := e.Apply(t.Context(), u, p); err != nil {
		t.Fatal(err)
	}
	if rec := w.record(t); rec != nil {
		t.Fatalf("skipped plan wrote an intent record: %+v", rec)
	}
	w.assertState(t, originalState(), "after skipping apply")
}

func TestFileTxReplaceFile(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	// #nosec G302 -- use a distinct mode on a temporary file to check preservation.
	if err := os.Chmod(filepath.Join(w.root, pathA), 0o640); err != nil {
		t.Fatal(err)
	}
	u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
		if err := tx.ReplaceFile(ctx, pathA, fileDigest("old-a\n"), []byte("updated\n")); err != nil {
			return err
		}
		if err := tx.ReplaceFile(ctx, pathC, fileDigest("old-c\n"), nil); err != nil {
			return err
		}
		return tx.ReplaceFile(ctx, pathD, "", []byte{})
	}}
	if err := e.Apply(t.Context(), u, testPlan()); err != nil {
		t.Fatal(err)
	}
	want := originalState()
	want[pathA], want[pathC], want[pathD] = ptr("updated\n"), nil, ptr("")
	w.assertState(t, want, "after replace, remove and empty-file creation")
	info, err := os.Stat(filepath.Join(w.root, pathA))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o640 {
		t.Errorf("replacement mode = %v, want 0640", mode)
	}
	rec := w.record(t)
	if rec == nil {
		t.Fatal("apply did not write an intent record")
	}
	r := w.receipt(t, rec.RunID)
	if r == nil || r.Outcome != contract.OutcomeVerified || len(r.Changes) != 3 {
		t.Fatalf("receipt = %+v, want three verified changes", r)
	}
	for i, want := range []contract.ChangeAction{contract.ActionReplace, contract.ActionRemove, contract.ActionCreate} {
		if ch := r.Changes[i]; ch.Action != want || ch.Backup == "" {
			t.Errorf("change %d = %+v, want %s with backup reference", i, ch, want)
		}
	}
}

func TestFileTxDigestMismatchRollsBackEarlierFiles(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
		if err := tx.ReplaceFile(ctx, pathA, fileDigest("old-a\n"), []byte("updated\n")); err != nil {
			t.Errorf("replace first file: %v", err)
			return err
		}
		if err := tx.ReplaceFile(ctx, pathD, "", []byte("new file\n")); err != nil {
			t.Errorf("create second file: %v", err)
			return err
		}
		return tx.ReplaceFile(ctx, pathB, fileDigest("stale preview\n"), []byte("wrong bytes\n"))
	}}
	err := e.Apply(t.Context(), u, testPlan())
	if !errors.Is(err, engine.ErrApplyFailed) || !errors.Is(err, engine.ErrTargetChanged) {
		t.Fatalf("apply error = %v, want ErrApplyFailed wrapping ErrTargetChanged from the last file", err)
	}
	w.assertState(t, originalState(), "after a later file's digest mismatch")
	w.assertNoTemps(t)
	assertFailedFileApply(t, w)
}

type fileApplyUnit struct {
	testUnit
	apply func(context.Context, contract.FileTx) error
}

func (u *fileApplyUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	files, ok := tx.(contract.FileTx)
	if !ok {
		return errors.New("engine transaction does not implement FileTx")
	}
	return u.apply(ctx, files)
}

func (*fileApplyUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: contract.UnitShell, Outcome: contract.OutcomeVerified}, nil
}

func fileDigest(data string) contract.Digest {
	sum := sha256.Sum256([]byte(data))
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func assertFailedFileApply(t *testing.T, w *world) {
	t.Helper()
	rec := w.record(t)
	if rec == nil || rec.Status != engine.StatusIdle {
		t.Fatalf("record = %+v, want idle", rec)
	}
	r := w.receipt(t, rec.RunID)
	if r == nil || r.RunID != rec.RunID || r.Unit != rec.Unit || r.PlanDigest != testPlan().Digest ||
		r.Outcome != contract.OutcomeFailed || len(r.Changes) != 0 {
		t.Fatalf("receipt = %+v, want an empty failed receipt for run %s", r, rec.RunID)
	}
}
