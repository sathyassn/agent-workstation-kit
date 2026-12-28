package cli

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/units/catalog"
)

const (
	rootReportSchemaVersion = 1
	ruleRootPartNotOffered  = "administrator-part-not-offered"
	ruleNotGuarded          = "no-safety-timer"
)

// RootPart connects one administrator part to the shared path. A part whose
// unit is not an engine.RootRevertUnit has no undo and is never offered.
type RootPart struct {
	// New builds the unit for this machine.
	New func() (engine.RootUnit, error)
	// Inputs resolves what the plan depends on. config is the value of
	// --config, or empty.
	Inputs func(ctx context.Context, config string) (contract.Inputs, error)
	// Notes returns lines for a person about p, which u made from in just before.
	// They say what u found when it made p. A second look at the machine could
	// find something else than the plan that the person approves. It can be nil.
	Notes func(ctx context.Context, u engine.RootUnit, in contract.Inputs, p contract.Plan) ([]string, error)
	// UndoNotes is Notes for p, the undo that u planned just before. It can be nil.
	UndoNotes func(ctx context.Context, u engine.RootUnit, p contract.Plan) ([]string, error)
	// UndoStep returns the exact words of a step that only a person can do and
	// that comes before the undo, or empty text. With a step the preview ends with
	// it and with exit 3, and saves nothing. The approved undo asks again before
	// its first change. It can be nil.
	UndoStep func(ctx context.Context, u engine.RootUnit) (string, error)
	// UndoLeft returns, after the undo, whole sentences about what it could not take
	// away. The command ends with them. It can be nil.
	UndoLeft func(u engine.RootUnit) []string
	// PersonStep returns the exact words of the step that the last apply left to a
	// person, the same as in Verify, or empty text. An apply that waits for the
	// step ends with these words and with exit 3. It can be nil.
	PersonStep func(ctx context.Context, u engine.RootUnit) (string, error)
	// Ways are the ways in that the apply of a plan from in can block, and UndoWays
	// those of the undo. With one of them, the change runs under the safety timer.
	// nil is for a part that blocks none.
	Ways     func(ctx context.Context, u engine.RootUnit, in contract.Inputs) ([]guard.Way, error)
	UndoWays func(ctx context.Context, u engine.RootUnit) ([]guard.Way, error)
	// Explain gives the errors of the unit their exit codes and returns every other
	// error as it is. It can be nil.
	Explain func(error) error
	// Drift is what an approved apply does when somebody changed what the part
	// set. Without it the apply is refused. DriftReapply fits only a part whose
	// preview shows the present values and whose plan no longer fits when one of
	// them changes: the approval is then the choice to set them again.
	Drift engine.DriftChoice
	// Verify checks the part without a plan. With nil the verify command keeps
	// what it does already.
	Verify func(ctx context.Context, u engine.RootUnit) (contract.Result, error)
	// Status says in one line whether the part is applied. nil is as for Verify.
	Status func(ctx context.Context, u engine.RootUnit) (contract.Status, string, error)
	// Remembered returns the options of the last apply, or nil when there was none.
	// It is nil for a part that takes no options of its own.
	Remembered func(u engine.RootUnit) (map[contract.ConfigKey]string, error)
	// Needs are the parts without which this one is not in order, although its own
	// check cannot see that. After the undo of one of them, the part waits.
	Needs []contract.UnitID
	// Again looks at the part after an undo of a part that it depends on: is everything
	// still there that it needs, and would it still set the same? It returns what is
	// missing or different. Verify looks only at what the part itself set. It can be nil.
	Again func(ctx context.Context, u engine.RootUnit) ([]string, error)
	// ForDoctor adds to the answer of the part what only doctor says. Setup does not
	// hear it, so it holds no other part back there. It can be nil.
	ForDoctor func(health.Part) health.Part
}

// RootParts is the shared path of the administrator parts: preview, apply with
// approval, check and undo.
type RootParts struct {
	// Open opens the engine for u. Without administrator rights it returns
	// engine.ErrRootApprovalRequired.
	Open func(ctx context.Context, u engine.RootUnit) (*engine.Engine, error)
	// OpenGuarded opens the engine for one approved change of u that can block
	// ways. The engine makes it under the safety timer and calls waits when the
	// change is made and waits for a person. nil is a machine without the timer,
	// where no such change is made.
	OpenGuarded func(ctx context.Context, u engine.RootUnit, ways []guard.Way, waits func(guard.Waiting)) (*engine.Engine, error)
	// Timer opens the safety timer. It is called only with administrator rights.
	// nil is a machine without the timer.
	Timer func(ctx context.Context) (*safetytimer.Timer, error)
	// TimerToRead is Timer for plan. It creates no folder, and returns nil when the
	// timer has never run here. With nil plan uses Timer.
	TimerToRead func(ctx context.Context) (*safetytimer.Timer, error)
	// OpenToRead is Open for plan, verify and status. It creates no folder and
	// changes no mode. With nil they use Open.
	OpenToRead func(ctx context.Context, u engine.RootUnit) (*engine.Engine, error)
	// Fresh reports that this machine has no journal of an administrator part
	// yet. Then plan and verify answer without the engine, because opening it
	// creates the folders of the kit. It returns the same error as Open without
	// administrator rights. With nil every command opens the engine.
	Fresh func() (bool, error)
	Parts map[contract.UnitID]RootPart
	// OS overrides runtime.GOOS.
	OS string
}

type rootChangeDocument struct {
	SchemaVersion  int               `json:"schema_version"`
	Unit           contract.UnitID   `json:"unit"`
	Operation      engine.Operation  `json:"operation"`
	Saved          bool              `json:"saved"`
	Changes        []contract.Change `json:"changes"`
	Notes          []string          `json:"notes"`
	BlockedBy      []string          `json:"blocked_by"`
	CannotUndo     []string          `json:"cannot_undo"`
	PlanDigest     contract.Digest   `json:"plan_digest,omitempty"`
	ApprovalPhrase string            `json:"approval_phrase,omitempty"`
	ApplyCommand   string            `json:"apply_command,omitempty"`
	// PersonStep is what a person does before the command can go on.
	PersonStep string `json:"person_step,omitempty"`
}

type rootDoneDocument struct {
	SchemaVersion int              `json:"schema_version"`
	Unit          contract.UnitID  `json:"unit"`
	Operation     engine.Operation `json:"operation"`
	Done          bool             `json:"done"`
	// Closed: the command closed an interrupted apply instead.
	Closed bool `json:"closed_interrupted_apply,omitempty"`
	// WaitsForCheck says why the part still waits for a check, and with which command.
	WaitsForCheck string `json:"waits_for_check,omitempty"`
	// Left is what the undo could not take away, in whole sentences.
	Left []string `json:"left,omitempty"`
	// personStep asks the part for the step that the apply left to a person.
	personStep func(context.Context) (string, error)
}

type rootVerifyDocument struct {
	SchemaVersion int                    `json:"schema_version"`
	Unit          contract.UnitID        `json:"unit"`
	Outcome       contract.Outcome       `json:"outcome"`
	Checks        []contract.CheckResult `json:"checks"`
}

// StagedExecutable is the wskit that an administrator runs.
func StagedExecutable() string { return stagedExecutable }

// rootCommand returns the command that an administrator types.
func rootCommand(unit contract.UnitID, verb contract.Verb, more ...string) string {
	return strings.Join(append([]string{"sudo", stagedExecutable, unit.String(), verb.String()}, more...), " ")
}

func approveArgs(phrase string) []string {
	return []string{"--" + flagApply, "--" + flagApprovePlan, phrase}
}

func onlyUnit(sel RootSelection) (contract.UnitID, bool) {
	if sel.All || sel.Stage != "" || len(sel.Units) != 1 {
		return "", false
	}
	return sel.Units[0], true
}

// ResolveStep is an Options.ResolveRootStep for the connected parts. It returns
// nil for a unit that is not an administrator part, and refuses an
// administrator part that is not offered.
func (r RootParts) ResolveStep(ctx context.Context, sel RootSelection) (*RootStep, error) {
	id, ok := onlyUnit(sel)
	if !ok {
		return nil, nil
	}
	part, ok := r.Parts[id]
	if !ok {
		if sel.Purpose == RootApproved || sel.Purpose == RootPreview {
			return nil, r.notOffered(id)
		}
		return nil, nil
	}
	if (sel.Purpose == RootVerify && part.Verify == nil) || (sel.Purpose == RootStatus && part.Status == nil) {
		return nil, nil
	}
	u, err := part.unit(id)
	if err != nil {
		return nil, err
	}
	switch sel.Purpose {
	case RootVerify:
		report, err := r.verify(ctx, r.namingOpenRun(part), u)
		return &RootStep{Unit: u, Report: report}, err
	case RootStatus:
		report, err := r.status(ctx, r.namingOpenRun(part), u)
		return &RootStep{Unit: u, Report: report}, err
	case RootPreview, RootPlan:
		report, err := r.preview(ctx, part, u, sel)
		return &RootStep{Unit: u, Report: report}, err
	}
	eng, err := r.openApproved(ctx, u, contract.VerbApply, sel.ApprovePlan)
	if err != nil {
		return nil, err
	}
	if p, open, err := closeFirst(ctx, eng, id); err != nil || open {
		return &RootStep{Engine: eng, Unit: u, Plan: p, Report: closedReport(id, engine.OpApply, contract.VerbApply)}, err
	}
	plan, err := eng.ApprovedRootPlan(id, sel.ApprovePlan)
	if err != nil {
		return nil, previewAgain(id, contract.VerbApply, err)
	}
	report := doneReport(id, engine.OpApply)
	if part.PersonStep != nil {
		report.Document = rootDoneDocument{
			SchemaVersion: rootReportSchemaVersion, Unit: id, Operation: engine.OpApply, Done: true,
			personStep: func(ctx context.Context) (string, error) { return part.PersonStep(ctx, u) },
		}
	}
	if part.Verify != nil {
		eng.CheckAfterApply(part.checkAfterApply(eng, u, report))
	}
	if part.Ways != nil {
		in, err := eng.StagedRootInputs(plan)
		if err != nil {
			return nil, previewAgain(id, contract.VerbApply, err)
		}
		ways, err := part.Ways(ctx, u, in)
		if err != nil {
			return nil, part.explain(err)
		}
		if eng, err = r.guarded(ctx, eng, u, engine.OpApply, ways, report); err != nil {
			return nil, err
		}
	}
	return &RootStep{Engine: eng, Unit: u, Plan: plan, Drift: part.Drift, Report: report}, nil
}

// guarded returns the engine for a change that can block ways, and eng when there
// are none. The part itself refuses a change that the timer does not guard for
// exactly the ways of the approved plan. So a wrong answer here changes nothing.
func (r RootParts) guarded(
	ctx context.Context, eng *engine.Engine, u engine.RootUnit, op engine.Operation, ways []guard.Way, report *RootReport,
) (*engine.Engine, error) {
	if len(ways) == 0 {
		return eng, nil
	}
	if r.OpenGuarded == nil {
		return nil, NewRefusal(ruleNotGuarded, fmt.Errorf("%s: %w", u.ID(), guard.ErrNotGuarded))
	}
	timed, err := r.OpenGuarded(ctx, u, ways, func(w guard.Waiting) {
		*report = *waitingReport(u.ID(), op, w)
		if op == engine.OpApply {
			addCheckAfterConfirm(eng, u.ID(), report)
		}
	})
	if err != nil {
		return nil, timerError(err)
	}
	return timed, nil
}

// timerError adds the way on while the safety timer still guards a change.
func timerError(err error) error {
	if errors.Is(err, guard.ErrActive) {
		return NewError(ClassRecovery, fmt.Errorf(
			"%w. Nothing else changes until a person confirms that change or the timer takes it back. To see it or confirm it, run in a new connection: %s",
			err, disarmCommand("")))
	}
	return rootStepError(err)
}

// explain gives err its exit code.
func (p RootPart) explain(err error) error {
	if err == nil {
		return nil
	}
	if p.Explain != nil {
		err = p.Explain(err)
	}
	return keepClass(err)
}

// keepClass gives err an exit code when it has none yet.
func keepClass(err error) error {
	var known *Error
	if errors.As(err, &known) {
		return err
	}
	return timerError(err)
}

// RevertResolver is an Options.ResolveRootRevertStep for the connected parts.
// Every other unit goes to next.
func (r RootParts) RevertResolver(
	next func(context.Context, RootSelection) (*RootRevertStep, error),
) func(context.Context, RootSelection) (*RootRevertStep, error) {
	return func(ctx context.Context, sel RootSelection) (*RootRevertStep, error) {
		id, ok := onlyUnit(sel)
		part, connected := r.Parts[id]
		if !ok || !connected {
			if next == nil {
				return nil, nil
			}
			return next(ctx, sel)
		}
		u, err := part.unit(id)
		if err != nil {
			return nil, err
		}
		if sel.Purpose == RootPreview {
			report, err := r.previewUndo(ctx, part, u)
			return &RootRevertStep{Unit: u, Report: report}, err
		}
		eng, err := r.openApproved(ctx, u, contract.VerbRevert, sel.ApprovePlan)
		if err != nil {
			return nil, err
		}
		if p, open, err := closeFirst(ctx, eng, id); err != nil || open {
			return &RootRevertStep{Engine: eng, Unit: u, Plan: p, Report: closedReport(id, engine.OpRevert, contract.VerbRevert)}, err
		}
		plan, found, err := eng.FindStagedRootPlanByPhrase(id, engine.OpRevert, sel.ApprovePlan)
		if err == nil && !found {
			err = fmt.Errorf("%w: no saved preview of the undo has this value", engine.ErrApprovalChanged)
		}
		if err == nil {
			err = undoIsUsed(eng, id, plan)
		}
		if err != nil {
			return nil, previewAgain(id, contract.VerbRevert, err)
		}
		report := doneReport(id, engine.OpRevert)
		if part.UndoWays != nil {
			ways, err := part.UndoWays(ctx, u)
			if err != nil {
				return nil, part.explain(err)
			}
			if eng, err = r.guarded(ctx, eng, u, engine.OpRevert, ways, report); err != nil {
				return nil, err
			}
		}
		own := u
		if part.UndoStep != nil {
			u = undoAfterStep{RootRevertUnit: u, step: part.UndoStep}
		}
		if part.UndoLeft != nil {
			u = undoWithRest{RootRevertUnit: u, rest: func() []string { return part.UndoLeft(own) }, report: report}
		}
		return &RootRevertStep{Engine: eng, Unit: u, Plan: plan, Report: report}, nil
	}
}

// undoWithRest adds what the undo could not take away to the report.
type undoWithRest struct {
	engine.RootRevertUnit
	rest   func() []string
	report *RootReport
}

// Revert undoes the part and then asks what is left.
func (u undoWithRest) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := u.RootRevertUnit.Revert(ctx, tx, r); err != nil {
		return err //nolint:wrapcheck // the unit names itself
	}
	left := u.rest()
	if len(left) == 0 {
		return nil
	}
	u.report.Text += "\n" + strings.Join(left, "\n")
	if done, ok := u.report.Document.(rootDoneDocument); ok {
		done.Left = left
		u.report.Document = done
	}
	return nil
}

// undoAfterStep asks for the step of a person once more, under the locks of the
// engine and before the first change of the undo. Between the preview and the
// approval, somebody can have undone the step.
type undoAfterStep struct {
	engine.RootRevertUnit
	step func(context.Context, engine.RootUnit) (string, error)
}

// CheckRevertPreconditions asks for the step and then lets the unit check. An undo
// that goes on after an interruption has asked before.
func (u undoAfterStep) CheckRevertPreconditions(ctx context.Context, p contract.Plan, r contract.Receipt, resuming bool, done []string) error {
	if !resuming {
		step, err := u.step(ctx, u.RootRevertUnit)
		if err != nil {
			return fmt.Errorf("undo %s: %w", u.ID(), err)
		}
		if step != "" {
			return NewError(ClassPersonMustAct, fmt.Errorf("undo %s: a person does this first: %s", u.ID(), step))
		}
	}
	if err := u.RootRevertUnit.CheckRevertPreconditions(ctx, p, r, resuming, done); err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	return nil
}

// undoIsUsed refuses the plan of an undo that is already done. While an undo is
// open, the same value finishes it, so the engine decides then.
func undoIsUsed(eng *engine.Engine, id contract.UnitID, plan contract.Plan) error {
	open, _, err := eng.UnfinishedRootRevert()
	if err != nil || open != "" {
		return nil //nolint:nilerr // the engine reads the same journal next and says what is wrong with it
	}
	used, err := eng.PlanUsed(id, plan.Digest)
	if err != nil {
		return fmt.Errorf("read the journal: %w", err)
	}
	if used {
		return fmt.Errorf("%w: this undo of %s is already done", engine.ErrApprovalChanged, id)
	}
	return nil
}

// unit builds the unit and refuses a part without an undo.
func (p RootPart) unit(id contract.UnitID) (engine.RootRevertUnit, error) {
	u, err := p.New()
	if err != nil {
		return nil, NewError(ClassFailed, err)
	}
	if u == nil || u.ID() != id {
		return nil, NewError(ClassFailed, fmt.Errorf("the administrator part %s is connected to another unit", id))
	}
	withUndo, ok := u.(engine.RootRevertUnit)
	if !ok {
		return nil, noUndo(id)
	}
	return withUndo, nil
}

func noUndo(id contract.UnitID) error {
	return NewRefusal(ruleRootPartNotOffered, fmt.Errorf(
		"%s is not offered in this version, because wskit cannot undo it yet; nothing was changed", id))
}

// notOffered explains why an administrator part cannot be applied. It returns
// nil for every other unit, which keeps its own command.
func (r RootParts) notOffered(id contract.UnitID) error {
	switch id {
	case contract.UnitIndexing, contract.UnitDoctor:
		return nil
	case contract.UnitFirewall, contract.UnitSSH, contract.UnitRemoteDesktop:
		if r.Timer != nil {
			break
		}
		return NewRefusal(ruleRootPartNotOffered, fmt.Errorf(
			"%s is not offered in this version: it waits for the safety timer that gives you access again when a change locks you out; nothing was changed", id))
	}
	goos := r.OS
	if goos == "" {
		goos = runtime.GOOS
	}
	for _, entry := range catalog.Entries() {
		meta := entry.Linux
		if goos == platform.Darwin {
			meta = entry.MacOS
		}
		if entry.ID == id && meta.Supported && meta.Scope == contract.ScopeRoot {
			return noUndo(id)
		}
	}
	return nil
}

// open returns nil without an error when this process has no administrator
// rights.
func (r RootParts) open(ctx context.Context, u engine.RootUnit) (*engine.Engine, error) {
	if r.Open == nil {
		return nil, nil
	}
	eng, err := r.Open(ctx, u)
	if errors.Is(err, engine.ErrRootApprovalRequired) {
		return nil, nil
	}
	if err != nil {
		return nil, rootStepError(err)
	}
	return eng, nil
}

// openToRead is open for a command that must not create anything. On a fresh
// machine it returns fresh and no engine.
func (r RootParts) openToRead(ctx context.Context, u engine.RootUnit) (eng *engine.Engine, fresh bool, err error) {
	if r.Fresh != nil {
		fresh, err = r.Fresh()
		if errors.Is(err, engine.ErrRootApprovalRequired) {
			return nil, false, nil
		}
		if fresh || err != nil {
			return nil, fresh, rootStepError(err)
		}
	}
	if r.OpenToRead != nil {
		r.Open = r.OpenToRead
	}
	eng, err = r.open(ctx, u)
	return eng, false, err
}

func (r RootParts) openApproved(ctx context.Context, u engine.RootUnit, verb contract.Verb, phrase string) (*engine.Engine, error) {
	eng, err := r.open(ctx, u)
	if err != nil {
		return nil, err
	}
	if eng == nil {
		return nil, needsAdministrator(u.ID(), verb)
	}
	if phrase == "" {
		return nil, NewError(ClassPersonMustAct, fmt.Errorf(
			"--%s needs --%s with the value from the preview; nothing was changed. Preview it with: %s",
			flagApply, flagApprovePlan, rootCommand(u.ID(), verb)))
	}
	// A guarded change that was cut off goes back first. It keeps everything else
	// out, and the engine does not go on with it.
	return eng, r.timer(ctx, func(t *safetytimer.Timer) error {
		_, err := t.Recover(ctx)
		return err //nolint:wrapcheck // r.timer adds the way on
	})
}

// openPreview opens the engine for a preview. While the safety timer guards a
// change there is none, because the plan after it depends on how that one ends.
func (r RootParts) openPreview(ctx context.Context, u engine.RootUnit, verb contract.Verb) (*engine.Engine, error) {
	eng, err := r.open(ctx, u)
	if err != nil {
		return nil, err
	}
	if eng == nil {
		return nil, needsAdministrator(u.ID(), verb)
	}
	return eng, r.timer(ctx, func(t *safetytimer.Timer) error { return t.RefuseWhileActive(ctx) })
}

// openPlan is openPreview for plan, which saves nothing and creates no folder. On a
// fresh machine it returns no engine.
func (r RootParts) openPlan(ctx context.Context, u engine.RootUnit) (*engine.Engine, error) {
	eng, fresh, err := r.openToRead(ctx, u)
	if err != nil || fresh {
		return nil, err
	}
	if eng == nil {
		return nil, needsAdministrator(u.ID(), contract.VerbApply)
	}
	if r.TimerToRead != nil {
		r.Timer = r.TimerToRead
	}
	return eng, r.timer(ctx, func(t *safetytimer.Timer) error { return t.RefuseWhileActive(ctx) })
}

func (r RootParts) timer(ctx context.Context, do func(*safetytimer.Timer) error) error {
	if r.Timer == nil {
		return nil
	}
	t, err := r.Timer(ctx)
	if err == nil && t != nil {
		err = do(t)
	}
	return timerError(err)
}

func needsAdministrator(id contract.UnitID, verb contract.Verb) error {
	return NewError(ClassPersonMustAct, fmt.Errorf(
		"this needs an administrator; nothing was changed. Start with the preview: %s", rootCommand(id, verb)))
}

func previewAgain(id contract.UnitID, verb contract.Verb, err error) error {
	return rootStepError(fmt.Errorf("%w. Preview it again with: %s", saidOnce(err), rootCommand(id, verb)))
}

// onceError is an error whose text does not repeat itself.
type onceError struct {
	text string
	err  error
}

func (e onceError) Error() string { return e.text }
func (e onceError) Unwrap() error { return e.err }

// beforeStop returns err without a full stop at its end, for a text that goes on with one.
// Some reasons are whole sentences.
func beforeStop(err error) error {
	text := strings.TrimRight(err.Error(), ".")
	if text == err.Error() {
		return err
	}
	return onceError{text: text, err: err}
}

// saidOnce takes out the doubled reason of an error that two layers wrapped with
// the same words.
func saidOnce(err error) error {
	reason := engine.ErrRootInputsChanged.Error()
	text := err.Error()
	for strings.Contains(text, reason+": "+reason) {
		text = strings.ReplaceAll(text, reason+": "+reason, reason)
	}
	if text == err.Error() {
		return err
	}
	return onceError{text: text, err: err}
}

// finishUndoFirst returns err with the command that finishes an undo which did
// not finish, or nil when there is none. That undo keeps every other change of
// an administrator part out.
func finishUndoFirst(eng *engine.Engine, err error) error {
	unit, plan, readErr := eng.UnfinishedRootRevert()
	if readErr != nil || unit == "" || errors.Is(err, engine.ErrActiveExecutor) || errors.Is(err, engine.ErrRecoveryClaimed) {
		return nil
	}
	return rootStepError(fmt.Errorf("%w. The approved undo of %s has not finished. To finish it, run: %s",
		beforeStop(err), unit, rootCommand(unit, contract.VerbRevert, approveArgs(engine.ApprovalPhrase(plan))...)))
}

// closeFirst returns the plan that closes an interrupted apply of id, which
// comes before everything else that a command for id does. For an apply of
// another part it returns an error with the command that closes that one.
func closeFirst(ctx context.Context, eng *engine.Engine, id contract.UnitID) (p contract.Plan, open bool, err error) {
	p, open, err = eng.InterruptedRootApply(ctx)
	if open && p.Unit != id {
		err = closeWith(p, engine.ErrRecoveryPending)
	}
	return p, open, rootStepError(err)
}

func closeWith(p contract.Plan, err error) error {
	next := "To go on"
	if errors.Is(err, engine.ErrRestoreFailed) { // the same command again gives the same answer until then
		next = "When that is settled"
	}
	return rootStepError(fmt.Errorf("%w. The apply of %s was interrupted and keeps out every change of a part for administrators. %s, start with the preview: %s",
		beforeStop(err), p.Unit, next, rootCommand(p.Unit, contract.VerbApply)))
}

// closePreview shows p, the plan of closeFirst, and what stays after it. The command does
// nothing else, because the plan after it depends on what is there then.
func closePreview(ctx context.Context, eng *engine.Engine, p contract.Plan, op engine.Operation, verb contract.Verb) (*RootReport, error) {
	what := "This command only puts back what that apply changed, and closes it. What somebody else changed since stays as it is and is named."
	if len(p.Changes) == 1 { // the journal
		what = "It had finished its work. This command only closes it in the journal."
	}
	notes := []string{"The apply of " + p.Unit.String() + " was interrupted.", what}
	kept, err := eng.InterruptedKeeps(ctx)
	switch {
	case errors.Is(err, platform.ErrAccountInUse), errors.Is(err, platform.ErrSignInOn):
		// The value would only lead to the same answer.
		return nil, NewError(ClassPersonMustAct, fmt.Errorf("the interrupted apply of %s cannot be closed yet: %w", p.Unit, err))
	case err != nil:
		notes = append(notes, "wskit cannot say now what stays: "+err.Error())
	case len(kept) > 0:
		notes = append(notes, "This is how it is after that:")
	}
	for _, k := range kept {
		notes = append(notes, "  "+k.Stays)
		// Without a step of a person, wskit does not remove it in any case.
		if k.Instead != "" {
			notes = append(notes, "  Do you want wskit to remove it instead? Then do not approve this yet. "+k.Instead+" Then make this preview again.")
		}
	}
	next := "After that, start again with the preview: " + rootCommand(p.Unit, verb)
	return changeReport(p, op, append(notes, next), true), nil
}

// closeFirstPreview is the preview of closeFirst. open is false when no apply waits.
func closeFirstPreview(ctx context.Context, eng *engine.Engine, id contract.UnitID, op engine.Operation, verb contract.Verb) (report *RootReport, open bool, err error) {
	p, open, err := closeFirst(ctx, eng, id)
	if err != nil || !open {
		return nil, open, err
	}
	report, err = closePreview(ctx, eng, p, op, verb)
	return report, true, err
}

func closedReport(id contract.UnitID, op engine.Operation, verb contract.Verb) *RootReport {
	return &RootReport{
		Document: rootDoneDocument{SchemaVersion: rootReportSchemaVersion, Unit: id, Operation: op, Closed: true},
		Text:     "The interrupted apply of " + id.String() + " is closed. Start again with the preview: " + rootCommand(id, verb),
	}
}

// personStepLeft names the step that an apply left to a person. It returns nil when
// err is something else or the part does not name one.
func personStepLeft(ctx context.Context, id contract.UnitID, report *RootReport, err error) error {
	if report == nil || !errors.Is(err, engine.ErrHandoverPending) {
		return nil
	}
	done, ok := report.Document.(rootDoneDocument)
	if !ok || done.personStep == nil {
		return nil
	}
	step, stepErr := done.personStep(ctx)
	if stepErr != nil || step == "" {
		return nil //nolint:nilerr // the caller reports the apply itself
	}
	return NewError(ClassPersonMustAct, fmt.Errorf(
		"%s is applied and waits for one step of a person: %s\nThen check it with: %s", id, step, rootCommand(id, contract.VerbVerify)))
}

// changeError adds the way on when an undo or an apply is still open, or when
// the machine no longer fits the approved plan. report is nil for a step that
// the shared path did not resolve.
func changeError(ctx context.Context, eng *engine.Engine, id contract.UnitID, verb contract.Verb, report *RootReport, err error) error {
	if errors.Is(err, guard.ErrActive) {
		return timerError(err)
	}
	if left := personStepLeft(ctx, id, report, err); left != nil {
		return left
	}
	if first := finishUndoFirst(eng, err); first != nil {
		return first
	}
	if p, open, readErr := eng.InterruptedRootApply(ctx); readErr == nil && open {
		return closeWith(p, err)
	}
	if waits := staleRefusal(eng, id, err); waits != nil {
		return waits
	}
	if report != nil && errors.Is(err, engine.ErrRootInputsChanged) {
		return previewAgain(id, verb, err)
	}
	if errors.Is(err, engine.ErrBaselineRequired) {
		return baselineFirst(err)
	}
	return keepClass(err)
}

// baselineFirst adds the way on to err, which says that the baseline is missing or
// not whole. nil stays nil.
func baselineFirst(err error) error {
	if err == nil {
		return nil
	}
	return rootStepError(fmt.Errorf("%w. The baseline comes first. Start with its preview: %s",
		err, rootCommand(contract.UnitBaseline, contract.VerbApply)))
}

func (r RootParts) preview(ctx context.Context, part RootPart, u engine.RootRevertUnit, sel RootSelection) (*RootReport, error) {
	save := sel.Purpose == RootPreview
	var eng *engine.Engine
	var err error
	if save {
		eng, err = r.openPreview(ctx, u, contract.VerbApply)
	} else {
		eng, err = r.openPlan(ctx, u)
	}
	if err != nil {
		return nil, err
	}
	fresh := eng == nil
	if !fresh {
		if report, open, err := closeFirstPreview(ctx, eng, u.ID(), engine.OpApply, contract.VerbApply); err != nil || open {
			return report, err
		}
	}
	in, err := part.Inputs(ctx, sel.Config)
	if err != nil {
		return nil, err
	}
	waits, err := staleWaitOf(eng, u.ID())
	if err != nil {
		return nil, err
	}
	var p contract.Plan
	var stale []string
	if len(waits.parts) > 0 {
		if p, err = eng.Plan(ctx, u, in); err != nil {
			return nil, part.explain(err)
		}
		if stale, err = part.waitsFor(eng, waits, p); err != nil {
			return nil, part.explain(err)
		}
	}
	switch {
	case len(stale) > 0:
		// The apply would refuse the change, so nobody gets a value to approve it.
		p.BlockedBy, save = append(stale, p.BlockedBy...), false
	case save:
		if missing := baselineFirst(eng.CheckBaselineGate(u.ID(), contract.ScopeRoot)); missing != nil {
			// The apply would refuse the change, so nobody gets a value to approve it.
			if p, err := eng.Plan(ctx, u, in); err == nil && changesSomething(p) {
				return nil, missing
			}
		}
		p, err = eng.StageRootPlan(ctx, u, in, "")
	case fresh:
		p, err = u.Plan(ctx, in)
	default:
		p, err = eng.Plan(ctx, u, in)
	}
	if err != nil {
		return nil, part.explain(err)
	}
	var notes []string
	if part.Notes != nil {
		if notes, err = part.Notes(ctx, u, in, p); err != nil {
			return nil, part.explain(err)
		}
	}
	notes = readyNotes(notes, p.BlockedBy)
	mark, marked := waits.own()
	// A blocked plan gives no value to approve, so no apply follows that could check the part.
	marked = marked && len(stale) == 0 && len(p.BlockedBy) == 0 && changesSomething(p)
	if marked {
		notes = append(notes, capital(happened(mark, u.ID().String()))+". This apply also checks the whole part again.")
	}
	if part.Ways != nil && changesSomething(p) {
		ways, err := part.Ways(ctx, u, in)
		if err != nil {
			return nil, part.explain(err)
		}
		notes = append(notes, r.guardNotes(ways)...)
		if marked && len(ways) > 0 {
			notes = append(notes, "After you confirm this change, check "+u.ID().String()+" once more: "+rootCommand(u.ID(), contract.VerbVerify)+".")
		}
	}
	return changeReport(p, engine.OpApply, notes, save), nil
}

// readyNotes leaves out each note that holds only after an apply (managed.ReadyNote) when
// something blocks the plan, also a part that waits for a check. No apply follows then.
func readyNotes(notes, blocked []string) []string {
	if len(blocked) == 0 {
		return notes
	}
	return slices.DeleteFunc(notes, func(note string) bool { return strings.HasPrefix(note, managed.ReadyNote) })
}

func (r RootParts) previewUndo(ctx context.Context, part RootPart, u engine.RootRevertUnit) (*RootReport, error) {
	eng, err := r.openPreview(ctx, u, contract.VerbRevert)
	if err != nil {
		return nil, err
	}
	if err := finishUndoFirst(eng, engine.ErrRecoveryPending); err != nil {
		return nil, err // a new preview could not be approved
	}
	if report, open, err := closeFirstPreview(ctx, eng, u.ID(), engine.OpRevert, contract.VerbRevert); err != nil || open {
		return report, err
	}
	receipt, found, err := eng.LatestVerifiedReceipt(u.ID())
	if err != nil {
		return nil, rootStepError(err)
	}
	if !found {
		return changeReport(contract.Plan{Unit: u.ID()}, engine.OpRevert,
			[]string{"The journal has no change of " + u.ID().String() + ", so there is nothing to undo."}, false), nil
	}
	step := ""
	if part.UndoStep != nil {
		if step, err = part.UndoStep(ctx, u); err != nil {
			return nil, part.explain(err)
		}
	}
	var p contract.Plan
	if step != "" {
		p, _, err = u.PlanRevert(ctx, receipt) // only for the notes, and saved nowhere
		if errors.Is(err, managed.ErrPersonFirst) {
			p, err = contract.Plan{Unit: u.ID()}, nil // there is no plan before the step
		}
	} else {
		p, err = eng.StageRootRevert(ctx, u, receipt, "")
	}
	if err != nil {
		return nil, part.explain(err)
	}
	var notes []string
	if part.UndoNotes != nil {
		if notes, err = part.UndoNotes(ctx, u, p); err != nil {
			return nil, part.explain(err)
		}
	}
	if part.UndoWays != nil {
		ways, err := part.UndoWays(ctx, u)
		if err != nil {
			return nil, part.explain(err)
		}
		notes = append(notes, r.guardNotes(ways)...)
	}
	if step != "" {
		return undoStepReport(u.ID(), notes, step), nil
	}
	return changeReport(p, engine.OpRevert, notes, true), nil
}

func changesSomething(p contract.Plan) bool {
	return slices.ContainsFunc(p.Changes, func(c contract.Change) bool { return c.Action != contract.ActionNone })
}

// guardNotes say before the approval what a change that can shut a person out
// will ask of them.
func (r RootParts) guardNotes(ways []guard.Way) []string {
	if len(ways) == 0 {
		return nil
	}
	names := make([]string, len(ways))
	for i, w := range ways {
		names[i] = wayName(w)
	}
	first := "This change can shut you out of: " + strings.Join(names, ", ") + "."
	if r.OpenGuarded == nil {
		return []string{first, "This machine has no safety timer, so the change cannot be made."}
	}
	return []string{
		first,
		"Before you approve it, make ready what you need to open a second, new connection over one of them.",
		"After the change you have " + safetytimer.DefaultConfirmTime.String() + " to confirm it there. If nobody does, everything goes back by itself.",
	}
}

// wayName names a way in for a person.
func wayName(w guard.Way) string {
	switch w {
	case guard.PrivateNetworkSSH:
		return "SSH over the private network"
	case guard.RemoteDesktop:
		return "the remote desktop"
	case guard.Console:
		return "the login at the machine itself"
	}
	return string(w)
}

// undoStepReport is the preview of an undo that waits for a person.
func undoStepReport(id contract.UnitID, notes []string, step string) *RootReport {
	var b strings.Builder
	b.WriteString("Preview of " + id.String() + " (undo). The system was not changed.\n")
	for _, note := range notes {
		b.WriteString(note + "\n")
	}
	b.WriteString("A person does this first: " + step + "\nThen start again with the preview: " + rootCommand(id, contract.VerbRevert) + "\n")
	return &RootReport{
		Document: rootChangeDocument{
			SchemaVersion: rootReportSchemaVersion, Unit: id, Operation: engine.OpRevert,
			Changes: []contract.Change{}, Notes: orEmpty(notes), BlockedBy: []string{}, CannotUndo: []string{}, PersonStep: step,
		},
		Text: b.String(),
		Err:  NewError(ClassPersonMustAct, errResultReported),
	}
}

// changeReport shows a plan. It gives an approval value only for a saved plan
// that changes something and that nothing blocks.
func changeReport(p contract.Plan, op engine.Operation, notes []string, saved bool) *RootReport {
	doc := rootChangeDocument{
		SchemaVersion: rootReportSchemaVersion, Unit: p.Unit, Operation: op,
		Changes: orEmpty(p.Changes), Notes: orEmpty(notes),
		BlockedBy: orEmpty(p.BlockedBy), CannotUndo: orEmpty(p.CannotUndo),
	}
	verb, what := contract.VerbApply, "change"
	if op == engine.OpRevert {
		verb, what = contract.VerbRevert, "undo"
	}
	var b strings.Builder
	b.WriteString("Preview of " + p.Unit.String() + " (" + what + "). The system was not changed.\n")
	for _, note := range notes {
		b.WriteString(note + "\n")
	}
	for _, ch := range p.Changes {
		if ch.Action != contract.ActionNone {
			b.WriteString("  " + string(ch.Action) + " " + ch.Target + "\n")
		}
	}
	for _, text := range p.CannotUndo {
		b.WriteString("About the undo: " + text + "\n")
	}
	switch {
	case len(p.BlockedBy) > 0:
		word := "Blocked: "
		if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped {
			word = "Not on this machine: " // nobody has to do anything
		}
		for _, text := range p.BlockedBy {
			b.WriteString(word + text + "\n")
		}
	case !changesSomething(p):
		b.WriteString("Nothing to change.\n")
	case !saved:
		b.WriteString("The plan was not saved. To save it and get the approval value, run: " + rootCommand(p.Unit, verb) + "\n")
	default:
		phrase := engine.ApprovalPhrase(p.Digest)
		doc.Saved, doc.PlanDigest, doc.ApprovalPhrase = true, p.Digest, phrase
		doc.ApplyCommand = rootCommand(p.Unit, verb, approveArgs(phrase)...)
		b.WriteString("The plan is saved. Approval value: " + phrase + "\nTo do it, run: " + doc.ApplyCommand + "\n")
	}
	return &RootReport{Document: doc, Text: b.String()}
}

func orEmpty[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func doneReport(id contract.UnitID, op engine.Operation) *RootReport {
	text := id.String() + " is applied and checked.\nTo undo it, start with the preview: " + rootCommand(id, contract.VerbRevert)
	if op == engine.OpRevert {
		text = id.String() + " is undone."
	}
	return &RootReport{
		Document: rootDoneDocument{SchemaVersion: rootReportSchemaVersion, Unit: id, Operation: op, Done: true},
		Text:     text,
	}
}

// waitingDocument is a change that waits for a person.
type waitingDocument struct {
	SchemaVersion int              `json:"schema_version"`
	Unit          contract.UnitID  `json:"unit"`
	Operation     engine.Operation `json:"operation"`
	Done          bool             `json:"done"`
	Run           contract.RunID   `json:"run"`
	Ways          []guard.Way      `json:"confirm_over"`
	SecondsLeft   int              `json:"seconds_left"`
	Command       string           `json:"confirm_command"`
	Code          string           `json:"code"`
	// WaitsForCheck names the check that follows after a person confirmed the change.
	WaitsForCheck string `json:"waits_for_check,omitempty"`
}

// disarmCommand is what a person types to confirm a change.
func disarmCommand(run contract.RunID) string {
	command := "sudo " + stagedExecutable + " " + contract.VerbDisarm.String()
	if run != "" {
		command += " --" + flagRun + " " + string(run)
	}
	return command
}

// waitingReport tells the person how to keep a change that can shut them out. It
// ends with exit 3, because the change is not finished without them.
func waitingReport(id contract.UnitID, op engine.Operation, w guard.Waiting) *RootReport {
	what := " is applied"
	if op == engine.OpRevert {
		what = " is undone"
	}
	names := make([]string, len(w.Ways))
	for i, way := range w.Ways {
		names[i] = wayName(way)
	}
	command := disarmCommand(w.Run)
	return &RootReport{
		Document: waitingDocument{
			SchemaVersion: rootReportSchemaVersion, Unit: id, Operation: op, Run: w.Run, Ways: w.Ways,
			SecondsLeft: int(w.Left.Seconds()), Command: command, Code: w.Code,
		},
		Text: id.String() + what + " and waits for you. You have " + w.Left.Round(time.Second).String() + ".\n" +
			"  1. Keep this connection open.\n" +
			"  2. Open a new connection over " + strings.Join(names, " or ") + ".\n" +
			"  3. In the new connection, run: " + command + "\n" +
			"  4. Type this code there: " + w.Code + "\n" +
			"If you cannot get in or do not confirm in time, everything goes back by itself.",
		Err: NewError(ClassPersonMustAct, errResultReported),
	}
}

// checkWithJournal checks the part and compares its files with the journal. fresh says that
// there is no journal yet.
func (p RootPart) checkWithJournal(eng *engine.Engine, u engine.RootUnit, fresh bool) func(context.Context) (contract.Result, error) {
	return func(ctx context.Context) (contract.Result, error) {
		res, err := p.Verify(ctx, u)
		if err != nil {
			return res, NewError(ClassFailed, err)
		}
		journal := contract.CheckResult{Name: "journal", OK: true, Detail: "ok"}
		if fresh {
			journal.Detail = "there is none yet"
		} else if err := eng.VerifyLiveJournaledFiles(u.ID()); err != nil {
			journal.OK, journal.Detail = false, err.Error()
			res.Outcome = contract.OutcomeFailed
		}
		res.Checks = append(slices.Clone(res.Checks), journal)
		return res, nil
	}
}

// verify is the verify command of the part.
func (r RootParts) verify(ctx context.Context, part RootPart, u engine.RootUnit) (*RootReport, error) {
	eng, fresh, err := r.openToRead(ctx, u)
	if err != nil {
		return nil, err
	}
	if eng == nil && !fresh {
		return nil, NewError(ClassPersonMustAct, fmt.Errorf(
			"this check needs an administrator. Run: %s", rootCommand(u.ID(), contract.VerbVerify)))
	}
	check := part.checkWithJournal(eng, u, fresh)
	waits, err := staleWaitOf(eng, u.ID())
	if err != nil {
		return nil, err
	}
	var res checkedPart
	if _, marked := waits.own(); marked {
		res, err = r.checkAgain(ctx, part, u, waits, check)
	} else {
		res.Result, err = check(ctx)
	}
	if err != nil {
		return nil, err
	}
	doc := rootVerifyDocument{SchemaVersion: rootReportSchemaVersion, Unit: u.ID(), Outcome: res.Outcome, Checks: res.Checks}
	report := &RootReport{}
	switch {
	case doc.Outcome == contract.OutcomeFailed:
		report.Err = NewError(ClassFailed, errResultReported)
	case res.left != "":
		doc.Outcome = contract.OutcomeStale
		report.Err = NewError(ClassPersonMustAct, errResultReported)
	}
	var b strings.Builder
	b.WriteString(u.ID().String() + " " + doc.Outcome.String() + "\n")
	for _, check := range doc.Checks {
		label := statusLabelPass
		if !check.OK {
			label = statusLabelFail
		}
		b.WriteString("  " + label + " " + string(check.Name) + ": " + check.Detail + "\n")
	}
	report.Document, report.Text = doc, b.String()
	return report, nil
}

func (r RootParts) status(ctx context.Context, part RootPart, u engine.RootUnit) (*RootReport, error) {
	st, line, err := part.Status(ctx, u)
	if err != nil {
		return nil, keepClass(err)
	}
	waits, err := r.StaleWait(ctx, u.ID())
	if err != nil && len(st.Drift) == 0 { // otherwise the answer names what is wrong already
		return nil, err
	}
	report := &RootReport{Document: unitStatusDocument{
		SchemaVersion: rootReportSchemaVersion, Unit: u.ID(), Applied: st.Applied, Drift: orEmpty(st.Drift), WaitsForCheck: waits,
	}}
	if waits != "" {
		line += "\n" + waits
		report.Err = NewError(ClassPersonMustAct, errResultReported)
	}
	var b strings.Builder
	b.WriteString(line + "\n")
	for _, drift := range st.Drift {
		b.WriteString("  DRIFT " + drift + "\n")
	}
	if len(st.Drift) > 0 {
		report.Err = NewError(ClassDrift, errResultReported)
	}
	report.Text = b.String()
	return report, nil
}
