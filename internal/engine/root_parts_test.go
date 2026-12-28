package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
)

// These tests cover what every administrator part shares: which saved preview
// an approval value allows, and what an undo may remove.

const (
	partRecordPath  = "/var/backups/agent-workstation-kit/baseline.json"
	partReceiptPath = "/var/lib/agent-workstation-kit/public/baseline-receipt.json"
	partFilePath    = "/etc/wskit-test/part.conf"
)

// filePart is an administrator part that writes one file and removes it again.
type filePart struct {
	root string
	id   contract.UnitID
	text string
	// broken makes the check after the change fail. partial makes it one that could not
	// look at everything.
	broken, partial bool
	// path is the file. Empty is partFilePath.
	path string
	// cut ends the program right after the change.
	cut bool
}

var _ engine.RootRevertUnit = filePart{}

func (u filePart) ID() contract.UnitID { return u.id }

func (u filePart) file() string {
	if u.path == "" {
		return partFilePath
	}
	return u.path
}

func (u filePart) Describe(context.Context) (contract.Description, error) {
	return contract.Description{Unit: u.id, Scope: contract.ScopeRoot, OwnedPaths: []string{u.file()}}, nil
}

func (u filePart) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: contract.PlanID("part-" + u.text), Unit: u.id}, nil
}

func (filePart) CheckPreconditions(context.Context, contract.Plan) error { return nil }

func (u filePart) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	err := tx.WriteFile(ctx, u.file(), []byte(u.text), 0o600, contract.Owner{UID: os.Getuid(), GID: os.Getgid()})
	if err == nil && u.cut {
		panic(crashSentinel{})
	}
	return err
}

func (u filePart) Verify(context.Context, contract.Plan) (contract.Result, error) {
	if u.broken {
		return contract.Result{Unit: u.id, Outcome: contract.OutcomeFailed}, nil
	}
	return contract.Result{Unit: u.id, Outcome: contract.OutcomeVerified, Checks: []contract.CheckResult{{Name: "file", OK: true, Partial: u.partial}}}, nil
}

func (u filePart) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: u.id}, nil
}

func (u filePart) PlanRevert(context.Context, contract.Receipt) (contract.Plan, map[string][]byte, error) {
	data, err := os.ReadFile(filepath.Join(u.root, u.file())) //nolint:gosec // test temp root
	if err != nil {
		return contract.Plan{}, nil, err
	}
	return contract.Plan{
		ID: "part-undo", Unit: u.id,
		Changes: []contract.Change{{Target: u.file(), Action: contract.ActionRemove, Before: "x", Risk: contract.RiskLow}},
	}, map[string][]byte{u.file(): data}, nil
}

func (filePart) CheckRevertPreconditions(context.Context, contract.Plan, contract.Receipt, bool, []string) error {
	return nil
}

func (u filePart) Revert(ctx context.Context, tx contract.Tx, _ contract.Receipt) error {
	return tx.Remove(ctx, u.file())
}

// partWorld returns a test machine without a baseline, and an administrator
// engine whose clock moves one second with each look.
func partWorld(t *testing.T) (*world, *engine.Engine) {
	t.Helper()
	w, open := partMachine(t)
	eng, _ := open()
	return w, eng
}

// partMachine is partWorld for more than one program. open starts the next one.
func partMachine(t *testing.T) (w *world, open func() (*engine.Engine, platform.ProcessIdentity)) {
	t.Helper()
	w = newWorld(t)
	pubDir := filepath.Dir(filepath.Join(w.root, partReceiptPath))
	for _, dir := range []string{pubDir, filepath.Dir(filepath.Join(w.root, partRecordPath))} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var seconds atomic.Int64
	start := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	return w, func() (*engine.Engine, platform.ProcessIdentity) {
		return w.engine(t, func(o *engine.Options) {
			o.Scope, o.CatalogOS = contract.ScopeRoot, "linux"
			o.PublicExportDir = pubDir
			o.Now = func() time.Time { return start.Add(time.Duration(seconds.Add(1)) * time.Second) }
			engine.SetIsRootForTest(o, true)
		})
	}
}

func baselinePart(t *testing.T, w *world, name string) *baseline.Unit {
	t.Helper()
	host, err := baseline.NewOSHost(w.root)
	if err != nil {
		t.Fatal(err)
	}
	view := sampleLinuxStateView()
	view.Hostname.Pretty = name
	u, err := baseline.New(baseline.Options{
		Scope: contract.ScopeRoot, BaselinePath: partRecordPath, PublicReceiptPath: partReceiptPath,
		Collector: staticCollector{view: view}, Host: host,
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func stagePart(t *testing.T, eng *engine.Engine, u engine.RootUnit) contract.Plan {
	t.Helper()
	p, err := eng.StageRootPlan(t.Context(), u, contract.Inputs{}, "")
	if err != nil {
		t.Fatalf("preview %s: %v", u.ID(), err)
	}
	return p
}

// applyApproved applies u with the saved plan that the phrase of p approves.
func applyApproved(t *testing.T, eng *engine.Engine, u engine.RootUnit, p contract.Plan) error {
	t.Helper()
	phrase := engine.ApprovalPhrase(p.Digest)
	saved, err := eng.ApprovedRootPlan(u.ID(), phrase)
	if err != nil {
		return err
	}
	return eng.ApplyRoot(t.Context(), u, saved, phrase)
}

func undoPart(t *testing.T, eng *engine.Engine, u engine.RootRevertUnit) error {
	t.Helper()
	receipt, found, err := eng.LatestVerifiedReceipt(u.ID())
	if err != nil || !found {
		t.Fatalf("receipt of %s: found %t, %v", u.ID(), found, err)
	}
	p, err := eng.StageRootRevert(t.Context(), u, receipt, "")
	if err != nil {
		return err
	}
	return eng.RevertRoot(t.Context(), u, p, engine.ApprovalPhrase(p.Digest))
}

func assertFile(t *testing.T, w *world, path string, want bool) {
	t.Helper()
	_, err := os.Lstat(filepath.Join(w.root, path))
	if (err == nil) != want {
		t.Errorf("%s exists = %t, want %t (%v)", path, err == nil, want, err)
	}
}

func TestApprovedRootPlanTakesOnlyTheNewestPreview(t *testing.T) {
	t.Parallel()
	w, eng := partWorld(t)
	first := stagePart(t, eng, baselinePart(t, w, "First"))
	second := stagePart(t, eng, baselinePart(t, w, "Second"))

	for _, phrase := range []string{"", "000000000000", engine.ApprovalPhrase(first.Digest)} {
		_, err := eng.ApprovedRootPlan(contract.UnitBaseline, phrase)
		if !errors.Is(err, engine.ErrApprovalChanged) || engine.ExitCode(err) != contract.ExitPersonMustAct {
			t.Errorf("value %q = %v, want ErrApprovalChanged", phrase, err)
		}
	}
	if _, err := eng.ApprovedRootPlan(contract.UnitMachineIdentity, engine.ApprovalPhrase(second.Digest)); !errors.Is(err, engine.ErrApprovalChanged) {
		t.Errorf("the value approves another part: %v", err)
	}
	got, err := eng.ApprovedRootPlan(contract.UnitBaseline, engine.ApprovalPhrase(second.Digest))
	if err != nil || got.Digest != second.Digest {
		t.Errorf("newest preview = %s, %v, want %s", got.Digest, err, second.Digest)
	}
	assertFile(t, w, partRecordPath, false)
}

func TestApprovalValueWorksOnce(t *testing.T) {
	t.Parallel()
	w, eng := partWorld(t)
	u := baselinePart(t, w, "Lab")
	p := stagePart(t, eng, u)
	if err := applyApproved(t, eng, u, p); err != nil {
		t.Fatal(err)
	}
	if err := applyApproved(t, eng, u, p); !errors.Is(err, engine.ErrApprovalChanged) {
		t.Errorf("the used value = %v, want ErrApprovalChanged", err)
	}
	if err := undoPart(t, eng, baselinePart(t, w, "Lab")); err != nil {
		t.Fatal(err)
	}
	assertFile(t, w, partRecordPath, false)
	assertFile(t, w, partReceiptPath, false)
	if err := applyApproved(t, eng, u, p); !errors.Is(err, engine.ErrApprovalChanged) {
		t.Errorf("the value from before the undo = %v, want ErrApprovalChanged", err)
	}
	assertFile(t, w, partRecordPath, false)

	// A new preview of the same state is a new approval.
	again := baselinePart(t, w, "Lab")
	if err := applyApproved(t, eng, again, stagePart(t, eng, again)); err != nil {
		t.Fatalf("apply after the undo: %v", err)
	}
	assertFile(t, w, partRecordPath, true)
}

func TestApprovalValueStaysAfterAFailedApply(t *testing.T) {
	t.Parallel()
	w, eng := partWorld(t)
	base := baselinePart(t, w, "Lab")
	if err := applyApproved(t, eng, base, stagePart(t, eng, base)); err != nil {
		t.Fatal(err)
	}
	part := filePart{root: w.root, id: contract.UnitMachineIdentity, text: "one\n"}
	p := stagePart(t, eng, part)
	part.broken = true
	if err := applyApproved(t, eng, part, p); err == nil {
		t.Fatal("an apply whose check fails reports success")
	}
	assertFile(t, w, partFilePath, false)
	part.broken = false
	if err := applyApproved(t, eng, part, p); err != nil {
		t.Fatalf("second try with the same value: %v", err)
	}
	assertFile(t, w, partFilePath, true)
}

func TestApplyRefusesAMachineThatChanged(t *testing.T) {
	t.Parallel()
	w, eng := partWorld(t)
	p := stagePart(t, eng, baselinePart(t, w, "Before"))
	err := applyApproved(t, eng, baselinePart(t, w, "After"), p)
	if !errors.Is(err, engine.ErrRootInputsChanged) || engine.ExitCode(err) != contract.ExitRefused {
		t.Fatalf("err = %v, want ErrRootInputsChanged", err)
	}
	assertFile(t, w, partRecordPath, false)
	assertFile(t, w, partReceiptPath, false)
}

func TestBaselineStaysWhileAnotherPartIsApplied(t *testing.T) {
	t.Parallel()
	w, eng := partWorld(t)
	base := baselinePart(t, w, "Lab")
	if err := applyApproved(t, eng, base, stagePart(t, eng, base)); err != nil {
		t.Fatal(err)
	}
	receipt, _, err := eng.LatestVerifiedReceipt(contract.UnitBaseline)
	if err != nil {
		t.Fatal(err)
	}
	early, err := eng.StageRootRevert(t.Context(), base, receipt, "")
	if err != nil {
		t.Fatal(err)
	}

	part := filePart{root: w.root, id: contract.UnitMachineIdentity, text: "one\n"}
	if err := applyApproved(t, eng, part, stagePart(t, eng, part)); err != nil {
		t.Fatal(err)
	}
	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, engine.ErrBaselineInUse) || engine.ExitCode(err) != contract.ExitRefused || !strings.Contains(err.Error(), string(contract.UnitMachineIdentity)) {
			t.Errorf("%s = %v, want ErrBaselineInUse with the part", what, err)
		}
	}
	refused("preview of the undo", undoPart(t, eng, base))
	refused("undo approved earlier", eng.RevertRoot(t.Context(), base, early, engine.ApprovalPhrase(early.Digest)))
	assertFile(t, w, partRecordPath, true)
	assertFile(t, w, partReceiptPath, true)

	if err := undoPart(t, eng, part); err != nil {
		t.Fatal(err)
	}
	assertFile(t, w, partFilePath, false)
	if err := undoPart(t, eng, base); err != nil {
		t.Fatalf("undo of the baseline after the part: %v", err)
	}
	assertFile(t, w, partRecordPath, false)
}

func TestUndoDoesNotRemoveAFileThatWasThereBefore(t *testing.T) {
	t.Parallel()
	w, eng := partWorld(t)
	base := baselinePart(t, w, "Lab")
	if err := applyApproved(t, eng, base, stagePart(t, eng, base)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.root, partFilePath), []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	part := filePart{root: w.root, id: contract.UnitMachineIdentity, text: "one\n"}
	if err := applyApproved(t, eng, part, stagePart(t, eng, part)); err != nil {
		t.Fatal(err)
	}
	err := undoPart(t, eng, part)
	if !errors.Is(err, engine.ErrRootInputsChanged) || !strings.Contains(err.Error(), partFilePath) {
		t.Errorf("undo = %v, want a refusal with the path", err)
	}
	assertFile(t, w, partFilePath, true)
}
