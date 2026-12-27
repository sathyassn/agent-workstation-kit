package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
)

// checkAfterUndo is the check of a part after another one, which it depends on, was
// undone or put back.
const checkAfterUndo contract.CheckName = "after_an_undo"

// staleWait is what keeps the apply of unit out after an undo: the parts that somebody
// checks first, in their order. unit itself can be the last of them.
type staleWait struct {
	unit  contract.UnitID
	parts []engine.StaleUnit
}

func staleWaitOf(eng *engine.Engine, unit contract.UnitID) (staleWait, error) {
	w := staleWait{unit: unit}
	if eng == nil {
		return w, nil
	}
	var err error
	if w.parts, err = eng.StaleBlockers(unit); err != nil {
		return w, timerError(fmt.Errorf("read which parts wait for a check: %w", err))
	}
	return w, nil
}

// own returns the mark of the unit itself.
func (w staleWait) own() (engine.StaleUnit, bool) {
	i := slices.IndexFunc(w.parts, func(s engine.StaleUnit) bool { return s.Unit == w.unit })
	if i < 0 {
		return engine.StaleUnit{}, false
	}
	return w.parts[i], true
}

// alone says that no other part has to be checked before the unit.
func (w staleWait) alone() bool { return len(w.parts) == 1 && w.parts[0].Unit == w.unit }

// happened says what came after the apply of the part. it is how the sentence names the
// part.
func happened(s engine.StaleUnit, it string) string {
	if s.AfterRestore() {
		return "a change of " + s.Cause.String() + " failed and was put back after " + it + " was applied"
	}
	return s.Cause.String() + " was undone after " + it + " was applied"
}

// text says for a person why the unit waits and which commands come first. It is empty
// when nothing keeps the unit out.
func (w staleWait) text() string {
	if len(w.parts) == 0 {
		return ""
	}
	first := w.parts[0]
	command := func(s engine.StaleUnit) string { return rootCommand(s.Unit, contract.VerbVerify) }
	if len(w.parts) == 1 {
		name, check := first.Unit.String(), first.Unit.String()
		if first.Unit == w.unit {
			name, check = "it", "it"
		}
		return fmt.Sprintf("%s waits, because %s. Check %s first: %s. Then start again.", w.unit, happened(first, name), check, command(first))
	}
	var reasons, commands []string
	for _, s := range w.parts {
		reasons = append(reasons, happened(s, s.Unit.String()))
		commands = append(commands, command(s))
	}
	return fmt.Sprintf("%s waits, because %s. Check these parts first, in this order: %s. Then start again.",
		w.unit, strings.Join(reasons, ", and "), strings.Join(commands, "; "))
}

// staleRefusal is the refusal of an apply that comes too early, in the words of the
// preview. It returns nil when err is something else.
func staleRefusal(eng *engine.Engine, unit contract.UnitID, err error) error {
	if !errors.Is(err, engine.ErrStaleDependant) {
		return nil
	}
	w, readErr := staleWaitOf(eng, unit)
	if readErr != nil || len(w.parts) == 0 {
		return nil
	}
	// Nothing is cut off here, so this is a step for a person and not a recovery.
	return NewError(ClassPersonMustAct, onceError{text: w.text(), err: err})
}

// missingNeeds names the parts that part does not work without and that were undone.
func (p RootPart) missingNeeds(eng *engine.Engine, unit contract.UnitID) ([]string, error) {
	if len(p.Needs) == 0 {
		return nil, nil
	}
	undone, err := eng.UndoneDependencies(unit)
	if err != nil {
		return nil, fmt.Errorf("read which parts were undone: %w", err)
	}
	var out []string
	for _, id := range p.Needs {
		if slices.Contains(undone, id) {
			out = append(out, fmt.Sprintf("%s needs %s, and that was undone. Apply it first: %s", unit, id, rootCommand(id, contract.VerbApply)))
		}
	}
	return out, nil
}

// waitsFor returns why the change p of the part cannot be made yet. A part with a mark of
// its own can be set again when no other one comes first: checkAfterApply looks at the whole
// part at its end. Without a change there is no apply, so the verify command checks it.
func (p RootPart) waitsFor(eng *engine.Engine, w staleWait, plan contract.Plan) ([]string, error) {
	switch {
	case plan.Outcome != nil && *plan.Outcome == contract.OutcomeSkipped:
		return nil, nil // it does nothing on this machine
	case !w.alone():
		return []string{w.text()}, nil
	}
	missing, err := p.missingNeeds(eng, w.unit)
	if err != nil || len(missing) > 0 || changesSomething(plan) {
		return missing, err
	}
	return []string{w.text()}, nil
}

func capital(text string) string { return strings.ToUpper(text[:1]) + text[1:] }

// checkedPart is a part with everything that its verify command looked at.
type checkedPart struct {
	contract.Result
	// left is the reason why the part still waits, for a part that its checks alone would
	// call in order.
	left string
}

func (c *checkedPart) add(ok bool, detail string) {
	c.Checks = append(c.Checks, contract.CheckResult{Name: checkAfterUndo, OK: ok, Detail: detail})
}

// good says that everything was looked at and is in order.
func (c *checkedPart) good() bool { return c.Outcome == contract.OutcomeVerified && c.left == "" }

// why says what keeps the mark of a part that is not good.
func (c *checkedPart) why() string {
	if c.left != "" {
		return c.left
	}
	var wrong []string
	for _, check := range c.Checks {
		switch {
		case check.OK:
		case check.Name == checkAfterUndo:
			wrong = append(wrong, check.Detail)
		default:
			wrong = append(wrong, string(check.Name)+": "+check.Detail)
		}
	}
	return strings.Join(wrong, "; ")
}

// lookAgain is the whole look that takes a mark away: check, which is the verify command
// of the part, what the part needs from others, and a new plan. An apply and the verify
// command use the same one.
func (p RootPart) lookAgain(
	ctx context.Context, eng *engine.Engine, u engine.RootUnit, check func(context.Context) (contract.Result, error),
) (checkedPart, error) {
	var out checkedPart
	var err error
	if out.Result, err = check(ctx); err != nil {
		return out, err
	}
	missing, err := p.missingNeeds(eng, u.ID())
	if err == nil && p.Again != nil {
		var more []string
		more, err = p.Again(ctx, u)
		missing = append(missing, more...)
	}
	if err != nil {
		return out, p.explain(err)
	}
	for _, text := range missing {
		out.add(false, text)
		out.Outcome = contract.OutcomeFailed
	}
	partial := slices.IndexFunc(out.Checks, func(c contract.CheckResult) bool { return c.Partial })
	if out.Outcome == contract.OutcomeVerified && partial >= 0 {
		out.left = "this check could not look at everything (" + string(out.Checks[partial].Name) + ")"
	}
	return out, nil
}

// checkAfterApply is the look at the end of an apply of a part that has a mark itself. When
// it is not good, the mark stays and report says so. The apply counts and nothing of it
// goes back.
func (p RootPart) checkAfterApply(eng *engine.Engine, u engine.RootUnit, report *RootReport) func(context.Context, engine.StaleUnit, bool) bool {
	return func(ctx context.Context, mark engine.StaleUnit, partial bool) bool {
		if mark.Unit != u.ID() {
			return false // this look is only about u
		}
		out, err := p.lookAgain(ctx, eng, u, p.checkWithJournal(eng, u, false))
		if partial && out.good() {
			out.left = "the check of the apply itself could not look at everything"
		}
		if err == nil {
			err = ctx.Err() // a check that was cut off proves nothing
		}
		why := out.why()
		switch {
		case err != nil:
			why = "the check did not finish: " + err.Error()
		case out.good():
			return true
		}
		id := u.ID()
		left := fmt.Sprintf("%s still waits, because %s, and the check at the end of this apply does not count yet: %s. Check it again after that: %s",
			id, happened(mark, "it"), why, rootCommand(id, contract.VerbVerify))
		*report = RootReport{
			Document: rootDoneDocument{SchemaVersion: rootReportSchemaVersion, Unit: id, Operation: engine.OpApply, Done: true, WaitsForCheck: left},
			Text: id.String() + " is applied, and what it wrote stays in place.\n" + left +
				"\nTo undo it, start with the preview: " + rootCommand(id, contract.VerbRevert),
			Err: NewError(ClassPersonMustAct, errResultReported),
		}
		return false
	}
}

// addCheckAfterConfirm adds to the report of a change that waits for a person that the part
// has to be checked after that. The safety timer can still take the change back, so the
// apply itself leaves the mark. A journal that cannot be read now is a matter of the next
// command.
func addCheckAfterConfirm(eng *engine.Engine, id contract.UnitID, report *RootReport) {
	w, err := staleWaitOf(eng, id)
	mark, waits := w.own()
	doc, ok := report.Document.(waitingDocument)
	if err != nil || !waits || !ok {
		return
	}
	doc.WaitsForCheck = capital(happened(mark, id.String())) + ". After you confirm this change, check " + id.String() + ": " + rootCommand(id, contract.VerbVerify)
	report.Document = doc
	report.Text += "\n" + doc.WaitsForCheck
}

// checkAgain is the verify command of a part that has a mark. It checks the part under
// the lock of the engine, and takes the mark away only when everything was looked at and
// is in order.
func (r RootParts) checkAgain(
	ctx context.Context, part RootPart, u engine.RootUnit, w staleWait, check func(context.Context) (contract.Result, error),
) (checkedPart, error) {
	mark, _ := w.own()
	var out checkedPart
	var ran bool
	var checkErr error
	look := func(ctx context.Context) error {
		out.Result, checkErr = check(ctx)
		return checkErr
	}
	if !w.alone() {
		if err := look(ctx); err != nil {
			return out, err
		}
		out.left = w.text()
		out.add(false, out.left)
		return out, nil
	}
	// This writes to the journal, so it is not the engine of a command that only reads.
	eng, err := r.open(ctx, u)
	if err != nil {
		return out, err
	}
	if eng == nil {
		return out, needsAdministrator(u.ID(), contract.VerbVerify)
	}
	cleared, err := eng.CheckStale(ctx, u, func(ctx context.Context) (bool, error) {
		ran = true
		out, checkErr = part.lookAgain(ctx, eng, u, check)
		return checkErr == nil && out.good(), checkErr
	})
	name := u.ID().String()
	switch {
	case cleared:
		out.add(true, happened(mark, name)+". "+name+" was checked again and is in order, so the parts that waited for this check can go on")
		return out, nil
	case ctx.Err() != nil:
		return out, NewError(ClassCancelled, fmt.Errorf("check %s: %w", name, ctx.Err()))
	case checkErr != nil:
		return out, checkErr
	case err != nil && !ran:
		// Something else is going on, so nobody may write now. The part is still checked.
		why := timerError(err)
		if err := look(ctx); err != nil {
			return out, err
		}
		out.left = why.Error()
	case err != nil:
		return out, keepClass(err)
	case !ran: // the mark went away before this check began
		if err := look(ctx); err != nil {
			return out, err
		}
	}
	now, err := staleWaitOf(eng, u.ID())
	if err != nil {
		return out, err
	}
	var waits bool
	if mark, waits = now.own(); !waits {
		out.left = ""
		if out.Outcome == contract.OutcomeVerified {
			out.add(true, "nothing waits any more, because another command checked or changed "+name+" in the meantime")
		}
		return out, nil
	}
	if out.Outcome == contract.OutcomeFailed {
		out.add(false, happened(mark, name)+". "+name+" waits until this check finds everything in order. To set the part again, start with the preview: "+
			rootCommand(u.ID(), contract.VerbApply))
		return out, nil
	}
	if out.left == "" {
		out.left = "this happened while the check ran"
	}
	out.left = happened(mark, name) + ". " + name + " still waits: " + out.left + ". Check it again after that: " + rootCommand(u.ID(), contract.VerbVerify)
	out.add(false, out.left)
	return out, nil
}

// StaleWait says for a person why part id waits for a check after an undo of another
// part. It is empty for a part that does not wait, and for an account that may not read
// the journal. It changes nothing.
func (r RootParts) StaleWait(ctx context.Context, id contract.UnitID) (string, error) {
	part, ok := r.Parts[id]
	if !ok {
		return "", nil
	}
	u, err := part.New()
	if err != nil {
		return "", fmt.Errorf("set up %s: %w", id, err)
	}
	eng, _, err := r.openToRead(ctx, u)
	if err != nil {
		return "", err
	}
	w, err := staleWaitOf(eng, id)
	if err != nil {
		return "", err
	}
	if _, waits := w.own(); !waits {
		return "", nil
	}
	return w.text(), nil
}

// markedAnswer is a part as doctor asks it, with the mark that an undo of another part
// left on it.
type markedAnswer struct {
	health.Part
	wait func(context.Context, contract.UnitID) (string, error)
}

var (
	_ health.CheckWaiter   = markedAnswer{}
	_ health.PersonStepper = markedAnswer{}
)

// WaitsForCheck returns why the part waits.
func (a markedAnswer) WaitsForCheck(ctx context.Context) (string, error) { return a.wait(ctx, a.ID()) }

// PersonStep is that of the part itself.
func (a markedAnswer) PersonStep(ctx context.Context) (string, error) {
	stepper, ok := a.Part.(health.PersonStepper)
	if !ok {
		return "", nil
	}
	step, err := stepper.PersonStep(ctx)
	if err != nil {
		return "", fmt.Errorf("ask %s for an open step: %w", a.ID(), err)
	}
	return step, nil
}
