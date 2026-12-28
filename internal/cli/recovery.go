package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runawaywatch"
)

// PutBackOffered switches the put-back after a crash. With false, resume says
// that it is not available, exits with status 2 and changes nothing. It then
// names the saved copies of the interrupted run and the steps to go on by hand.
// The help and the tests follow this value. After a change, run go generate for
// this package, and change the changelog, the runbook and the other documents
// that name the limit.
const PutBackOffered = false

// Rules a recovery refusal names.
const (
	ruleJournalFolder = "journal-folder"
	ruleTwoJournals   = "one-journal-at-a-time"
	ruleUndoneByPart  = "part-undoes-itself"
)

// recoveryRules is the part of the help that resume and revert share.
const recoveryRules = "Without --apply it only shows what would happen. --apply also needs --approve-plan with the value that the preview shows, " +
	"so it does what you read and nothing else. Close programs that write these files first: " +
	"a file they save in the moment between the last comparison and its replacement can be lost.\n\n"

// notAvailable answers a request that this version knows and does not offer.
func notAvailable(cmd *cobra.Command, what, instead string) error {
	name := strings.TrimSpace(cmd.CommandPath() + " " + what)
	return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s is %w. %s", name, ErrNotAvailable, instead)}
}

// withoutPutBack answers resume while the put-back is switched off. It changes
// nothing. When a run was interrupted, it says what is not as before the run,
// where the saved copies are, and how a person goes on.
func withoutPutBack(cmd *cobra.Command, sel recoverySelection) error {
	journals, err := sel.journals()
	if err != nil {
		return err
	}
	inspector, err := sel.inspector()
	if err != nil {
		return err
	}
	text := "It does not put files back after an interrupted run, and nothing was changed."
	interrupted := false
	for _, j := range journals {
		run, found, err := engine.ReadInterruptedRun(cmd.Context(), j.dir, j.access(inspector))
		if err != nil {
			return inJournal(j, err)
		}
		if found {
			interrupted = true
			text += "\n" + formatInterruptedRun(run, j.stateDir)
		}
	}
	if !interrupted {
		text += " No run of this account is interrupted."
	}
	return notAvailable(cmd, "", text)
}

func formatInterruptedRun(run engine.InterruptedRun, stateDir string) string {
	var b strings.Builder
	closeRun := fmt.Sprintf("in %s, change the status from %q to %q", run.Record, run.Status, engine.StatusIdle)
	name := fmt.Sprintf("Run %s of %s", run.RunID, run.Unit)
	if run.Finished {
		b.WriteString(name + " had finished its work, so nothing has to go back. To go on, " + closeRun + ".")
		return b.String()
	}
	b.WriteString(name + " was interrupted. Its saved copies are in " + run.Backups + ".\n")
	steps := []string{"Copy the folder " + stateDir + " to a safe place. A later run of wskit deletes the saved copies."}
	if len(run.Targets) == 0 {
		b.WriteString("Everything is as it was before the run.\n")
	} else {
		b.WriteString("These are not as they were before the run. The kit or somebody else changed them:\n")
		hasCmd := slices.ContainsFunc(run.Targets, func(t engine.RecoveryTarget) bool { return t.Command != "" })
		hasHand := slices.ContainsFunc(run.Targets, func(t engine.RecoveryTarget) bool { return t.ByHand != "" || t.Command == "" })
		do, check := "run its command.", ""
		switch {
		case hasCmd && hasHand:
			do = "run its command or make its change."
			check = "Run `" + programName + " " + putBackCommand.args + "` again. What is as before is not in the list any more. Repeat step 2 for the rest."
		case hasHand:
			do = "make its change."
			check = "Run `" + programName + " " + putBackCommand.args + "` again. What is as before is not in the list any more. Repeat step 2 for the rest."
		}
		steps = append(steps, "Look at each one. Keep what you still need from it in another place, and then "+do)
		if check != "" {
			steps = append(steps, check)
		}
	}
	for _, t := range run.Targets {
		b.WriteString("  " + t.Target + ": " + t.Reason + t.WayBack() + "\n" + keptLine(t))
	}
	steps = append(steps, "Then "+closeRun+".", "Start the interrupted command again.")
	b.WriteString("To go on:")
	for i, step := range steps {
		b.WriteString("\n  " + strconv.Itoa(i+1) + ". " + step)
	}
	return b.String()
}

// userEngineParts are the host-bound parts of a user engine.
type userEngineParts struct {
	inspector   engine.ProcessInspector
	containment engine.Containment
	// provider changes a provider in a test, for example to cut a run between two
	// writes. Nil leaves it as it is.
	provider func(contract.StateProvider) contract.StateProvider
}

// newUserEngine opens the user-scope engine on one journal. Every command
// that changes something under the user's account opens it here.
func newUserEngine(ctx context.Context, opts Options, j recoveryJournal) (*engine.Engine, error) {
	if err := refuseOverInterrupted(ctx, opts, j, false); err != nil {
		return nil, err
	}
	if err := refuseLooseFolders(j); err != nil {
		return nil, err
	}
	parts := opts.userEngine
	if parts == nil {
		cont, err := userContainment(j.stateDir)
		if err != nil {
			return nil, err
		}
		inspector, err := userProcessInspector()
		if err != nil {
			return nil, err
		}
		parts = &userEngineParts{inspector: inspector, containment: cont}
	}
	providers := j.providers
	if parts.provider != nil {
		providers = maps.Clone(providers)
		for name, p := range providers {
			providers[name] = parts.provider(p)
		}
	}
	public := ""
	if engine.RequiresRootBaseline(j.unit, contract.ScopeUser) {
		public = opts.PublicDir
	}
	var sink contract.Sink
	if j.unit == contract.UnitRuntimes {
		sink = applyNotes{opts.Stderr}
	}
	eng, err := engine.New(engine.Options{
		Sink:       sink,
		JournalDir: j.dir, PublicExportDir: public,
		HostLock:    j.hostLock,
		UnderLock:   func(ctx context.Context) error { return checkUnderLock(ctx, opts, j) },
		LockHeld:    func() { noteOtherCommand(opts, j.unit) },
		Applied:     j.applied,
		Scope:       contract.ScopeUser,
		Containment: parts.containment,
		Inspector:   parts.inspector,
		Providers:   providers,
		Blocks:      j.blocks,
		Answer:      j.answer(),
	})
	if err != nil {
		return nil, fmt.Errorf("open user engine: %w", err)
	}
	return eng, nil
}

func checkUnderLock(ctx context.Context, opts Options, j recoveryJournal) error {
	if err := refuseOverInterrupted(ctx, opts, j, true); err != nil || j.underLock == nil {
		return err
	}
	return j.underLock(ctx)
}

// applyNotes shows what a part says to the person while it works.
type applyNotes struct{ w io.Writer }

// Deliver implements contract.Sink.
func (n applyNotes) Deliver(ev contract.Event) {
	if n.w != nil && ev.Kind == contract.EventWarning && ev.Step == contract.StepApply {
		_, _ = io.WriteString(n.w, ev.Text+"\n")
	}
}

// noteOtherCommand says on standard error why this command waits, and what follows if
// it then stops because its plan no longer fits.
func noteOtherCommand(opts Options, unit contract.UnitID) {
	if opts.Stderr != nil {
		_, _ = io.WriteString(opts.Stderr, "Another "+programName+" command is changing this account now. "+unit.String()+" waits for it. If "+
			unit.String()+" then stops because a file changed, run it again.\n")
	}
}

// otherRunOpenError marks the refusal of refuseOverInterrupted for a run of another part
// that is open, as distinct from a journal of another part that cannot be read. Its
// text is that of the error it holds.
type otherRunOpenError struct{ err error }

func (e otherRunOpenError) Error() string { return e.err.Error() }
func (e otherRunOpenError) Unwrap() error { return e.err }

// isOpenRun reports whether err is the refusal for an open run of another part.
func isOpenRun(err error) bool {
	var open otherRunOpenError
	return errors.As(err, &open)
}

// refuseOverInterrupted refuses a change while a run of another part of the
// account is cut off. The saved copies of that run are from before it. Putting
// them back by hand would take out what this command writes into a file that
// both parts change. A part that shares no file is left out on both sides.
//
// A run that is still at work holds the lock of the account, so this command
// waits for it. That run can be cut off meanwhile, so the engine asks again once
// it has the lock. locked says so: then a run that is still open has ended
// without closing.
func refuseOverInterrupted(ctx context.Context, opts Options, j recoveryJournal, locked bool) error {
	if j.sharesNoFile() {
		return nil
	}
	sel := recoverySelection{opts: opts}
	others, err := sel.others(j)
	if err != nil {
		return err
	}
	inspector, err := sel.inspector()
	if err != nil {
		return err
	}
	for _, other := range others {
		if !j.canShareWith(other) {
			continue
		}
		run, found, err := engine.ReadInterruptedRun(ctx, other.dir, other.access(inspector))
		switch {
		case !locked && errors.Is(err, engine.ErrActiveExecutor):
			continue
		case err != nil:
			return inJournal(other, fmt.Errorf("%s was not changed, because another part of the account needs attention first: %w", j.unit, err))
		case found && !run.Finished:
			return NewError(ClassRecovery, otherRunOpenError{fmt.Errorf("%s was not changed, because run %s of %s was interrupted and both can write the same files. "+
				"Run `%s %s` first: it names the saved copies and the steps to go on by hand", j.unit, run.RunID, run.Unit, programName, putBackCommand.args)})
		}
	}
	return nil
}

// interruptedFirst returns the error for a change of unit that could not be
// planned because of err. What stands in the way can be a file that the
// interrupted run or a person left, such as a link. Then the interrupted run is
// the answer, because no change can start before it is settled.
func interruptedFirst(ctx context.Context, opts Options, unit contract.UnitID, err error) error {
	sel := recoverySelection{opts: opts, part: unit}
	journals, journalErr := sel.journals()
	inspector, inspectorErr := sel.inspector()
	if journalErr != nil || inspectorErr != nil {
		return err
	}
	for _, j := range journals {
		run, found, readErr := engine.ReadInterruptedRun(ctx, j.dir, j.access(inspector))
		if readErr == nil && found {
			return inJournal(j, fmt.Errorf("%w: run %s is %s", engine.ErrRecoveryPending, run.RunID, run.Status))
		}
		if errors.Is(readErr, engine.ErrEmptinessUnknown) { // a tool that the run started still works
			return inJournal(j, readErr)
		}
	}
	return err
}

// refuseInterrupted refuses a change in j while a run of the same part is cut
// off. The engine refuses it too, but only once there is something to change.
func refuseInterrupted(ctx context.Context, opts Options, j recoveryJournal) error {
	if err := checkJournalFolder(j.dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return NewRefusal(ruleJournalFolder, fmt.Errorf("journal %s: %w", j.dir, err))
	}
	inspector, err := recoverySelection{opts: opts}.inspector()
	if err != nil {
		return err
	}
	run, found, err := engine.ReadInterruptedRun(ctx, j.dir, j.access(inspector))
	switch {
	case errors.Is(err, engine.ErrActiveExecutor):
		return nil // the engine waits for it
	case err != nil:
		return inJournal(j, err)
	case found:
		return inJournal(j, fmt.Errorf("%w: run %s of %s was interrupted, and nothing was changed now", engine.ErrRecoveryPending, run.RunID, run.Unit))
	}
	return nil
}

// partChangeError explains an error of the engine for a part with commands of
// its own. Every other error stays as it is.
func partChangeError(j recoveryJournal, err error) error {
	var drift *engine.DriftError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &drift):
		return NewError(ClassDrift, fmt.Errorf("%s was not changed, because somebody edited what an earlier apply wrote: %s. "+
			"Keep what you need from it, move it away and run the command again", j.unit, strings.Join(drift.Details, "; ")))
	case engine.ExitCode(err) == contract.ExitRecoveryBlocks:
		return inJournal(j, err)
	}
	return err
}

// recoveryJournal is the journal of one part of this account.
type recoveryJournal struct {
	unit                    contract.UnitID
	dir, hostLock, stateDir string
	providers               map[contract.StateProviderName]contract.StateProvider
	// blocks are the blocks that the part keeps in files of a person, by file
	// name. An undo can take them out of a file that changed since.
	blocks map[string]contract.ManagedBlock
	// underLock and applied are for one command: see engine.Options.
	underLock func(context.Context) error
	applied   func(contract.RunID)
}

func (j recoveryJournal) settings() bool { return j.unit == contract.UnitAgentSettings }

// sharesNoFile reports whether no other part writes the files of j.
func (j recoveryJournal) sharesNoFile() bool {
	return j.unit == contract.UnitRunawayWatch || j.unit == contract.UnitOrca
}

// canShareWith reports whether j and other can write the same files. Only mcp writes into
// the settings files of agent-settings.
func (j recoveryJournal) canShareWith(other recoveryJournal) bool {
	switch {
	case j.sharesNoFile() || other.sharesNoFile():
		return false
	case j.settings():
		return other.unit == contract.UnitMCP
	case other.settings():
		return j.unit == contract.UnitMCP
	}
	return true
}

// undoneByPart is the command that undoes j when the journal alone cannot. The
// journal of Orca holds its files and not the app.
func (j recoveryJournal) undoneByPart() string {
	if j.unit != contract.UnitOrca {
		return ""
	}
	return programName + " " + j.unit.String() + " " + contract.VerbRevert.String()
}

func (j recoveryJournal) access(inspector engine.ProcessInspector) engine.JournalAccess {
	return engine.JournalAccess{Inspector: inspector, Providers: j.providers, Blocks: j.blocks, Answer: j.answer()}
}

// answer is the file with the answer to who uses the login. The settings of the
// agent programs follow it.
func (j recoveryJournal) answer() *engine.AnswerFile {
	if !j.settings() {
		return nil
	}
	return &engine.AnswerFile{
		Name: loginFileName, Against: agentsettings.StandsAgainst, Needed: agentsettings.NeedsAnswer,
		HeldReason: agentsettings.HeldReason, HeldAnswerReason: agentsettings.HeldAnswerReason,
		Settle: "To settle it, run " + settleCommand() + ".",
		SettleFor: func(savedAnswer []byte) string {
			if l, err := agentsettings.ReadLoginFile(savedAnswer); err == nil {
				return "To return to the saved answer, run " + settleCommandFor(l) + "."
			}
			return "To settle it, run " + settleCommand() + "."
		},
	}
}

// exact is j for an undo that returns whole files only.
func (j recoveryJournal) exact() recoveryJournal {
	j.blocks = nil
	return j
}

// accountJournals lists the journals of an account, one for each part. A part
// that is not in this list cannot be undone. placement is the folder of
// agent-placement; the others are folders in the state folder.
func accountJournals(placement, hostLock, stateDir string) []recoveryJournal {
	found := []recoveryJournal{{unit: contract.UnitAgentPlacement, dir: placement, hostLock: hostLock, stateDir: stateDir}}
	units := []contract.UnitID{contract.UnitAgentSettings}
	for _, part := range accountParts() {
		units = append(units, part.id)
	}
	units = append(units, contract.UnitRunawayWatch, contract.UnitOrca)
	for _, unit := range units {
		found = append(found, recoveryJournal{unit: unit, dir: partJournalDir(stateDir, unit), hostLock: hostLock, stateDir: stateDir})
	}
	return found
}

// partJournalDir is the journal folder of a part other than agent-placement.
func partJournalDir(stateDir string, unit contract.UnitID) string {
	return filepath.Join(stateDir, journalDirName, unit.String())
}

// unitOfJournal names the part that a journal folder belongs to.
func unitOfJournal(dir string) contract.UnitID {
	for _, j := range accountJournals("", "", "") {
		if j.unit != contract.UnitAgentPlacement && filepath.Base(dir) == j.unit.String() {
			return j.unit
		}
	}
	return contract.UnitAgentPlacement
}

// recoverySelection is what resume and revert --to have in common.
type recoverySelection struct {
	opts    Options
	flags   *sharedFlags
	journal string
	// part limits the command to one part of the account.
	part contract.UnitID
}

// recoveryCommand is one of the two commands.
type recoveryCommand struct {
	args    string // the command without --journal
	nothing string // what to say when there is nothing to do
	preview func(ctx context.Context, dir string, a engine.JournalAccess) (engine.RecoveryPlan, error)
	apply   func(e *engine.Engine, ctx context.Context, approve string) (engine.RecoveryResult, error)
}

var (
	putBackCommand = recoveryCommand{
		args: "resume --restore-only", nothing: "Nothing to put back: no run was interrupted.\n",
		preview: engine.PreviewPutBack, apply: (*engine.Engine).PutBack,
	}
	undoCommand = recoveryCommand{
		args: "revert --to baseline", nothing: "Nothing to undo: wskit has no changes recorded for this account.\n",
		preview: engine.PreviewUndo, apply: (*engine.Engine).Undo,
	}
)

// partUndoCommand is undoCommand for one part.
func partUndoCommand(unit contract.UnitID) recoveryCommand {
	c := undoCommand
	c.args = unit.String() + " " + contract.VerbRevert.String()
	c.nothing = "Nothing to undo: wskit has no changes of " + unit.String() + " recorded for this account.\n"
	return c
}

// journalPlan is what a command can do in one journal.
type journalPlan struct {
	journal recoveryJournal
	plan    engine.RecoveryPlan
}

// changes reports whether the plan returns all of target to what it was.
func (p journalPlan) changes(target string) bool {
	return slices.ContainsFunc(p.plan.Targets, func(t engine.RecoveryTarget) bool {
		return t.Target == target && (t.Effect == engine.EffectRestore || t.Effect == engine.EffectRemove)
	})
}

// heldJournal is a journal whose targets are not as its part left them.
type heldJournal struct {
	journal recoveryJournal
	changed *engine.ChangedError
}

// waits reports whether an undo in ready explains every difference: another
// part wrote into the same file later. That undo has to come first.
func (h heldJournal) waits(ready []journalPlan) bool {
	return !slices.ContainsFunc(h.changed.Targets, func(t engine.RecoveryTarget) bool {
		return !slices.ContainsFunc(ready, func(p journalPlan) bool { return p.changes(t.Target) })
	})
}

// preview is what c can do in j. If a file changed since, it tries to take only
// the block of the part out, but not while another part can still return the
// same file exactly: that part wrote later and has to go first. Its undo would
// not work any more once the block is gone.
func (s recoverySelection) preview(ctx context.Context, j recoveryJournal, c recoveryCommand, inspector engine.ProcessInspector) (engine.RecoveryPlan, error) {
	plan, err := c.preview(ctx, j.dir, j.exact().access(inspector))
	var changed *engine.ChangedError
	if len(j.blocks) == 0 || !errors.As(err, &changed) {
		return plan, err
	}
	others, otherErr := s.others(j)
	if otherErr != nil {
		return plan, otherErr
	}
	for _, other := range others {
		p, otherErr := c.preview(ctx, other.dir, other.exact().access(inspector))
		if otherErr == nil && slices.ContainsFunc(changed.Targets, func(t engine.RecoveryTarget) bool { return journalPlan{plan: p}.changes(t.Target) }) {
			return plan, err
		}
	}
	return c.preview(ctx, j.dir, j.access(inspector))
}

// explainHeld says why nothing can be undone in h. When another part wrote into
// the same file, the shown command would take its lines out too, so the text
// says so and names the way that keeps them. free are the commands for the parts
// that nothing holds back.
func (s recoverySelection) explainHeld(ctx context.Context, h heldJournal, c recoveryCommand, inspector engine.ProcessInspector, free []string) error {
	refuse := func(note string) error { return inJournal(h.journal, fmt.Errorf("%w%s", h.changed, note)) }
	others, err := s.others(h.journal)
	if err != nil {
		return refuse("")
	}
	var later, shared []string
	for _, other := range others {
		p, err := c.preview(ctx, other.dir, other.exact().access(inspector))
		var changed *engine.ChangedError
		in := func(t engine.RecoveryTarget) bool { return journalPlan{plan: p}.changes(t.Target) }
		if errors.As(err, &changed) {
			in = func(t engine.RecoveryTarget) bool {
				return slices.ContainsFunc(changed.Targets, func(o engine.RecoveryTarget) bool { return o.Target == t.Target })
			}
		}
		if !slices.ContainsFunc(h.changed.Targets, in) {
			continue
		}
		if changed == nil {
			later = append(later, "`"+programName+" "+undoCommand.args+" "+journalArgs(other.dir)+"`")
		} else {
			shared = append(shared, other.unit.String())
		}
	}
	if len(later) > 0 {
		return refuse("\nDo not use a command above: another part of wskit wrote into the same file later, and the command would take that out too. " +
			"Undo that part first with " + strings.Join(later, ", then ") + ". Then start again")
	}
	note := ""
	if len(shared) > 0 {
		note = "\n" + strings.Join(shared, " and ") + " changed a file above too. The command for it can take that out as well"
	}
	if way := takeOutByHand(h); way != "" {
		note += "\nTo keep everything else in the file, " + way
	}
	if len(free) > 0 {
		note += "\nNothing holds the other parts back. For them run " + strings.Join(free, ", then ")
	}
	return refuse(note)
}

// takeOutByHand says how a person takes only the lines of a part out of a file
// that somebody else changed too.
func takeOutByHand(h heldJournal) string {
	unit := h.journal.unit
	if unit == contract.UnitAgentPlacement {
		return "use `" + programName + " " + unit.String() + " " + contract.VerbRevert.String() + "`: it takes only its own lines out"
	}
	for _, t := range h.changed.Targets {
		if b, ok := h.journal.blocks[filepath.Base(t.Target)]; ok && t.BlockChanged {
			return "delete the block of the kit, from `" + b.Begin + "` to `" + b.End + "`, in " + t.Target + " yourself. Then `" +
				programName + " " + unit.String() + " " + contract.VerbRevert.String() + "` undoes the rest and leaves the file as it is"
		}
	}
	return ""
}

// previews looks at every journal. stuck says for each journal that c cannot
// handle why not. Such a journal does not stop the others.
func (s recoverySelection) previews(ctx context.Context, journals []recoveryJournal, c recoveryCommand, inspector engine.ProcessInspector) (ready []journalPlan, held []heldJournal, stuck error) {
	for _, j := range journals {
		p, err := s.preview(ctx, j, c, inspector)
		var changed *engine.ChangedError
		switch {
		case errors.As(err, &changed):
			held = append(held, heldJournal{journal: j, changed: changed})
		case err != nil:
			stuck = errors.Join(stuck, inJournal(j, err))
		case p.Action != engine.RecoveryNothing:
			ready = append(ready, journalPlan{journal: j, plan: p})
		}
	}
	return ready, held, stuck
}

// runRecovery looks at every journal of the account, and changes at most one:
// with two, one could succeed and the other fail. A journal that it cannot
// handle is named, and the command then ends with that error after the change.
func runRecovery(cmd *cobra.Command, sel recoverySelection, c recoveryCommand) error {
	ctx, f := cmd.Context(), sel.flags
	journals, err := sel.journals()
	if err != nil {
		return err
	}
	inspector, err := sel.inspector()
	if err != nil {
		return err
	}
	ready, held, stuck := sel.previews(ctx, journals, c, inspector)
	if stuck != nil && (ctx.Err() != nil || len(ready)+len(held) == 0) {
		return stuck
	}
	// In this order, because an undo in ready makes way for a held one.
	var busy []string
	undo := c.args == undoCommand.args
	name := func(j recoveryJournal) {
		command := programName + " " + c.args + " " + journalArgs(j.dir)
		if own := j.undoneByPart(); undo && own != "" {
			command = own
		}
		busy = append(busy, "`"+command+"`")
	}
	for _, r := range ready {
		name(r.journal)
	}
	for _, h := range held {
		if !h.waits(ready) {
			return errors.Join(sel.explainHeld(ctx, h, c, inspector, busy[:len(ready)]), stuck)
		}
		name(h.journal)
	}
	out := configRenderer(cmd, f.json)
	write := func(v any, text string) error {
		if err := out.WriteResult(v, text); err != nil {
			return fmt.Errorf("write the result of %s: %w", cmd.Name(), err)
		}
		return nil
	}
	switch {
	case len(busy) == 0:
		if sel.journal == "" {
			if sysHome, herr := systemAccountHome(sel.opts); herr == nil {
				if envHome, legacy := legacyHomeJournals(sel.opts, sysHome, sel.part); len(legacy) > 0 {
					return NewRefusal(ruleJournalFolder, fmt.Errorf("no changes are recorded under %s; an older journal under HOME (%s) lies at %s: this version does not undo it; the version that wrote it can", sysHome, envHome, strings.Join(legacy, ", ")))
				}
			}
		}
		return write(engine.RecoveryResult{Action: engine.RecoveryNothing, Targets: []engine.RecoveryTarget{}}, c.nothing)
	case len(busy) > 1:
		order := ""
		if len(held) > 0 {
			order = ". Keep this order: two parts wrote into the same file, and the later one has to go first"
		}
		return errors.Join(NewRefusal(ruleTwoJournals, fmt.Errorf("%d journals have work; run them one after the other: %s%s", len(busy), strings.Join(busy, ", then "), order)), stuck)
	}
	journal, plan := ready[0].journal, ready[0].plan
	if own := journal.undoneByPart(); undo && own != "" {
		return errors.Join(NewRefusal(ruleUndoneByPart, fmt.Errorf("nothing was undone. The journal does not hold the app that %s installed. "+
			"Use `%s` instead: it takes back the files and the app", journal.unit, own)), stuck)
	}
	again := programName + " " + c.args
	if sel.journal != "" {
		again += " " + journalArgs(journal.dir)
	}
	again += " --" + flagApply + " --" + flagApprovePlan + " " + engine.ApprovalPhrase(plan.Digest)
	folders := madeFolders(ctx, journal, c, inspector)
	if !f.apply {
		if stuck != nil {
			cmd.PrintErrln("Not part of this preview, because the command cannot handle it: " + stuck.Error())
		}
		wire, err := undoPreview(sel.opts, plan)
		if err != nil {
			return err
		}
		notes := ""
		for _, note := range wire.Notes {
			notes += note + "\n"
		}
		sayFolders(cmd, folders)
		warnLooseFolders(cmd, journal.dir)
		return write(wire, formatRecoveryPlan(plan)+notes+"Nothing was changed yet. To do this, run:\n  "+again+"\n")
	}
	if f.approvePlan == "" {
		return approvalMissing()
	}
	eng, err := newUserEngine(ctx, sel.opts, journal)
	if err != nil {
		return err
	}
	res, err := c.apply(eng, ctx, f.approvePlan)
	if len(res.Targets) > 0 || err == nil {
		if werr := write(res, formatRecoveryResult(res)); werr != nil {
			return errors.Join(inJournal(journal, err), werr)
		}
	}
	if err == nil {
		removeMadeFolders(cmd, folders)
	}
	if err = inJournal(journal, err); stuck == nil {
		return err
	}
	return errors.Join(err, fmt.Errorf("this part is still as it was, because the command cannot handle it: %w", stuck))
}

// approvalMissing answers --apply without the value of the preview.
func approvalMissing() error {
	return NewError(ClassPersonMustAct, fmt.Errorf("--%s needs --%s, so nothing was changed. Read the preview first (the command without --%s); it shows the value", flagApply, flagApprovePlan, flagApply))
}

func (s recoverySelection) inspector() (engine.ProcessInspector, error) {
	if s.opts.userEngine != nil {
		return s.opts.userEngine.inspector, nil
	}
	return userProcessInspector()
}

// others returns the existing journals of the other parts of j's account.
func (s recoverySelection) others(j recoveryJournal) ([]recoveryJournal, error) {
	all := accountJournals(filepath.Join(j.stateDir, journalDirName), j.hostLock, j.stateDir)
	return s.existing(slices.DeleteFunc(all, func(o recoveryJournal) bool { return o.unit == j.unit }))
}

// journals returns the existing journals to look at: the one --journal names,
// or every journal this version keeps for the account or for the chosen part.
func (s recoverySelection) journals() ([]recoveryJournal, error) {
	var found []recoveryJournal
	if s.journal != "" {
		dir, err := filepath.Abs(s.journal)
		if err != nil {
			return nil, fmt.Errorf("resolve journal path: %w", err)
		}
		// Only links above the journal are followed, such as /tmp on macOS.
		parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
		if err == nil {
			dir = filepath.Join(parent, filepath.Base(dir))
			_, err = os.Lstat(dir)
		}
		if err != nil {
			return nil, NewRefusal(ruleJournalFolder, fmt.Errorf("--%s %s: %w", flagJournal, dir, err))
		}
		state, unit := filepath.Dir(dir), unitOfJournal(dir)
		if unit != contract.UnitAgentPlacement && filepath.Base(state) == journalDirName {
			state = filepath.Dir(state)
		}
		found = append(found, recoveryJournal{unit: unit, dir: dir, hostLock: filepath.Join(state, hostLockFileName), stateDir: state})
	} else {
		home, err := systemAccountHome(s.opts)
		if err != nil {
			return nil, err
		}
		dir, lock, state, err := resolveAgentPlacementStatePaths(s.opts, home)
		if err != nil {
			return nil, err
		}
		found = accountJournals(dir, lock, state)
	}
	if s.part != "" {
		found = slices.DeleteFunc(found, func(j recoveryJournal) bool { return j.unit != s.part })
	}
	return s.existing(found)
}

// existing leaves out the journals that are not there, refuses an unsafe one,
// and adds what an undo needs for settings and for blocks.
func (s recoverySelection) existing(found []recoveryJournal) ([]recoveryJournal, error) {
	out := found[:0]
	for _, j := range found {
		if err := checkJournalFolder(j.dir); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			if reason := unsafeFolders(j.dir); reason != "" {
				return nil, NewRefusal(ruleJournalFolder, fmt.Errorf("journal %s: %s", j.dir, reason))
			}
			return nil, NewRefusal(ruleJournalFolder, fmt.Errorf("journal %s: %w", j.dir, err))
		}
		if j.settings() {
			_, prov, _, _, err := buildAgentSettingsUnit(s.opts)
			if err != nil {
				return nil, err
			}
			j.providers = map[contract.StateProviderName]contract.StateProvider{contract.ProviderGSettings: prov}
		}
		if j.unit == contract.UnitRunawayWatch {
			prov, err := runawaywatch.NewProvider(runawayWatchOptions(s.opts))
			if err != nil {
				return nil, runawayWatchError(err)
			}
			j.providers = map[contract.StateProviderName]contract.StateProvider{contract.ProviderLaunchd: prov}
		}
		if part, ok := findAccountPart(j.unit); ok {
			j.providers = part.providers(nil)
			if part.blocks != nil {
				var err error
				if j.blocks, err = part.blocks(); err != nil {
					return nil, fmt.Errorf("prepare the undo of %s: %w", j.unit, err)
				}
			}
		}
		out = append(out, j)
	}
	return out, nil
}

// checkJournalFolder refuses a journal another account owns or can change:
// its contents decide which files this command writes.
func checkJournalFolder(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("inspect journal: %w", err)
	}
	if !info.IsDir() {
		return errors.New("is not a folder")
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("resolve journal: %w", err)
	}
	if err := platform.CheckPrivateDir(resolved); err != nil {
		return fmt.Errorf("must be a private folder of this account: %w", err)
	}
	return nil
}

func journalArgs(dir string) string { return "--" + flagJournal + " '" + dir + "'" }

// inJournal names the journal in an error and says what a person can do.
func inJournal(j recoveryJournal, err error) error {
	if err == nil {
		return nil
	}
	_, exactOnly := findAccountPart(j.unit)
	next := ""
	switch {
	case errors.Is(err, engine.ErrRecordUnusable):
		next = fmt.Sprintf(".\nThe journal still blocks new changes. To go on without it, move the folder %s away. "+
			"wskit then no longer knows the originals that it saved there", j.dir)
	case errors.Is(err, engine.ErrSettingsUnknown):
		next = ". The changelog of 1.0.0-alpha.1 says how to set them back by hand"
	case errors.Is(err, engine.ErrJournalWrite), errors.Is(err, engine.ErrRestoreFailed):
		next = ".\nRepair the cause, such as a full disk, and start again with the preview"
	case errors.Is(err, engine.ErrUndoNotAvailable) && exactOnly:
		next = ". The saved copies are in the folder backups of this journal"
	case errors.Is(err, engine.ErrUndoNotAvailable):
		next = fmt.Sprintf(". Use `%s %s %s` instead", programName, j.unit, contract.VerbRevert)
	case errors.Is(err, engine.ErrRecoveryPending) && !PutBackOffered:
		next = fmt.Sprintf(". Run `%s %s`: it names the saved copies and the steps to go on by hand", programName, putBackCommand.args)
	case errors.Is(err, engine.ErrRecoveryPending):
		next = fmt.Sprintf(". Run `%s %s` first", programName, putBackCommand.args)
	case errors.Is(err, engine.ErrEmptinessUnknown):
		next = fmt.Sprintf(". Wait until it has ended. Then run `%s %s`", programName, putBackCommand.args)
	case errors.Is(err, engine.ErrApprovalChanged):
		next = ". Read the new preview: run the command without --" + flagApply
	}
	return engineCLIError(fmt.Errorf("journal %s of %s: %w%s", j.dir, j.unit, err, next))
}

// reasonAsBefore is why a target needs no change, unless the plan says more.
const reasonAsBefore = "already as before"

// keptLine is a line of its own below a target, or empty.
func keptLine(t engine.RecoveryTarget) string {
	note := t.KeptNote()
	if note == "" {
		return ""
	}
	return "            " + note + "\n"
}

func formatRecoveryPlan(p engine.RecoveryPlan) string {
	run := fmt.Sprintf("%s of %s", p.RunID, p.Unit)
	var title string
	switch {
	case p.Action == engine.RecoveryClose:
		title = "Run " + run + " had finished. Only its journal is closed; no file changes."
	case p.Action == engine.RecoveryUndo:
		title = "Undo all changes of " + string(p.Unit) + ", back to the baseline:"
	case len(p.Targets) == 0:
		title = "Run " + run + " was interrupted before it changed anything. It is closed; no file changes."
	case p.Op == engine.OpRevert:
		title = "The interrupted undo " + run + " is put back. You can then undo again:"
	default:
		title = "The interrupted run " + run + " is put back:"
	}
	var b strings.Builder
	b.WriteString(title + "\nJournal: " + p.Journal + "\n")
	for _, t := range p.Targets {
		switch t.Effect {
		case engine.EffectRestore:
			b.WriteString("  put back  " + t.Target + "\n" + keptLine(t))
		case engine.EffectRemove:
			b.WriteString("  remove    " + t.Target + " (" + cmp.Or(t.Reason, "it did not exist before") + ")\n" + keptLine(t))
		case engine.EffectTakeOut:
			b.WriteString("  take out  " + t.Target + " (" + t.Reason + ")\n")
		case engine.EffectLeave:
			b.WriteString("  leave     " + t.Target + " (" + t.Reason + ")" + t.WayBack() + "\n")
		default:
			b.WriteString("  no change " + t.Target + " (" + cmp.Or(t.Reason, reasonAsBefore) + ")\n")
		}
	}
	if len(p.Targets) > 0 {
		b.WriteString("Close programs that write these files first: a file they save at the moment it is replaced can be lost.\n")
	}
	return b.String()
}

func formatRecoveryResult(r engine.RecoveryResult) string {
	title := fmt.Sprintf("Run %s of %s:", r.RunID, r.Unit)
	switch {
	case r.Action == engine.RecoveryClose:
		title = "Run " + string(r.RunID) + " had finished. Its journal is closed; no file was changed."
	case r.Action == engine.RecoveryPutBack && len(r.Targets) == 0:
		title = "Run " + string(r.RunID) + " is closed; it had not changed anything."
	}
	var b strings.Builder
	b.WriteString(title + "\n")
	for _, t := range r.Targets {
		switch t.Effect {
		case engine.EffectRestore:
			b.WriteString("  put back  " + t.Target + "\n" + keptLine(t))
		case engine.EffectRemove:
			b.WriteString("  removed   " + t.Target)
			if t.Reason != "" {
				b.WriteString(" (" + t.Reason + ")")
			}
			b.WriteString("\n" + keptLine(t))
		case engine.EffectTakeOut:
			b.WriteString("  taken out " + t.Target + " (" + t.Reason + ")\n")
		case engine.EffectLeave:
			b.WriteString("  left      " + t.Target + " (" + t.Reason + ")\n")
		case engine.EffectNotDone:
			b.WriteString("  not done  " + t.Target + "\n")
		default:
			b.WriteString("  no change " + t.Target + " (" + cmp.Or(t.Reason, reasonAsBefore) + ")\n")
		}
	}
	changedFile := func(t engine.RecoveryTarget) bool {
		changed := t.Effect == engine.EffectRestore || t.Effect == engine.EffectRemove || t.Effect == engine.EffectTakeOut
		return changed && filepath.IsAbs(t.Target)
	}
	if r.Backups != "" && slices.ContainsFunc(r.Targets, changedFile) {
		b.WriteString("What the changed files held before this undo is saved in " + r.Backups + "\n")
	}
	return b.String()
}

func (o Options) effectiveUID() int {
	if o.geteuid != nil {
		return o.geteuid()
	}
	return os.Geteuid()
}
