package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// editTarget changes a declared file as another program would.
func (w *world) editTarget(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(w.root, path), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// noteRun returns an option that keeps the run that the hook was told.
func noteRun(run *engine.StartingRun) func(*engine.Options) {
	return func(o *engine.Options) {
		o.BeforeChange = func(_ context.Context, r engine.StartingRun) error { *run = r; return nil }
	}
}

func TestBeforeChangeRunsWithABackupAndNoChange(t *testing.T) {
	w := newWorld(t)
	var calls int
	var seen engine.StartingRun
	e, self := w.engine(t, func(o *engine.Options) {
		o.BeforeChange = func(_ context.Context, r engine.StartingRun) error {
			calls++
			seen = r
			w.assertState(t, originalState(), "in the hook")
			if rec := w.record(t); rec != nil {
				t.Errorf("the run is recorded as begun before the hook: %+v", rec)
			}
			if _, err := os.Stat(filepath.Join(w.journal, "backups", string(r.RunID), "manifest.json")); err != nil {
				t.Errorf("no backup when the hook runs: %v", err)
			}
			return nil
		}
	})
	if err := e.Apply(context.Background(), &testUnit{root: w.root}, testPlan()); err != nil {
		t.Fatal(err)
	}
	if rec := w.record(t); calls != 1 || seen.RunID != rec.RunID || seen.Unit != contract.UnitShell || seen.Executor != self {
		t.Fatalf("the hook ran %d times with %+v; the run is %s", calls, seen, rec.RunID)
	}
}

func TestBeforeChangeErrorChangesNothing(t *testing.T) {
	w := newWorld(t)
	refused := errors.New("the timer did not start")
	e, _ := w.engine(t, func(o *engine.Options) {
		o.BeforeChange = func(context.Context, engine.StartingRun) error { return refused }
	})
	if err := e.Apply(context.Background(), &testUnit{root: w.root}, testPlan()); !errors.Is(err, refused) {
		t.Fatalf("Apply = %v, want the error of the hook", err)
	}
	w.assertState(t, originalState(), "after a refusal")
	if rec := w.record(t); rec != nil {
		t.Fatalf("a refused run is recorded: %+v", rec)
	}
	e, _ = w.engine(t)
	if err := e.Apply(context.Background(), &testUnit{root: w.root}, testPlan()); err != nil {
		t.Fatalf("the next apply: %v", err)
	}
}

func TestTakeBackUndoesAFinishedRun(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	u := &testUnit{root: w.root}
	var run engine.StartingRun
	e, _ := w.engine(t, noteRun(&run))
	if err := e.Apply(ctx, u, testPlan()); err != nil {
		t.Fatal(err)
	}
	for i := range 2 { // the second call finds everything done
		res, err := e.TakeBack(ctx, run.RunID)
		if err != nil || res.Unchanged || len(res.Left) != 0 || res.Unit != contract.UnitShell {
			t.Fatalf("TakeBack %d = %+v, %v", i+1, res, err)
		}
		w.assertState(t, originalState(), "after the take-back")
		if rec := w.record(t); rec.Status != engine.StatusIdle {
			t.Fatalf("the journal is still open: %+v", rec)
		}
	}
	if err := e.Apply(ctx, u, testPlan()); err != nil {
		t.Fatalf("the part cannot be applied again: %v", err)
	}
}

// TestTakeBackReturnsToTheRunBefore: only the last run goes back.
func TestTakeBackReturnsToTheRunBefore(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	var run engine.StartingRun
	e, _ := w.engine(t, noteRun(&run))
	first, second := &oneFileUnit{text: "first\n"}, &oneFileUnit{text: "second\n"}
	if err := e.Apply(ctx, first, testPlan()); err != nil {
		t.Fatal(err)
	}
	old := run.RunID
	if err := e.Apply(ctx, second, testPlan()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.TakeBack(ctx, old); !errors.Is(err, engine.ErrRecoveryPending) {
		t.Fatalf("TakeBack of the older run = %v, want a refusal", err)
	}
	if got := w.state(t)[pathA]; got == nil || *got != "second\n" {
		t.Fatal("a refused take-back changed the file")
	}
	if res, err := e.TakeBack(ctx, run.RunID); err != nil || len(res.Left) != 0 {
		t.Fatalf("TakeBack = %+v, %v", res, err)
	}
	if got := w.state(t)[pathA]; got == nil || *got != "first\n" {
		t.Fatal("the take-back did not stop at the run before")
	}
}

func TestTakeBackLeavesAndNamesAFileThatSomebodyChanged(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	u := &testUnit{root: w.root}
	var run engine.StartingRun
	e, _ := w.engine(t, noteRun(&run))
	if err := e.Apply(ctx, u, testPlan()); err != nil {
		t.Fatal(err)
	}
	w.editTarget(t, pathA, "somebody else\n")
	res, err := e.TakeBack(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	want := originalState()
	want[pathA] = ptr("somebody else\n")
	w.assertState(t, want, "after the take-back")
	if len(res.Left) != 1 || res.Left[0].Target != pathA || res.Left[0].Saved == "" || res.Left[0].Command != "" {
		t.Fatalf("Left = %+v, want %s with its saved copy and no command", res.Left, pathA)
	}
}

// TestTakeBackIgnoresDependants: a part that needs this one does not stop a
// take-back, and is checked again before its next use.
func TestTakeBackIgnoresDependants(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	u := &oneFileUnit{text: "x\n"}
	var run engine.StartingRun
	e, _ := w.engine(t, noteRun(&run))
	if err := e.Apply(ctx, u, testPlan()); err != nil {
		t.Fatal(err)
	}
	guarded := run.RunID
	dep := &oneFileUnit{id: contract.UnitAgentSettings, path: pathD, text: "dep\n", needs: []contract.UnitID{contract.UnitShell}}
	p := testPlan()
	p.Unit = dep.ID()
	if err := e.Apply(ctx, dep, p); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RevertUnit(ctx, contract.UnitShell, resolverFor(u), engine.RevertOptions{}); !errors.Is(err, engine.ErrHasDependants) {
		t.Fatalf("RevertUnit = %v, want ErrHasDependants", err)
	}
	if res, err := e.TakeBack(ctx, guarded); err != nil || len(res.Left) != 0 {
		t.Fatalf("TakeBack = %+v, %v", res, err)
	}
	if got := w.state(t)[pathA]; got == nil || *got != *originalState()[pathA] {
		t.Fatal("the file is not back")
	}
}

func TestTakeBackOfARunThatNeverBegan(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	u := &testUnit{root: w.root}
	var run engine.StartingRun
	e, _ := w.engine(t, func(o *engine.Options) {
		o.BeforeChange = func(_ context.Context, r engine.StartingRun) error { run = r; return errors.New("stop") }
	})
	_ = e.Apply(ctx, u, testPlan())
	res, err := e.TakeBack(ctx, run.RunID)
	if err != nil || !res.Unchanged {
		t.Fatalf("TakeBack = %+v, %v, want unchanged", res, err)
	}
	w.assertState(t, originalState(), "after it")
}

func TestTakeBackRefusals(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	u := &testUnit{root: w.root}
	var run engine.StartingRun
	e, _ := w.engine(t, noteRun(&run))
	if err := e.Apply(ctx, u, testPlan()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.TakeBack(ctx, "../x"); !errors.Is(err, engine.ErrInvalidOptions) {
		t.Errorf("bad run number: %v", err)
	}
	// A lost result is damage. It is not a run that never began.
	if err := os.Remove(filepath.Join(w.journal, "receipts", string(run.RunID)+".json")); err != nil {
		t.Fatal(err)
	}
	if res, err := e.TakeBack(ctx, run.RunID); !errors.Is(err, engine.ErrRecordUnusable) || res.Unchanged {
		t.Errorf("lost result: %+v, %v", res, err)
	}
	w.assertState(t, appliedState(), "after the refusals")
}

// TestConfirmedRunIsNotTakenBack: the proof lies with the backup of the run. While
// one is there and cannot be read, nothing goes back.
func TestConfirmedRunIsNotTakenBack(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	u := &testUnit{root: w.root}
	var run engine.StartingRun
	e, _ := w.engine(t, noteRun(&run))
	if err := e.Apply(ctx, u, testPlan()); err != nil {
		t.Fatal(err)
	}
	if ok, err := e.RunConfirmed(run.RunID); ok || err != nil {
		t.Fatalf("confirmed before the answer: %t, %v", ok, err)
	}
	if err := e.ConfirmRun(ctx, run.RunID); err != nil {
		t.Fatal(err)
	}
	if ok, err := e.RunConfirmed(run.RunID); !ok || err != nil {
		t.Fatalf("after the answer: %t, %v", ok, err)
	}
	if _, err := e.TakeBack(ctx, run.RunID); !errors.Is(err, engine.ErrRunConfirmed) {
		t.Fatalf("TakeBack of a confirmed run = %v", err)
	}
	w.assertState(t, appliedState(), "after the refusal")
	if err := e.ConfirmRun(ctx, "r0000000000000000"); !errors.Is(err, engine.ErrRecordUnusable) {
		t.Errorf("a run without a backup was confirmed: %v", err)
	}
	proof := filepath.Join(w.journal, "backups", string(run.RunID), "confirmed.json")
	good, err := os.ReadFile(proof) //nolint:gosec // test journal in a temp dir
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"empty": "", "cut short": "{", "of another run": strings.ReplaceAll(string(good), string(run.RunID), "r0000000000000000"), "locked": string(good),
	} {
		if err := os.WriteFile(proof, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if name == "locked" {
			if os.Geteuid() == 0 {
				continue // root reads every file
			}
			if err := os.Chmod(proof, 0); err != nil {
				t.Fatal(err)
			}
		}
		if ok, err := e.RunConfirmed(run.RunID); ok || !errors.Is(err, engine.ErrConfirmationUnreadable) {
			t.Errorf("%s: RunConfirmed = %t, %v", name, ok, err)
		}
		if _, err := e.TakeBack(ctx, run.RunID); !errors.Is(err, engine.ErrConfirmationUnreadable) {
			t.Errorf("%s: TakeBack = %v", name, err)
		}
		w.assertState(t, appliedState(), "beside a proof that cannot be read")
		if err := os.Chmod(proof, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(proof); err != nil {
		t.Fatal(err)
	}
	if res, err := e.TakeBack(ctx, run.RunID); err != nil || len(res.Left) != 0 {
		t.Fatalf("TakeBack = %+v, %v", res, err)
	}
	w.assertState(t, originalState(), "after the take-back")
}

// oneFileUnit writes one file.
type oneFileUnit struct {
	id    contract.UnitID
	path  string
	text  string
	needs []contract.UnitID
	run   contract.RunID // what the transaction says
}

func (u *oneFileUnit) ID() contract.UnitID {
	if u.id == "" {
		return contract.UnitShell
	}
	return u.id
}

func (u *oneFileUnit) target() string {
	if u.path == "" {
		return pathA
	}
	return u.path
}

func (u *oneFileUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{Unit: u.ID(), Scope: contract.ScopeUser, OwnedPaths: []string{u.target()}, DependsOn: u.needs}, nil
}

func (u *oneFileUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return testPlan(), nil
}

func (u *oneFileUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	if r, ok := tx.(interface{ RunID() contract.RunID }); ok {
		u.run = r.RunID()
	}
	return tx.WriteFile(ctx, u.target(), []byte(u.text), 0o600, contract.Owner{UID: os.Getuid(), GID: os.Getgid()})
}

func (u *oneFileUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified}, nil
}

func (u *oneFileUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }

func (u *oneFileUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: u.ID()}, nil
}

func TestTransactionNamesItsRun(t *testing.T) {
	w := newWorld(t)
	u := &oneFileUnit{text: "x\n"}
	var run engine.StartingRun
	e, _ := w.engine(t, noteRun(&run))
	if err := e.Apply(context.Background(), u, testPlan()); err != nil {
		t.Fatal(err)
	}
	if u.run == "" || u.run != run.RunID {
		t.Fatalf("the transaction says run %q, the hook %q", u.run, run.RunID)
	}
}

func TestStateFile(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	s, err := engine.OpenStateFile(dir, "one.json")
	if err != nil {
		t.Fatal(err)
	}
	type content struct {
		N int `json:"n"`
	}
	var got content
	if found, err := s.Read(&got); found || err != nil {
		t.Fatalf("missing file: %v, %v", found, err)
	}
	const run, before = contract.RunID("r1111111111111111"), contract.RunID("r2222222222222222")
	temp := func(name string) string { return filepath.Join(dir, name+".wskit-tmp-"+"0123456789abcdef") }
	own := []string{
		filepath.Join(dir, ".one.json.wskit-tmp-"+string(run)+"-0123456789abcdef"),
		filepath.Join(dir, ".one.json.wskit-tmp-"+string(before)+"-0123456789abcdef"),
	}
	others := []string{
		temp(".one.json"), temp(".two.json"),
		filepath.Join(dir, ".one.json.wskit-tmp-r3333333333333333-0123456789abcdef"), // another run
		filepath.Join(dir, ".one.json.wskit-tmp-"+string(run)+"-my-notes"),
	}
	for _, p := range append(slices.Clone(own), others...) {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WithLock(ctx, func() error { return s.Write(content{N: 7}, run, before) }); err != nil {
		t.Fatal(err)
	}
	if found, err := s.Read(&got); !found || err != nil || got.N != 7 {
		t.Fatalf("Read = %v, %v, %+v", found, err, got)
	}
	for _, p := range own {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the unfinished write is still there: %v", err)
		}
	}
	for _, p := range others {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("a file that is not its own is gone: %v", err)
		}
	}
	release, ok, err := s.TryWork()
	if err != nil || !ok {
		t.Fatalf("TryWork = %t, %v", ok, err)
	}
	if _, ok, err := s.TryWork(); ok || err != nil {
		t.Fatalf("a second TryWork beside the first = %t, %v", ok, err)
	}
	release()
	if again, ok, err := s.TryWork(); err != nil || !ok {
		t.Fatalf("TryWork after the release = %t, %v", ok, err)
	} else {
		again()
	}
	if err := os.WriteFile(s.Path(), []byte(`{"n": 7, "x`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(&got); !errors.Is(err, engine.ErrCorruptRecord) {
		t.Errorf("damaged file: %v, want ErrCorruptRecord", err)
	}
	for _, bad := range [][2]string{{"rel", "a.json"}, {dir, "../a.json"}, {dir, ""}} {
		if _, err := engine.OpenStateFile(bad[0], bad[1]); !errors.Is(err, engine.ErrInvalidOptions) {
			t.Errorf("OpenStateFile(%q, %q) = %v", bad[0], bad[1], err)
		}
	}
	open := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil { //nolint:gosec // the test needs a folder that everybody can write
		t.Fatal(err)
	}
	if _, err := engine.OpenStateFile(open, "a.json"); err == nil {
		t.Error("a folder that everybody can write was accepted")
	}
}

type oomdCutRunner struct {
	enabled        bool
	enabledRuntime bool
	active         bool
	cutOnEnableNow bool
}

func (r *oomdCutRunner) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if len(spec.Argv) < 2 {
		return platform.ExecResult{ExitCode: 1}, nil
	}
	switch spec.Argv[1] {
	case "is-active":
		if r.active {
			return platform.ExecResult{Stdout: "active\n"}, nil
		}
		return platform.ExecResult{ExitCode: 3, Stdout: "inactive\n"}, nil
	case "is-enabled":
		switch {
		case r.enabled:
			return platform.ExecResult{Stdout: "enabled\n"}, nil
		case r.enabledRuntime:
			return platform.ExecResult{Stdout: "enabled-runtime\n"}, nil
		default:
			return platform.ExecResult{ExitCode: 1, Stdout: "disabled\n"}, nil
		}
	case "enable":
		isRuntime := slices.Contains(spec.Argv[2:], "--runtime")
		isNow := slices.Contains(spec.Argv[2:], "--now")
		if isRuntime {
			r.enabledRuntime = true
		} else {
			r.enabled = true
		}
		if isNow {
			if r.cutOnEnableNow {
				r.cutOnEnableNow = false
				panic("cut between enable and start")
			}
			r.active = true
		}
		return platform.ExecResult{}, nil
	case "disable":
		if slices.Contains(spec.Argv[2:], "--runtime") {
			r.enabledRuntime = false
		} else {
			r.enabled = false
		}
		if slices.Contains(spec.Argv[2:], "--now") {
			r.active = false
		}
		return platform.ExecResult{}, nil
	case "start":
		r.active = true
		return platform.ExecResult{}, nil
	case "stop":
		r.active = false
		return platform.ExecResult{}, nil
	default:
		return platform.ExecResult{ExitCode: 1}, nil
	}
}

type oomdTestUnit struct {
	prov contract.StateProvider
}

func (*oomdTestUnit) ID() contract.UnitID { return contract.UnitResourceLimits }

func (u *oomdTestUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		OwnedStateKeys: []contract.StateKey{linux.OomdServiceStateKey},
	}, nil
}

func (u *oomdTestUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: "oomd-plan", Unit: u.ID(), Digest: "oomd-digest"}, nil
}

func (u *oomdTestUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return tx.SetState(ctx, u.prov, linux.OomdServiceStateKey, contract.State{Value: linux.OomdStateEnabledActive})
}

func (u *oomdTestUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified}, nil
}

func (u *oomdTestUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }

func (u *oomdTestUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: u.ID()}, nil
}

type oomdTestProvider struct {
	*linux.OomdServiceProvider
}

func (oomdTestProvider) SavedValues(snapshot []byte) (map[contract.StateKey]string, error) {
	var snap struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(snapshot, &snap); err != nil {
		return nil, err
	}
	return map[contract.StateKey]string{linux.OomdServiceStateKey: snap.State}, nil
}

func (oomdTestProvider) SetCommand(contract.StateKey, contract.State) string { return "" }

// TestTakeBackRestoresOomdCutBetweenEnableAndStart verifies that a guarded run
// cut after systemctl enable and before start (leaving enabled,inactive) is
// recognised as the kit's own write and restored to enabled-runtime,inactive.
func TestTakeBackRestoresOomdCutBetweenEnableAndStart(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	runner := &oomdCutRunner{enabledRuntime: true, active: false, cutOnEnableNow: true}
	w.cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, err := runner.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		stderrW := spec.Stderr
		if stderrW == nil {
			stderrW = spec.Output
		}
		if stderrW != nil && res.Stderr != "" {
			_, _ = stderrW.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
	})
	prov := oomdTestProvider{OomdServiceProvider: linux.NewOomdServiceProvider(runner, "")}
	u := &oomdTestUnit{prov: prov} // the provider that the engine has registered
	withProv := func(o *engine.Options) {
		o.Providers = map[contract.StateProviderName]contract.StateProvider{prov.Name(): prov}
	}

	var run engine.StartingRun
	e, self := w.engine(t, withProv, noteRun(&run))
	func() {
		defer func() {
			r := recover()
			if r != "cut between enable and start" {
				t.Fatalf("recover = %v, want cut panic", r)
			}
		}()
		_ = e.Apply(ctx, u, contract.Plan{ID: "oomd-plan", Unit: u.ID(), Digest: "oomd-digest"})
	}()
	w.table.Kill(self)

	mid, err := prov.Read(ctx, linux.OomdServiceStateKey)
	if err != nil || mid.Value != linux.OomdStateEnabledInactive {
		t.Fatalf("live state after cut = (%+v, %v), want %q", mid, err, linux.OomdStateEnabledInactive)
	}

	e2, _ := w.engine(t, withProv)
	res, err := e2.TakeBack(ctx, run.RunID)
	if err != nil {
		t.Fatalf("TakeBack: %v", err)
	}
	if len(res.Left) != 0 {
		t.Fatalf("TakeBack left targets behind: %+v", res.Left)
	}
	got, err := prov.Read(ctx, linux.OomdServiceStateKey)
	if err != nil || got.Value != linux.OomdStateEnabledRuntimeInactive {
		t.Fatalf("state after TakeBack = (%+v, %v), want %q", got, err, linux.OomdStateEnabledRuntimeInactive)
	}
}
