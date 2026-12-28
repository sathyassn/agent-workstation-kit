package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// RecoveryAction is what a put-back or an undo does.
type RecoveryAction string

// Recovery actions.
const (
	// RecoveryNothing: there is no interrupted run, or nothing to undo.
	RecoveryNothing RecoveryAction = "nothing"
	// RecoveryClose: the run had finished; only the journal is closed.
	RecoveryClose RecoveryAction = "close"
	// RecoveryPutBack: an interrupted run is put back.
	RecoveryPutBack RecoveryAction = "put-back"
	// RecoveryUndo: everything the journal records is undone.
	RecoveryUndo RecoveryAction = "undo"
)

// TargetEffect is what happens to one file or setting.
type TargetEffect string

// Target effects.
const (
	// EffectRestore puts the saved version back.
	EffectRestore TargetEffect = "restore"
	// EffectRemove removes a file that did not exist before.
	EffectRemove TargetEffect = "remove"
	// EffectTakeOut takes only the managed block of the kit out of a file that
	// somebody changed. Everything else in the file stays.
	EffectTakeOut TargetEffect = "take-out"
	// EffectKeep: the target is already as it was before.
	EffectKeep TargetEffect = "keep"
	// EffectLeave: somebody changed the target, so it stays as it is.
	EffectLeave TargetEffect = "leave"
	// EffectNotDone: an undo stopped before it reached the target.
	EffectNotDone TargetEffect = "not-done"
)

// RecoveryTarget says what happens to one file or setting. Live and Want are
// digests of the whole state, so an approval covers permissions too.
type RecoveryTarget struct {
	Target string       `json:"target"`
	Effect TargetEffect `json:"effect"`
	Reason string       `json:"reason,omitempty"`
	// Saved is the checked backup of the version from before the run.
	Saved string          `json:"saved,omitempty"`
	Live  contract.Digest `json:"live,omitempty"`
	Want  contract.Digest `json:"want,omitempty"`
	// Command is the shell command that puts a setting back which the kit
	// leaves. A file has none, because it can change before somebody types it.
	Command string `json:"command,omitempty"`
	// ByHand says in words what a person does: for a file, which saved copy goes
	// where with which owner and mode, and the way back of wskit.
	ByHand string `json:"by_hand,omitempty"`
	// Kept are copies of what the file held after a command of the kit, oldest
	// first. An edit that a person made during the command is in one of them.
	Kept []string `json:"kept,omitempty"`
	// BlockChanged: the target stays because the managed block in it is not what
	// the kit wrote.
	BlockChanged bool `json:"-"`
	// NoFolder is the folder above the target that is a link now, or not a folder
	// at all. A command would then change a file in another place, so Command is
	// empty.
	NoFolder string `json:"no_folder,omitempty"`
}

// WayBack says how a person gets the version from before.
func (t RecoveryTarget) WayBack() string {
	if t.NoFolder == "" {
		return wayBack(t.Saved, t.Command, t.ByHand)
	}
	return wayBack(t.Saved, "", "") + "\n    " + t.NoFolder + " is a link now, or not a folder, so no command is shown: it would change a file in another place. " +
		"Put the folder back first, and then start again"
}

// KeptNote names the copies in Kept. It is empty when there are none.
func (t RecoveryTarget) KeptNote() string {
	if len(t.Kept) == 0 {
		return ""
	}
	return "It changed while a command of wskit ran. " + keptNote(t.Kept)
}

// changes reports whether the step replaces or removes the whole target.
func (t RecoveryTarget) changes() bool {
	return t.Effect == EffectRestore || t.Effect == EffectRemove
}

// RecoveryPlan is the preview of a put-back or an undo. Its digest names the
// journal, the run and the state of every target.
type RecoveryPlan struct {
	Journal string          `json:"journal"`
	Action  RecoveryAction  `json:"action"`
	RunID   contract.RunID  `json:"run_id,omitempty"`
	Op      Operation       `json:"op,omitempty"`
	Unit    contract.UnitID `json:"unit,omitempty"`
	// Undoes are the runs that an undo takes back, oldest first.
	Undoes  []contract.RunID `json:"undoes,omitempty"`
	Targets []RecoveryTarget `json:"targets"`
	Digest  contract.Digest  `json:"digest,omitempty"`
}

// ChangedError names targets that somebody changed. An undo then changes
// nothing; a put-back leaves them and puts the others back.
type ChangedError struct {
	What    string
	Targets []RecoveryTarget
}

func (c *ChangedError) Error() string {
	lines := []string{c.What}
	for _, t := range c.Targets {
		lines = append(lines, t.Target+": "+t.Reason+t.WayBack())
	}
	return strings.Join(lines, "\n  ")
}

func (c *ChangedError) Unwrap() error { return ErrDriftFound }

// JournalAccess is what a preview needs to look at the live machine.
type JournalAccess struct {
	Inspector ProcessInspector
	Providers map[contract.StateProviderName]contract.StateProvider
	// Blocks and Answer are as in Options.
	Blocks map[string]contract.ManagedBlock
	Answer *AnswerFile
}

// PreviewPutBack is PlanPutBack for a journal folder that is only read.
func PreviewPutBack(ctx context.Context, journalDir string, a JournalAccess) (RecoveryPlan, error) {
	e, err := journalReader(journalDir, a)
	if err != nil {
		return RecoveryPlan{}, err
	}
	return e.PlanPutBack(ctx)
}

// PreviewUndo is PlanUndo for a journal folder that is only read.
func PreviewUndo(ctx context.Context, journalDir string, a JournalAccess) (RecoveryPlan, error) {
	e, err := journalReader(journalDir, a)
	if err != nil {
		return RecoveryPlan{}, err
	}
	return e.PlanUndo(ctx)
}

// journalReader opens a journal without creating or locking anything.
func journalReader(journalDir string, a JournalAccess) (*Engine, error) {
	if !filepath.IsAbs(journalDir) || a.Inspector == nil {
		return nil, fmt.Errorf("%w: a preview needs an absolute journal folder and a process inspector", ErrInvalidOptions)
	}
	dir, err := canonical(journalDir)
	if err != nil {
		return nil, err
	}
	return &Engine{opts: Options{
		JournalDir: dir, Scope: contract.ScopeUser, Inspector: a.Inspector, Providers: a.Providers, Blocks: a.Blocks, Answer: a.Answer,
	}}, nil
}

// PlanPutBack previews PutBack. It changes nothing.
func (e *Engine) PlanPutBack(ctx context.Context) (RecoveryPlan, error) {
	r, err := e.planPutBack(ctx)
	if err != nil {
		return RecoveryPlan{}, err
	}
	return r.plan, nil
}

// PlanUndo previews Undo. It changes nothing. Files that are not as the kit
// left them are a ChangedError.
func (e *Engine) PlanUndo(ctx context.Context) (RecoveryPlan, error) {
	r, err := e.planUndo(ctx)
	if err != nil {
		return RecoveryPlan{}, err
	}
	return r.plan, nil
}

// recovery is a plan with everything its execution needs.
type recovery struct {
	plan RecoveryPlan
	// steps are the targets to change, in the order to change them.
	steps []recoveryStep
	// keeps are the targets that need no change, as the plan saw them.
	keeps   []recoveryStep
	rec     *Record
	backup  *Manifest // of a put-back
	after   *afterLog
	receipt *contract.Receipt
}

// recoveryStep changes one target from a known live state to a saved one.
type recoveryStep struct {
	target string
	// A file: its live state, the saved version and its checked content.
	live  ManifestEntry
	entry ManifestEntry
	data  []byte
	// leftover: the file is a temporary one that the run did not remove.
	leftover bool
	// A setting: its provider, key, live value and saved value.
	provider   contract.StateProvider
	key        contract.StateKey
	now, value string
	// missing: the machine does not have the setting now, so nobody can compare it.
	missing bool
}

func (r *recovery) add(t RecoveryTarget, s recoveryStep) {
	r.plan.Targets = append(r.plan.Targets, t)
	s.target = t.Target
	switch t.Effect {
	case EffectRestore, EffectRemove, EffectTakeOut:
		r.steps = append(r.steps, s)
	case EffectKeep:
		r.keeps = append(r.keeps, s)
	}
}

// seal computes the digest that an approval names.
func (r *recovery) seal() error {
	r.plan.Digest = ""
	raw, err := json.Marshal(r.plan)
	if err != nil {
		return fmt.Errorf("encode the recovery plan: %w", err)
	}
	r.plan.Digest = digest(raw)
	return nil
}

// approved compares the phrase a person passed with the plan made under the
// locks.
func (r *recovery) approved(phrase string) error {
	if want := ApprovalPhrase(r.plan.Digest); phrase == "" || phrase != want {
		return fmt.Errorf("%w (now %s)", ErrApprovalChanged, want)
	}
	return nil
}

// stateDigest covers what matchesTarget compares.
func stateDigest(en ManifestEntry) contract.Digest {
	raw, err := json.Marshal(fileState{
		Kind: en.Kind, Digest: en.Digest, Mode: en.Mode, UID: en.UID, GID: en.GID,
		Xattrs: sortXattrs(comparedXattrs(en.Xattrs)), ACL: en.ACL,
	})
	if err != nil {
		return "" // cannot happen: every field has a JSON form
	}
	return digest(raw)
}

func unusable(err error) error { return fmt.Errorf("%w: %w", ErrRecordUnusable, err) }

func unusablef(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRecordUnusable, fmt.Sprintf(format, args...))
}

// fileTarget describes moving path from live to the version en saved by run.
func (e *Engine) fileTarget(run contract.RunID, live, en ManifestEntry) RecoveryTarget {
	t := RecoveryTarget{Target: en.Path, Effect: EffectRestore, Live: stateDigest(live), Want: stateDigest(en)}
	if en.Kind == KindAbsent {
		t.Effect = EffectRemove
	} else {
		t.Saved = filepath.Join(e.backupDir(run), en.Data)
	}
	if t.NoFolder = live.noFolder; t.NoFolder == "" {
		t.ByHand = byHandBack(en, live, t.Saved)
	}
	if matchesTarget(en, live) {
		t.Effect = EffectKeep
	}
	return t
}

// leave turns t into a target that stays as it is.
func leave(t RecoveryTarget, reason string) RecoveryTarget {
	t.Effect, t.Reason = EffectLeave, reason
	return t
}

// planPutBack reads the interrupted run and decides, target by target, what
// is put back. Nothing in the journal is taken for granted: whatever is
// damaged, missing or contradictory is an error, and the run stays open.
func (e *Engine) planPutBack(ctx context.Context) (*recovery, error) {
	if e.opts.Scope != contract.ScopeUser {
		return nil, ErrNotForRoot
	}
	rec, err := e.readRecord()
	if err != nil {
		return nil, unusable(err)
	}
	if !rec.unfinished() {
		return &recovery{plan: RecoveryPlan{Journal: e.opts.JournalDir, Action: RecoveryNothing, Targets: []RecoveryTarget{}}}, nil
	}
	if err := e.checkInterrupted(ctx, rec); err != nil {
		return nil, err
	}
	return e.planPutBackOf(ctx, rec)
}

// planPutBackOf plans the put-back of the run of rec. The run of a take-back can
// be finished.
func (e *Engine) planPutBackOf(ctx context.Context, rec *Record) (*recovery, error) {
	r := &recovery{rec: rec, plan: RecoveryPlan{
		Journal: e.opts.JournalDir, Targets: []RecoveryTarget{}, RunID: rec.RunID, Op: rec.Op, Unit: rec.Unit,
	}}
	m, saved, err := e.readRun(rec.RunID, rec.Unit)
	if err != nil {
		return nil, unusable(err)
	}
	r.backup = m
	if r.receipt, err = e.readRunReceipt(rec.RunID, rec.Unit); err != nil {
		return nil, unusable(err)
	}
	if r.after, err = e.readAfter(m); errors.Is(err, ErrSettingsUnknown) {
		return nil, err
	} else if err != nil {
		return nil, unusable(err)
	}
	after := &r.after.rec
	if r.receipt != nil && r.receipt.Outcome != contract.OutcomeFailed && !rec.TakeBack {
		if r.receipt.PlanDigest != rec.PlanDigest {
			return nil, unusablef("the result of run %s belongs to another plan", rec.RunID)
		}
		if _, err := checkResult(*r.receipt, m, after); err != nil {
			return nil, unusable(err)
		}
		r.plan.Action = RecoveryClose
		return r, r.seal()
	}
	r.plan.Action = RecoveryPutBack
	for _, st := range m.States {
		p, ok := e.lookupProvider(st.Provider)
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnregisteredProvider, st.Provider)
		}
		if !e.byKey(p, after.Guarded) {
			return nil, unusablef("run %s changed %q, and a put-back cannot return that", rec.RunID, st.Provider)
		}
	}
	for _, f := range after.Files {
		if _, ok := m.entry(f.Path); !ok {
			return nil, unusablef("run %s has no backup of %s", rec.RunID, f.Path)
		}
	}
	for _, en := range m.Entries {
		if err := e.planLeftovers(r, en.Path); err != nil {
			return nil, err
		}
	}
	for _, en := range slices.Backward(after.inWriteOrder(m.Entries)) {
		recorded := slices.ContainsFunc(after.Files, func(f fileAfter) bool { return f.Path == en.Path })
		if !recorded && after.Version != afterVersionFirst {
			continue // the run never wrote it
		}
		live, err := e.look(en.Path)
		if err != nil {
			return nil, fmt.Errorf("inspect %s: %w", en.Path, err)
		}
		t := e.fileTarget(rec.RunID, live, en)
		why := e.heldBack(m, en, staying(r.plan.Targets))
		switch {
		case t.Effect == EffectKeep && !recorded:
			continue
		case why != "":
			t = hold(t, why)
		case t.Effect != EffectKeep && !r.owns(live):
			// Version 1 proves nothing about an interrupted run.
			t = leave(t, r.after.why(en.Path))
		}
		if t.changes() {
			t.Kept = e.kept(after, en.Path)
		}
		r.add(t, recoveryStep{live: live, entry: en, data: saved[en.Path]})
	}
	gone := map[contract.StateProviderName][]contract.StateKey{}
	for _, s := range slices.Backward(after.Settings) {
		t, step, err := e.settingTarget(ctx, s, s.Values[0])
		if err != nil {
			return nil, err
		}
		keeper, keeps := step.provider.(workKeeper)
		switch {
		case t.Effect != EffectKeep && !r.ownsSetting(s, step.now):
			t = leave(t, r.after.why(t.Target))
		case keeps && t.Effect != EffectKeep:
			if t, err = keepWork(ctx, keeper, t, step, gone[step.provider.Name()]); err != nil {
				return nil, err
			}
			if t.changes() {
				gone[step.provider.Name()] = append(gone[step.provider.Name()], step.key)
			}
		}
		r.add(t, step)
	}
	return r, r.seal()
}

// leftoverReason describes a temporary file of the interrupted run.
const leftoverReason = "an unfinished copy that the run left"

// planLeftovers adds the temporary files that the run left beside path. Their
// names hold the run ID, so nobody else's file is among them.
func (e *Engine) planLeftovers(r *recovery, path string) error {
	p, err := e.openParent(e.real(path))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrPathLink) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect the folder of %s: %w", path, err)
	}
	defer p.close()
	names, err := staleTemps(p, r.rec.RunID)
	if err != nil {
		return err
	}
	for _, name := range names {
		en := ManifestEntry{Path: filepath.Join(filepath.Dir(path), name), Kind: KindAbsent}
		live, err := e.look(en.Path)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", en.Path, err)
		}
		if live.Kind != KindFile {
			continue // not something the kit makes
		}
		t := e.fileTarget(r.rec.RunID, live, en)
		t.Reason = leftoverReason
		r.add(t, recoveryStep{live: live, entry: en, leftover: true})
	}
	return nil
}

// checkInterrupted refuses a run that is still active, that needs a command
// this version does not have, or that another recovery has claimed.
func (e *Engine) checkInterrupted(ctx context.Context, rec *Record) error {
	switch {
	case rec.Scope != contract.ScopeUser:
		return ErrNotForRoot
	case rec.Client != e.isClient():
		return unusablef("run %s was started in another mode", rec.RunID)
	case rec.Op == OpRevert && !rec.receiptRevert():
		return unusablef("run %s was started by a command that this version does not have", rec.RunID)
	case rec.Claim != nil:
		return unusablef("run %s carries the claim of another recovery", rec.RunID)
	}
	if err := e.blockedBy(ctx, rec); errors.Is(err, ErrActiveExecutor) {
		return err
	}
	if c := rec.Command; c != nil && !c.Finished && c.Supervisor.PID != 0 {
		alive, err := e.opts.Inspector.Alive(ctx, c.Supervisor)
		if err != nil || alive {
			return errors.Join(fmt.Errorf("%w: a command of run %s is still running", ErrEmptinessUnknown, rec.RunID), err)
		}
	}
	return nil
}

// readRun reads the manifest of a run and checks every backup it names.
func (e *Engine) readRun(id contract.RunID, unit contract.UnitID) (*Manifest, map[string][]byte, error) {
	m, err := e.readManifest(id)
	if err != nil {
		return nil, nil, err
	}
	if m.Unit != unit {
		return nil, nil, fmt.Errorf("%w: run %s belongs to %s, but its backup to %q", ErrCorruptRecord, id, unit, m.Unit)
	}
	saved := map[string][]byte{}
	for _, en := range m.Entries {
		if _, ok := saved[en.Path]; ok {
			return nil, nil, fmt.Errorf("%w: run %s backs up %s twice", ErrCorruptRecord, id, en.Path)
		}
		if saved[en.Path], err = e.readBackup(id, en); err != nil {
			return nil, nil, err
		}
	}
	for _, st := range m.States {
		en := ManifestEntry{Path: string(st.Provider) + " settings", Kind: KindFile, Digest: st.Digest, Data: st.Data}
		if _, err := e.readBackup(id, en); err != nil {
			return nil, nil, err
		}
	}
	return m, saved, nil
}

// readRunReceipt reads the result of a run. A missing one is nil.
func (e *Engine) readRunReceipt(id contract.RunID, unit contract.UnitID) (*contract.Receipt, error) {
	r, err := e.readReceipt(id)
	if err != nil || r == nil {
		return nil, err
	}
	known := r.Outcome == contract.OutcomeVerified || r.Outcome == contract.OutcomeDeferred || r.Outcome == contract.OutcomeFailed
	if r.RunID != id || r.Unit == "" || (unit != "" && r.Unit != unit) || r.Time.IsZero() || !known {
		return nil, fmt.Errorf("%w: the result of run %s is damaged", ErrCorruptRecord, id)
	}
	return r, nil
}

// xattrChange marks a row of a result that names a dropped attribute of a file.
const xattrChange = "#xattr:"

// checkResult compares the result of a finished run with its backup and with
// the record of what it left. The three are written at different moments, so
// a difference means damage. One is allowed: version 1 does not record a write
// into a file that already held somebody's edit. Those files are returned.
func checkResult(r contract.Receipt, m *Manifest, a *runAfter) (edited []string, err error) {
	if a == nil {
		return nil, fmt.Errorf("%w: run %s did not record what it left", ErrCorruptRecord, r.RunID)
	}
	bad := func(target string) ([]string, error) {
		return nil, fmt.Errorf("%w: the result of run %s and its record of changes differ for %s", ErrCorruptRecord, r.RunID, target)
	}
	last := map[string]contract.AppliedChange{}
	for _, c := range r.Changes {
		if !strings.Contains(c.Target, xattrChange) {
			last[c.Target] = c
		}
	}
	unproven := func(placed bool) bool { return !placed && a.Version != afterVersionFirst }
	for _, f := range a.Files {
		c, ok := last[f.Path]
		en, saved := m.entry(f.Path)
		if !ok || unproven(f.Placed) || !saved || len(f.States) == 0 || c.Before != en.Digest || c.After != f.States[len(f.States)-1].Digest {
			return bad(f.Path)
		}
		delete(last, f.Path)
	}
	for _, s := range a.Settings {
		c, ok := last[s.label()]
		if !ok || unproven(s.Placed) || c.After != digest([]byte(s.Values[len(s.Values)-1])) {
			return bad(s.label())
		}
		delete(last, s.label())
	}
	for target := range last {
		if _, saved := m.entry(target); !saved || a.Version != afterVersionFirst {
			return bad(target)
		}
		edited = append(edited, target)
	}
	slices.Sort(edited)
	return edited, nil
}

// workKeeper is a provider whose settings can hold a person's work, as a folder
// does. The provider then decides alone whether an undo takes the setting back,
// because the value does not show what is in it.
type workKeeper interface {
	// KeepReason says why key stays as it is, although an undo would give it the
	// value want. It is empty when nothing speaks against that. gone are the keys
	// of the provider that the same undo takes back before this one.
	KeepReason(ctx context.Context, key contract.StateKey, want contract.State, gone []contract.StateKey) (string, error)
}

// keepWork turns t into a target that stays, if the provider has a reason.
func keepWork(ctx context.Context, p workKeeper, t RecoveryTarget, s recoveryStep, gone []contract.StateKey) (RecoveryTarget, error) {
	reason, err := p.KeepReason(ctx, s.key, contract.State{Value: s.value}, gone)
	if err != nil {
		return t, fmt.Errorf("look into %s: %w", t.Target, err)
	}
	if reason != "" {
		t.Effect, t.Reason, t.Want = EffectKeep, reason, t.Live
	}
	return t, nil
}

// optionalSettings is a provider whose settings a machine can lose, as it does when
// somebody removes the desktop.
type optionalSettings interface {
	// Available says whether the settings are there, and if not, why. A program that
	// is there and fails is an error.
	Available(ctx context.Context) (bool, string, error)
}

// missingHere says why the settings of a provider are not on this machine now. It is
// empty when they are.
func (e *Engine) missingHere(ctx context.Context, name contract.StateProviderName) (string, error) {
	p, _ := e.lookupProvider(name)
	o, ok := p.(optionalSettings)
	if !ok {
		return "", nil
	}
	there, reason, err := o.Available(ctx)
	if err != nil || there {
		return "", err //nolint:wrapcheck // the caller says what it looked for
	}
	return cmp.Or(reason, "no reason is known"), nil
}

// settingTarget describes moving one key from its live value to want. An empty
// value is a setting that is not there.
func (e *Engine) settingTarget(ctx context.Context, s settingAfter, want string) (RecoveryTarget, recoveryStep, error) {
	p, ok := e.lookupProvider(s.Provider)
	if !ok {
		return RecoveryTarget{}, recoveryStep{}, fmt.Errorf("%w: %q", ErrUnregisteredProvider, s.Provider)
	}
	live, err := e.readSetting(ctx, p, s.Key)
	if err != nil {
		return RecoveryTarget{}, recoveryStep{}, err
	}
	t := RecoveryTarget{Target: s.label(), Effect: EffectRestore, Live: digest([]byte(live)), Want: digest([]byte(want))}
	switch want {
	case live:
		t.Effect = EffectKeep
	case "":
		t.Effect = EffectRemove
	}
	t.Command, t.ByHand = settingBack(p, s.Key, want)
	return t, recoveryStep{provider: p, key: s.Key, now: live, value: want}, nil
}

// chain follows one target through the finished runs of a journal. Each run
// must have found what the run before it left.
type chain struct {
	run contract.RunID // the first run that changed the target
	// A file.
	entry ManifestEntry
	data  []byte
	end   ManifestEntry
	// found is the content that the last run found, and wrote says that a run
	// of this journal wrote the file.
	found []byte
	wrote bool
	// A setting.
	setting *settingAfter
	want    string
	value   string
	// broken: a run did not find what the run before it had left, or wrote
	// into a file that already held somebody's edit.
	broken bool
	// left is the run whose put-back left somebody's edit here.
	left contract.RunID
	// kept are the copies of what the file held after a command.
	kept []string
	// runs are the runs that changed the target, oldest first.
	runs []contract.RunID
	// undone: an undo noted the target as finished after these runs. That is only
	// a note. A person can have taken that undo back by hand since, as resume
	// tells them after an interruption, so the live state decides.
	undone bool
	// takenOut: the part's own revert, such as `agent-placement revert`, took the
	// changes of the kit out of a target that somebody had changed too.
	takenOut bool
}

// holdsKit reports whether the target still has the content or the value that
// the kit left. asLeft says that it is exactly as the last run left it. The mode
// and the attributes can get lost when a person puts a file back by hand. After
// takenOut, the last run left nothing of the kit.
func (c *chain) holdsKit(now recoveryStep, asLeft bool) bool {
	return !c.takenOut && (asLeft || (c.setting == nil && now.live.Kind == KindFile && now.live.Digest == c.end.Digest && c.end.Digest != c.entry.Digest))
}

// reasonAfterUndo describes a target that somebody changed, and that an earlier
// undo freed from the changes of the kit. The rest is theirs, so it stays.
const reasonAfterUndo = "an earlier undo took the changes of the kit back, and the rest of it is not from the kit"

// reasonUndoneOnce describes a setting that can hold a person's work, such as a
// folder, and that an earlier undo finished: it left it, or removed it and
// somebody made it again. The value does not show the difference, so no later undo
// touches it. That also holds after a person took an undo back by hand: then an
// empty folder of the kit can stay.
const reasonUndoneOnce = "an earlier undo is done with it, so what is there now stays"

// planUndo follows every target from its live state back to what the first
// run found. It refuses when any target is not exactly as the kit left it,
// unless the kit can take its own block out of that file alone (see takeOut).
func (e *Engine) planUndo(ctx context.Context) (*recovery, error) {
	if e.opts.Scope != contract.ScopeUser {
		return nil, ErrNotForRoot
	}
	r := &recovery{plan: RecoveryPlan{Journal: e.opts.JournalDir, Action: RecoveryNothing, Targets: []RecoveryTarget{}}}
	rec, err := e.readRecord()
	if err != nil {
		return nil, unusable(err)
	}
	if rec.unfinished() {
		return nil, e.blockedBy(ctx, rec)
	}
	h, err := e.readHistory(rec)
	if err != nil {
		return nil, err
	}
	nothing := r.plan
	r.plan.Action, r.plan.Unit, r.plan.Undoes = RecoveryUndo, h.unit, h.undoes()
	var changed []RecoveryTarget
	work := false
	gone := map[contract.StateProviderName][]contract.StateKey{}
	for _, target := range slices.Backward(e.answerFirst(h.order)) {
		c := h.chains[target]
		t, step, asLeft, err := e.liveChain(ctx, target, c)
		if err != nil {
			return nil, err
		}
		block, hasBlock := e.blockOf(target)
		keeper, keeps := step.provider.(workKeeper)
		switch {
		case keeps && c.undone && t.Effect != EffectKeep:
			t.Effect, t.Reason, t.Want = EffectKeep, reasonUndoneOnce, t.Live
		case keeps && t.Effect != EffectKeep:
			if t, err = keepWork(ctx, keeper, t, step, gone[step.provider.Name()]); err != nil {
				return nil, err
			}
			if t.changes() {
				gone[step.provider.Name()] = append(gone[step.provider.Name()], step.key)
			}
		case t.Effect == EffectKeep || (asLeft && !c.broken):
			// Already as before, or exactly as the kit left it.
		case c.left != "":
			t = leave(t, fmt.Sprintf("run %s could not put it back, because it had changed", c.left))
		case hasBlock && c.wrote:
			if t, step, err = e.takeOut(t, step, c, block); err != nil {
				return nil, err
			}
		case c.broken:
			t = leave(t, "it was changed between two runs of the kit, or during one")
		default:
			t = leave(t, "it is not as the kit left it")
		}
		if t.Effect == EffectLeave && (c.undone || c.takenOut) && !c.holdsKit(step, asLeft) {
			t = RecoveryTarget{Target: target, Effect: EffectKeep, Reason: reasonAfterUndo, Live: t.Live, Want: t.Live}
		}
		work = work || (!c.undone && !c.takenOut) || t.Effect != EffectKeep
		switch {
		case t.Effect == EffectLeave:
			changed = append(changed, t)
		case t.changes():
			t.Kept = c.kept
		}
		r.add(t, step)
	}
	if !work {
		return &recovery{plan: nothing}, nil
	}
	if len(changed) > 0 {
		return nil, &ChangedError{What: "nothing was undone, because these are not exactly as the kit left them:", Targets: changed}
	}
	return r, r.seal()
}

// liveChain compares target with c. t is the way back to what the first run
// found, and asLeft says that target is exactly as the last run left it.
func (e *Engine) liveChain(ctx context.Context, target string, c *chain) (t RecoveryTarget, step recoveryStep, asLeft bool, err error) {
	if c.setting != nil {
		missing, err := e.missingHere(ctx, c.setting.Provider)
		if err != nil {
			return t, step, false, fmt.Errorf("look for the settings of %s: %w", c.setting.Provider, err)
		}
		if missing != "" {
			return RecoveryTarget{
				Target: target, Effect: EffectKeep,
				Reason: "it stays as it is, because this machine does not have it now: " + missing + ". When it is there again, undo it again",
			}, recoveryStep{missing: true}, false, nil
		}
		t, step, err = e.settingTarget(ctx, *c.setting, c.want)
		return t, step, step.now == c.value, err
	}
	live, err := e.look(target)
	if err != nil {
		return t, step, false, fmt.Errorf("inspect %s: %w", target, err)
	}
	return e.fileTarget(c.run, live, c.entry), recoveryStep{live: live, entry: c.entry, data: c.data}, matchesTarget(c.end, live), nil
}

// gone reports whether an undo returned target and nothing of the kit is in it
// now. A person can have taken that undo back by hand, so the live state decides.
func (e *Engine) gone(ctx context.Context, target string, c *chain) (bool, error) {
	if !c.undone && !c.takenOut {
		return false, nil
	}
	t, step, asLeft, err := e.liveChain(ctx, target, c)
	if err != nil {
		return false, err
	}
	if _, keeps := step.provider.(workKeeper); keeps {
		return true, nil // see reasonUndoneOnce
	}
	return t.Effect == EffectKeep || !c.holdsKit(step, asLeft), nil
}

// history is what the finished runs of a journal did.
type history struct {
	unit   contract.UnitID
	runs   []contract.RunID
	order  []string // targets, in the order they were first changed
	chains map[string]*chain
	undos  []*runAfter // the undos, with the targets that they noted as finished
	// steps are the single changes of each file, also of a file that the kit
	// returned to its original, and also those that an undo took back.
	steps map[string][]notedStep
}

// undoes are the runs that an undo of every target in h takes back.
func (h *history) undoes() []contract.RunID {
	return slices.DeleteFunc(slices.Clone(h.runs), func(id contract.RunID) bool {
		return !slices.ContainsFunc(h.order, func(target string) bool { return slices.Contains(h.chains[target].runs, id) })
	})
}

// undone reports whether an undo noted target as finished for run id. When next
// is set, only an undo from before that run counts.
func (h *history) undone(target string, id, next contract.RunID) bool {
	return slices.ContainsFunc(h.undos, func(a *runAfter) bool {
		return slices.Contains(a.Done, target) && slices.Contains(a.Undoes, id) && !slices.Contains(a.Undoes, next)
	})
}

// finishedRun is a run with a result, and what it recorded about its changes.
type finishedRun struct {
	receipt contract.Receipt
	after   *runAfter
}

// before is what the run found, by target. It lists only what the run changed.
func (r finishedRun) before() map[string]contract.Digest {
	out := map[string]contract.Digest{}
	for _, c := range r.receipt.Changes {
		if _, ok := out[c.Target]; !ok && c.Action != contract.ActionNone {
			out[c.Target] = c.Before
		}
	}
	return out
}

// settledWithoutRecord lists the runs that changed settings without a record of
// the values, as alpha.1 does, and that `agent-settings revert` took back. An
// undo has nothing to do for them and needs no record. runs are the verified
// ones, oldest first.
//
// Such a revert returns the newest run that changed something. An older run is
// settled too when it had found the same values as that one.
func (e *Engine) settledWithoutRecord(runs []finishedRun) (map[contract.RunID]bool, error) {
	idx, err := e.readUnitIndex()
	if err != nil {
		return nil, unusable(err)
	}
	settled := map[contract.RunID]bool{}
	var open []finishedRun
	for _, run := range runs {
		id := run.receipt.RunID
		if !IsRevertRunID(id) {
			if len(run.before()) > 0 {
				open = append(open, run)
			}
			continue
		}
		if len(open) == 0 {
			continue
		}
		last := open[len(open)-1]
		if en := idx.find(last.receipt.Unit); en != nil && slices.Contains(en.Receipts, last.receipt.RunID) {
			continue // the journal still counts it as applied
		}
		found := last.before()
		for _, o := range open {
			same := true
			for target, was := range o.before() {
				now, ok := found[target]
				same = same && ok && now == was
			}
			if same && checkRecorded(o.receipt, o.after) != nil {
				settled[o.receipt.RunID] = true
			}
		}
		if settled[last.receipt.RunID] {
			settled[id] = true
		}
		open = open[:len(open)-1]
	}
	return settled, nil
}

// readHistory reads every finished run. The order comes from the time in the
// results; a wrong clock can only make chains look broken, which refuses.
func (e *Engine) readHistory(rec *Record) (*history, error) {
	receipts, err := e.readReceipts()
	if err != nil {
		return nil, unusable(err)
	}
	if err := e.checkIndex(rec, receipts); err != nil {
		return nil, err
	}
	h := &history{chains: map[string]*chain{}, steps: map[string][]notedStep{}}
	var runs, verified []finishedRun
	for _, receipt := range receipts {
		a, err := e.loadAfter(receipt.RunID)
		if err != nil {
			return nil, unusable(err)
		}
		applied := receipt.Outcome != contract.OutcomeFailed
		switch {
		case a == nil && (!applied || len(receipt.Changes) > 0):
			return nil, fmt.Errorf("%w: run %s of %s did not record what it left", ErrUndoNotAvailable, receipt.RunID, receipt.Unit)
		case a == nil:
			continue // it changed nothing
		case a.Unit != receipt.Unit:
			return nil, unusablef("run %s belongs to %s, but its record of changes to %s", receipt.RunID, receipt.Unit, a.Unit)
		}
		if len(a.Undoes) > 0 {
			h.undos = append(h.undos, a)
			continue
		}
		if !applied {
			// Of a run that was put back, only what stayed behind matters.
			a.Files = slices.DeleteFunc(a.Files, func(f fileAfter) bool { return !a.stayed(f) })
			a.Settings = slices.DeleteFunc(a.Settings, func(s settingAfter) bool { return !s.Left })
		} else {
			verified = append(verified, finishedRun{receipt, a})
		}
		if len(receipt.Changes)+len(a.Files)+len(a.Settings) > 0 {
			runs = append(runs, finishedRun{receipt, a})
		}
	}
	settled, err := e.settledWithoutRecord(verified)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		id := run.receipt.RunID
		if settled[id] {
			continue
		}
		if err := checkRecorded(run.receipt, run.after); err != nil {
			return nil, err
		}
		putBack := run.receipt.Outcome == contract.OutcomeFailed
		m, saved, err := e.readRun(id, run.receipt.Unit)
		if err != nil {
			return nil, unusable(err)
		}
		if !putBack {
			edited, err := checkResult(run.receipt, m, run.after)
			if err != nil {
				return nil, unusable(err)
			}
			for _, path := range edited {
				en, _ := m.entry(path)
				h.follow(id, en, saved[path]).broken = true
			}
		}
		if h.unit != "" && h.unit != run.receipt.Unit {
			return nil, fmt.Errorf("%w: this journal holds runs of %s and of %s", ErrUndoNotAvailable, h.unit, run.receipt.Unit)
		}
		h.unit = run.receipt.Unit
		h.runs = append(h.runs, id)
		for _, f := range run.after.Files {
			en, ok := m.entry(f.Path)
			if !ok {
				return nil, unusablef("run %s has no backup of %s", id, f.Path)
			}
			c := h.follow(id, en, saved[f.Path])
			step := notedStep{
				FileStep: FileStep{Run: len(h.runs), Existed: en.Kind == KindFile, Found: saved[f.Path]},
				id:       id, undone: h.undone(f.Path, id, ""),
			}
			// An answer that a put-back held back counts like one of a finished run.
			held := putBack && f.Placed && e.isAnswer(f.Path)
			if putBack && !held {
				c.left = id // the file should be as this run found it, and is not
				if n := len(f.States); n > 0 {
					step.Left, step.Behind = f.States[n-1].Digest, true
					h.steps[f.Path] = append(h.steps[f.Path], step)
				}
				continue
			}
			c.broken = c.broken || (f.Left && !held) || !matchesTarget(c.end, en)
			c.end = f.States[len(f.States)-1].entry(f.Path)
			// Only the own revert of agent-placement runs without a plan.
			c.takenOut = c.broken && run.receipt.PlanDigest == ""
			c.found, c.wrote = saved[f.Path], true
			step.Left = c.end.Digest
			h.steps[f.Path] = append(h.steps[f.Path], step)
			c.kept = append(c.kept, e.kept(run.after, f.Path)...)
			if !c.broken && matchesTarget(c.entry, c.end) {
				h.drop(f.Path)
			}
		}
		for _, s := range run.after.Settings {
			c := h.enter(s.label(), id, func(c *chain) bool { return c.value == s.Values[0] },
				&chain{run: id, setting: &s, want: s.Values[0], value: s.Values[0]})
			if putBack {
				c.left = id
				continue
			}
			c.broken = c.broken || c.value != s.Values[0]
			c.value = s.Values[len(s.Values)-1]
			if !c.broken && c.value == c.want {
				h.drop(s.label())
			}
		}
	}
	return h, nil
}

// follow returns the chain of a file for run id, which found en.
func (h *history) follow(id contract.RunID, en ManifestEntry, data []byte) *chain {
	return h.enter(en.Path, id, func(c *chain) bool { return matchesTarget(c.end, en) },
		&chain{run: id, entry: en, data: data, end: en})
}

// enter returns the chain of target for run id. That is fresh, which starts with
// what the run found, when no run changed the target before. It is fresh too
// after an undo of the target, unless foundLeft says that the run found what the
// kit had left before that undo: then somebody had taken the undo back.
func (h *history) enter(target string, id contract.RunID, foundLeft func(*chain) bool, fresh *chain) *chain {
	c := h.chains[target]
	if c != nil && (c.takenOut || h.undone(target, c.runs[len(c.runs)-1], id) && !foundLeft(c)) {
		h.drop(target)
		c = nil
	}
	if c == nil {
		c = fresh
		h.chains[target] = c
		h.order = append(h.order, target)
	}
	c.runs, c.undone = append(c.runs, id), h.undone(target, id, "")
	return c
}

// drop forgets a target that the kit itself returned to its original, such as
// with a unit's own revert. What a person does with it later is not undone.
func (h *history) drop(target string) {
	delete(h.chains, target)
	h.order = slices.DeleteFunc(h.order, func(o string) bool { return o == target })
}

// receiptIDs lists the runs that have a result.
func (e *Engine) receiptIDs() ([]contract.RunID, error) {
	dir, err := openDir(filepath.Join(e.opts.JournalDir, receiptsDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	names, err := listDir(dir)
	if err != nil {
		return nil, err
	}
	var out []contract.RunID
	for _, n := range names {
		id, ok := strings.CutSuffix(n, jsonExt)
		if !ok || strings.Contains(n, tempMarker) {
			continue
		}
		if err := platform.ValidateRunID(contract.RunID(id)); err != nil {
			return nil, fmt.Errorf("%w: result file %q: %w", ErrCorruptRecord, n, err)
		}
		out = append(out, contract.RunID(id))
	}
	return out, nil
}

// checkRecorded refuses a run of alpha.1 that changed settings and did not
// record their values.
func checkRecorded(r contract.Receipt, a *runAfter) error {
	if a.Version != afterVersionFirst || len(a.Settings) > 0 {
		return nil
	}
	for _, c := range r.Changes {
		if !strings.HasPrefix(c.Target, "/") {
			return fmt.Errorf("%w: run %s of %s did not record what it left in %s", ErrUndoNotAvailable, r.RunID, r.Unit, c.Target)
		}
	}
	return nil
}

// readReceipts reads the results of all runs, oldest first.
func (e *Engine) readReceipts() ([]contract.Receipt, error) {
	ids, err := e.receiptIDs()
	if err != nil {
		return nil, err
	}
	var out []contract.Receipt
	for _, id := range ids {
		r, err := e.readRunReceipt(id, "")
		if err != nil {
			return nil, err
		}
		if r != nil {
			out = append(out, *r)
		}
	}
	slices.SortStableFunc(out, func(a, b contract.Receipt) int {
		return cmp.Or(a.Time.Compare(b.Time), cmp.Compare(a.RunID, b.RunID))
	})
	return out, nil
}

// checkIndex makes sure that no result is missing: without one, an undo would
// take a later state for the original.
func (e *Engine) checkIndex(rec *Record, receipts []contract.Receipt) error {
	known := func(id contract.RunID) bool {
		return slices.ContainsFunc(receipts, func(r contract.Receipt) bool { return r.RunID == id })
	}
	idx, err := e.readUnitIndex()
	if err != nil {
		return unusable(err)
	}
	for _, u := range idx.Units {
		for _, id := range u.Receipts {
			if !known(id) {
				return unusablef("the result of run %s of %s is missing", id, u.Unit)
			}
		}
	}
	if rec == nil && len(receipts) > 0 {
		return unusablef("the journal holds results, but its main record is missing")
	}
	return nil
}
