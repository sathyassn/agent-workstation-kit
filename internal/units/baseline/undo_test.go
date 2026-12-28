package baseline_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
)

const (
	undoRecordPath  = "/var/backups/agent-workstation-kit/baseline.json"
	undoReceiptPath = "/var/lib/agent-workstation-kit/public/baseline-receipt.json"
)

// removingTx removes files, and fails when it is about to remove failAt.
type removingTx struct {
	*fakeTx
	removed []string
	failAt  string
}

var errStopped = errors.New("stopped")

func (r *removingTx) Remove(_ context.Context, path string) error {
	if path == r.failAt {
		return errStopped
	}
	r.removed = append(r.removed, path)
	return os.Remove(filepath.Join(r.root, path))
}

func rootBaseline(t *testing.T, root string) *baseline.Unit {
	t.Helper()
	host, err := baseline.NewOSHost(root)
	if err != nil {
		t.Fatal(err)
	}
	u, err := baseline.New(baseline.Options{
		Scope: contract.ScopeRoot, BaselinePath: undoRecordPath, PublicReceiptPath: undoReceiptPath,
		Collector: &fakeCollector{view: sampleView()}, Host: host,
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// recordedBaseline returns a test root with an applied baseline, and its
// approved undo as the engine hands it over.
func recordedBaseline(t *testing.T) (string, contract.Plan) {
	t.Helper()
	root := t.TempDir()
	u := rootBaseline(t, root)
	p, err := u.Plan(t.Context(), contract.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Apply(t.Context(), newFakeTx(root), p); err != nil {
		t.Fatal(err)
	}
	undo, files, err := u.PlanRevert(t.Context(), baselineReceipt())
	if err != nil {
		t.Fatal(err)
	}
	undo.StagedInputs = &contract.Inputs{Files: files}
	return root, undo
}

func baselineReceipt() contract.Receipt { return contract.Receipt{Unit: contract.UnitBaseline} }

func left(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	for _, path := range []string{undoRecordPath, undoReceiptPath} {
		if _, err := os.Lstat(filepath.Join(root, path)); err == nil {
			paths = append(paths, path)
		}
	}
	return paths
}

func TestUndoRemovesTheReceiptAndThenTheRecord(t *testing.T) {
	t.Parallel()
	root, undo := recordedBaseline(t)
	if len(undo.Changes) != 2 || len(undo.CannotUndo) != 0 {
		t.Fatalf("undo = %+v", undo)
	}
	for _, ch := range undo.Changes {
		if ch.Action != contract.ActionRemove || ch.Before == "" {
			t.Errorf("change = %+v", ch)
		}
	}
	u := rootBaseline(t, root) // another process does the approved undo
	if err := u.CheckRevertPreconditions(t.Context(), undo, baselineReceipt(), false, nil); err != nil {
		t.Fatal(err)
	}
	tx := &removingTx{fakeTx: newFakeTx(root)}
	if err := u.Revert(t.Context(), tx, baselineReceipt()); err != nil {
		t.Fatal(err)
	}
	if want := []string{undoReceiptPath, undoRecordPath}; !slices.Equal(tx.removed, want) {
		t.Errorf("removed %v, want %v", tx.removed, want)
	}
	if rest := left(t, root); len(rest) != 0 {
		t.Errorf("left behind: %v", rest)
	}
	if _, _, err := u.PlanRevert(t.Context(), baselineReceipt()); !errors.Is(err, baseline.ErrNothingToUndo) {
		t.Errorf("second undo = %v, want ErrNothingToUndo", err)
	}
}

func TestUndoNeedsAnAdmittedPlan(t *testing.T) {
	t.Parallel()
	root, undo := recordedBaseline(t)
	u := rootBaseline(t, root)
	other := undo
	other.ID = "baseline-undo-0000000000000000"
	fewer := undo
	fewer.Changes = undo.Changes[:1]
	noInputs := undo
	noInputs.StagedInputs = nil
	for name, p := range map[string]contract.Plan{"other ID": other, "fewer changes": fewer, "no inputs": noInputs} {
		if err := u.CheckRevertPreconditions(t.Context(), p, baselineReceipt(), false, nil); !errors.Is(err, baseline.ErrPlanUnknown) {
			t.Errorf("%s = %v, want ErrPlanUnknown", name, err)
		}
	}
	tx := &removingTx{fakeTx: newFakeTx(root)}
	if err := u.Revert(t.Context(), tx, baselineReceipt()); !errors.Is(err, baseline.ErrBaselineImmutable) {
		t.Errorf("Revert = %v, want ErrBaselineImmutable", err)
	}
	if rest := left(t, root); len(rest) != 2 {
		t.Errorf("left = %v, want both files", rest)
	}
}

func TestUndoKeepsAChangedFile(t *testing.T) {
	t.Parallel()
	for _, path := range []string{undoRecordPath, undoReceiptPath} {
		for _, when := range []string{"before the check", "after the check"} {
			root, undo := recordedBaseline(t)
			u := rootBaseline(t, root)
			change := func() {
				if err := os.WriteFile(filepath.Join(root, path), []byte("mine\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if when == "before the check" {
				change()
			}
			err := u.CheckRevertPreconditions(t.Context(), undo, baselineReceipt(), false, nil)
			if when == "after the check" {
				if err != nil {
					t.Fatal(err)
				}
				change()
				err = u.Revert(t.Context(), &removingTx{fakeTx: newFakeTx(root)}, baselineReceipt())
			}
			if !errors.Is(err, baseline.ErrPlanDrifted) || !strings.Contains(err.Error(), path) {
				t.Errorf("%s changed %s: %v, want ErrPlanDrifted with the path", path, when, err)
			}
			if rest := left(t, root); len(rest) != 2 {
				t.Errorf("%s changed %s: left = %v, want both files", path, when, rest)
			}
		}
	}
}

func TestUndoContinuesAfterAStop(t *testing.T) {
	t.Parallel()
	root, undo := recordedBaseline(t)
	u := rootBaseline(t, root)
	if err := u.CheckRevertPreconditions(t.Context(), undo, baselineReceipt(), false, nil); err != nil {
		t.Fatal(err)
	}
	if err := u.Revert(t.Context(), &removingTx{fakeTx: newFakeTx(root), failAt: undoRecordPath}, baselineReceipt()); !errors.Is(err, errStopped) {
		t.Fatalf("Revert = %v, want the stop", err)
	}
	if rest := left(t, root); !slices.Equal(rest, []string{undoRecordPath}) {
		t.Fatalf("left = %v", rest)
	}

	again := rootBaseline(t, root)
	if err := again.CheckRevertPreconditions(t.Context(), undo, baselineReceipt(), false, nil); !errors.Is(err, baseline.ErrPlanDrifted) {
		t.Errorf("a new undo accepts the missing file: %v", err)
	}
	if err := again.CheckRevertPreconditions(t.Context(), undo, baselineReceipt(), true, nil); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if err := again.Revert(t.Context(), &removingTx{fakeTx: newFakeTx(root)}, baselineReceipt()); err != nil {
		t.Fatal(err)
	}
	if rest := left(t, root); len(rest) != 0 {
		t.Errorf("left = %v", rest)
	}
}

// The undo removes the receipt first. A record that is gone while the receipt
// is there was removed by somebody else.
func TestUndoDoesNotContinueInAnotherOrder(t *testing.T) {
	t.Parallel()
	root, undo := recordedBaseline(t)
	if err := os.Remove(filepath.Join(root, undoRecordPath)); err != nil {
		t.Fatal(err)
	}
	err := rootBaseline(t, root).CheckRevertPreconditions(t.Context(), undo, baselineReceipt(), true, nil)
	if !errors.Is(err, baseline.ErrPlanDrifted) {
		t.Fatalf("err = %v, want ErrPlanDrifted", err)
	}
}

func TestAccountBaselineHasNoUndo(t *testing.T) {
	t.Parallel()
	host, err := baseline.NewOSHost(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u, err := baseline.New(baseline.Options{
		Scope: contract.ScopeUser, BaselinePath: "/srv/agent-state/baseline.json",
		Collector: &fakeCollector{view: sampleView()}, Host: host,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := u.PlanRevert(t.Context(), baselineReceipt()); !errors.Is(err, baseline.ErrBaselineImmutable) {
		t.Errorf("PlanRevert = %v, want ErrBaselineImmutable", err)
	}
	if err := u.CheckRevertPreconditions(t.Context(), contract.Plan{Unit: u.ID()}, baselineReceipt(), false, nil); !errors.Is(err, baseline.ErrBaselineImmutable) {
		t.Errorf("CheckRevertPreconditions = %v, want ErrBaselineImmutable", err)
	}
	desc, err := u.Describe(t.Context())
	if err != nil || len(desc.Irreversible) == 0 {
		t.Errorf("the account baseline does not say that it stays: %+v, %v", desc.Irreversible, err)
	}
	rootDesc, err := rootBaseline(t, t.TempDir()).Describe(t.Context())
	if err != nil || len(rootDesc.Irreversible) != 0 {
		t.Errorf("the administrator baseline says that it has no undo: %+v, %v", rootDesc.Irreversible, err)
	}
}

func TestOneFileWithoutTheOtherIsNamed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		gone, stays string
		want        error
	}{
		{undoRecordPath, undoReceiptPath, baseline.ErrReceiptWithoutRecord},
		{undoReceiptPath, undoRecordPath, baseline.ErrRecordWithoutReceipt},
	} {
		root, _ := recordedBaseline(t)
		if err := os.Remove(filepath.Join(root, tc.gone)); err != nil {
			t.Fatal(err)
		}
		command := "sudo rm " + tc.stays
		lone, err := rootBaseline(t, root).LoneFile(t.Context())
		if err != nil || !errors.Is(lone, tc.want) || !strings.Contains(lone.Error(), command) {
			t.Errorf("LoneFile = %v, %v, want %v with %q", lone, err, tc.want, command)
		}
		// Without the record there is nothing that a new receipt could be made from.
		if _, err := rootBaseline(t, root).Plan(t.Context(), contract.Inputs{}); tc.gone == undoRecordPath && !errors.Is(err, tc.want) {
			t.Errorf("Plan = %v, want %v", err, tc.want)
		}
		status, err := rootBaseline(t, root).Status(t.Context())
		if err != nil || status.Applied || len(status.Drift) != 1 || !strings.Contains(status.Drift[0], command) {
			t.Errorf("Status = %+v (%v), want it to name %q", status, err, command)
		}
	}
}

// On macOS the folders of the kit have a space in their names.
func TestTheCommandQuotesThePath(t *testing.T) {
	t.Parallel()
	const folder = "/Library/Application Support/agent-workstation-kit"
	root := t.TempDir()
	host, err := baseline.NewOSHost(root)
	if err != nil {
		t.Fatal(err)
	}
	u, err := baseline.New(baseline.Options{
		Scope: contract.ScopeRoot, BaselinePath: folder + "/backups/baseline.json", PublicReceiptPath: folder + "/public/baseline-receipt.json",
		Collector: &fakeCollector{view: sampleView()}, Host: host,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, folder, "backups"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, folder, "backups", "baseline.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lone, err := u.LoneFile(t.Context())
	if want := "sudo rm '" + folder + "/backups/baseline.json'"; err != nil || lone == nil || !strings.HasSuffix(lone.Advice, want) {
		t.Errorf("LoneFile = %v, %v, want it to end with %q", lone, err, want)
	}
}

func TestVerifyCurrent(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(t *testing.T, root string)
		failed []contract.CheckName
	}{
		"untouched": {func(*testing.T, string) {}, nil},
		"no receipt": {func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, undoReceiptPath)); err != nil {
				t.Fatal(err)
			}
		}, []contract.CheckName{baseline.CheckPublicReceipt}},
		"changed record": {func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, undoRecordPath), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, []contract.CheckName{baseline.CheckBaselineRecord, baseline.CheckPublicReceipt}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, _ := recordedBaseline(t)
			tc.change(t, root)
			res, err := rootBaseline(t, root).VerifyCurrent(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			var failed []contract.CheckName
			for _, c := range res.Checks {
				if !c.OK {
					failed = append(failed, c.Name)
				}
			}
			if !slices.Equal(failed, tc.failed) || (res.Outcome == contract.OutcomeVerified) != (len(tc.failed) == 0) {
				t.Errorf("result = %+v, want failed checks %v", res, tc.failed)
			}
		})
	}
}
