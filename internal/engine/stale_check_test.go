package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// staleMachine has the applied units and then a failed change of machine-identity, which
// was put back. The units declare no dependency, so only the registry of the kit counts.
func staleMachine(t *testing.T, system string, units ...contract.UnitID) (*engine.Engine, map[contract.UnitID]*fixtureUnit) {
	t.Helper()
	w := newWorld(t)
	eng, _ := w.engine(t, func(o *engine.Options) { o.CatalogOS = system })
	return eng, w.stale(t, eng, units...)
}

// stale brings the machine into the state of staleMachine.
func (w *world) stale(t *testing.T, eng *engine.Engine, units ...contract.UnitID) map[contract.UnitID]*fixtureUnit {
	t.Helper()
	if _, err := eng.RecordBaselinePoint(t.Context(), engine.BaselinePointSpec{KitVersion: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	all := map[contract.UnitID]*fixtureUnit{}
	for _, id := range append([]contract.UnitID{contract.UnitMachineIdentity}, units...) {
		path := "/etc/wskit-test/" + id.String() + ".conf"
		u := &fixtureUnit{id: id, ownedPaths: []string{path}}
		u.applyFn = func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, path, []byte("kit\n"), 0o600, testOwner())
		}
		if err := eng.Apply(t.Context(), u, u.plan()); err != nil {
			t.Fatalf("apply %s: %v", id, err)
		}
		all[id] = u
	}
	broken := *all[contract.UnitMachineIdentity]
	broken.applyFn = func(context.Context, contract.Tx, contract.Plan) error { return errors.New("no such name") }
	if err := eng.Apply(t.Context(), &broken, broken.plan()); !errors.Is(err, engine.ErrApplyFailed) {
		t.Fatalf("the change that fails = %v", err)
	}
	return all
}

// inOrder is a check that finds nothing wrong. With partial it could not look at everything.
func inOrder(id contract.UnitID, partial bool) func(context.Context, contract.Plan) (contract.Result, error) {
	return func(context.Context, contract.Plan) (contract.Result, error) {
		return contract.Result{Unit: id, Outcome: contract.OutcomeVerified, Checks: []contract.CheckResult{{Name: "network", OK: true, Partial: partial}}}, nil
	}
}

func blockersOf(t *testing.T, eng *engine.Engine, id contract.UnitID) []contract.UnitID {
	t.Helper()
	marks, err := eng.StaleBlockers(id)
	if err != nil {
		t.Fatal(err)
	}
	var out []contract.UnitID
	for _, m := range marks {
		if m.Cause != contract.UnitMachineIdentity || !m.AfterRestore() {
			t.Errorf("the mark of %s = %+v", m.Unit, m)
		}
		out = append(out, m.Unit)
	}
	return out
}

// The registry of each system says who waits, and in which order somebody checks them.
func TestStaleBlockersComeInTheirOrder(t *testing.T) {
	t.Parallel()
	// The last one depends on all the others, and its name comes before most of theirs.
	long := []contract.UnitID{contract.UnitAccounts, contract.UnitShell, contract.UnitRuntimes, contract.UnitTools, contract.UnitAgentSettings}
	for _, tc := range []struct {
		system string
		want   []contract.UnitID
	}{
		// On a Mac workloads is a part of an account and agentctl does not exist.
		{"linux", []contract.UnitID{contract.UnitAccounts, contract.UnitAgentctl, contract.UnitWorkloads}},
		{"darwin", []contract.UnitID{contract.UnitAccounts, contract.UnitSSH}},
		{"linux", long},
		{"darwin", long},
	} {
		eng, _ := staleMachine(t, tc.system, tc.want...)
		last := tc.want[len(tc.want)-1]
		if got := blockersOf(t, eng, last); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %s waits for %q, want %q", tc.system, last, got, tc.want)
		}
		if got := blockersOf(t, eng, contract.UnitMachineIdentity); len(got) != 0 {
			t.Errorf("%s: machine-identity itself waits for %q", tc.system, got)
		}
	}
}

// An apply always counts. It takes the mark of its own unit away only after a check that
// saw everything and found it in order.
func TestAnApplyOfAUnitThatWaitsItself(t *testing.T) {
	t.Parallel()
	answer := func(good bool) wholeLook {
		return func(_ context.Context, m engine.StaleUnit, _ bool) bool {
			if m.Unit != contract.UnitAccounts || m.Cause != contract.UnitMachineIdentity || !m.AfterRestore() {
				t.Errorf("the check is about %+v", m)
			}
			return good
		}
	}
	for name, tc := range map[string]struct {
		partial bool
		look    wholeLook
		waits   bool
	}{
		"a check without a look":            {waits: true},
		"a partial check without a look":    {partial: true, waits: true},
		"a good look after a partial check": {look: answer(true), partial: true, waits: true},
		"a look that finds a difference":    {look: answer(false), waits: true},
		"a good look":                       {look: answer(true)},
	} {
		eng, units := staleMachine(t, "linux", contract.UnitAccounts)
		u := units[contract.UnitAccounts]
		u.verifyFn = inOrder(u.id, tc.partial)
		if tc.look != nil {
			eng.CheckAfterApply(tc.look)
		}
		if err := eng.Apply(t.Context(), u, u.plan()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		applied, err := eng.AppliedUnits(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(applied, func(a engine.AppliedUnitState) bool { return a.Unit == u.id })
		if i < 0 || len(applied[i].Receipts) != 2 {
			t.Errorf("%s: the apply does not count: %+v", name, applied)
		}
		if got := len(blockersOf(t, eng, u.id)) > 0; got != tc.waits {
			t.Errorf("after %s accounts waits = %t, want %t", name, got, tc.waits)
		}
	}
}

// A resume makes the apply again that was cut off. The mark of the unit follows the same
// rule as after every other apply.
func TestAResumeOfAUnitThatWaitsItself(t *testing.T) {
	t.Parallel()
	for name, partial := range map[string]bool{"a whole check": false, "a partial check": true} {
		w := newWorld(t)
		linux := func(o *engine.Options) { o.CatalogOS = "linux" }
		eng, self := w.engine(t, linux)
		units := w.stale(t, eng, contract.UnitAccounts)
		u := units[contract.UnitAccounts]
		u.verifyFn = inOrder(u.id, partial)
		write := u.applyFn
		u.applyFn = func(ctx context.Context, tx contract.Tx, p contract.Plan) error {
			if err := write(ctx, tx, p); err != nil {
				return err
			}
			panic(crashSentinel{})
		}
		if !runCrashing(func() { _ = eng.Apply(t.Context(), u, u.plan()) }) {
			t.Fatal("the apply was not cut off")
		}
		w.table.Kill(self)
		u.applyFn = write

		eng, _ = w.engine(t, linux)
		eng.CheckAfterApply(look(true))
		res, err := eng.Resume(t.Context(), mapResolver(units), engine.ResumeOptions{})
		if err != nil || res.Action != engine.ResumeReapplied {
			t.Fatalf("%s: resume = %+v, %v", name, res, err)
		}
		if got := len(blockersOf(t, eng, u.id)) > 0; got != partial {
			t.Errorf("after %s accounts waits = %t, want %t", name, got, partial)
		}
	}
}

// adminMachine has the parts for an administrator, each applied with an approval.
func adminMachine(t *testing.T, ids ...contract.UnitID) (*world, func() (*engine.Engine, platform.ProcessIdentity), map[contract.UnitID]filePart) {
	t.Helper()
	w, open := partMachine(t)
	eng, _ := open()
	record := baselinePart(t, w, "Lab")
	if err := applyApproved(t, eng, record, stagePart(t, eng, record)); err != nil {
		t.Fatal(err)
	}
	parts := map[contract.UnitID]filePart{}
	for _, id := range ids {
		p := filePart{root: w.root, id: id, text: "one\n", path: "/etc/wskit-test/" + id.String() + ".conf"}
		if err := applyApproved(t, eng, p, stagePart(t, eng, p)); err != nil {
			t.Fatalf("apply %s: %v", id, err)
		}
		parts[id] = p
	}
	return w, open, parts
}

// cutApply approves a new text for the part and ends the program in the middle of it. It
// returns the part as the next program has it.
func cutApply(t *testing.T, w *world, open func() (*engine.Engine, platform.ProcessIdentity), p filePart) filePart {
	t.Helper()
	eng, self := open()
	p.text, p.cut = "two\n", true
	if !runCrashing(func() { _ = applyApproved(t, eng, p, stagePart(t, eng, p)) }) {
		t.Fatal("the apply was not cut off")
	}
	w.table.Kill(self)
	p.cut = false
	return p
}

func resumeAs(p filePart) engine.ResumeOptions {
	return engine.ResumeOptions{ResolveRootUnit: func(context.Context, contract.UnitID) (engine.RootUnit, error) { return p, nil }}
}

func waitsFor(t *testing.T, eng *engine.Engine, id contract.UnitID) []contract.UnitID {
	t.Helper()
	marks, err := eng.StaleBlockers(id)
	if err != nil {
		t.Fatal(err)
	}
	var out []contract.UnitID
	for _, m := range marks {
		out = append(out, m.Unit)
	}
	return out
}

// wholeLook is what CheckAfterApply takes.
type wholeLook = func(context.Context, engine.StaleUnit, bool) bool

func look(good bool) wholeLook {
	return func(context.Context, engine.StaleUnit, bool) bool { return good }
}

// personChecks is the verify command of a person, which finds everything in order.
func personChecks(t *testing.T, eng *engine.Engine, u contract.Unit) {
	t.Helper()
	cleared, err := eng.CheckStale(t.Context(), u, func(context.Context) (bool, error) { return true, nil })
	if !cleared || err != nil {
		t.Errorf("the check of %s by a person = %t, %v", u.ID(), cleared, err)
	}
}

// A resume makes an approved apply of an administrator part again. Only a whole and good look
// takes the mark of that part away. In every other case a person still can.
func TestAResumeOfAnAdministratorPartThatWaitsItself(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		look    wholeLook
		partial bool
		waits   bool
	}{
		"no look":                             {waits: true},
		"a look that finds a difference":      {look: look(false), waits: true},
		"a good look after a partial check":   {look: look(true), partial: true, waits: true},
		"a good look after a check of it all": {look: look(true)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, open, parts := adminMachine(t, contract.UnitMachineIdentity, contract.UnitAccounts)
			eng, _ := open()
			if err := undoPart(t, eng, parts[contract.UnitMachineIdentity]); err != nil {
				t.Fatal(err)
			}
			accounts := parts[contract.UnitAccounts]
			accounts.partial = tc.partial
			accounts = cutApply(t, w, open, accounts)

			eng, _ = open()
			eng.CheckAfterApply(tc.look)
			res, err := eng.Resume(t.Context(), nil, resumeAs(accounts))
			if err != nil || res.Action != engine.ResumeReapplied {
				t.Fatalf("resume = %+v, %v", res, err)
			}
			if got := len(waitsFor(t, eng, accounts.id)) > 0; got != tc.waits {
				t.Errorf("accounts waits = %t, want %t", got, tc.waits)
			}
			if tc.waits {
				personChecks(t, eng, accounts)
			}
			if got := waitsFor(t, eng, accounts.id); len(got) != 0 {
				t.Errorf("after the check of a person accounts waits for %q", got)
			}
		})
	}
}

// A resume does not make the apply again while a part that it needs has a mark. A person
// puts the interrupted one back, checks the other and starts again.
func TestAResumeWaitsForThePartsThatItNeeds(t *testing.T) {
	t.Parallel()
	w, open, parts := adminMachine(t, contract.UnitMachineIdentity, contract.UnitAccounts, contract.UnitAgentctl)
	accounts, agentctl := parts[contract.UnitAccounts], cutApply(t, w, open, parts[contract.UnitAgentctl])
	markByHand(t, w, accounts.id)

	eng, _ := open()
	eng.CheckAfterApply(look(true))
	if _, err := eng.Resume(t.Context(), nil, resumeAs(agentctl)); !errors.Is(err, engine.ErrStaleDependant) {
		t.Errorf("resume while accounts waits = %v, want ErrStaleDependant", err)
	}
	data, err := os.ReadFile(filepath.Join(w.root, agentctl.path)) //nolint:gosec // below the test's own folder
	if err != nil || string(data) != "one\n" {
		t.Errorf("the file of agentctl = %q, %v, want the one from before", data, err)
	}
	if got := waitsFor(t, eng, accounts.id); !slices.Equal(got, []contract.UnitID{accounts.id}) {
		t.Errorf("accounts waits for %q, want itself", got)
	}

	o := resumeAs(agentctl)
	o.RestoreOnly = true
	if _, err := eng.Resume(t.Context(), nil, o); err != nil {
		t.Fatalf("put the interrupted apply back: %v", err)
	}
	personChecks(t, eng, accounts)
	if err := applyApproved(t, eng, agentctl, stagePart(t, eng, agentctl)); err != nil {
		t.Errorf("a new apply after the check: %v", err)
	}
}

// markByHand gives the unit a mark in the journal, as an undo of machine-identity leaves it.
func markByHand(t *testing.T, w *world, id contract.UnitID) {
	t.Helper()
	path := filepath.Join(w.journal, "unit-index.json")
	data, err := os.ReadFile(path) //nolint:gosec // below the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	var idx struct {
		Schema string           `json:"schema"`
		Units  []map[string]any `json:"units"`
	}
	if err := json.Unmarshal(data, &idx); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(idx.Units, func(u map[string]any) bool { return u["unit"] == id.String() })
	if i < 0 {
		t.Fatalf("%s is not in %s", id, data)
	}
	idx.Units[i]["stale"] = engine.StaleMark{Cause: contract.UnitMachineIdentity, CauseRunID: "r0123456789abcdef", MarkedAt: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC), Reason: "revert"}
	if data, err = json.Marshal(idx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The engine checks every waiting unit in one go. A check that is not whole and good leaves
// the mark there too, and then no unit above it is checked.
func TestReverifyStaleNeedsAWholeCheck(t *testing.T) {
	t.Parallel()
	eng, units := staleMachine(t, "linux", contract.UnitAccounts, contract.UnitAgentctl)
	accounts, agentctl := units[contract.UnitAccounts], units[contract.UnitAgentctl]
	both := []contract.UnitID{accounts.id, agentctl.id}
	step := func(name string, waits []contract.UnitID, want ...engine.ReverifyResult) {
		t.Helper()
		got, err := eng.ReverifyStale(t.Context(), mapResolver(units))
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s = %+v, %v, want %+v", name, got, err, want)
		}
		if got := blockersOf(t, eng, agentctl.id); !slices.Equal(got, waits) {
			t.Errorf("after %s agentctl waits for %q, want %q", name, got, waits)
		}
	}
	calls := agentctl.verifyCalls

	accounts.verifyFn = inOrder(accounts.id, false)
	step("a check without the whole look", both, engine.ReverifyResult{Unit: accounts.id}, engine.ReverifyResult{Unit: agentctl.id})
	eng.CheckAfterApply(look(false))
	step("a look that finds a difference", both, engine.ReverifyResult{Unit: accounts.id}, engine.ReverifyResult{Unit: agentctl.id})

	eng.CheckAfterApply(look(true))
	accounts.verifyFn = inOrder(accounts.id, true)
	step("a partial check", both, engine.ReverifyResult{Unit: accounts.id}, engine.ReverifyResult{Unit: agentctl.id})

	failed := false
	accounts.verifyFn = func(ctx context.Context, p contract.Plan) (contract.Result, error) {
		if !failed {
			failed = true
			return contract.Result{Unit: accounts.id, Outcome: contract.OutcomeFailed}, nil
		}
		return inOrder(accounts.id, true)(ctx, p)
	}
	step("an apply with a partial check", both, engine.ReverifyResult{Unit: accounts.id, Reapplied: true}, engine.ReverifyResult{Unit: agentctl.id})
	if agentctl.verifyCalls != calls {
		t.Errorf("agentctl was checked %d times before accounts was in order", agentctl.verifyCalls-calls)
	}

	accounts.verifyFn = inOrder(accounts.id, false)
	step("a whole check", nil, engine.ReverifyResult{Unit: accounts.id, Verified: true}, engine.ReverifyResult{Unit: agentctl.id, Verified: true})
}

// Somebody who stops the program during the look has not seen the end of it.
func TestALookThatWasCutOffKeepsTheMark(t *testing.T) {
	t.Parallel()
	eng, units := staleMachine(t, "linux", contract.UnitAccounts)
	u := units[contract.UnitAccounts]
	u.verifyFn = inOrder(u.id, false)
	ctx, cancel := context.WithCancel(t.Context())
	eng.CheckAfterApply(func(context.Context, engine.StaleUnit, bool) bool { cancel(); return true })
	if err := eng.Apply(ctx, u, u.plan()); err != nil {
		t.Fatal(err)
	}
	if got := blockersOf(t, eng, u.id); !slices.Equal(got, []contract.UnitID{u.id}) {
		t.Errorf("accounts waits for %q, want itself", got)
	}
}

// Adopting records the files as they are. It does not look at what the unit needs.
func TestAdoptingAUnitKeepsItsMark(t *testing.T) {
	t.Parallel()
	eng, units := staleMachine(t, "linux", contract.UnitAccounts)
	u := units[contract.UnitAccounts]
	if res, err := eng.Adopt(t.Context(), u.id, mapResolver(units), engine.AdoptOptions{}); err != nil || !res.Applied {
		t.Fatalf("adopt = %+v, %v", res, err)
	}
	if got := blockersOf(t, eng, u.id); !slices.Equal(got, []contract.UnitID{u.id}) {
		t.Errorf("accounts waits for %q, want itself", got)
	}
	personChecks(t, eng, u)
}

// Only a whole good check takes a mark away, and only when no other unit comes first.
func TestCheckStale(t *testing.T) {
	t.Parallel()
	eng, units := staleMachine(t, "linux", contract.UnitAccounts, contract.UnitAgentctl)
	accounts, agentctl := units[contract.UnitAccounts], units[contract.UnitAgentctl]
	good := func(context.Context) (bool, error) { return true, nil }
	never := func(context.Context) (bool, error) { t.Error("this check must not run"); return true, nil }
	ctx, cancel := context.WithCancel(t.Context())

	if cleared, err := eng.CheckStale(t.Context(), agentctl, never); cleared || !errors.Is(err, engine.ErrStaleDependant) {
		t.Errorf("before the check of accounts = %t, %v", cleared, err)
	}
	if cleared, err := eng.CheckStale(t.Context(), units[contract.UnitMachineIdentity], never); cleared || err != nil {
		t.Errorf("a unit without a mark = %t, %v", cleared, err)
	}
	failed := errors.New("disk")
	for name, tc := range map[string]struct {
		ctx   context.Context
		check func(context.Context) (bool, error)
		want  error
	}{
		"a difference":  {t.Context(), func(context.Context) (bool, error) { return false, nil }, nil},
		"an error":      {t.Context(), func(context.Context) (bool, error) { return true, failed }, failed},
		"a cut":         {ctx, func(context.Context) (bool, error) { cancel(); return true, nil }, context.Canceled},
		"already ended": {canceled(), never, context.Canceled},
	} {
		if cleared, err := eng.CheckStale(tc.ctx, accounts, tc.check); cleared || !errors.Is(err, tc.want) {
			t.Errorf("%s = %t, %v, want %v", name, cleared, err, tc.want)
		}
		if got := blockersOf(t, eng, contract.UnitAccounts); !slices.Equal(got, []contract.UnitID{contract.UnitAccounts}) {
			t.Fatalf("after %s accounts waits for %q", name, got)
		}
	}

	if cleared, err := eng.CheckStale(t.Context(), accounts, good); !cleared || err != nil {
		t.Errorf("a good check = %t, %v", cleared, err)
	}
	if got := blockersOf(t, eng, contract.UnitAgentctl); !slices.Equal(got, []contract.UnitID{contract.UnitAgentctl}) {
		t.Errorf("agentctl waits for %q", got)
	}
	// Nothing else comes first now, so an apply can set agentctl again. It looks at the
	// whole unit at its end.
	eng.CheckAfterApply(look(true))
	if err := eng.Apply(t.Context(), agentctl, agentctl.plan()); err != nil {
		t.Errorf("apply of a unit with a mark of its own: %v", err)
	}
	if got := blockersOf(t, eng, contract.UnitAgentctl); len(got) != 0 {
		t.Errorf("after the apply agentctl waits for %q", got)
	}
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}
