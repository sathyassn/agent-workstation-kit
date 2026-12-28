package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// confirmedFile, in the backup folder of a run, proves that a person confirmed
// it. It lies there because a take-back needs that folder: whatever else is lost,
// a run that can be taken back still has its proof.
const confirmedFile = "confirmed.json"

var (
	// ErrRunConfirmed reports a run that a person confirmed. It stays.
	ErrRunConfirmed = errors.New("the run is confirmed, so it is not taken back")
	// ErrConfirmationUnreadable reports a confirmation that is there and cannot be
	// read. A person may have confirmed the run, so it is not taken back.
	ErrConfirmationUnreadable = errors.New("the confirmation of the run cannot be read, so the run is not taken back")
)

// StartingRun is an apply that has its backup and has not changed anything yet.
type StartingRun struct {
	RunID contract.RunID
	Unit  contract.UnitID
	// Executor is the process that makes the change.
	Executor platform.ProcessIdentity
}

// TakenBack says how the files and settings of a run stand after TakeBack.
type TakenBack struct {
	RunID contract.RunID
	Unit  contract.UnitID
	// Unchanged: the run had never changed anything.
	Unchanged bool
	// Left are the files and settings that are not as they were before the run.
	// Somebody else changed them, or the run was cut off while it worked on them.
	Left []RecoveryTarget
	// Copies are of targets that held exactly what the run wanted to write, but
	// nothing proves that the run wrote it. If a person did, their work is there.
	Copies []SavedCopy
}

// SavedCopy is what a take-back found in a target before it put that back.
type SavedCopy struct {
	// Target is a path, or the label of a setting.
	Target string `json:"target"`
	// Copy is the file that holds what was there.
	Copy string `json:"copy"`
}

// confirmation is the content of confirmedFile.
type confirmation struct {
	RunID contract.RunID `json:"run_id"`
	Time  time.Time      `json:"time"`
}

// ConfirmRun notes durably that a person confirmed run. TakeBack refuses the run
// from then on. Once a take-back has begun, ConfirmRun refuses.
func (e *Engine) ConfirmRun(ctx context.Context, run contract.RunID) error {
	if err := platform.ValidateRunID(run); err != nil {
		return fmt.Errorf("%w: confirm: %w", ErrInvalidOptions, err)
	}
	l := &locks{e: e}
	return l.withJournal(ctx, func() error {
		if _, err := e.readManifest(run); err != nil {
			return unusable(err)
		}
		if e.takeBackBegan(run) {
			return fmt.Errorf("%w: run %s is being taken back", ErrRecoveryPending, run)
		}
		return e.writeJSON(e.confirmedPath(run), confirmation{RunID: run, Time: e.opts.Now().UTC()})
	})
}

// RunConfirmed reports whether a person confirmed run. Only a proof that is
// certainly not there means no. One that is damaged or cannot be read is
// ErrConfirmationUnreadable. A take-back that has begun has to come to its end, so
// nothing beside it counts.
func (e *Engine) RunConfirmed(run contract.RunID) (bool, error) {
	if err := platform.ValidateRunID(run); err != nil {
		return false, fmt.Errorf("%w: confirmed: %w", ErrInvalidOptions, err)
	}
	if e.takeBackBegan(run) {
		return false, nil
	}
	var c confirmation
	found, err := readJSON(e.confirmedPath(run), &c)
	if err == nil && found && c.RunID != run {
		err = fmt.Errorf("%w: it names run %q", ErrCorruptRecord, c.RunID)
	}
	if err != nil {
		return false, fmt.Errorf("%w: run %s, file %q: %w", ErrConfirmationUnreadable, run, e.confirmedPath(run), err)
	}
	return found, nil
}

func (e *Engine) takeBackBegan(run contract.RunID) bool {
	rec, err := e.readRecord()
	return err == nil && rec.unfinished() && rec.RunID == run && rec.TakeBack
}

func (e *Engine) confirmedPath(run contract.RunID) string {
	return filepath.Join(e.backupDir(run), confirmedFile)
}

// TakeBack returns the machine to how it was before one run, whether that run is
// cut off, finished or already put back. The safety timer calls it when nobody
// confirmed the run. It has no undo of its own: it plans and works as PutBack
// does, and each target is compared again directly before its change. In one thing
// it goes further: a target that holds exactly what the run noted before a write
// goes back also without the note that the write was made, because a change that
// nobody confirmed can lock a person out. Copies names what was there then.
// Everything else stays, and Left names it. It calls neither the undo of the part
// nor the restore validators, so a service that runs has to read its files again
// afterwards.
//
// After an error, TakeBack can run again and goes on where it stopped. A journal
// that is damaged is an error, and nothing is changed then. TakeBack refuses when
// another run is open, and when the part was applied again after this run.
//
// It holds the execution lock, which the program of the run holds for as long as
// it works. So it never changes a file beside that program, also when the system
// does not say whether the program lives.
//
// In the journal of the administrator parts it takes back only a run with a
// safety timer, because only that one notes each setting by itself. Such a run can
// also be an undo: then the part is applied again as it was before the undo.
func (e *Engine) TakeBack(ctx context.Context, run contract.RunID) (res TakenBack, err error) {
	defer redactReturnedError(&err)
	res.RunID = run
	if e.opts.Scope == contract.ScopeRoot && !e.opts.isRoot() {
		return res, ErrRootApprovalRequired
	}
	if err := platform.ValidateRunID(run); err != nil {
		return res, fmt.Errorf("%w: take back: %w", ErrInvalidOptions, err)
	}
	// Only for the record. The lock keeps others out, not this name.
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		self = platform.ProcessIdentity{}
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return res, err
	}
	defer l.releaseHost()
	// A command of the run can still work, such as one that turns the firewall on.
	// A plan made before its end would keep what it changes after and take the way
	// in away, and a reading during it can fail. So it ends before anything is read.
	if err := e.commandFirst(ctx, l, true, func(rec *Record) bool {
		confirmed, err := e.RunConfirmed(run)
		return err == nil && !confirmed && rec.RunID == run && (rec.Op == OpApply || rec.rootUnitRevert()) && e.checkGuarded(run) == nil
	}); err != nil {
		return res, fmt.Errorf("take back run %s: nothing was changed: %w", run, err)
	}
	var r *recovery
	if err := l.withJournal(ctx, func() error {
		r, err = e.planTakeBack(ctx, run, &res)
		return err
	}); err != nil {
		return res, err
	}
	if r != nil {
		// A ChangedError names what stays. The comparison below does that too.
		var stays *ChangedError
		if _, err := e.runPutBack(ctx, l, self, r); err != nil && !errors.As(err, &stays) {
			return res, fmt.Errorf("take back run %s: %w", run, err)
		}
		res.Copies = r.rec.Copies
	}
	if res.Unchanged {
		return res, nil
	}
	m, _, err := e.readRun(run, res.Unit)
	if err != nil {
		return res, unusable(err)
	}
	res.Left, err = e.notAsBefore(ctx, &Record{RunID: run}, m)
	return res, err
}

// commandFirst ends the command that the open run started last and that nothing
// proves finished, before anything reads a target. Until it ends it can change a
// target, or keep a reading from working. It looks only at the record, and only at a
// run that goes on reports true for; for every other run, and for a record that
// cannot be read, it does nothing, and the plan after it says why.
func (e *Engine) commandFirst(ctx context.Context, l *locks, takeBack bool, goesOn func(*Record) bool) error {
	var rec *Record
	if err := l.withJournal(ctx, func() error {
		r, err := e.readRecord()
		if err == nil && r.unfinished() && r.Command != nil && !r.Command.Finished && goesOn(r) {
			rec = r
		}
		return nil
	}); err != nil {
		return err
	}
	if rec == nil {
		return nil
	}
	rec.TakeBack = takeBack
	return e.drainCommand(context.WithoutCancel(ctx), rec)
}

// planTakeBack finds the run in the journal. The plan is nil when the run is not
// applied any more, or never was.
func (e *Engine) planTakeBack(ctx context.Context, run contract.RunID, res *TakenBack) (*recovery, error) {
	if confirmed, err := e.RunConfirmed(run); err != nil {
		return nil, err
	} else if confirmed {
		return nil, fmt.Errorf("%w: run %s", ErrRunConfirmed, run)
	}
	rec, err := e.readRecord()
	if err != nil {
		return nil, unusable(err)
	}
	if rec != nil && rec.RunID == run {
		res.Copies = rec.Copies // an earlier take-back came to its end
	}
	if rec.unfinished() {
		if rec.RunID != run || (rec.Op != OpApply && !rec.rootUnitRevert()) {
			return nil, fmt.Errorf("%w: run %s is open, so run %s cannot be taken back", ErrRecoveryPending, rec.RunID, run)
		}
		if err := e.checkGuarded(run); err != nil {
			return nil, err
		}
		res.Unit, rec.TakeBack, rec.RestoreOnly, rec.Claim = rec.Unit, true, true, nil
		return e.planPutBackOf(ctx, rec)
	}
	receipts, err := e.readReceipts()
	if err != nil {
		return nil, unusable(err)
	}
	// A lost result must not look like a run that never began.
	if err := e.checkIndex(rec, receipts); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(receipts, func(r contract.Receipt) bool { return r.RunID == run })
	if i < 0 {
		res.Unchanged = true
		return nil, nil
	}
	receipt := receipts[i]
	res.Unit = receipt.Unit
	idx, err := e.readUnitIndex()
	if err != nil {
		return nil, unusable(err)
	}
	var applied []contract.RunID
	if en := idx.find(receipt.Unit); en != nil {
		applied = en.Receipts
	}
	op := OpApply
	if e.rootRevertRuns(receipt) != nil {
		op = OpRevert
	}
	switch {
	case receipt.Outcome == contract.OutcomeFailed, op == OpApply && !slices.Contains(applied, run):
		return nil, nil
	case op == OpRevert && len(applied) > 0, op == OpApply && applied[len(applied)-1] != run:
		return nil, fmt.Errorf("%w: %s was applied again after run %s, so that run cannot be taken back alone", ErrRecoveryPending, receipt.Unit, run)
	}
	if err := e.checkGuarded(run); err != nil {
		return nil, err
	}
	r, err := e.planPutBackOf(ctx, &Record{
		Op: op, Status: StatusRestoring, RunID: run, Unit: receipt.Unit, Scope: e.opts.Scope, Client: e.isClient(),
		Step: contract.StepRevert, PlanDigest: receipt.PlanDigest, RestoreOnly: true, TakeBack: true,
	})
	if err != nil {
		return nil, err
	}
	m, err := e.readManifest(run)
	if err != nil {
		return nil, unusable(err)
	}
	if _, err := checkResult(receipt, m, &r.after.rec); err != nil {
		return nil, unusable(err)
	}
	return r, nil
}

// checkGuarded refuses an administrator run without a safety timer.
func (e *Engine) checkGuarded(run contract.RunID) error {
	if e.opts.Scope != contract.ScopeRoot {
		return nil
	}
	a, err := e.loadAfter(run)
	switch {
	case err != nil:
		return unusable(err)
	case a == nil:
		return unusablef("run %s did not record what it changed", run)
	case !a.Guarded:
		return fmt.Errorf("%w: run %s has no safety timer", ErrNotForRoot, run)
	}
	return nil
}

// RunUnit returns the part that run belongs to, or empty for a run that the
// journal does not know. A take-back needs an engine with the settings of that
// part.
func (e *Engine) RunUnit(run contract.RunID) (contract.UnitID, error) {
	if err := platform.ValidateRunID(run); err != nil {
		return "", fmt.Errorf("%w: part of a run: %w", ErrInvalidOptions, err)
	}
	var m Manifest
	found, err := readJSON(filepath.Join(e.backupDir(run), manifestFile), &m)
	switch {
	case err != nil:
		return "", unusable(err)
	case !found:
		return "", nil
	case m.RunID != run:
		return "", unusablef("the backup of run %s names run %q", run, m.RunID)
	}
	return m.Unit, nil
}

// OpenGuardedRun returns the run with a safety timer that is open and whose
// program ended, or empty. Nobody finishes such a run: TakeBack returns it.
func (e *Engine) OpenGuardedRun(ctx context.Context) (contract.RunID, error) {
	rec, err := e.readRecord()
	if err != nil || !rec.unfinished() || errors.Is(e.blockedBy(ctx, rec), ErrActiveExecutor) {
		return "", err
	}
	a, err := e.loadAfter(rec.RunID)
	if err != nil || a == nil || !a.Guarded {
		return "", err
	}
	return rec.RunID, nil
}

// owns reports whether the put-back changes a file that is as in cur.
func (r *recovery) owns(cur ManifestEntry) bool {
	noted, _ := r.after.noted(cur)
	return r.after.owns(cur) || r.rec.TakeBack && noted
}

func (r *recovery) ownsSetting(s settingAfter, now string) bool {
	return s.owns(now) || (r.rec.TakeBack && r.after.rec.Guarded && (slices.Contains(s.Values[1:], now) || (!s.Placed && slices.Contains(s.Intermediate, now))))
}

// noted reports whether cur is exactly a state that a run with a safety timer
// noted before it wrote it. written means that it is also the very file that the
// run made, so no person did.
func (a *afterLog) noted(cur ManifestEntry) (ok, written bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, f := range a.rec.Files {
		if !a.rec.Guarded || f.Path != cur.Path {
			continue
		}
		for _, st := range f.States {
			// A state that a command left was noted after the command.
			if st.Kept == "" && matchesTarget(st.entry(f.Path), cur) {
				ok = true
				written = written || st.Inode != 0 && st.Inode == cur.id.ino
			}
		}
	}
	return ok, written
}

// openTakeBack saves what each target holds now, and then makes the record of the
// take-back durable. From then on only a take-back can go on with the run.
func (e *Engine) openTakeBack(ctx context.Context, l *locks, self platform.ProcessIdentity, r *recovery) error {
	failed := func(err error) error { return fmt.Errorf("%w: nothing was put back: %w", ErrRestoreFailed, err) }
	save := func(target string, data []byte, written bool) error {
		c := SavedCopy{Target: target, Copy: filepath.Join(e.backupDir(r.rec.RunID), keptName(digest(data)))}
		if err := e.atomicWrite(c.Copy, fileSpec{data: data, perm: newFileMode}); err != nil {
			return failed(fmt.Errorf("save what is in %q now: %w", target, err))
		}
		if !written && !slices.Contains(r.rec.Copies, c) {
			r.rec.Copies = append(r.rec.Copies, c)
		}
		return nil
	}
	for _, s := range r.steps {
		if s.provider != nil {
			proven := slices.ContainsFunc(r.after.rec.Settings, func(a settingAfter) bool { return a.label() == s.target && a.owns(s.now) })
			if err := save(s.target, []byte(s.now), proven); err != nil {
				return err
			}
			continue
		}
		if s.leftover || s.live.Kind != KindFile {
			continue
		}
		now, data, err := e.readTarget(s.target)
		if err != nil || now.Kind != KindFile {
			if e.stillThere(s.live) {
				return failed(fmt.Errorf("read what is in %q now: %w", s.target, err))
			}
			continue // it changed, so the comparison before the change leaves it
		}
		_, written := r.after.noted(now)
		if err := save(s.target, data, written); err != nil {
			return err
		}
	}
	return l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return failed(err)
		}
		r.rec.Status, r.rec.Executor = StatusRestoring, self
		if err := e.writeRecord(r.rec); err != nil {
			return failed(err)
		}
		return nil
	})
}

// forgetRunLocked takes a run out of the list of applied runs.
func (e *Engine) forgetRunLocked(unit contract.UnitID, run contract.RunID) error {
	idx, err := e.readUnitIndex()
	if err != nil {
		return err
	}
	idx.dropReceipt(unit, run)
	return e.writeUnitIndex(idx)
}

// appliedAgainLocked puts the runs back into the list of applied runs that the
// undo of rec had taken out, and takes the marks away that it had set on the parts
// which need this one.
func (e *Engine) appliedAgainLocked(rec *Record, a *runAfter) error {
	idx, err := e.readUnitIndex()
	if err != nil {
		return err
	}
	for i := range idx.Units {
		if s := idx.Units[i].Stale; s != nil && s.CauseRunID == rec.RunID {
			idx.Units[i].Stale = nil
		}
	}
	for _, run := range a.Undoes {
		idx.addReceipt(rec.Unit, "", a.DependsOn, run)
	}
	return e.writeUnitIndex(idx)
}
