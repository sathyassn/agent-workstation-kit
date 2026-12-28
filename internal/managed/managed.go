// Package managed is the common half of every administrator part that consists of
// files and settings. The part says what it wants; this package makes the
// preview, the change, the checks, the preview of the undo and the undo from it.
//
// Before the first change it writes a record: how each file and setting was
// before the kit, what the kit set, and the options of the part. The first
// earlier state is never replaced, so an undo after several applies goes back to
// the state before the first one. A file that existed is also kept as a plain
// copy beside the record. The record can be read by administrators only, but it
// is not a place for secrets.
//
// It never replaces or removes something that somebody else wrote without saying
// so: such a file blocks the preview, or is kept as a copy that the preview
// names.
//
// Limit: it looks at a file or a setting directly before each write and stops when
// somebody changed it, and it looks at a setting again after the write, for up to
// five seconds, because some systems show a new value only a moment later. The
// systems offer no lock for the moment between the last look and the write. What
// somebody else writes in exactly that moment is overwritten, and nothing says so.
package managed

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Folders of the records of the administrator parts. The one for macOS is the
// canonical path, because /var is a link there.
const (
	linuxRecordDir  = "/var/lib/agent-workstation-kit/parts"
	darwinRecordDir = "/private/var/db/agent-workstation-kit/parts"
	recordName      = "record.json"
	copyPrefix      = "earlier-"
)

// Sentinel errors.
var (
	// ErrPlanChanged reports that the machine no longer fits the approved plan.
	ErrPlanChanged = errors.New("the machine changed since the preview")
	// ErrChangedByOthers reports something that an undo must not replace.
	ErrChangedByOthers = errors.New("somebody changed what the kit wrote, so nothing was changed")
	// ErrEditedMeanwhile reports something that a person changed before a run was
	// taken back. It stays as the person left it.
	ErrEditedMeanwhile = errors.New("somebody changed this after wskit began, so wskit leaves it alone")
	// ErrPersonFirst reports an undo that waits for something only a person does.
	ErrPersonFirst = errors.New("a person does this first")
	// ErrNothingToUndo reports a part that the kit has not applied.
	ErrNothingToUndo = errors.New("the kit has not applied this part here")
	// ErrRecord reports a record that cannot be used.
	ErrRecord = errors.New("the record of the earlier state is not valid")
	// ErrNeedsAdministrator reports a file that only an administrator reads.
	ErrNeedsAdministrator = errors.New("only an administrator can read this")
	// ErrCommand reports a check or a reload that failed.
	ErrCommand = errors.New("a command of the part failed")
	// ErrNotInPlace reports a change that a check does not find afterwards.
	ErrNotInPlace = errors.New("the change did not pass its check")
	// ErrPart reports a part that wants something it did not declare.
	ErrPart = errors.New("the part is not put together correctly")
)

// File is a file that the part wants. Set Data or Block.
type File struct {
	Path string
	Data []byte
	// Block puts only these lines into a file that others write too.
	Block *contract.ManagedBlock
	// Mode and Owner are those of a whole file. Zero is 0644 and the account that
	// runs the part, and for a Shared file that exists its own. A file with a Block
	// always keeps its own.
	Mode  fs.FileMode
	Owner *contract.Owner
	// Shared says that the system brings this file, so the part may replace it.
	// The file from before is kept as a copy, and the preview names the copy.
	// Without Shared, a file that the kit did not write blocks the preview. So does
	// a file that has the wanted content and other rights, and one with an access
	// list or attributes that a new file would lose.
	Shared bool
}

// Setting is a value that the part wants from a provider. An empty value and no
// value are two things. If the key can be without a value, before the kit or
// because of Unset, the provider is also a platform.Unsetter.
type Setting struct {
	Provider contract.StateProvider
	Key      contract.StateKey
	Value    string
	// Unset wants the key without a value. Value is then not used.
	Unset bool
	// Label says for a person what the setting is.
	Label string
}

func (s Setting) value() value {
	if s.Unset {
		return value{}
	}
	return value{set: true, text: s.Value}
}

// Work is something that is neither a file nor a setting, such as an
// installation. It runs after the files are written and before the settings. An
// undo does not take it back, and Stays says so to a person.
type Work struct {
	// Target names it in the preview, such as "apt:install openssh-server".
	Target string
	// Needed is false when it is done already. Commands are then not used.
	Needed bool
	// Commands run one after the other. The preview shows them, and the approval
	// is for exactly these: when Want returns others at the apply, nothing runs.
	// Use absolute paths. Dir is "/" when it is empty, and Timeout two minutes.
	Commands []contract.Command
	Stays    string
	// IfItFails says for a person what to do when a command fails. The error ends with
	// it. It can be empty.
	IfItFails string
}

// Want is everything that the part wants for some inputs.
type Want struct {
	// Skip is the reason why the part does nothing on this machine.
	Skip     string
	Files    []File
	Settings []Setting
	Work     []Work
	// Ways are the ways in that the change can block. With one of them, the apply
	// and the undo run only under the safety timer.
	Ways []guard.Way
	// UndoWays are the ways in over which a person confirms the undo, when they
	// are others than Ways. If the SSH server was off before the kit, the undo turns
	// it off again and nobody confirms over SSH. Empty is the same as Ways. They
	// depend on the state before the kit, so those of the first apply with ways
	// count, and an undo ignores later ones. An apply without Ways changes nothing
	// about that. They end when nothing of the earlier applies is left to undo.
	UndoWays []guard.Way
	// Blocked names what a person must settle first.
	Blocked []string
	// Notes are for a person who reads the preview. They belong to the approval: when
	// Want returns others at the apply, nothing runs. So leave out what changes by
	// itself, such as a time or a number of processes.
	Notes []string
}

// Options describe one part.
type Options struct {
	Unit contract.UnitID
	// DependsOn, Env and Irreversible are as in contract.Description.
	DependsOn    []contract.UnitID
	Env          []string
	Irreversible []string
	// Paths are all files that the part can want, with any options. Use the
	// canonical path: on macOS /private/etc, not /etc.
	Paths []string
	// Providers and Keys are all settings that the part can want.
	Providers []contract.StateProvider
	Keys      []contract.StateKey
	// OwnsKey accepts more keys than Keys, for keys that hold a name from the
	// options, such as the name of an account (platform.IsAccountKey). It can be
	// nil.
	OwnsKey func(contract.StateKey) bool
	// Want reads the machine and changes nothing.
	Want func(ctx context.Context, in contract.Inputs) (Want, error)
	// CheckFiles are commands that check the files and change nothing, such as
	// `/usr/sbin/sshd -t`. Reload are commands that make a running service read
	// them. Both run after an apply, after an undo and after a take-back, each time
	// when every file, piece of work and setting is in place, also when only a
	// setting changed. They must give the same result when they run twice. Use
	// absolute paths, and for a service that may be stopped a form such as
	// `systemctl try-reload-or-restart`.
	CheckFiles, Reload [][]string
	// Check looks at what files and settings do not show, such as whether a
	// service runs. It changes nothing.
	Check func(ctx context.Context) ([]contract.CheckResult, error)
	// BlockedFails is for a part that only looks at most of what it needs. Verify,
	// VerifyCurrent and Status then plan again with the options of the last apply, with the
	// same check as the preview, and fail with every reason that would stop the preview: those
	// of Want and those of the planner. So such a part is never shown as in place while its
	// preview would stop. False keeps the checks of the other parts as they are.
	BlockedFails bool
	// FileStays says in a whole sentence why the undo and the rollback of an interrupted apply
	// leave the file path of the part as it is, or "". Nil lets every file go back.
	FileStays func(ctx context.Context, path string) (string, error)
	// Guard is the safety timer. A part without Ways needs none.
	Guard guard.Guard
	// Dir is the folder of the record. Empty is the folder for administrators.
	Dir string
	// Host reads files and runs CheckFiles and Reload outside a transaction. The
	// zero value is the real machine.
	Host platform.HostReader
}

// Unit is the part. It implements contract.Unit and engine.RootRevertUnit. A
// preview and its approved run can be two processes.
type Unit struct {
	o     Options
	files *fileStore
	// filed is the store of files, and settings are those of o.Providers.
	filed    *store
	settings []*store

	mu     sync.Mutex
	inputs map[contract.PlanID]contract.Inputs
	// notes are the lines about each plan of this process, of an apply or an undo.
	notes map[contract.PlanID][]string
	// finished is the run whose undo is complete, as this process has seen itself.
	finished contract.RunID
	// left are the sentences about what the last undo of this process left as it is.
	left []string
}

var _ contract.Unit = (*Unit)(nil)

// New checks o.
func New(o Options) (*Unit, error) {
	if o.Dir == "" {
		o.Dir = filepath.Join(linuxRecordDir, o.Unit.String())
		if runtime.GOOS == platform.Darwin {
			o.Dir = filepath.Join(darwinRecordDir, o.Unit.String())
		}
	}
	bad := func(what string) error { return fmt.Errorf("%w: %s: %s", ErrPart, o.Unit, what) }
	switch {
	case !o.Unit.Valid():
		return nil, bad("it needs a unit")
	case o.Want == nil:
		return nil, bad("it needs Want")
	case (len(o.Keys) > 0 || o.OwnsKey != nil) && len(o.Providers) == 0:
		return nil, bad("it has settings and no provider")
	}
	for _, path := range append([]string{o.Dir}, o.Paths...) {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return nil, bad("path " + path + " is not absolute and clean")
		}
	}
	for _, argv := range slices.Concat(o.CheckFiles, o.Reload) {
		if len(argv) == 0 || !filepath.IsAbs(argv[0]) {
			return nil, bad("a command needs an absolute path")
		}
	}
	u := &Unit{o: o, inputs: map[contract.PlanID]contract.Inputs{}, notes: map[contract.PlanID][]string{}}
	paths := []string{u.RecordPath()}
	for _, path := range o.Paths {
		paths = append(paths, u.copyPath(path), path)
	}
	u.files = newFileStore(o.Host, paths)
	u.filed = newStore(u.files, func(key contract.StateKey) bool { return u.files.known(key) == nil })
	u.filed.fileStays = o.FileStays
	for _, p := range o.Providers {
		u.settings = append(u.settings, newStore(p, u.owns))
	}
	return u, nil
}

// ID returns the unit ID.
func (u *Unit) ID() contract.UnitID { return u.o.Unit }

// Providers are the providers that the engine must know. Each stands before one of
// Options.Providers and has its name.
func (u *Unit) Providers() []contract.StateProvider {
	out := []contract.StateProvider{u.filed}
	for _, s := range u.settings {
		out = append(out, s)
	}
	return out
}

// owns reports whether key is one that the part declared.
func (u *Unit) owns(key contract.StateKey) bool {
	return slices.Contains(u.o.Keys, key) || (u.o.OwnsKey != nil && u.o.OwnsKey(key))
}

// begin tells the providers what the run is about to write.
func (u *Unit) begin(steps []step) {
	for _, s := range append([]*store{u.filed}, u.settings...) {
		s.begin(steps)
	}
}

// RecordPath is where the record is.
func (u *Unit) RecordPath() string { return filepath.Join(u.o.Dir, recordName) }

// copyPath is where the file from before the kit is kept. A "%" in a name is
// written as %25 and a "/" as %2F, so no two files have the same copy.
func (u *Unit) copyPath(path string) string {
	name := strings.NewReplacer("%", "%25", "/", "%2F").Replace(strings.TrimPrefix(path, "/"))
	return filepath.Join(u.o.Dir, copyPrefix+name)
}

// Describe returns every path and key that the part may touch.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	keys := orEmpty(u.o.Keys)
	// The engine asks again after it has checked the plan. Then the names from the
	// options are known.
	for _, s := range u.settings {
		for _, key := range s.keys() {
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	for _, path := range u.files.paths {
		keys = append(keys, contract.StateKey(path))
	}
	return contract.Description{
		Unit: u.ID(), Scope: contract.ScopeRoot,
		DependsOn: orEmpty(u.o.DependsOn), Capabilities: []contract.Capability{},
		OwnedPaths: []string{}, OwnedStateKeys: keys,
		Irreversible: orEmpty(u.o.Irreversible), DeclaredEnv: orEmpty(u.o.Env),
	}, nil
}

func orEmpty[T any](items []T) []T { return append([]T{}, items...) }

// Plan returns the changes for in.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	p, err := u.prepare(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.inputs[p.plan.ID], u.notes[p.plan.ID] = in, p.notes
	return p.plan, nil
}

// PlanNotes returns the lines for a person about p, which this unit planned. They
// say what it found then. It does not look at the machine again, so the text is
// about exactly what the person approves.
func (u *Unit) PlanNotes(p contract.Plan) ([]string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	notes, ok := u.notes[p.ID]
	if !ok || p.Unit != u.ID() {
		return nil, fmt.Errorf("preview %s: %w: this process did not make the plan %s", u.ID(), ErrPlanChanged, p.ID)
	}
	return slices.Clone(notes), nil
}

// UndoPlanNotes is PlanNotes for an undo from PlanRevert.
func (u *Unit) UndoPlanNotes(p contract.Plan) ([]string, error) { return u.PlanNotes(p) }

// Notes returns lines for a person about a new plan for in. After Plan, use
// PlanNotes.
func (u *Unit) Notes(ctx context.Context, in contract.Inputs) ([]string, error) {
	p, err := u.prepare(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("preview %s: %w", u.ID(), err)
	}
	return p.notes, nil
}

// inputsOf returns what p was made from: the staged inputs of an approved plan,
// or the inputs of a plan of this process.
func (u *Unit) inputsOf(p contract.Plan) (contract.Inputs, error) {
	if p.Unit == u.ID() && p.StagedInputs != nil {
		return *p.StagedInputs, nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	in, ok := u.inputs[p.ID]
	if !ok || p.Unit != u.ID() {
		return contract.Inputs{}, fmt.Errorf("%w: plan %s has no inputs", ErrPlanChanged, p.ID)
	}
	return in, nil
}

// again makes the plan once more and compares it with the approved one.
func (u *Unit) again(ctx context.Context, p contract.Plan) (prepared, error) {
	in, err := u.inputsOf(p)
	if err != nil {
		return prepared{}, err
	}
	now, err := u.prepare(ctx, in)
	if err != nil {
		return prepared{}, err
	}
	if now.plan.ID != p.ID || !slices.Equal(now.plan.Changes, p.Changes) {
		return prepared{}, ErrPlanChanged
	}
	// Here, because the engine takes its first snapshot after this.
	u.begin(slices.Concat(u.steps(now)))
	return now, nil
}

// steps are all writes of an apply, in their order: the record and the files, the
// settings, and at the end what is no longer needed.
func (u *Unit) steps(p prepared) (files, settings, closing []step) {
	if p.raw.digest() != p.first.digest() {
		files = append(files, u.fileStep(fileStep{path: u.RecordPath(), now: p.raw, next: p.first}))
	}
	for _, s := range slices.Concat(p.copies, p.files) {
		files = append(files, u.fileStep(s))
	}
	for _, s := range p.settings {
		settings = append(settings, s.step)
	}
	for _, s := range p.dropped {
		closing = append(closing, u.fileStep(s))
	}
	if p.first.digest() != p.last.digest() {
		closing = append(closing, u.fileStep(fileStep{path: u.RecordPath(), now: p.first, next: p.last}))
	}
	return files, settings, closing
}

func (u *Unit) fileStep(s fileStep) step {
	return step{store: u.filed, key: contract.StateKey(s.path), from: s.now.value(), to: s.next.value()}
}

// CheckPreconditions compares the machine with the plan under the locks of the
// engine.
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if _, err := u.again(ctx, p); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	return nil
}

// Apply makes the changes of p.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	now, err := u.again(ctx, p)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if len(now.blocked) > 0 {
		return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrChangedByOthers, strings.Join(now.blocked, "; "))
	}
	if !now.changes() {
		return nil
	}
	if err := guard.Require(ctx, u.o.Guard, now.ways, tx); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := u.apply(ctx, tx, now); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	return nil
}

func (u *Unit) apply(ctx context.Context, tx contract.Tx, p prepared) error {
	files, settings, closing := u.steps(p)
	if err := writeAll(ctx, tx, files); err != nil {
		return err
	}
	// Before the settings, because a setting can turn on a service that the work
	// installs.
	for _, w := range p.work {
		if err := runAll(ctx, tx, w.commands()); err != nil {
			if w.IfItFails != "" {
				return fmt.Errorf("%s: %w. %s", w.Target, err, w.IfItFails)
			}
			return fmt.Errorf("%s: %w", w.Target, err)
		}
	}
	if err := writeAll(ctx, tx, settings); err != nil {
		return err
	}
	if len(p.files)+len(p.work)+len(p.settings) > 0 {
		if err := runAll(ctx, tx, asCommands(slices.Concat(u.o.CheckFiles, u.o.Reload))); err != nil {
			return err
		}
	}
	return writeAll(ctx, tx, closing)
}

func writeAll(ctx context.Context, tx contract.Tx, steps []step) error {
	for _, st := range steps {
		if err := st.write(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

// Ways are the ways in that an apply for in can block, together with those in the
// record. Without any, the shared path makes the change without the timer.
func (u *Unit) Ways(ctx context.Context, in contract.Inputs) ([]guard.Way, error) {
	p, err := u.prepare(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("ways of %s: %w", u.ID(), err)
	}
	return p.ways, nil
}

// UndoWays are the ways in over which a person confirms an undo.
func (u *Unit) UndoWays() ([]guard.Way, error) {
	rec, _, err := u.readRecord()
	if err != nil {
		return nil, fmt.Errorf("ways of %s: %w", u.ID(), err)
	}
	return rec.undoWays(), nil
}

// runAll runs commands inside the transaction.
func runAll(ctx context.Context, tx contract.Tx, commands []contract.Command) error {
	for _, c := range commands {
		line := strings.Join(c.Argv, " ")
		res, err := tx.Run(ctx, c)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrCommand, line, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("%w: %s ended with status %d", ErrCommand, line, res.ExitCode)
		}
	}
	return nil
}

func asCommands(argvs [][]string) []contract.Command {
	out := make([]contract.Command, 0, len(argvs))
	for _, argv := range argvs {
		out = append(out, contract.Command{Argv: argv, Dir: "/", Timeout: commandTimeout})
	}
	return out
}

// commands are the commands with every default filled in, as they run.
func (w Work) commands() []contract.Command {
	out := slices.Clone(w.Commands)
	for i := range out {
		if out[i].Dir == "" {
			out[i].Dir = "/"
		}
		if out[i].Timeout == 0 {
			out[i].Timeout = commandTimeout
		}
	}
	return out
}

// check refuses work that the preview could not show.
func (w Work) check() error {
	if w.Target == "" || (w.Needed && len(w.Commands) == 0) {
		return fmt.Errorf("%w: work needs a target and its commands: %q", ErrPart, w.Target)
	}
	for _, c := range w.Commands {
		if len(c.Argv) == 0 || !filepath.IsAbs(c.Argv[0]) {
			return fmt.Errorf("%w: a command of %s needs an absolute path", ErrPart, w.Target)
		}
	}
	return nil
}

// Settle checks the files and reloads the service, outside a transaction. The
// safety timer calls it after it has put the files back, and the engine after it
// has taken back a failed run. It can run again after it was cut off.
func (u *Unit) Settle(ctx context.Context) error {
	for _, argv := range u.settling() {
		res, err := u.o.Host.RunTool(ctx, argv...)
		if err != nil {
			return fmt.Errorf("settle %s: %w: %w", u.ID(), ErrCommand, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("settle %s: %w: %s ended with status %d: %s",
				u.ID(), ErrCommand, strings.Join(argv, " "), res.ExitCode, strings.TrimSpace(res.Stderr))
		}
	}
	return nil
}

// settling are the commands after files went back. A program that is not there
// reads no files, so its commands are left out: an undo must also work after
// somebody removed the program.
func (u *Unit) settling() [][]string {
	var out [][]string
	for _, argv := range slices.Concat(u.o.CheckFiles, u.o.Reload) {
		if _, err := os.Lstat(u.o.Host.Path(argv[0])); !errors.Is(err, fs.ErrNotExist) {
			out = append(out, argv)
		}
	}
	return out
}

// Verify checks that everything of p is in place.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped {
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeSkipped, Checks: []contract.CheckResult{}}, nil
	}
	in, err := u.inputsOf(p)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	now, err := u.prepare(ctx, in)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	checks := []contract.CheckResult{}
	for _, ch := range now.plan.Changes {
		ok := ch.Action == contract.ActionNone
		detail := "as wanted"
		if !ok {
			detail = "not as wanted"
		}
		checks = append(checks, contract.CheckResult{Name: contract.CheckName(ch.Target), OK: ok, Detail: detail})
	}
	res, err := u.result(ctx, checks, in)
	if err != nil {
		return res, err
	}
	// The run is taken back now, so the person must see here what was wrong.
	var wrong []string
	for _, c := range res.Checks {
		if !c.OK {
			wrong = append(wrong, string(c.Name)+": "+c.Detail)
		}
	}
	if len(wrong) > 0 {
		return res, fmt.Errorf("verify %s: %w: %s", u.ID(), ErrNotInPlace, strings.Join(wrong, "; "))
	}
	return res, nil
}

// VerifyCurrent checks without a plan whether what the kit wrote is still there.
func (u *Unit) VerifyCurrent(ctx context.Context) (contract.Result, error) {
	rec, raw, err := u.readRecord()
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !raw.exists {
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeFailed, Checks: []contract.CheckResult{
			{Name: "record", OK: false, Detail: ErrNothingToUndo.Error()},
		}}, nil
	}
	states, err := u.compare(ctx, rec)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	checks := make([]contract.CheckResult, 0, len(states))
	for _, s := range states {
		check := contract.CheckResult{Name: contract.CheckName(s.target), OK: s.differs == "", Detail: "as the kit left it"}
		if !check.OK {
			check.Detail = s.differs
		}
		checks = append(checks, check)
	}
	return u.result(ctx, checks, rec.Inputs)
}

// CheckPrerequisites is the check of Options.BlockedFails.
const CheckPrerequisites contract.CheckName = "prerequisites"

// ReadyNote begins a note that holds only after an apply, such as a command that tries the
// result. A preview whose plan is blocked leaves such notes out, because no apply follows.
const ReadyNote = "  After the apply: "

func (u *Unit) result(ctx context.Context, checks []contract.CheckResult, in contract.Inputs) (contract.Result, error) {
	if u.o.Check != nil {
		more, err := u.o.Check(ctx)
		if err != nil {
			return contract.Result{}, fmt.Errorf("check %s: %w", u.ID(), err)
		}
		checks = append(checks, more...)
	}
	lacking, err := u.lacking(ctx, in)
	if err != nil {
		return contract.Result{}, err
	}
	if len(lacking) > 0 {
		checks = append(checks, contract.CheckResult{Name: CheckPrerequisites, OK: false, Detail: strings.Join(lacking, " ")})
	}
	res := contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified, Checks: checks}
	if slices.ContainsFunc(checks, func(c contract.CheckResult) bool { return !c.OK }) {
		res.Outcome = contract.OutcomeFailed
	}
	return res, nil
}

// Status says whether the kit applied the part, and what differs since.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	st := contract.Status{Unit: u.ID(), Drift: []string{}}
	rec, raw, err := u.readRecord()
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if !raw.exists {
		return st, nil
	}
	st.Applied = true
	states, err := u.compare(ctx, rec)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	for _, s := range states {
		if s.differs != "" {
			st.Drift = append(st.Drift, s.target+": "+s.differs)
		}
	}
	lacking, err := u.lacking(ctx, rec.Inputs)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	for _, text := range lacking {
		st.Drift = append(st.Drift, string(CheckPrerequisites)+": "+text)
	}
	return st, nil
}

// lacking is every reason that would stop the preview for in, when Options.BlockedFails asks
// for it. It is the check of the preview itself.
func (u *Unit) lacking(ctx context.Context, in contract.Inputs) ([]string, error) {
	if !u.o.BlockedFails {
		return nil, nil
	}
	now, err := u.prepare(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("check what %s needs: %w", u.ID(), err)
	}
	return now.blocked, nil
}

// Remembered returns the inputs of the last apply. A command that names no
// options uses them, so nobody has to repeat an option. found is false when the
// part is not applied.
func (u *Unit) Remembered() (in contract.Inputs, found bool, err error) {
	rec, raw, err := u.readRecord()
	if err != nil {
		return contract.Inputs{}, false, fmt.Errorf("options of %s: %w", u.ID(), err)
	}
	return rec.Inputs, raw.exists, nil
}

// Made returns the settings that had no value before the kit, such as an account that
// the kit made. It is empty when the part is not applied.
func (u *Unit) Made() ([]contract.StateKey, error) {
	rec, _, err := u.readRecord()
	if err != nil {
		return nil, fmt.Errorf("what %s made: %w", u.ID(), err)
	}
	var out []contract.StateKey
	for _, s := range rec.Settings {
		if !s.Earlier.set {
			out = append(out, s.Key)
		}
	}
	return out, nil
}
