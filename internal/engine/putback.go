package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// RecoveryResult says what a put-back or an undo did.
type RecoveryResult struct {
	Action RecoveryAction  `json:"action"`
	RunID  contract.RunID  `json:"run_id,omitempty"`
	Unit   contract.UnitID `json:"unit,omitempty"`
	// Backups is the folder where an undo saved what each file held directly
	// before it.
	Backups string `json:"backups,omitempty"`
	// Targets carry what really happened to each target.
	Targets []RecoveryTarget `json:"targets"`
}

// result is the plan with nothing done yet: a step counts only once it took
// effect.
func (r *recovery) result() RecoveryResult {
	res := RecoveryResult{Action: r.plan.Action, RunID: r.plan.RunID, Unit: r.plan.Unit, Targets: slices.Clone(r.plan.Targets)}
	for _, s := range r.steps {
		res.set(s.target, EffectNotDone, "")
	}
	return res
}

// took notes in res that the planned change of target is in place.
func (r *recovery) took(res *RecoveryResult, target string) {
	for _, t := range r.plan.Targets {
		if t.Target == target {
			res.set(target, t.Effect, t.Reason)
		}
	}
}

func (r *RecoveryResult) set(target string, effect TargetEffect, reason string) {
	for i := range r.Targets {
		if r.Targets[i].Target == target {
			r.Targets[i].Effect, r.Targets[i].Reason = effect, reason
		}
	}
}

func (r *RecoveryResult) with(effect TargetEffect) []RecoveryTarget {
	return slices.DeleteFunc(slices.Clone(r.Targets), func(t RecoveryTarget) bool { return t.Effect != effect })
}

// PutBack returns the files and settings of an interrupted run to what they
// were before it, and closes the run. It never continues a run. approve is
// the ApprovalPhrase of the previewed plan; the plan is made again under the
// locks and must still be the same one.
//
// Only a target that is exactly as the run left it is changed. A target that
// somebody edited stays, and the returned ChangedError names it. When a write
// fails, or ctx ends, the run stays open, so PutBack can run again.
func (e *Engine) PutBack(ctx context.Context, approve string) (res RecoveryResult, err error) {
	defer redactReturnedError(&err)
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return res, fmt.Errorf("own identity: %w", err)
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return res, err
	}
	defer l.releaseHost()
	// A command of the run that still works can change what the plan reads. So it
	// comes to its end first, and the approval holds for the plan after it.
	if err := e.commandFirst(ctx, l, false, func(rec *Record) bool {
		return e.opts.Scope == contract.ScopeUser && e.checkInterrupted(ctx, rec) == nil
	}); err != nil {
		return res, err
	}
	var r *recovery
	if err := l.withJournal(ctx, func() error {
		if r, err = e.planPutBack(ctx); err != nil || r.plan.Action == RecoveryNothing {
			return err
		}
		return r.approved(approve)
	}); err != nil {
		return res, err
	}
	return e.runPutBack(ctx, l, self, r)
}

// runPutBack does what r plans. The caller holds the execution lock. TakeBack
// uses it too: its record says so, also after a cut.
func (e *Engine) runPutBack(ctx context.Context, l *locks, self platform.ProcessIdentity, r *recovery) (res RecoveryResult, err error) {
	res = r.result()
	bk, rec := context.WithoutCancel(ctx), r.rec
	switch r.plan.Action {
	case RecoveryNothing:
		return res, nil
	case RecoveryClose:
		if err := l.withJournal(bk, func() error { return e.closeFinishedLocked(r) }); err != nil {
			return res, fmt.Errorf("%w: run %s had finished, but it is still open: %w", ErrJournalWrite, rec.RunID, err)
		}
		return res, nil
	}
	// The caller drained it before its plan. This proves it once more.
	if err := e.drainCommand(bk, rec); err != nil {
		return res, err
	}
	if rec.TakeBack {
		// Before the notes: without the open record they would contradict the
		// result of the finished run.
		if err := e.openTakeBack(bk, l, self, r); err != nil {
			return res, err
		}
	}
	// First the notes about what stays and what is already as before. If they
	// cannot be saved, such as on a full disk, nothing is changed and the run
	// stays open.
	var stay, before []string
	for _, t := range res.Targets {
		switch t.Effect {
		case EffectLeave:
			stay = append(stay, t.Target)
		case EffectKeep:
			before = append(before, t.Target)
		}
	}
	if err := r.after.settle(stay, before); err != nil {
		return res, fmt.Errorf("%w: %w", ErrRestoreFailed, notesNotSaved(stay, err))
	}
	rec.Status, rec.Step, rec.RestoreOnly = StatusRestoring, contract.StepRevert, true
	rec.Executor, rec.Command = self, nil
	if err := l.withJournal(bk, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		return e.writeRecord(rec)
	}); err != nil {
		return res, fmt.Errorf("%w: nothing was put back: %w", ErrRestoreFailed, err)
	}
	e.fault(PointRestoreStart)
	for _, s := range r.steps {
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("%w: %s: %w: %w", ErrRestoreFailed, s.target, ErrCancelled, err)
		}
		var took bool
		why, err := e.heldBack(r.backup, s.entry, staying(res.Targets)), errEditedMeanwhile
		if why == "" {
			took, err = e.takeStep(bk, l, r, s)
		}
		if took {
			r.took(&res, s.target)
		}
		if !took && errors.Is(err, errEditedMeanwhile) {
			var kept keptSetting
			switch {
			case why != "":
				res.hold(s.target, why)
			case errors.As(err, &kept):
				res.hold(s.target, kept.why)
			default:
				res.set(s.target, EffectLeave, "it changed while the kit was working")
			}
			if s.leftover {
				continue // the run never owned what is there now
			}
			if err := r.after.markLeft(s.target); err != nil {
				return res, fmt.Errorf("%w: the note that %s stays as it is could not be saved, so the put-back stopped before it changed anything else: %w", ErrRestoreFailed, s.target, err)
			}
			continue
		}
		if err != nil {
			return res, fmt.Errorf("%w: %s: %w", ErrRestoreFailed, s.target, err)
		}
		e.fault(PointRestoreEntry)
	}
	left := res.with(EffectLeave)
	// What stays of a cut write is in no program's way, so it keeps no run open.
	unfinished := e.removeUnfinished(rec.RunID, r.after.rec.Guarded)
	if err := e.closePutBack(bk, l, r); err != nil {
		return res, fmt.Errorf("%w: the files are put back, but the run could not be closed: %w", ErrRestoreFailed, errors.Join(err, unfinished))
	}
	if unfinished != nil {
		return res, fmt.Errorf("the run is put back and closed: %w", unfinished)
	}
	if len(left) > 0 {
		return res, &ChangedError{What: "the run is put back and closed, except for these, which stay as they are:", Targets: left}
	}
	return res, nil
}

// drainCommand ends the command that the run of rec started last, when nothing
// proves that it finished. A put-back waits for it and never signals it. Only a
// take-back ends it, because nobody is there to wait for it. Such a command can
// still change a file or a setting, so a plan of a put-back is made only after
// it.
func (e *Engine) drainCommand(ctx context.Context, rec *Record) error {
	c := rec.Command
	if c == nil || c.Finished {
		return nil
	}
	wait, grace := true, time.Duration(0)
	if rec.TakeBack {
		wait, grace = c.PackageTransaction, e.opts.Grace
	}
	if err := e.empty(ctx, c.Name, c.Supervisor, wait, grace); err != nil {
		return fmt.Errorf("%w: run %s: %w", ErrEmptinessUnknown, rec.RunID, err)
	}
	return nil
}

// closePutBack writes the failed result and closes the run. Until the last
// write, PutBack can run again.
func (e *Engine) closePutBack(ctx context.Context, l *locks, r *recovery) error {
	rec := r.rec
	// An undo that is put back has undone nothing.
	if err := r.after.update(func(a *runAfter) bool {
		had := len(a.Done) > 0
		a.Done = nil
		return had
	}); err != nil {
		return err
	}
	if r.receipt == nil || rec.TakeBack {
		if err := e.writeReceipt(contract.Receipt{
			RunID: rec.RunID, Unit: rec.Unit, PlanDigest: rec.PlanDigest,
			Time: e.opts.Now().UTC(), Outcome: contract.OutcomeFailed,
		}); err != nil {
			return err
		}
	}
	e.fault(PointRestored)
	return l.withJournal(ctx, func() error {
		if rec.TakeBack && rec.Op == OpRevert {
			if err := e.appliedAgainLocked(rec, &r.after.rec); err != nil {
				return err
			}
			return e.closeLocked(rec) // whoever needs the part finds it as before
		}
		if rec.TakeBack {
			if err := e.forgetRunLocked(rec.Unit, rec.RunID); err != nil {
				return err
			}
		}
		if err := e.markDependantsStaleLocked(rec.Unit, rec.RunID, staleReasonRestore); err != nil {
			return err
		}
		return e.closeLocked(rec)
	})
}

// closeFinishedLocked does the bookkeeping that a finished run missed.
func (e *Engine) closeFinishedLocked(r *recovery) error {
	rec := r.rec
	if rec.receiptRevert() {
		if err := e.recordReceiptRevertedLocked(rec); err != nil {
			return err
		}
		return e.closeLocked(rec)
	}
	if err := e.recordAppliedUnitLocked(contract.Description{Unit: rec.Unit, DependsOn: r.after.rec.DependsOn}, rec.RunID); err != nil {
		return err
	}
	if r.receipt.Outcome == contract.OutcomeDeferred {
		if err := e.recordRunHandover(rec.RunID, contract.HandoverOpen, rec.Unit, r.receipt.PlanDigest, reasonHandoverPending); err != nil {
			return err
		}
	}
	return e.closeLocked(rec)
}

func (e *Engine) closeLocked(rec *Record) error {
	rec.Status = StatusIdle
	if err := e.writeRecord(rec); err != nil {
		return err
	}
	e.fault(PointIdle)
	return nil
}

// takeStep changes one target of a put-back. Before that it takes the proof
// away that the target is the run's own, and gives it back when the change
// failed. took reports that the change is visible, also when what follows it
// failed.
func (e *Engine) takeStep(ctx context.Context, l *locks, r *recovery, s recoveryStep) (took bool, err error) {
	// A take-back keeps the proof, so that the next one goes on after a cut. It has
	// saved what is there.
	if !r.rec.TakeBack {
		if err := r.after.release(s.target); err != nil {
			return false, err
		}
	}
	unchanged := func() bool { return e.settingHas(ctx, s, s.now) }
	if s.provider == nil {
		unchanged = func() bool { return !s.leftover && e.stillThere(s.live) }
		took, err = e.putExact(r.rec.RunID, s.live, s.entry, s.data, nil)
	} else {
		err = e.putSetting(ctx, l, r.rec, s, nil)
		// A write that reports a failure can still have changed the setting.
		took = err == nil || e.settingIs(ctx, s, err)
	}
	if took || r.rec.TakeBack {
		return took, err
	}
	return false, r.after.proveAgain(err, s.target, unchanged)
}

// settingIs reports whether the key has the value of the step after a write
// that ended with err.
func (e *Engine) settingIs(ctx context.Context, s recoveryStep, err error) bool {
	return !errors.Is(err, errEditedMeanwhile) && e.settingHas(ctx, s, s.value)
}

// settingHas reports whether the key of the step has this value now.
func (e *Engine) settingHas(ctx context.Context, s recoveryStep, value string) bool {
	live, err := e.readSetting(ctx, s.provider, s.key)
	return err == nil && live == value
}

func (e *Engine) putSetting(ctx context.Context, l *locks, rec *Record, s recoveryStep, log io.Writer) error {
	var failed error
	runner := e.containedStateRunner(l, rec, false, log, func(err error) { failed = errors.Join(failed, err) }, func() error { return failed }, nil)
	ctx = platform.WithCommandRunner(ctx, runner)
	live, err := e.readSetting(ctx, s.provider, s.key)
	if err != nil {
		return errors.Join(err, failed)
	}
	if live != s.now {
		return errEditedMeanwhile
	}
	if err := e.writeBack(ctx, s.provider, s.key, s.now, s.value); err != nil {
		// The provider keeps it for a person, such as a rule of the kit that a rule
		// of the person needs. That is settled and keeps no run open.
		if stays := (*platform.KeptError)(nil); errors.As(err, &stays) && failed == nil {
			return keptSetting{why: stays.Error()}
		}
		return errors.Join(fmt.Errorf("write the setting: %w", err), failed)
	}
	if live, err = e.readSetting(ctx, s.provider, s.key); err != nil || live != s.value {
		return errors.Join(errNotTaken, err, failed)
	}
	return failed
}

// keptSetting is a setting that its provider keeps for a person. It stays as it is,
// as one that changed while the kit was working, and why says so.
type keptSetting struct{ why string }

func (k keptSetting) Error() string { return k.why }

// Is makes it one that stays as it is.
func (keptSetting) Is(target error) bool { return target == errEditedMeanwhile } //nolint:errorlint // a sentinel

// errNotTaken reports a setting that a write did not change, such as one that
// an administrator locked.
var errNotTaken = fmt.Errorf("%w: the setting did not take the saved value", ErrRestoreMismatch)

// Undo returns everything this journal records to what the first run found.
// approve is the ApprovalPhrase of the previewed plan.
//
// Nothing changes unless every target is exactly as the kit left it. Each
// target is compared again directly before its write. If one changed in
// between, or a write fails, Undo stops there and closes the run as
// incomplete: finished targets stay undone, the others stay as they are, and
// Undo can run again for the rest.
func (e *Engine) Undo(ctx context.Context, approve string) (res RecoveryResult, err error) {
	defer redactReturnedError(&err)
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return res, fmt.Errorf("own identity: %w", err)
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return res, err
	}
	defer l.releaseHost()
	bk := context.WithoutCancel(ctx)
	var r *recovery
	first := contract.RunID("")
	if err := l.withJournal(ctx, func() error {
		if r, err = e.planUndo(ctx); err != nil || r.plan.Action == RecoveryNothing {
			return err
		}
		if err := r.approved(approve); err != nil {
			return err
		}
		if first, err = e.firstRunLocked(r.plan.Unit, r.plan.Undoes); err != nil {
			return err
		}
		return e.prepareJournal()
	}); err != nil {
		return res, err
	}
	res = r.result()
	if r.plan.Action == RecoveryNothing {
		return res, nil
	}
	id, err := newRunID()
	if err != nil {
		return res, err
	}
	res.RunID = revertRunIDPrefix + id
	desc := contract.Description{Unit: r.plan.Unit, Scope: contract.ScopeUser}
	for _, s := range r.steps {
		if s.provider == nil {
			desc.OwnedPaths = append(desc.OwnedPaths, s.target)
		} else {
			desc.OwnedStateKeys = append(desc.OwnedStateKeys, s.key)
		}
	}
	rec := &Record{
		Op: OpRevert, Status: StatusApplying, RunID: res.RunID, Unit: desc.Unit, Scope: e.opts.Scope,
		Executor: self, Step: contract.StepRevert, RestoreOnly: true, RevertedRun: first,
	}
	notBegun := func(err error) error {
		return fmt.Errorf("%w: nothing was undone: %w", ErrJournalWrite, err)
	}
	// A file that is already as before counts as undone at the end, also when an
	// undo before this one changed it and could not sync its folder.
	var paths []string
	for _, target := range r.plan.Targets {
		if filepath.IsAbs(target.Target) {
			paths = append(paths, target.Target)
		}
	}
	if err := e.syncFolders(paths); err != nil {
		return res, fmt.Errorf("nothing was undone: %w", err)
	}
	m, err := e.backup(bk, rec.RunID, desc)
	if err != nil {
		return res, notBegun(err)
	}
	for _, s := range r.steps {
		if en, _ := m.entry(s.target); s.provider == nil && !matchesTarget(en, s.live) {
			return res, &ChangedError{What: "nothing was undone, because this changed while the kit was working:", Targets: []RecoveryTarget{{
				Target: s.target, Effect: EffectLeave, Reason: "it is not as the kit left it",
			}}}
		}
	}
	t := newTx(e, l, rec, desc, m)
	if err := t.after.update(func(a *runAfter) bool { a.Undoes = r.plan.Undoes; return true }); err != nil {
		return res, notBegun(err)
	}
	if err := l.withJournal(bk, func() error { return e.writeRecord(rec) }); err != nil {
		return res, notBegun(err)
	}
	e.fault(PointIntent)
	res.Backups = e.backupDir(rec.RunID)
	err = e.runUndo(ctx, t, r, &res)
	return res, err
}

// runUndo changes the targets one after the other and closes the undo.
func (e *Engine) runUndo(ctx context.Context, t *tx, r *recovery, res *RecoveryResult) error {
	bk := context.WithoutCancel(ctx)
	var stop error
	var done []string
	for _, target := range r.plan.Targets {
		i := slices.IndexFunc(r.steps, func(s recoveryStep) bool { return s.target == target.Target })
		if stop != nil {
			break
		}
		if i >= 0 {
			if err := ctx.Err(); err != nil {
				stop = fmt.Errorf("%w: %w", ErrCancelled, err)
				break
			}
			var took bool
			if took, stop = t.undoStep(bk, r.steps[i]); took {
				r.took(res, target.Target)
			} else if errors.Is(stop, errEditedMeanwhile) {
				res.set(target.Target, EffectLeave, "it changed while the kit was working")
			}
			if stop != nil {
				continue // visible or not: it is not finished, so the next undo looks again
			}
		} else if stop = e.stillAsPlanned(bk, r, target); stop != nil {
			// The plan saw that nothing has to change here, and that is over.
			if errors.Is(stop, errEditedMeanwhile) {
				res.set(target.Target, EffectLeave, "it changed while the kit was working")
			}
			continue
		}
		done = append(done, target.Target)
	}
	open := func(err error) error {
		why := fmt.Errorf("%w: the undo could not record its end: %w", ErrRecoveryPending, err)
		if stop != nil {
			// Only the text: the open run decides the exit status.
			why = fmt.Errorf("%w; it had stopped before: %s", why, stop.Error())
		}
		return why
	}
	// A note for the next undo, which compares each target all the same.
	if err := t.after.update(func(a *runAfter) bool { a.Done = done; return true }); err != nil {
		return open(err)
	}
	receipt := contract.Receipt{
		RunID: t.rec.RunID, Unit: t.rec.Unit, Changes: t.Changes(), Time: e.opts.Now().UTC(), Outcome: contract.OutcomeVerified,
	}
	if stop != nil {
		receipt.Outcome = contract.OutcomeFailed
	}
	if err := e.writeReceipt(receipt); err != nil {
		return open(err)
	}
	e.fault(PointReceipt)
	if err := t.l.withJournal(bk, func() error {
		if stop == nil {
			if err := e.recordReceiptRevertedLocked(t.rec); err != nil {
				return err
			}
		} else if err := e.markDependantsStaleLocked(t.rec.Unit, t.rec.RunID, staleReasonRevert); err != nil {
			return err
		}
		return e.closeLocked(t.rec)
	}); err != nil {
		return open(err)
	}
	if left := res.with(EffectLeave); len(left) > 0 {
		return &ChangedError{What: "the undo stopped here:", Targets: left}
	}
	if stop != nil {
		return fmt.Errorf("the undo stopped before it was finished: %w", stop)
	}
	return nil
}

// stillAsPlanned returns errEditedMeanwhile when a target that needs no change
// is not what the plan saw any more.
func (e *Engine) stillAsPlanned(ctx context.Context, r *recovery, t RecoveryTarget) error {
	for _, s := range r.keeps {
		if s.target != t.Target || s.missing {
			continue
		}
		same := false
		if s.provider != nil {
			live, err := s.provider.Read(ctx, s.key)
			if err != nil {
				return fmt.Errorf("read %s: %w", t.Target, err)
			}
			same = live.Value == s.now
		} else {
			live, err := e.look(t.Target)
			if err != nil {
				return fmt.Errorf("inspect %s: %w", t.Target, err)
			}
			same = stateDigest(live) == t.Live
		}
		if !same {
			return errEditedMeanwhile
		}
	}
	return nil
}

// undoStep changes one target of an undo and records the change. took is as for
// takeStep.
func (t *tx) undoStep(ctx context.Context, s recoveryStep) (took bool, err error) {
	t.opMu.Lock()
	defer t.opMu.Unlock()
	if s.provider == nil {
		took, err := t.e.putExact(t.rec.RunID, s.live, s.entry, s.data, t.after)
		if !took {
			return false, err
		}
		action := contract.ActionReplace
		switch {
		case s.entry.Kind == KindAbsent:
			action = contract.ActionRemove
		case s.live.Kind == KindAbsent:
			action = contract.ActionCreate
		}
		now, _ := t.m.entry(s.target)
		t.record(now, action, s.entry.Digest)
		return true, err
	}
	// The value that the preview showed is what the key must still have.
	t.after.expectSetting(s.provider.Name(), s.key, s.now)
	if err := t.setStateLocked(ctx, s.provider, s.key, string(s.provider.Name())+":"+string(s.key),
		contract.State{Value: s.value}, contract.ActionSet, contract.RiskMedium); err != nil {
		return t.e.settingIs(ctx, s, err), err
	}
	live, err := s.provider.Read(ctx, s.key)
	if err != nil {
		return true, fmt.Errorf("read the setting: %w", err)
	}
	if live.Value != s.value {
		return false, errNotTaken
	}
	return true, nil
}

// firstRunLocked is the oldest run the unit index lists, so that closing an
// undo takes all of them out of the index.
func (e *Engine) firstRunLocked(unit contract.UnitID, undoes []contract.RunID) (contract.RunID, error) {
	idx, err := e.readUnitIndex()
	if err != nil {
		return "", unusable(err)
	}
	if en := idx.find(unit); en != nil && len(en.Receipts) > 0 {
		return en.Receipts[0], nil
	}
	return undoes[0], nil
}
