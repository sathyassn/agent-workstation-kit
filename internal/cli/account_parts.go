package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Rules that a refusal of an account part names.
const (
	rulePartAccount = "part-runs-as-its-account"
	rulePartBlocked = "part-plan-is-blocked"
)

// accountPart is a part of one account with the same six commands as every
// other part: plan, apply, verify, revert, status and explain. Each part has its
// own journal. Its revert is the undo of that journal. It brings back exactly
// what was there before the first apply. In a file that a person edited since, it
// takes only the block of the part out. If it can do neither, it changes nothing.
//
// A part in accountParts is also known to resume and to revert --to.
type accountPart struct {
	id contract.UnitID
	// open returns the part for the account with this home folder.
	open func(opts Options, home string) (contract.Unit, error)
	// options takes the values of the part from the file of --config, for plan,
	// apply and verify. A part without it refuses --config.
	options func(c planner.Config) (map[contract.ConfigKey]string, error)
	// chosen are options that the command itself names, such as `wskit mcp add`.
	chosen map[contract.ConfigKey]string
	// notes returns lines for a person about a plan that u made. Without it they
	// come from the unit, when that is a notedUnit.
	notes func(u contract.Unit, p contract.Plan) []string
	// wholeFiles are the files, below the home folder, that belong to the part as
	// a whole. It never replaces one that a person wrote. In every other file it
	// changes only its own lines. A journalUnit looks for such files itself.
	wholeFiles []string
	// blocks returns the blocks that the part keeps in files of a person, by file
	// name. An undo takes an unchanged block out of a file that a person edited.
	blocks func() (map[string]contract.ManagedBlock, error)
	// provider returns the provider of what the part changes besides files. u is
	// the unit of an apply, and nil for an undo, which needs only the journal. A
	// part without it changes only files.
	provider func(u contract.Unit) contract.StateProvider
	// stays names what an undo does not take back.
	stays []string
	// undoNotes returns lines for the preview of the undo, for the account with
	// this home folder, such as the programs that stay on the machine. The preview
	// stops at an error, because a person would otherwise approve the undo without
	// them. A part without it adds no line.
	undoNotes func(home string) ([]string, error)
	explain   contract.Explain
}

// journalUnit is a unit whose files hold values that a person chose. The files
// alone do not show who wrote them, so the unit needs the journal: it stops before
// something that the journal does not know, and checks against the last apply.
type journalUnit interface {
	contract.Unit
	// SetLast gives the last apply in the journal, or nil when there is none, and
	// the files that an undo left because somebody had changed them.
	SetLast(last *contract.Receipt, left []string)
	// VerifyLast is Verify, and it compares with the last apply too.
	VerifyLast(ctx context.Context, p contract.Plan) (contract.Result, error)
}

// accountParts are the parts that the commands in this file serve.
func accountParts() []accountPart {
	return append([]accountPart{shellPart(), gitIdentityPart(), runtimesPart(), workspacePart()}, connectedAccountParts()...)
}

// providers is provider in the form that a journal takes.
func (part accountPart) providers(u contract.Unit) map[contract.StateProviderName]contract.StateProvider {
	if part.provider == nil {
		return nil
	}
	p := part.provider(u)
	return map[contract.StateProviderName]contract.StateProvider{p.Name(): p}
}

func findAccountPart(id contract.UnitID) (accountPart, bool) {
	for _, part := range accountParts() {
		if part.id == id {
			return part, true
		}
	}
	return accountPart{}, false
}

// undoPreviewWire is the preview of an undo or a put-back, with the lines of
// undoNotes.
type undoPreviewWire struct {
	engine.RecoveryPlan
	Notes []string `json:"notes,omitempty"`
}

// undoPreview adds the lines of undoNotes to the preview of an undo. Every command
// that shows such a preview uses it.
func undoPreview(opts Options, p engine.RecoveryPlan) (undoPreviewWire, error) {
	wire := undoPreviewWire{RecoveryPlan: p}
	part, ok := findAccountPart(p.Unit)
	if ok && opts.changePart != nil {
		part = opts.changePart(part)
	}
	if !ok || part.undoNotes == nil || p.Action != engine.RecoveryUndo {
		return wire, nil
	}
	home, err := filepath.EvalSymlinks(resolveAccountHome(opts))
	if err == nil {
		wire.Notes, err = part.undoNotes(home)
	}
	if err != nil {
		return wire, fmt.Errorf("the preview of the undo of %s stopped, and nothing was changed: %w", part.id, err)
	}
	return wire, nil
}

// revertCommand is the undo of the part, as messages show it.
func (part accountPart) revertCommand() string {
	return "`" + programName + " " + part.id.String() + " " + contract.VerbRevert.String() + "`"
}

func wireAccountPart(unitCmd *cobra.Command, opts Options, f *sharedFlags, part accountPart) {
	run := map[contract.Verb]func(*cobra.Command, partRun) error{
		contract.VerbPlan:   runPartPlan,
		contract.VerbApply:  runPartApply,
		contract.VerbVerify: runPartVerify,
		contract.VerbRevert: runPartRevert,
		contract.VerbStatus: runPartStatus,
	}
	for _, v := range unitVerbs() {
		cmd := &cobra.Command{Use: v.String(), Short: fmt.Sprintf("%s the %s unit", v, part.id), Args: cobra.NoArgs}
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			if f.apply && v != contract.VerbApply && v != contract.VerbRevert {
				return NewRefusal(ruleReadOnlyVerb, fmt.Errorf("%s does not accept --%s", v, flagApply))
			}
			if v == contract.VerbExplain {
				return runPartExplain(cmd, f, part)
			}
			r, err := newPartRun(opts, f, part, v)
			if err != nil {
				return err
			}
			return run[v](cmd, r)
		})
		// The approval of a root step must never reach an account part.
		selection := func() RootSelection {
			return RootSelection{Units: []contract.UnitID{part.id}, Config: f.config, ApprovePlan: f.approvePlan}
		}
		switch v {
		case contract.VerbApply:
			wireRootApply(cmd, opts, f, selection)
		case contract.VerbRevert:
			wireRootRevert(cmd, opts, f, selection)
		}
		unitCmd.AddCommand(cmd)
	}
}

// partRun is one command of one part in the account that runs it.
type partRun struct {
	part  accountPart
	opts  Options
	flags *sharedFlags
	home  string
	unit  contract.Unit
	// values are the options from the file of --config.
	values map[contract.ConfigKey]string
}

// newPartRun checks who runs the command, and reads the options. It takes the
// home folder only from HOME, never from the system, so a command without one
// cannot reach a home that nobody named.
func newPartRun(opts Options, f *sharedFlags, part accountPart, verb contract.Verb) (partRun, error) {
	r := partRun{part: part, opts: opts, flags: f}
	if opts.effectiveUID() == 0 {
		return r, NewRefusal(rulePartAccount, fmt.Errorf("%s changes the files of one account. Run it as that account, not as root", part.id))
	}
	if f.config != "" {
		if part.options == nil {
			return r, NewError(ClassUsage, fmt.Errorf("%w: %s takes no options from --%s in this version", ErrUsage, part.id, flagConfig))
		}
		if verb != contract.VerbPlan && verb != contract.VerbApply && verb != contract.VerbVerify {
			return r, NewError(ClassUsage, fmt.Errorf("%w: %s %s takes no options from --%s", ErrUsage, part.id, verb, flagConfig))
		}
		c, err := readPlanningConfig(f.config)
		if err != nil {
			return r, err
		}
		if r.values, err = part.options(c); err != nil {
			return r, NewError(ClassUsage, err)
		}
	}
	if len(part.chosen) > 0 {
		values := maps.Clone(part.chosen)
		maps.Copy(values, r.values)
		r.values = values
	}
	home := opts.Getenv(homeEnv)
	if !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return r, NewRefusal(rulePartAccount, fmt.Errorf("%s needs %s with the home folder of the account", part.id, homeEnv))
	}
	var err error
	if r.home, err = filepath.EvalSymlinks(home); err != nil {
		return r, NewRefusal(rulePartAccount, fmt.Errorf("find the home folder of the account: %w", err))
	}
	if r.unit, err = part.open(opts, r.home); err != nil {
		return r, fmt.Errorf("prepare %s: %w", part.id, err)
	}
	if u, ok := r.unit.(journalUnit); ok && verb != contract.VerbRevert { // an undo reads the journal itself
		last, left, err := r.lastApply()
		if err != nil {
			return r, err
		}
		u.SetLast(last, left)
	}
	return r, nil
}

// lastApply reads the last apply from the journal of the part. It is nil when the
// journal knows of none. left are the files that an undo left, because somebody
// had changed them after the kit wrote them.
func (r partRun) lastApply() (last *contract.Receipt, left []string, err error) {
	journals, err := recoverySelection{opts: r.opts, flags: r.flags, part: r.part.id}.journals()
	if err != nil || len(journals) == 0 {
		return nil, nil, err
	}
	last, left, err = engine.LastApplied(journals[0].dir, r.part.id)
	return last, left, inJournal(journals[0], err)
}

// inputs are what every part reads for its plan. An option that --config does
// not name has its default.
func (r partRun) inputs() contract.Inputs {
	return contract.Inputs{Platform: contract.PlatformFacts{OS: partOS()}, Config: r.values}
}

// partOS is the name that the parts use for this system.
func partOS() string {
	if runtime.GOOS == platform.Darwin {
		return osMacOS
	}
	return runtime.GOOS
}

func (r partRun) plan(cmd *cobra.Command) (contract.Plan, error) {
	p, err := r.unit.Plan(cmd.Context(), r.inputs())
	if err != nil {
		return p, fmt.Errorf("plan %s: %w", r.part.id, err)
	}
	return p, nil
}

// complete adds to a plan what the part itself does not know: a file or a block of
// a person that is in the way, and what an undo does not take back. class is the
// class of a refusal of this plan. A preview also names what the engine would refuse.
func (r partRun) complete(cmd *cobra.Command, p contract.Plan) (_ contract.Plan, class Class, err error) {
	class = ClassRefused
	p.CannotUndo = append(append([]string{}, p.CannotUndo...), r.part.stays...)
	_, _, stateDir, err := resolveAgentPlacementStatePaths(r.opts, r.home)
	if err != nil {
		return p, class, err
	}
	if reason := unsafeFolders(partJournalDir(stateDir, r.part.id)); reason != "" {
		p.BlockedBy = append(append([]string{}, p.BlockedBy...), reason)
	}
	foreign, class, err := r.foreign(cmd, p)
	if err != nil {
		return p, class, err
	}
	if reason := r.noServiceManager(cmd.Context(), p); reason != "" {
		p.BlockedBy = append(append([]string{}, p.BlockedBy...), reason)
	}
	if len(foreign) > 0 {
		p.BlockedBy = slices.Concat([]string{}, p.BlockedBy, foreign)
	}
	if !r.flags.apply && len(p.BlockedBy) == 0 { // an apply lets the engine look, under its lock
		reason, err := r.changedSince(cmd.Context())
		if err != nil {
			return p, class, err
		}
		if reason != "" {
			p.BlockedBy = []string{reason}
		}
	}
	return p, class, nil
}

// foreign returns the reasons why p would replace something that is not from the
// kit: a whole file, or a block with its marks. class is the class of the refusal.
func (r partRun) foreign(cmd *cobra.Command, p contract.Plan) (reasons []string, class Class, err error) {
	class = ClassRefused
	replaced := slices.DeleteFunc(slices.Clone(p.Changes), func(ch contract.Change) bool { return ch.Action != contract.ActionReplace })
	if len(replaced) == 0 {
		return nil, class, nil
	}
	last, left, err := r.lastApply()
	if err != nil {
		return nil, class, err
	}
	// unknown are for files that the last apply did not write, known for those that it
	// wrote, and stayed for those that an undo left.
	var unknown, known, stayed []string
	for _, ch := range replaced {
		wrote := wroteLast(last, ch.Target)
		wasLeft := !wrote && slices.Contains(left, ch.Target)
		reason := ""
		switch {
		case !r.wholeFile(ch.Target):
			if reason, err = r.part.otherBlock(ch.Target, wasLeft); err != nil {
				return nil, class, err
			}
		case wasLeft:
			reason = "an earlier undo left " + ch.Target + ", because it was changed after wskit wrote it. So wskit does not replace it. Move it away, keep what you need from it, and start again"
		default:
			reason = ch.Target + " exists and wskit did not write it, so wskit does not replace it. Move it away first, and keep what you need from it"
		}
		switch {
		case reason == "":
		case wasLeft:
			stayed = append(stayed, reason)
		case wrote:
			known = append(known, reason)
		default:
			unknown = append(unknown, reason)
		}
	}
	if len(unknown)+len(known)+len(stayed) == 0 {
		return nil, class, nil
	}
	undo, err := r.undoState(cmd)
	if err != nil {
		return nil, class, err
	}
	if undo == partUndoNothing {
		return slices.Concat(unknown, known, stayed), class, nil
	}
	// The kit wrote the files of known, and the engine looks for edits in them. What
	// the last apply did not write, nobody else looks at, so its reason stays.
	if len(unknown) > 0 {
		reason, err := r.changedSince(cmd.Context())
		if err != nil {
			return nil, class, err
		}
		if reason != "" { // the engine refuses too, and its way comes first
			unknown, class = []string{reason}, ClassDrift
		}
	}
	if len(stayed) > 0 {
		class = ClassDrift
	}
	return slices.Concat(unknown, stayed), class, nil
}

// wroteLast says whether the last apply in the journal left a file at path.
func wroteLast(last *contract.Receipt, path string) bool {
	return last != nil && slices.ContainsFunc(last.Changes, func(ch contract.AppliedChange) bool { return ch.Target == path && ch.After != "" })
}

func (r partRun) write(cmd *cobra.Command, v any, text string) error {
	if err := configRenderer(cmd, r.flags.json).WriteResult(v, strings.TrimSuffix(text, "\n")); err != nil {
		return fmt.Errorf("write the result of %s %s: %w", r.part.id, cmd.Name(), err)
	}
	return nil
}

// notedUnit is a unit that has lines for a person about a plan it made. A part
// with a file of its own, an ownfile.Unit, is one.
type notedUnit interface {
	Notes(ctx context.Context, p contract.Plan) ([]string, error)
}

// notesOf are the lines for a person about the plan. While something stands in
// the way they would speak of a change that does not come.
func (r partRun) notesOf(ctx context.Context, p contract.Plan) ([]string, error) {
	if r.part.notes != nil {
		return r.part.notes(r.unit, p), nil
	}
	u, ok := r.unit.(notedUnit)
	if !ok || len(p.BlockedBy) > 0 {
		return nil, nil
	}
	notes, err := u.Notes(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("preview %s: %w", r.part.id, err)
	}
	return notes, nil
}

// describe is the preview: what changes, what stands in the way, and what a
// person should know about it.
func (r partRun) describe(ctx context.Context, p contract.Plan) (string, error) {
	notes, err := r.notesOf(ctx, p)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("Unit " + r.part.id.String() + "\nChanges:\n" + formatPlanChanges(p.Changes))
	for _, reason := range p.BlockedBy {
		b.WriteString("  blocked: " + reason + "\n")
	}
	for _, note := range notes {
		b.WriteString(note + "\n")
	}
	for _, what := range p.CannotUndo {
		b.WriteString("An undo does not take back: " + what + "\n")
	}
	return b.String(), nil
}

func (r partRun) wholeFile(target string) bool {
	for _, name := range r.part.wholeFiles {
		if target == filepath.Join(r.home, name) {
			return true
		}
	}
	return false
}

func runPartPlan(cmd *cobra.Command, r partRun) error {
	return r.preview(cmd, "")
}

// preview shows the plan. notice says how to go on.
func (r partRun) preview(cmd *cobra.Command, notice string) error {
	p, err := r.plan(cmd)
	if err != nil {
		return err
	}
	if p, _, err = r.complete(cmd, p); err != nil {
		return err
	}
	text, err := r.describe(cmd.Context(), p)
	if err != nil {
		return err
	}
	return r.write(cmd, unitPlanWire{SchemaVersion: unitSchemaVersion, Plan: p}, text+notice)
}

func runPartApply(cmd *cobra.Command, r partRun) error {
	if !r.flags.apply {
		return r.preview(cmd, apPreviewNotice)
	}
	p, err := r.plan(cmd)
	if err == nil {
		err = r.blocked(cmd, p)
	}
	if err != nil {
		return interruptedFirst(cmd.Context(), r.opts, r.part.id, err)
	}
	_, hostLock, stateDir, err := ensureAgentPlacementStatePaths(r.opts, r.home)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	j := recoveryJournal{
		unit: r.part.id, dir: partJournalDir(stateDir, r.part.id), hostLock: hostLock, stateDir: stateDir,
		providers: r.part.providers(r.unit),
	}
	if s := r.opts.stopping; s != nil {
		j.underLock = s.change
	}
	eng, err := newUserEngine(ctx, r.opts, j)
	if err != nil {
		return err
	}
	if p, err = eng.Plan(ctx, r.unit, r.inputs()); err != nil {
		return r.applyError(j, err)
	}
	// Again for this plan: a file can have appeared since the first look.
	if err := r.blocked(cmd, p); err != nil {
		return err
	}
	if err := eng.RecordAccountBaseline(ctx, r.unit); err != nil {
		return r.applyError(j, err)
	}
	if err := eng.Apply(ctx, r.unit, p); err != nil {
		return r.applyError(j, err)
	}
	p.CannotUndo = append(append([]string{}, p.CannotUndo...), r.part.stays...)
	wire := unitApplyWire{SchemaVersion: unitSchemaVersion, Unit: r.part.id, Applied: true, Outcome: contract.OutcomeVerified, Plan: p}
	text := "Applied " + r.part.id.String() + " and checked it.\n" + formatPlanChanges(p.Changes)
	if u, ok := r.unit.(steppedUnit); ok {
		for _, step := range u.NextSteps(p) {
			text += "Next, for a person: " + step + "\n"
		}
	}
	return r.write(cmd, wire, text+"To take it back: "+r.part.revertCommand()+"\n")
}

// steppedUnit is a unit after whose apply a person has something to do, such as a
// sign-in.
type steppedUnit interface {
	NextSteps(p contract.Plan) []string
}

// blocked refuses a plan that something stands in the way of. No file of the
// account is changed yet.
func (r partRun) blocked(cmd *cobra.Command, p contract.Plan) error {
	p, class, err := r.complete(cmd, p)
	if err != nil {
		return err
	}
	if len(p.BlockedBy) == 0 {
		return nil
	}
	err = fmt.Errorf("%s was not applied, and wskit changed nothing: %s", r.part.id, strings.Join(p.BlockedBy, "; "))
	if class == ClassRefused {
		return NewRefusal(rulePartBlocked, err)
	}
	return NewError(class, err)
}

// applyError says what a person can do. The choices that the engine names for a
// changed file are not offered by any command yet.
func (r partRun) applyError(j recoveryJournal, err error) error {
	var drift *engine.DriftError
	if errors.As(err, &drift) {
		return NewError(ClassDrift, fmt.Errorf("%s was not applied, and wskit changed nothing, because %s", r.part.id, r.driftReason(drift.Details)))
	}
	return inJournal(j, err)
}

func runPartVerify(cmd *cobra.Command, r partRun) error {
	p, err := r.plan(cmd)
	if err != nil {
		return err
	}
	wire := unitVerifyWire{SchemaVersion: unitSchemaVersion}
	verify := r.unit.Verify
	if u, ok := r.unit.(journalUnit); ok {
		verify = u.VerifyLast
		last, _, err := r.lastApply()
		if err != nil {
			return err
		}
		if last != nil {
			wire.LastRun = last.RunID
		}
	}
	res, err := verify(cmd.Context(), p)
	if err != nil {
		return fmt.Errorf("verify %s: %w", r.part.id, err)
	}
	text := "Unit " + r.part.id.String() + ": " + string(res.Outcome) + "\n"
	for _, ch := range res.Checks {
		label := statusLabelPass
		if !ch.OK {
			label = statusLabelFail
		}
		text += "  " + label + " " + string(ch.Name) + ": " + ch.Detail + "\n"
	}
	wire.Result = res
	if err := r.write(cmd, wire, text); err != nil {
		return err
	}
	if res.Outcome != contract.OutcomeVerified {
		return NewError(ClassFailed, errResultReported)
	}
	return nil
}

func runPartRevert(cmd *cobra.Command, r partRun) error {
	return runRecovery(cmd, recoverySelection{opts: r.opts, flags: r.flags, part: r.part.id}, partUndoCommand(r.part.id))
}

// partUndo says whether the changes of a part can be undone now.
type partUndo int

const (
	partUndoNothing partUndo = iota // no change is recorded
	partUndoReady                   // everything is as the kit left it
	partUndoHeld                    // something changed since
)

// status returns the state of the part, and what a person should know although
// nothing is wrong.
func (r partRun) status(ctx context.Context) (st contract.Status, notes []string, err error) {
	u, ok := r.unit.(journalUnit)
	if !ok {
		if st, err = r.unit.Status(ctx); err != nil {
			return st, nil, fmt.Errorf("status of %s: %w", r.part.id, err)
		}
		return st, nil, nil
	}
	p, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		return st, nil, fmt.Errorf("status of %s: %w", r.part.id, err)
	}
	res, err := u.VerifyLast(ctx, p)
	if err != nil {
		return st, nil, fmt.Errorf("status of %s: %w", r.part.id, err)
	}
	st = contract.Status{Unit: r.part.id, Applied: res.Outcome == contract.OutcomeVerified}
	for _, c := range res.Checks {
		switch {
		case !c.OK:
			st.Drift = append(st.Drift, c.Detail)
		case c.Detail != detailNothingToSay:
			notes = append(notes, c.Detail)
		}
	}
	return st, notes, nil
}

// detailNothingToSay is the detail of a check that found nothing to mention.
const detailNothingToSay = "ok"

func runPartStatus(cmd *cobra.Command, r partRun) error {
	undo, err := r.undoState(cmd)
	if err != nil {
		return err
	}
	st, notes, err := r.status(cmd.Context())
	if err != nil {
		return err
	}
	if st.Drift == nil || undo == partUndoNothing {
		st.Drift = []string{} // nothing differs from what the kit left when it left nothing
	}
	text := "Unit " + r.part.id.String() + ": "
	if st.Applied {
		text += "in place\n"
	} else {
		text += "not in place\n"
	}
	for _, d := range st.Drift {
		text += "  differs: " + d + "\n"
	}
	for _, note := range notes {
		text += "  note: " + note + "\n"
	}
	switch undo {
	case partUndoReady:
		text += "  undo: " + r.part.revertCommand() + " can take the changes back\n"
	case partUndoHeld:
		text += "  undo: not possible now, because a file changed since. " + r.part.revertCommand() + " names it\n"
	default:
		text += "  undo: wskit has no changes recorded here\n"
	}
	copies, err := r.keptCopies()
	if err != nil {
		return err
	}
	for _, c := range copies {
		text += "  kept: " + c.Note() + "\n"
	}
	return r.write(cmd, unitStatusWire{SchemaVersion: unitSchemaVersion, Status: st, KeptCopies: copies}, text)
}

// keptCopies lists what commands of the part left in files and is not there any
// more. It only reads.
func (r partRun) keptCopies() ([]engine.KeptCopy, error) {
	sel := recoverySelection{opts: r.opts, flags: r.flags, part: r.part.id}
	journals, err := sel.journals()
	if err != nil || len(journals) == 0 {
		return nil, err
	}
	copies, err := engine.KeptCopies(journals[0].dir)
	return copies, inJournal(journals[0], err)
}

// undoState asks the journal of the part, and only reads it.
func (r partRun) undoState(cmd *cobra.Command) (partUndo, error) {
	sel := recoverySelection{opts: r.opts, flags: r.flags, part: r.part.id}
	journals, err := sel.journals()
	if err != nil || len(journals) == 0 {
		return partUndoNothing, err
	}
	inspector, err := sel.inspector()
	if err != nil {
		return partUndoNothing, err
	}
	j := journals[0]
	plan, err := sel.preview(cmd.Context(), j, undoCommand, inspector)
	var changed *engine.ChangedError
	switch {
	case errors.As(err, &changed):
		return partUndoHeld, nil
	case err != nil:
		return partUndoNothing, inJournal(j, err)
	case plan.Action == engine.RecoveryNothing:
		return partUndoNothing, nil
	}
	return partUndoReady, nil
}

func runPartExplain(cmd *cobra.Command, f *sharedFlags, part accountPart) error {
	e := part.explain
	e.SchemaVersion, e.Subject, e.Risk = unitSchemaVersion, part.id.String(), string(contract.RiskLow)
	e.Undo = part.revertCommand() + " shows what goes back, and with --" + flagApply + " and --" + flagApprovePlan +
		" it brings back exactly what was there before the first apply. "
	if part.blocks == nil {
		e.Undo += "If a file changed since, it changes nothing and names the file."
	} else {
		e.Undo += "If you changed the file around the block of the kit since, it takes only the block out. If the block itself or another file changed, it changes nothing and names it."
	}
	text := fmt.Sprintf("%s\nWhat: %s\nWhy: %s\nUndo: %s\nBy hand: %s", e.Subject, e.What, e.Why, e.Undo, e.ManualEquivalent)
	if err := configRenderer(cmd, f.json).WriteResult(e, text); err != nil {
		return fmt.Errorf("write the explanation of %s: %w", part.id, err)
	}
	return nil
}
