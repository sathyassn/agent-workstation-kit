package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const (
	rootTestTarget = "/etc/example.conf"
	rootTestInput  = "profile.toml"
	rootTestBefore = "original"
	rootTestAfter  = "approved"
	rootTestCommit = "reviewed-revision"
)

type rootTestUnit struct {
	oneFileUnit
	check  func(contract.Plan) error
	status func() (contract.Status, error)
	verify func()
	calls  int
}

func (*rootTestUnit) ID() contract.UnitID { return contract.UnitBaseline }

func (u *rootTestUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{Unit: u.ID(), Scope: contract.ScopeRoot, OwnedPaths: []string{u.path}}, nil
}

func (u *rootTestUnit) Plan(_ context.Context, in contract.Inputs) (contract.Plan, error) {
	if len(in.Files[rootTestInput]) == 0 {
		return contract.Plan{}, errors.New("missing profile")
	}
	return contract.Plan{ID: "root-plan", Unit: u.ID()}, nil
}

func (u *rootTestUnit) CheckPreconditions(_ context.Context, p contract.Plan) error {
	if u.check != nil {
		return u.check(p)
	}
	return nil
}

func (u *rootTestUnit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	u.calls++
	return tx.WriteFile(ctx, u.path, p.StagedInputs.Files[rootTestInput], 0o600, contract.Owner{UID: os.Getuid(), GID: os.Getgid()})
}

func (u *rootTestUnit) Status(context.Context) (contract.Status, error) {
	if u.status != nil {
		return u.status()
	}
	return contract.Status{Unit: u.ID()}, nil
}

func (u *rootTestUnit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if u.verify != nil {
		u.verify()
	}
	return u.oneFileUnit.Verify(ctx, p)
}

func rootTestEngine(t *testing.T) (*Engine, *rootTestUnit, contract.Plan) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "root")
	target := filepath.Join(root, rootTestTarget)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(rootTestBefore), 0o600); err != nil {
		t.Fatal(err)
	}
	table := platformtest.NewProcessTable("boot")
	e, err := New(Options{
		JournalDir: filepath.Join(dir, "journal"), HostLock: filepath.Join(dir, "host.lock"),
		Root: root, Scope: contract.ScopeRoot, Inspector: table.Inspector(table.Spawn()),
		Containment: platformtest.NewContainment(table), isRoot: func() bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	u := &rootTestUnit{oneFileUnit: oneFileUnit{path: rootTestTarget}}
	profile := []byte(rootTestAfter)
	p, err := e.StageRootPlan(t.Context(), u, contract.Inputs{Files: map[string][]byte{rootTestInput: profile}}, rootTestCommit)
	if err != nil {
		t.Fatal(err)
	}
	profile[0] = 'X'
	return e, u, p
}

func TestRootApprovalBlocksWithoutTakingLocks(t *testing.T) {
	t.Parallel()
	e, u, p := rootTestEngine(t)
	ctx := t.Context()
	if err := e.Apply(ctx, u, p); !errors.Is(err, ErrRootApprovalRequired) {
		t.Fatalf("Apply without root admission returned %v", err)
	}
	if err := e.ApplyRoot(ctx, u, p, ApprovalPhrase(p.Digest)); err != nil {
		t.Fatal(err)
	}
	rec, err := e.readRecord()
	if err != nil || rec.RootApproval == nil || rec.RootApproval.FleetCommit != rootTestCommit || rec.RootApproval.Time.IsZero() {
		t.Fatalf("read root approval: %v (%v)", rec, err)
	}
	rcpt := e.receiptPath(rec.RunID)
	before, err := readFileAt(rcpt)
	if err != nil {
		t.Fatal(err)
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		t.Fatal(err)
	}
	defer l.releaseHost()
	if err := l.withJournal(ctx, func() error {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := e.ApplyRoot(ctx, u, p, "declined"); ExitCode(err) != contract.ExitPersonMustAct {
			t.Errorf("declined approval exit = %d (%v)", ExitCode(err), err)
		}
		forged := p
		forged.Changes = []contract.Change{{Target: rootTestTarget, Action: contract.ActionRemove}}
		if err := e.ApplyRoot(ctx, u, forged, ApprovalPhrase(p.Digest)); ExitCode(err) != contract.ExitPersonMustAct {
			t.Errorf("modified plan exit = %d (%v)", ExitCode(err), err)
		}
		if err := e.BlockRootStep(u.ID(), p.Digest, true); ExitCode(err) != contract.ExitPersonMustAct {
			t.Errorf("failed sudo exit = %d (%v)", ExitCode(err), err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if u.calls != 1 {
		t.Errorf("Apply calls = %d, want only the approved call", u.calls)
	}
	after, err := readFileAt(rcpt)
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("earlier receipt changed (%v)", err)
	}
	if current, err := e.readRecord(); err != nil || current.RunID != rec.RunID || current.Status != StatusIdle {
		t.Errorf("earlier record changed: %v (%v)", current, err)
	}
	dir := filepath.Join(e.opts.JournalDir, handoversDir)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 3 {
		t.Fatalf("hand-over entries = %v (%v)", entries, err)
	}
	var failed, declined int
	for _, file := range entries {
		data, err := readFileAt(filepath.Join(dir, file.Name()))
		if err != nil || !bytes.Contains(data, []byte(`"status": "blocked"`)) {
			t.Fatalf("hand-over missing blocked status (%v)", err)
		}
		if bytes.Contains(data, []byte("sudo failed")) {
			failed++
		}
		if bytes.Contains(data, []byte("approval declined")) {
			declined++
		}
	}
	if failed != 1 || declined != 2 {
		t.Errorf("hand-over reasons = %d failed, %d declined", failed, declined)
	}
}

func TestRootCannotApplyUserUnitToHost(t *testing.T) {
	t.Parallel()
	e := &Engine{opts: Options{Scope: contract.ScopeUser, isRoot: func() bool { return true }}}
	u := oneFileUnit{path: rootTestTarget}
	err := e.Apply(t.Context(), u, contract.Plan{Unit: u.ID()})
	if ExitCode(err) != contract.ExitRefused || !strings.Contains(err.Error(), "root cannot run user-scope units") {
		t.Fatalf("user-scope apply as root returned exit %d (%v)", ExitCode(err), err)
	}
}

func TestApplyRootRecordsCallerWithoutRoot(t *testing.T) {
	t.Parallel()
	e, u, p := rootTestEngine(t)
	e.opts.isRoot = func() bool { return false }
	err := e.ApplyRoot(t.Context(), u, p, ApprovalPhrase(p.Digest))
	const reason = "root privileges required"
	if ExitCode(err) != contract.ExitPersonMustAct || !strings.Contains(err.Error(), reason) {
		t.Errorf("non-root apply returned exit %d (%v)", ExitCode(err), err)
	}
	dir := filepath.Join(e.opts.JournalDir, handoversDir)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("hand-over entries = %v (%v)", entries, err)
	}
	data, err := readFileAt(filepath.Join(dir, entries[0].Name()))
	if err != nil || !bytes.Contains(data, []byte(`"status": "blocked"`)) ||
		!bytes.Contains(data, []byte(`"reason": "`+reason+`"`)) {
		t.Errorf("hand-over did not record blocked status and missing root privileges: %s (%v)", data, err)
	}
	assertNoRootMutation(t, e, u)
}

type notifyInspector struct {
	ProcessInspector
	ready chan struct{}
}

func (i notifyInspector) Self(ctx context.Context) (platform.ProcessIdentity, error) {
	close(i.ready)
	identity, err := i.ProcessInspector.Self(ctx)
	if err != nil {
		return platform.ProcessIdentity{}, err
	}
	return identity, nil
}

func TestRootRejectsStagedInputChangedAfterApproval(t *testing.T) {
	t.Parallel()
	e, u, p := rootTestEngine(t)
	// Self is called after approval and immediately before waiting on the
	// host lock. Change a staged file while the transaction cannot proceed.
	ready := make(chan struct{})
	e.opts.Inspector = notifyInspector{ProcessInspector: e.opts.Inspector, ready: ready}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		t.Fatal(err)
	}
	defer l.releaseHost()
	done := make(chan error, 1)
	go func() { done <- e.ApplyRoot(ctx, u, p, ApprovalPhrase(p.Digest)) }()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("apply did not reach the host lock")
	}
	staged, err := e.readRootBundle(p.Digest)
	if err != nil {
		t.Fatal(err)
	}
	staged.Files[rootTestInput] = []byte("modified")
	if err := e.writeJSON(e.rootPlanPath(p.Digest), staged); err != nil {
		t.Fatal(err)
	}
	l.releaseHost()
	if err := <-done; !errors.Is(err, ErrRootInputsChanged) || ExitCode(err) != contract.ExitRefused {
		t.Fatalf("tampered input was accepted: %v", err)
	}
	assertNoRootMutation(t, e, u)
}

func TestRootChecksPreconditionsUnderBothLocks(t *testing.T) {
	t.Parallel()
	e, u, p := rootTestEngine(t)
	u.check = func(p contract.Plan) error {
		for _, name := range []string{e.opts.HostLock, e.journalLockPath()} {
			f, err := os.Open(name) //nolint:gosec // The lock paths are under the test's temporary directory.
			if err != nil {
				t.Fatal(err)
			}
			err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			_ = f.Close()
			if !errors.Is(err, unix.EWOULDBLOCK) {
				t.Fatalf("precondition ran without lock %q: %v", name, err)
			}
		}
		if string(p.StagedInputs.Files[rootTestInput]) != rootTestAfter {
			t.Fatal("precondition did not receive the staged input")
		}
		return errors.New("target drifted")
	}
	if err := e.ApplyRoot(t.Context(), u, p, ApprovalPhrase(p.Digest)); !errors.Is(err, ErrRootInputsChanged) {
		t.Fatalf("failed precondition was accepted: %v", err)
	}
	assertNoRootMutation(t, e, u)
}

func assertNoRootMutation(t *testing.T, e *Engine, u *rootTestUnit) {
	t.Helper()
	if u.calls != 0 {
		t.Errorf("Apply called %d times", u.calls)
	}
	if data, err := os.ReadFile(e.real(rootTestTarget)); err != nil || string(data) != rootTestBefore {
		t.Errorf("target changed (%v)", err)
	}
	for _, name := range []string{recordFile, receiptsDir, backupsDir} {
		if _, err := os.Stat(filepath.Join(e.opts.JournalDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("transaction created %s: %v", name, err)
		}
	}
}

func TestRootApplyUsesVerifiedSnapshot(t *testing.T) {
	t.Parallel()
	e, u, p := rootTestEngine(t)
	u.check = func(probe contract.Plan) error {
		probe.StagedInputs.Files[rootTestInput][0] = 'X'
		delete(probe.InputHashes, rootTestInput)
		return nil
	}
	if err := e.ApplyRoot(t.Context(), u, p, ApprovalPhrase(p.Digest)); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(e.real(rootTestTarget)); err != nil || string(data) != rootTestAfter {
		t.Fatalf("applied bytes differ from the approved snapshot (%v)", err)
	}
	rec, err := e.readRecord()
	if err != nil {
		t.Fatal(err)
	}
	u.check = nil
	if err := e.ApplyRoot(t.Context(), u, p, ApprovalPhrase(p.Digest)); err != nil {
		t.Fatal(err)
	}
	var audit rootApproval
	ok, err := readJSON(filepath.Join(e.opts.JournalDir, rootApprovalsDir, string(rec.RunID)+jsonExt), &audit)
	if err != nil || !ok || audit != *rec.RootApproval {
		t.Fatalf("first approval was lost after another run (%v)", err)
	}
}

func TestRootResumeUsesOnlyApprovedInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		tampered bool
	}{
		{name: "reapply snapshotted inputs"},
		{name: "restore and reject modified inputs", tampered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, u, p := rootTestEngine(t)
			interrupt := errors.New("interrupted")
			u.verify = func() {
				panic(interrupt)
			}
			func() {
				defer func() {
					got, ok := recover().(error)
					if !ok || !errors.Is(got, interrupt) {
						t.Fatalf("apply did not reach the interruption point: %v", got)
					}
				}()
				_ = e.ApplyRoot(t.Context(), u, p, ApprovalPhrase(p.Digest))
			}()
			u.verify = nil
			rec, err := e.readRecord()
			if err != nil || rec == nil || rec.RootApproval == nil {
				t.Fatalf("interrupted apply did not retain approval (%v)", err)
			}
			if tc.tampered {
				bundle, err := e.readRootBundle(p.Digest)
				if err != nil {
					t.Fatal(err)
				}
				delete(bundle.Files, rootTestInput)
				if err := e.writeJSON(e.rootPlanPath(p.Digest), bundle); err != nil {
					t.Fatal(err)
				}
			}
			res, err := e.Resume(t.Context(), nil, ResumeOptions{
				ResolveRootUnit: func(_ context.Context, id contract.UnitID) (RootUnit, error) {
					if id != u.ID() {
						t.Fatalf("resolved %s, want %s", id, u.ID())
					}
					return u, nil
				},
			})
			data, readErr := os.ReadFile(e.real(rootTestTarget))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.tampered {
				if !errors.Is(err, ErrRootInputsChanged) || res.Action != ResumeRestored || u.calls != 1 || string(data) != rootTestBefore {
					t.Fatalf("expected restore without reapply, got %v after %d apply calls (%v)", res, u.calls, err)
				}
				return
			}
			if err != nil || res.Action != ResumeReapplied || u.calls != 2 || string(data) != rootTestAfter {
				t.Fatalf("expected reapply, got %v after %d apply calls (%v)", res, u.calls, err)
			}
			reapplied, err := e.readRecord()
			if err != nil || reapplied == nil || reapplied.RootApproval == nil || *reapplied.RootApproval != *rec.RootApproval {
				t.Fatalf("reapply did not preserve the original approval (%v)", err)
			}
		})
	}
}

func TestApplyRootWithDriftChoices(t *testing.T) {
	t.Parallel()
	e, u, p := rootTestEngine(t)
	ctx := t.Context()
	phrase := ApprovalPhrase(p.Digest)
	const driftDetail = "managed root setting changed"
	u.status = func() (contract.Status, error) {
		return contract.Status{Unit: u.ID(), Drift: []string{driftDetail}}, nil
	}

	// ApplyWithDrift must still refuse root-scope units without root admission.
	if err := e.ApplyWithDrift(ctx, u, p, DriftReapply); !errors.Is(err, ErrRootApprovalRequired) {
		t.Fatalf("ApplyWithDrift on root unit = %v, want ErrRootApprovalRequired", err)
	}

	// Invalid drift choice fails fast with ErrDriftChoice.
	if err := e.ApplyRootWithDrift(ctx, u, p, phrase, DriftChoice("bogus")); !errors.Is(err, ErrDriftChoice) || ExitCode(err) != contract.ExitRefused {
		t.Fatalf("ApplyRootWithDrift(bogus) = %v (exit %d), want ErrDriftChoice", err, ExitCode(err))
	}

	// A drift choice must never bypass approval phrase verification.
	if err := e.ApplyRootWithDrift(ctx, u, p, "declined", DriftReapply); !errors.Is(err, ErrRootApprovalRequired) || ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("ApplyRootWithDrift(declined, re-apply) = %v (exit %d), want ErrRootApprovalRequired", err, ExitCode(err))
	}

	// Approved ApplyRoot without a drift choice refuses with ErrDriftFound.
	if err := e.ApplyRoot(ctx, u, p, phrase); !errors.Is(err, ErrDriftFound) || ExitCode(err) != contract.ExitDriftFound {
		t.Fatalf("ApplyRoot with drift = %v (exit %d), want ErrDriftFound", err, ExitCode(err))
	}

	// Adopt returns ErrAdoptPending without mutating the target.
	if err := e.ApplyRootWithDrift(ctx, u, p, phrase, DriftAdopt); !errors.Is(err, ErrAdoptPending) || !errors.Is(err, ErrDriftFound) {
		t.Fatalf("ApplyRootWithDrift(adopt) = %v, want ErrAdoptPending wrapping ErrDriftFound", err)
	}

	// Ignore records the accepted drift and leaves target and receipts untouched.
	if err := e.ApplyRootWithDrift(ctx, u, p, phrase, DriftIgnore); err != nil {
		t.Fatalf("ApplyRootWithDrift(ignore) = %v, want nil", err)
	}
	if u.calls != 0 {
		t.Fatalf("Apply calls before re-apply = %d, want 0", u.calls)
	}
	if data, err := os.ReadFile(e.real(rootTestTarget)); err != nil || string(data) != rootTestBefore {
		t.Fatalf("target changed on ignore: %q (%v)", data, err)
	}
	if rec, err := e.readRecord(); err != nil || rec != nil {
		t.Fatalf("record written on ignore: %+v (%v)", rec, err)
	}
	accepted, err := filepath.Glob(filepath.Join(e.opts.JournalDir, "accepted-drift", "*.json"))
	if err != nil || len(accepted) != 1 {
		t.Fatalf("accepted-drift files = %v, %v", accepted, err)
	}
	if data, err := readFileAt(accepted[0]); err != nil || !bytes.Contains(data, []byte(driftDetail)) {
		t.Fatalf("accepted-drift missing detail: %q (%v)", data, err)
	}

	// Approved re-apply reconciles the drifted root target and records root approval.
	if err := e.ApplyRootWithDrift(ctx, u, p, phrase, DriftReapply); err != nil {
		t.Fatalf("ApplyRootWithDrift(re-apply) = %v, want nil", err)
	}
	if u.calls != 1 {
		t.Fatalf("Apply calls after re-apply = %d, want 1", u.calls)
	}
	if data, err := os.ReadFile(e.real(rootTestTarget)); err != nil || string(data) != rootTestAfter {
		t.Fatalf("target after re-apply = %q, want %q (%v)", data, rootTestAfter, err)
	}
	rec, err := e.readRecord()
	if err != nil || rec == nil || rec.Status != StatusIdle || rec.RootApproval == nil || rec.RootApproval.FleetCommit != rootTestCommit {
		t.Fatalf("record after root re-apply = %+v (%v)", rec, err)
	}
}
