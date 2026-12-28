package auditagent_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/auditagent"
)

const noRecord = "(absent)"

var errCut = errors.New("simulated cut")

// account is an account with made-up answers of its parts and the real engine.
type account struct {
	state string
	table *platformtest.ProcessTable
	// reports are the answers. A part without one is in place.
	reports map[contract.UnitID]health.Report
	// asked are the parts of the last question.
	asked []contract.UnitID
	// cutWhen ends the process as soon as the record holds this.
	cutWhen func(record string) bool
}

func newAccount(t *testing.T) *account {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &account{state: filepath.Join(home, "state"), table: platformtest.NewProcessTable("boot-1"), reports: map[contract.UnitID]health.Report{}}
	if err := os.Mkdir(a.state, 0o700); err != nil {
		t.Fatal(err)
	}
	return a
}

func (a *account) is(id contract.UnitID, state health.State, findings ...string) {
	a.reports[id] = health.Report{Unit: id, State: state, Findings: findings}
}

func (a *account) journal() string { return filepath.Join(a.state, "journal") }

func (a *account) path() string { return filepath.Join(a.state, auditagent.RecordFilename) }

func (a *account) record(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(a.path())
	if errors.Is(err, fs.ErrNotExist) {
		return noRecord
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// open is the part in a new process.
func (a *account) open(t *testing.T) *auditagent.Unit {
	t.Helper()
	u := auditagent.New(auditagent.Options{
		StateDir: a.state, System: "linux", Account: "agent",
		Ask: func(_ context.Context, parts []contract.UnitID) []health.Report {
			a.asked = parts
			out := make([]health.Report, len(parts))
			for i, id := range parts {
				out[i] = health.Report{Unit: id, State: health.InPlace}
				if r, ok := a.reports[id]; ok {
					out[i] = r
				}
			}
			return out
		},
	})
	if _, err := os.Stat(a.journal()); err == nil {
		last, left, err := engine.LastApplied(a.journal(), u.ID())
		if err != nil {
			t.Fatal(err)
		}
		u.SetLast(last, left)
	}
	return u
}

func (a *account) plan(t *testing.T, u *auditagent.Unit, in contract.Inputs) contract.Plan {
	t.Helper()
	p, err := u.Plan(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// process gives do an engine. The process is gone when do returns.
func (a *account) process(t *testing.T, do func(e *engine.Engine) error) error {
	t.Helper()
	self := a.table.Spawn()
	defer a.table.Kill(self)
	e, err := engine.New(engine.Options{
		JournalDir: a.journal(), HostLock: filepath.Join(a.state, "host.lock"), Scope: contract.ScopeUser,
		Containment: platformtest.NewContainment(a.table), Inspector: a.table.Inspector(self),
		Now: func() time.Time {
			if a.cutWhen != nil && a.cutWhen(a.record(t)) {
				panic(errCut)
			}
			return time.Now()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return do(e)
}

func (a *account) apply(t *testing.T, in contract.Inputs) error {
	t.Helper()
	u := a.open(t)
	return a.process(t, func(e *engine.Engine) error {
		p, err := e.Plan(t.Context(), u, in)
		if err != nil {
			return err
		}
		if err := e.RecordAccountBaseline(t.Context(), u); err != nil {
			return err
		}
		return e.Apply(t.Context(), u, p)
	})
}

func (a *account) undo(t *testing.T) error {
	t.Helper()
	return a.process(t, func(e *engine.Engine) error {
		p, err := e.PlanUndo(t.Context())
		if err != nil {
			return err
		}
		_, err = e.Undo(t.Context(), engine.ApprovalPhrase(p.Digest))
		return err
	})
}

// cut runs do in a process that ends as soon as the record holds what when says.
func (a *account) cut(t *testing.T, when func(record string) bool, do func() error) {
	t.Helper()
	a.cutWhen = when
	defer func() {
		a.cutWhen = nil
		if r := recover(); r != errCut { //nolint:errorlint // the exact value this test panics with
			t.Fatalf("the command ended with %v, want the cut", r)
		}
	}()
	err := do()
	t.Fatalf("the command came to its end: %v", err)
}

func options(parts string) contract.Inputs {
	return contract.Inputs{Config: map[contract.ConfigKey]string{auditagent.ConfigKeyRequireChecks: parts}}
}

func TestParseParts(t *testing.T) {
	t.Parallel()
	got, err := auditagent.ParseParts(" tools,shell, tools")
	if want := []contract.UnitID{contract.UnitShell, contract.UnitTools}; err != nil || !slices.Equal(got, want) {
		t.Errorf("parts = %v, %v, want %v", got, err, want)
	}
	for _, text := range []string{"", ",", "shell,", "power", "shell tools"} {
		if parts, err := auditagent.ParseParts(text); !errors.Is(err, auditagent.ErrInvalidConfig) || !strings.Contains(err.Error(), "agent-settings, mcp, shell, tools") {
			t.Errorf("%q = %v, %v, want an error that names the parts", text, parts, err)
		}
	}
}

// The preview names each part that is not in place and the way on. Such a plan
// writes nothing.
func TestPlanNamesWhatIsWrong(t *testing.T) {
	t.Parallel()
	wants := map[health.State]string{
		health.NotApplied:         "tools is not applied. Apply it first with `wskit tools apply`",
		health.Changed:            "tools was changed by somebody: one; two. See `wskit tools status`",
		health.Failing:            "a check of tools fails: one; two. See `wskit tools verify`",
		health.WaitsForPerson:     "tools waits for a step of a person: one; two. See `wskit tools status`",
		health.WaitsForCheck:      "tools waits for a check: one; two. Check it with `wskit tools verify`",
		health.NeedsAdministrator: "tools could not be checked: one; two. See `wskit tools status`",
		health.NeedsOtherAccount:  "tools could not be checked: one; two. See `wskit tools status`",
		health.NotAvailable:       "tools cannot be checked: one; two. Take it out of audit_agent.require_checks, and start again with `wskit audit-agent plan --config FILE`",
		health.Unknown:            "tools could not be checked: one; two. See `wskit tools status`",
	}
	for _, state := range health.AllStates() { // a new state needs a command too
		if state == health.InPlace {
			continue
		}
		want, known := wants[state]
		if !known {
			t.Errorf("no text for the state %s", state)
			continue
		}
		a := newAccount(t)
		a.is(contract.UnitTools, state, "one", "two")
		u := a.open(t)
		p := a.plan(t, u, options("shell,tools"))
		if !slices.Equal(p.BlockedBy, []string{want}) {
			t.Errorf("%s: blocked by %q, want %q", state, p.BlockedBy, want)
		}
		res, err := u.Verify(t.Context(), p)
		if err != nil || res.Outcome != contract.OutcomeFailed || !slices.Contains(res.Checks, contract.CheckResult{Name: "tools", Detail: want}) {
			t.Errorf("%s: verify = %+v, %v", state, res, err)
		}
	}
	a := newAccount(t)
	a.is(contract.UnitTools, health.Failing, "one")
	if err := a.apply(t, contract.Inputs{}); err == nil || a.record(t) != noRecord {
		t.Errorf("apply = %v, and the record is %s", err, a.record(t))
	}
}

// The record of a blocked plan never says that a broken part is in place. And while
// a part is broken, the record of the last apply is not called wrong.
func TestABrokenPartIsNotInTheRecord(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	want := a.plan(t, a.open(t), options("shell")).Changes[0]
	a.is(contract.UnitTools, health.Failing, "one")
	if got := a.plan(t, a.open(t), options("shell,tools")).Changes[0]; got != want {
		t.Errorf("the plan with a broken part = %+v, want the record without it, %+v", got, want)
	}

	a.is(contract.UnitTools, health.InPlace)
	if err := a.apply(t, options("shell,tools")); err != nil {
		t.Fatal(err)
	}
	a.is(contract.UnitTools, health.Failing, "one")
	u := a.open(t)
	p := a.plan(t, u, contract.Inputs{})
	res, err := u.VerifyLast(t.Context(), p)
	if err != nil || p.Changes[0].Action != contract.ActionNone {
		t.Errorf("the plan after the apply = %+v, %v", p, err)
	}
	for _, c := range res.Checks {
		if c.OK == (c.Name == "tools") {
			t.Errorf("verify = %+v, want only tools to fail", res.Checks)
		}
	}
}

// A check that does not answer once for each part writes nothing.
func TestAnswersThatDoNotFitWriteNothing(t *testing.T) {
	t.Parallel()
	good := func(ids ...contract.UnitID) (out []health.Report) {
		for _, id := range ids {
			out = append(out, health.Report{Unit: id, State: health.InPlace})
		}
		return out
	}
	for name, answers := range map[string][]health.Report{
		"none": nil, "one less": good(contract.UnitShell), "one twice": good(contract.UnitShell, contract.UnitShell),
		"one more": good(contract.UnitShell, contract.UnitTools, contract.UnitMCP), "another one": good(contract.UnitShell, contract.UnitMCP),
	} {
		u := auditagent.New(auditagent.Options{StateDir: t.TempDir(), Ask: func(context.Context, []contract.UnitID) []health.Report { return answers }})
		if p, err := u.Plan(t.Context(), options("shell,tools")); !errors.Is(err, auditagent.ErrAnswers) {
			t.Errorf("%s: plan = %+v, %v, want an error", name, p, err)
		}
	}
}

// A part that this version does not have is named and does not block, unless a
// person asks for it.
func TestAPartThatThisVersionDoesNotHave(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	a.is(contract.UnitMCP, health.NotAvailable, "not in this version")
	u := a.open(t)
	p := a.plan(t, u, contract.Inputs{})
	notes, err := u.Notes(t.Context(), p)
	if err != nil || len(p.BlockedBy) != 0 || !strings.Contains(strings.Join(notes, "\n"), "Not checked, because this version of wskit does not have it: mcp.") {
		t.Errorf("blocked by %q, notes %q, %v", p.BlockedBy, notes, err)
	}
	p = a.plan(t, u, options("mcp,shell"))
	if len(p.BlockedBy) != 1 || !strings.Contains(p.BlockedBy[0], "mcp cannot be checked: not in this version. Take it out of audit_agent.require_checks") {
		t.Errorf("a named part: blocked by %q", p.BlockedBy)
	}
	if err := a.apply(t, contract.Inputs{}); err != nil {
		t.Fatal(err)
	}
	// A later version has the part, and the record does not keep it out of the check.
	a.is(contract.UnitMCP, health.NotApplied)
	if p = a.plan(t, a.open(t), contract.Inputs{}); len(p.BlockedBy) != 1 || !strings.Contains(p.BlockedBy[0], "mcp is not applied") {
		t.Errorf("in a later version: blocked by %q", p.BlockedBy)
	}
}

func TestWhatAPartSaysIsCleaned(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	a.is(contract.UnitTools, health.Failing, "Bearer made-up-1 and tskey-made-up-2\nghp_madeup3\x1b[31m")
	text := a.plan(t, a.open(t), contract.Inputs{}).BlockedBy[0]
	for _, never := range []string{"made-up-1", "made-up-2", "madeup3", "\n", "\x1b"} {
		if strings.Contains(text, never) {
			t.Errorf("the text holds %q: %q", never, text)
		}
	}
}

// A person names the parts once. An edited record does not take one out.
func TestTheOptionsOfTheLastApplyStay(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	if err := a.apply(t, options("shell,tools")); err != nil {
		t.Fatal(err)
	}
	record := a.record(t)
	a.plan(t, a.open(t), contract.Inputs{})
	if want := []contract.UnitID{contract.UnitShell, contract.UnitTools}; !slices.Equal(a.asked, want) {
		t.Errorf("without options it asked %v, want %v", a.asked, want)
	}
	if err := a.apply(t, contract.Inputs{}); err != nil || a.record(t) != record {
		t.Errorf("a second apply = %v, record\n%s", err, a.record(t))
	}
	for name, edited := range map[string]string{
		"one part less": strings.Replace(record, "\"shell\",\n    ", "", 1), "damaged": record[:len(record)/2], "empty": "",
	} {
		if edited == record {
			t.Fatalf("%s: the test does not change the record", name)
		}
		if err := os.WriteFile(a.path(), []byte(edited), 0o600); err != nil {
			t.Fatal(err)
		}
		u := a.open(t)
		p := a.plan(t, u, contract.Inputs{})
		if !slices.Equal(a.asked, auditagent.AllParts()) {
			t.Errorf("%s: it asked %v, want every part", name, a.asked)
		}
		if res, err := u.VerifyLast(t.Context(), p); err != nil || res.Outcome != contract.OutcomeFailed {
			t.Errorf("%s: verify = %+v, %v", name, res, err)
		}
		if err := a.apply(t, contract.Inputs{}); !errors.Is(err, engine.ErrDriftFound) || a.record(t) != edited {
			t.Errorf("%s: apply = %v", name, err)
		}
	}
}

func TestOnlyTheAccountOfTheAgents(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	for agent, blocked := range map[string]int{"": 0, "agent": 0, "other": 1} {
		p := a.plan(t, a.open(t), contract.Inputs{Config: map[contract.ConfigKey]string{auditagent.ConfigKeyAgentAccount: agent}})
		if len(p.BlockedBy) != blocked {
			t.Errorf("with the account %q: blocked by %q", agent, p.BlockedBy)
		}
	}
}

func TestAuditAgentVerifyFailsForOtherAgentAccount(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	if err := a.apply(t, contract.Inputs{}); err != nil {
		t.Fatal(err)
	}
	u := a.open(t)
	p := a.plan(t, u, contract.Inputs{Config: map[contract.ConfigKey]string{auditagent.ConfigKeyAgentAccount: "other"}})
	res, err := u.VerifyLast(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != contract.OutcomeFailed {
		t.Fatalf("outcome = %q, want %q (checks: %+v)", res.Outcome, contract.OutcomeFailed, res.Checks)
	}
	if !slices.ContainsFunc(res.Checks, func(c contract.CheckResult) bool {
		return !c.OK && strings.Contains(c.Detail, "other")
	}) {
		t.Fatalf("checks do not name the other account: %+v", res.Checks)
	}
}

func TestOnlyTheAccountReadsTheRecord(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	if err := a.apply(t, contract.Inputs{}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(a.path()); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the record: %v, %v, want the rights 0600", info, err)
	}
}

// Something goes wrong between the preview and the write.
func TestApplyAsksOnceMore(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	u := a.open(t)
	err := a.process(t, func(e *engine.Engine) error {
		p, err := e.Plan(t.Context(), u, contract.Inputs{})
		if err != nil {
			return err
		}
		a.is(contract.UnitShell, health.Changed, "somebody was here")
		return e.Apply(t.Context(), u, p)
	})
	if err == nil || a.record(t) != noRecord {
		t.Errorf("apply = %v, record\n%s", err, a.record(t))
	}
}

func TestAStoppedCheckIsNoFinding(t *testing.T) {
	t.Parallel()
	ctx, stop := context.WithCancel(t.Context())
	u := auditagent.New(auditagent.Options{StateDir: t.TempDir(), Ask: func(context.Context, []contract.UnitID) []health.Report {
		stop()
		return []health.Report{{Unit: contract.UnitShell, State: health.Unknown}}
	}})
	if p, err := u.Plan(ctx, contract.Inputs{}); !errors.Is(err, context.Canceled) {
		t.Errorf("plan = %+v, %v, want the stop", p, err)
	}
}

// The process ends right after its only change, in the apply and in the undo. The
// put-back brings the state before the run, and everything goes on.
func TestACutAfterTheChange(t *testing.T) {
	t.Parallel()
	there := func(record string) bool { return record != noRecord }
	gone := func(record string) bool { return record == noRecord }
	putBack := func(a *account) {
		t.Helper()
		if err := a.process(t, func(e *engine.Engine) error {
			p, err := e.PlanPutBack(t.Context())
			if err == nil {
				_, err = e.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
			}
			return err
		}); err != nil {
			t.Fatalf("put-back = %v", err)
		}
	}

	a := newAccount(t)
	a.cut(t, there, func() error { return a.apply(t, contract.Inputs{}) })
	if a.record(t) == noRecord {
		t.Fatal("the cut came before the change")
	}
	if err := a.apply(t, contract.Inputs{}); err == nil {
		t.Error("an apply went over the open run")
	}
	putBack(a)
	if got := a.record(t); got != noRecord {
		t.Fatalf("after the put-back the record is\n%s", got)
	}
	if err := a.apply(t, contract.Inputs{}); err != nil {
		t.Fatal(err)
	}
	record := a.record(t)

	a.cut(t, gone, func() error { return a.undo(t) })
	if got := a.record(t); got != noRecord {
		t.Fatalf("the cut came before the change:\n%s", got)
	}
	putBack(a)
	if got := a.record(t); got != record {
		t.Fatalf("after the put-back of the undo the record is\n%s\nwant\n%s", got, record)
	}
	if err := a.undo(t); err != nil || a.record(t) != noRecord {
		t.Fatalf("the undo after the put-back = %v, record\n%s", err, a.record(t))
	}
	if err := a.apply(t, contract.Inputs{}); err != nil {
		t.Fatalf("a new apply = %v", err)
	}
	if err := a.undo(t); err != nil || a.record(t) != noRecord {
		t.Fatalf("a new undo = %v, record\n%s", err, a.record(t))
	}
}

// A second undo finds nothing. A file that somebody puts there after the first one
// stays.
func TestASecondUndoFindsNothing(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	if err := a.apply(t, contract.Inputs{}); err != nil {
		t.Fatal(err)
	}
	if err := a.undo(t); err != nil || a.record(t) != noRecord {
		t.Fatalf("the first undo = %v, record\n%s", err, a.record(t))
	}
	const mine = "mine\n"
	if err := os.WriteFile(a.path(), []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.process(t, func(e *engine.Engine) error {
		p, err := e.PlanUndo(t.Context())
		if err == nil && p.Action != engine.RecoveryNothing {
			t.Errorf("the second undo wants to %s: %+v", p.Action, p.Targets)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.undo(t); err != nil || a.record(t) != mine {
		t.Errorf("the second undo = %v, record\n%s", err, a.record(t))
	}
}

// tampered is the part, and right after its record is written somebody changes it.
type tampered struct {
	*auditagent.Unit
	change func(path string) error
}

func (u tampered) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	return u.Unit.Apply(ctx, tamperTx{Tx: tx, change: u.change}, p) //nolint:wrapcheck // the part names itself
}

type tamperTx struct {
	contract.Tx
	change func(path string) error
}

func (tx tamperTx) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if err := tx.Tx.WriteFile(ctx, path, data, perm, owner); err != nil {
		return err //nolint:wrapcheck // as the engine says it
	}
	return tx.change(path)
}

// The check after an apply looks at owner and mode too, also when the apply had
// nothing to write because the content was already right.
func TestAnApplyFailsOnARecordWithAnotherMode(t *testing.T) {
	t.Parallel()
	a := newAccount(t)
	if err := a.apply(t, contract.Inputs{}); err != nil {
		t.Fatal(err)
	}
	before := a.record(t)
	if err := os.Chmod(a.path(), 0o644); err != nil { //nolint:gosec // the case is a record that others can read
		t.Fatal(err)
	}
	if err := a.apply(t, contract.Inputs{}); err == nil {
		t.Fatal("the apply passed with a record that others can read")
	}
	if a.record(t) != before {
		t.Errorf("the record changed:\n%s", a.record(t))
	}
}

// The check inside an apply compares the record with the bytes that this apply
// handed to the transaction, and looks at its owner and mode. A record that
// somebody changes in between does not pass as the apply's own.
func TestTheCheckInsideAnApplyKnowsWhatItWrote(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(path string) error{
		"other content": func(path string) error { return os.WriteFile(path, []byte("{}\n"), 0o600) },
		"other mode":    func(path string) error { return os.Chmod(path, 0o644) }, //nolint:gosec // the case is a record that others can read
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAccount(t)
			u := tampered{Unit: a.open(t), change: change}
			err := a.process(t, func(e *engine.Engine) error {
				p, err := e.Plan(t.Context(), u, contract.Inputs{})
				if err != nil {
					return err
				}
				if err := e.RecordAccountBaseline(t.Context(), u); err != nil {
					return err
				}
				return e.Apply(t.Context(), u, p)
			})
			if err == nil {
				t.Fatalf("apply passed with a record that somebody changed, record\n%s", a.record(t))
			}
		})
	}
}
