package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Resolver returns the unit and its current plan for a reapply.
type Resolver func(ctx context.Context, id contract.UnitID) (contract.Unit, contract.Plan, error)

// ResumeOptions select how Resume handles an interrupted apply or revert.
type ResumeOptions struct {
	// RestoreOnly restores and stops; it never reapplies.
	RestoreOnly bool
	// ResolveRootUnit selects the unit without replanning from live inputs.
	ResolveRootUnit func(context.Context, contract.UnitID) (RootUnit, error)
	// DowngradeDeb is invoked with each verified kept .deb path when resuming
	// an interrupted revert that includes a package downgrade step.
	DowngradeDeb func(ctx context.Context, deb KeptDeb, debPath string) error
	// BaselinePath overrides the baseline record file used when verifying the
	// baseline match digest on a resumed revert to baseline (default
	// JournalDir/baseline.json).
	BaselinePath string
	// CollectState, when non-nil and resuming a revert to baseline, collects
	// the live post-revert StateView and checks CompareMatchDigest against
	// baseline before closing the revert as verified.
	CollectState func(ctx context.Context) (contract.StateView, error)
	// MatchOptions supplies provenance and accepted exceptions for the
	// post-revert baseline match digest check on a resumed revert.
	// ProtectedAccess is populated automatically from the persisted revert
	// state.
	MatchOptions MatchOptions
	// approved, when set, reports whether r is the run that the approval is for.
	// Resume asks under the journal lock, and leaves any other run alone.
	approved func(r *Record) bool
}

// ResumeAction is what Resume did.
type ResumeAction string

// Resume actions.
const (
	// ResumeNothing: the journal had no unfinished run, or another starter
	// finished it first.
	ResumeNothing ResumeAction = "nothing"
	// ResumeCompleted: the run's verified receipt existed, so the record was
	// closed without a restore.
	ResumeCompleted ResumeAction = "completed"
	// ResumeRestored: the run was restored and not reapplied.
	ResumeRestored ResumeAction = "restored"
	// ResumeReapplied: the run was restored, then applied again.
	ResumeReapplied ResumeAction = "reapplied"
	// ResumeReverted: an interrupted revert resumed toward its target and
	// completed without reapplying.
	ResumeReverted ResumeAction = "reverted"
)

// ResumeResult reports what Resume did.
type ResumeResult struct {
	Action ResumeAction
	// RunID is the interrupted run.
	RunID contract.RunID
	// Target is the revert target point when resuming an interrupted revert.
	Target PointID
	// MatchReport is populated when a resumed revert to baseline ran
	// post-revert baseline match verification.
	MatchReport *MatchReport `json:"match_report,omitempty"`
}

// Resume recovers an interrupted apply (SPC-001 "Intent, recovery and
// revert", apply machine). In order:
//
//  1. Under the journal lock, it reads the record. A live executor, told by
//     boot ID, PID and start time, or a live claim by another starter
//     returns exit 4. Otherwise it writes its own recovery claim.
//  2. It takes the execution lock (host or account), then empties the run's
//     containment within its bound. If it cannot, it withdraws the claim
//     and returns exit 4.
//  3. It re-reads the record and receipts under the execution lock. Another
//     starter may have finished meanwhile.
//  4. It restores from the manifest, closes the run with a failed receipt,
//     and reapplies the unit unless RestoreOnly is set.
func (e *Engine) Resume(ctx context.Context, resolve Resolver, o ResumeOptions) (_ ResumeResult, err error) {
	defer redactReturnedError(&err)
	if e.opts.Scope == contract.ScopeRoot && !e.opts.isRoot() {
		return ResumeResult{}, ErrRootApprovalRequired
	}
	bk := context.WithoutCancel(ctx)
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return ResumeResult{}, fmt.Errorf("own identity: %w", err)
	}
	l := &locks{e: e}
	rec, err := e.claim(ctx, l, self, o)
	if err != nil || rec == nil {
		return ResumeResult{Action: ResumeNothing}, err
	}
	res := ResumeResult{Action: ResumeNothing, RunID: rec.RunID}
	e.fault(PointClaimed)

	k := e.keepClaim(bk, rec.RunID, self)
	defer func() { _ = k.stopRenewing() }()

	// The host lock comes before the containment is touched, so no other
	// starter can signal a job that a live resumer runs.
	if err := l.takeHost(ctx); err != nil {
		_ = k.stopRenewing()
		return res, errors.Join(err, e.dropClaim(bk, l, rec.RunID, self))
	}
	defer l.releaseHost()
	if err := k.err(); err != nil {
		return res, err
	}
	if cmd := rec.Command; cmd != nil && !cmd.Finished {
		// A live recorded supervisor, or a containment the OS still
		// reports, is not empty; neither is one whose state is unknown.
		if err := e.empty(bk, cmd.Name, cmd.Supervisor, cmd.PackageTransaction, e.opts.Grace); err != nil {
			_ = k.stopRenewing()
			cause := fmt.Errorf("%w: run %s: %w", ErrEmptinessUnknown, rec.RunID, err)
			return res, errors.Join(e.failStep(rec, contract.StepRevert, cause, true), e.dropClaim(bk, l, rec.RunID, self))
		}
	}
	e.fault(PointEmptied)

	var cur *Record
	if err := l.withJournal(bk, func() error {
		cur, err = e.readRecord()
		return err
	}); err != nil {
		return res, err
	}
	if !cur.unfinished() || cur.RunID != rec.RunID {
		return res, nil
	}
	if cur.Claim == nil || cur.Claim.Claimant != self {
		return res, fmt.Errorf("%w: run %s, claim lost", ErrRecoveryClaimed, rec.RunID)
	}
	if err := k.err(); err != nil {
		return res, err
	}
	e.fault(PointRecoverLocked)
	return e.recoverLocked(ctx, l, self, cur, resolve, o, k)
}

// claim reads the record and, if it is unfinished and abandoned, writes this
// starter's claim. It returns nil when there is nothing to recover.
func (e *Engine) claim(ctx context.Context, l *locks, self platform.ProcessIdentity, o ResumeOptions) (*Record, error) {
	var rec *Record
	err := l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		r, err := e.readRecord()
		if err != nil || !r.unfinished() {
			return err
		}
		if r.Scope == contract.ScopeRoot && (e.opts.Scope != contract.ScopeRoot || !e.opts.isRoot()) {
			return ErrRootApprovalRequired
		}
		if r.Executor != self {
			if err := e.blockedBy(ctx, r); errors.Is(err, ErrActiveExecutor) {
				return err
			}
		}
		if r.Client != e.isClient() {
			return fmt.Errorf("%w: run %s requires its original transaction mode", ErrRecoveryPending, r.RunID)
		}
		if r.Claim != nil && r.Claim.Claimant != self {
			live, err := e.claimLive(ctx, r.Claim)
			if err != nil {
				return err
			}
			if live {
				return fmt.Errorf("%w: run %s, claimant pid %d", ErrRecoveryClaimed, r.RunID, r.Claim.Claimant.PID)
			}
		}
		if r.TakeBack {
			return fmt.Errorf("%w: the safety timer takes run %s of %s back", ErrRecoveryPending, r.RunID, r.Unit)
		}
		if r.rootUnitRevert() {
			// In doubt the way into the machine stays as it was before the undo.
			if a, err := e.loadAfter(r.RunID); err != nil {
				return err
			} else if a != nil && a.Guarded {
				return fmt.Errorf("%w: the undo of %s, run %s, has a safety timer, so it is taken back and not finished", ErrRecoveryPending, r.Unit, r.RunID)
			}
		}
		if o.approved != nil && !o.approved(r) {
			return fmt.Errorf("%w: another run, %s of %s, is open now", ErrApprovalChanged, r.RunID, r.Unit)
		}
		r.Claim = &Claim{RunID: r.RunID, Claimant: self, Expires: e.opts.Now().Add(e.opts.ClaimTTL).UTC()}
		r.RestoreOnly = r.RestoreOnly || o.RestoreOnly
		if err := e.writeRecord(r); err != nil {
			return err
		}
		rec = r
		return nil
	})
	return rec, err
}

// claimLive reports whether another starter's claim still holds. A claim
// whose claimant is alive holds even past its expiry: its renewals may only
// have lapsed. A dead claimant's claim is free. When the claimant cannot be
// inspected, the claim counts as live.
func (e *Engine) claimLive(ctx context.Context, c *Claim) (bool, error) {
	alive, err := e.opts.Inspector.Alive(ctx, c.Claimant)
	if err != nil {
		return false, fmt.Errorf("%w: cannot inspect claimant: %w", ErrRecoveryClaimed, err)
	}
	return alive, nil
}

// claimKeeper renews a recovery claim every ClaimRenew and records the
// first failure: a write that failed, or a claim no longer this starter's.
type claimKeeper struct {
	stop    chan struct{}
	once    sync.Once
	wg      sync.WaitGroup
	mu      sync.Mutex
	failure error
}

func (k *claimKeeper) err() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.failure
}

func (k *claimKeeper) setErr(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.failure == nil {
		k.failure = err
	}
}

// stopRenewing stops the renewer and returns its first failure.
func (k *claimKeeper) stopRenewing() error {
	k.once.Do(func() { close(k.stop) })
	k.wg.Wait()
	return k.err()
}

// keepClaim starts renewing this starter's claim on runID.
func (e *Engine) keepClaim(ctx context.Context, runID contract.RunID, self platform.ProcessIdentity) *claimKeeper {
	k := &claimKeeper{stop: make(chan struct{})}
	k.wg.Go(func() {
		t := time.NewTicker(e.opts.ClaimRenew)
		defer t.Stop()
		for {
			select {
			case <-k.stop:
				return
			case <-t.C:
				// A separate locks value: the renewer never shares the
				// recovery's lock bookkeeping.
				rl := &locks{e: e}
				err := rl.withJournal(ctx, func() error {
					r, err := e.readRecord()
					if err != nil {
						return err
					}
					if r == nil || r.RunID != runID || r.Claim == nil || r.Claim.Claimant != self {
						return fmt.Errorf("%w: run %s, claim lost", ErrRecoveryClaimed, runID)
					}
					return e.writeRecord(r)
				})
				if err != nil {
					k.setErr(fmt.Errorf("renew claim: %w", err))
					return
				}
			}
		}
	})
	return k
}

// dropClaim withdraws this starter's claim after it gave up.
func (e *Engine) dropClaim(ctx context.Context, l *locks, runID contract.RunID, self platform.ProcessIdentity) error {
	return l.withJournal(ctx, func() error {
		r, err := e.readRecord()
		if err != nil || r == nil || r.RunID != runID || r.Claim == nil || r.Claim.Claimant != self {
			return err
		}
		r.Claim = nil
		return e.writeRecord(r)
	})
}

// recoverLocked restores and reapplies, or resumes an interrupted revert.
// The caller holds the host lock and the claim on rec.
func (e *Engine) recoverLocked(ctx context.Context, l *locks, self platform.ProcessIdentity, rec *Record, resolve Resolver, o ResumeOptions, k *claimKeeper) (_ ResumeResult, err error) {
	if rec.Op == OpRevert && rec.Revert != nil {
		return e.resumeRevert(ctx, l, rec, resolve, o, k)
	}
	bk := context.WithoutCancel(ctx)
	res := ResumeResult{RunID: rec.RunID}
	receipt, err := e.readReceipt(rec.RunID)
	if err != nil {
		return res, err
	}
	// Receipts are the authority for what is done.
	if receipt != nil && (receipt.Outcome == contract.OutcomeVerified || receipt.Outcome == contract.OutcomeDeferred) {
		if err := k.stopRenewing(); err != nil {
			return res, err
		}
		var descDeps []contract.UnitID
		if resolve != nil {
			if u, _, rerr := resolve(ctx, rec.Unit); rerr == nil && u != nil {
				if d, derr := u.Describe(ctx); derr == nil && d.Unit == rec.Unit {
					descDeps = d.DependsOn
				}
			}
		}
		res.Action = ResumeCompleted
		if err := l.withJournal(bk, func() error {
			if rec.rootUnitRevert() {
				return e.recordRootUnitRevertedLocked(rec)
			}
			if rec.receiptRevert() {
				return e.recordReceiptRevertedLocked(rec)
			}
			if err := e.recordAppliedUnitLocked(contract.Description{Unit: rec.Unit, DependsOn: descDeps}, rec.RunID); err != nil {
				return err
			}
			if receipt.Outcome == contract.OutcomeDeferred {
				return e.recordRunHandover(rec.RunID, contract.HandoverOpen, rec.Unit, receipt.PlanDigest, reasonHandoverPending)
			}
			return nil
		}); err != nil {
			return res, e.notRecorded(rec, err)
		}
		return res, e.closeRecovery(bk, l, rec)
	}
	if rec.rootUnitRevert() {
		if err := k.stopRenewing(); err != nil {
			return res, err
		}
		if err := e.resumeRootRevert(ctx, l, self, rec, o); err != nil {
			return res, err
		}
		res.Action = ResumeReverted
		return res, nil
	}
	if receipt == nil || rec.Status != StatusRestored {
		m, err := e.readManifest(rec.RunID)
		if err != nil {
			_ = k.stopRenewing()
			cause := e.failStep(rec, contract.StepRevert, fmt.Errorf("%w: %w", ErrRestoreFailed, err), false)
			return res, errors.Join(cause, e.dropClaim(bk, l, rec.RunID, self))
		}
		if err := k.err(); err != nil {
			return res, err
		}
		// The durable intent and backup are the recovery authority.
		// Supplemental diagnostics must not prevent the next start restoring.
		reportErr := e.recordInterrupted(rec)
		left, restoreLogErr, restoreErr := e.restoreRun(bk, l, rec, m, nil, StatusRestored)
		reportErr = errors.Join(reportErr, restoreLogErr)
		if restoreErr != nil {
			_ = k.stopRenewing()
			return res, errors.Join(reportErr, e.failStep(rec, contract.StepRevert, restoreErr, true), e.dropClaim(bk, l, rec.RunID, self))
		}
		if leftErr := left.orNil(); leftErr != nil {
			// Close the run and never reapply: that would write over the files.
			res.Action = ResumeRestored
			reportErr = errors.Join(reportErr, e.failStep(rec, contract.StepRevert, leftErr, true))
			if err := k.stopRenewing(); err != nil {
				return res, errors.Join(reportErr, err, e.dropClaim(bk, l, rec.RunID, self))
			}
			return res, errors.Join(reportErr, e.closeRecovery(bk, l, rec))
		}
		if reportErr != nil {
			res.Action = ResumeRestored
			if err := k.stopRenewing(); err != nil {
				return res, errors.Join(reportErr, err, e.dropClaim(bk, l, rec.RunID, self))
			}
			if rec.RestoreOnly {
				// The restore is complete; only its diagnostics failed.
				return res, errors.Join(reportErr, e.closeRecovery(bk, l, rec))
			}
			return res, errors.Join(reportErr, e.dropClaim(bk, l, rec.RunID, self))
		}
	}
	res.Action = ResumeRestored
	// The claim ends here: the record is closed or replaced by the reapply.
	if err := k.stopRenewing(); err != nil {
		return res, err
	}
	if rec.RestoreOnly {
		return res, e.closeRecovery(bk, l, rec)
	}

	defer func() {
		if err != nil {
			err = errors.Join(err, e.dropClaim(bk, l, rec.RunID, self))
		}
	}()
	if rec.RootApproval != nil {
		if err := e.reapplyRoot(ctx, l, self, rec, o); err != nil {
			return res, err
		}
		res.Action = ResumeReapplied
		return res, nil
	}
	if err := e.rootAdmissionError(rec.Scope); err != nil {
		rec.Status, rec.Claim = StatusIdle, nil
		return res, errors.Join(err, l.withJournal(bk, func() error { return e.writeRecord(rec) }))
	}
	if resolve == nil {
		return res, fmt.Errorf("%w: resume requires a unit resolver", ErrInvalidOptions)
	}
	u, p, err := resolve(ctx, rec.Unit)
	if err != nil {
		return res, fmt.Errorf("resolve %s for reapply: %w", rec.Unit, err)
	}
	if u == nil {
		return res, fmt.Errorf("%w: resolver returned no unit for %q", ErrUnitMismatch, rec.Unit)
	}
	desc, err := u.Describe(ctx)
	if err != nil {
		return res, fmt.Errorf("describe %s: %w", rec.Unit, err)
	}
	p = e.clientPlan(rec.Unit, p)
	if desc.Unit != rec.Unit || u.ID() != rec.Unit || p.Unit != rec.Unit {
		return res, fmt.Errorf("%w: resolver returned %q for %q", ErrUnitMismatch, u.ID(), rec.Unit)
	}
	if err := e.checkClientDescription(desc); err != nil {
		return res, err
	}
	if err := e.rootAdmissionError(desc.Scope); err != nil {
		rec.Status, rec.Claim = StatusIdle, nil
		return res, errors.Join(err, l.withJournal(bk, func() error { return e.writeRecord(rec) }))
	}
	// Always re-inspect declared targets for OS-protected dropped attributes
	// (such as com.apple.macl) across every digest kind. Seeding p.CannotUndo
	// with plan-time PlanDroppedNotes ensures an already-approved attribute
	// that vanished after the pre-crash replace does not trigger a false
	// ErrPlanChanged, while any attribute appearing now that was not in
	// PlanDroppedNotes always refuses with ErrPlanChanged.
	candidate := p
	candidate.CannotUndo = mergePlanDroppedNotes(p.CannotUndo, rec.PlanDroppedNotes)
	finalised, warnings, err := e.finalisePlan(ctx, desc, candidate)
	if err != nil {
		return res, fmt.Errorf("finalise plan %s for reapply: %w", rec.Unit, err)
	}
	if hasUnrecordedDroppedXattr(warnings, rec.PlanDroppedNotes) {
		rec.Status, rec.Claim = StatusIdle, nil
		return res, errors.Join(
			fmt.Errorf("%w: %s target gained unapproved OS-protected extended attribute since run %s", ErrPlanChanged, rec.Unit, rec.RunID),
			l.withJournal(bk, func() error { return e.writeRecord(rec) }))
	}
	// Compare digests using the explicit digest kind recorded in the intent
	// record (never guessing from string shape).
	switch rec.PlanDigestKind {
	case PlanDigestCanonical:
		if finalised.Digest != rec.PlanDigest {
			rec.Status, rec.Claim = StatusIdle, nil
			return res, errors.Join(
				fmt.Errorf("%w: %s plan %s, run %s had %s", ErrPlanChanged, rec.Unit, finalised.Digest, rec.RunID, rec.PlanDigest),
				l.withJournal(bk, func() error { return e.writeRecord(rec) }))
		}
		p = finalised
	case PlanDigestVerbatim:
		if p.Digest == "" || p.Digest != rec.PlanDigest {
			rec.Status, rec.Claim = StatusIdle, nil
			return res, errors.Join(
				fmt.Errorf("%w: %s plan %s, run %s had %s", ErrPlanChanged, rec.Unit, p.Digest, rec.RunID, rec.PlanDigest),
				l.withJournal(bk, func() error { return e.writeRecord(rec) }))
		}
	default:
		// Backward compatibility for v1 records written before plan_digest_kind
		// existed: accept either a canonical match or a verbatim digest match.
		switch {
		case rec.Client:
			p.CannotUndo = finalised.CannotUndo
		case finalised.Digest == rec.PlanDigest:
			p = finalised
		case p.Digest != "" && p.Digest == rec.PlanDigest:
		default:
			rec.Status, rec.Claim = StatusIdle, nil
			return res, errors.Join(
				fmt.Errorf("%w: %s plan %s, run %s had %s", ErrPlanChanged, rec.Unit, finalised.Digest, rec.RunID, rec.PlanDigest),
				l.withJournal(bk, func() error { return e.writeRecord(rec) }))
		}
	}
	// Re-verify any stale dependencies before reapplying (EPC-005 AC-3). A mark of the
	// unit itself waits for the check at the end of its own apply.
	var staleDeps []contract.UnitID
	var curIdx *unitIndex
	if err := l.withJournal(ctx, func() error {
		var ierr error
		curIdx, ierr = e.readUnitIndex()
		if ierr != nil {
			return ierr
		}
		staleDeps = slices.DeleteFunc(curIdx.staleBlockers(desc.Unit, desc.DependsOn, e.catalogGraph("")),
			func(id contract.UnitID) bool { return id == desc.Unit })
		return nil
	}); err != nil {
		return res, err
	}
	if len(staleDeps) > 0 {
		if _, err := e.reverifyUnitsLocked(ctx, l, self, curIdx, staleDeps, resolve); err != nil {
			return res, fmt.Errorf("%w: re-verify before resume reapply: %w", ErrStaleDependant, err)
		}
		// A dependency that still waits keeps the apply out, as for every other apply.
		if err := l.withJournal(ctx, func() error {
			return e.checkStaleBlockersLocked(desc.Unit, desc.DependsOn)
		}); err != nil {
			return res, err
		}
	}
	if err := e.runApply(ctx, l, self, u, desc, p, nil); err != nil {
		return res, err
	}
	res.Action = ResumeReapplied
	return res, nil
}

func (e *Engine) closeRecovery(ctx context.Context, l *locks, rec *Record) error {
	rec.Status, rec.Claim = StatusIdle, nil
	if err := l.withJournal(ctx, func() error { return e.writeRecord(rec) }); err != nil {
		return e.notRecorded(rec, err)
	}
	e.fault(PointIdle)
	return nil
}

// reapplyRoot reuses the durable approval after restore. Both locks protect
// validation against another kit operation, and only the verified in-memory
// bytes are passed to the unit.
func (e *Engine) reapplyRoot(ctx context.Context, l *locks, self platform.ProcessIdentity, rec *Record, o ResumeOptions) error {
	var u RootUnit
	var p contract.Plan
	var desc contract.Description
	err := l.withJournal(ctx, func() error {
		if o.ResolveRootUnit == nil {
			return fmt.Errorf("%w: no root unit resolver for %s", ErrRecoveryPending, rec.Unit)
		}
		var err error
		u, err = o.ResolveRootUnit(ctx, rec.Unit)
		if err != nil {
			return fmt.Errorf("resolve %s for reapply: %w", rec.Unit, err)
		}
		desc, err = u.Describe(ctx)
		if err != nil {
			return fmt.Errorf("describe %s: %w", u.ID(), err)
		}
		if u.ID() != rec.Unit || desc.Unit != rec.Unit {
			return ErrUnitMismatch
		}
		staged, err := e.readRootBundle(rec.PlanDigest)
		if err != nil {
			return err
		}
		p = staged.Plan
		digest, err := planDigest(p)
		if err != nil || digest != rec.PlanDigest || p.Digest != rec.PlanDigest || p.Unit != rec.Unit {
			return ErrRootInputsChanged
		}
		p, err = e.checkRootInputs(ctx, u, desc, p, staged, rec.RootApproval)
		if err != nil {
			return err
		}
		desc, err = u.Describe(ctx)
		if err != nil {
			return fmt.Errorf("describe %s after preconditions: %w", u.ID(), err)
		}
		if desc.Unit != rec.Unit || desc.Scope != contract.ScopeRoot {
			return ErrRootInputsChanged
		}
		// A unit that this one needs and that still waits keeps the apply out, as for
		// every other apply. The engine cannot check it here, because setting it again
		// would need an approval of its own. A person checks it.
		return e.checkStaleBlockersLocked(desc.Unit, desc.DependsOn)
	})
	if err != nil {
		return errors.Join(err, e.dropClaim(context.WithoutCancel(ctx), l, rec.RunID, self))
	}
	return e.runApply(ctx, l, self, u, desc, p, rec.RootApproval)
}

// resumeRootRevert resumes an interrupted root revert toward its target without
// ever restoring or reapplying the reverted apply (SPC-001 lines 192-199).
func (e *Engine) resumeRootRevert(ctx context.Context, l *locks, self platform.ProcessIdentity, rec *Record, o ResumeOptions) error {
	var ru RootRevertUnit
	var p contract.Plan
	var desc contract.Description
	var targetReceipt contract.Receipt
	err := l.withJournal(ctx, func() error {
		if rec.RootApproval == nil {
			return ErrRootApprovalRequired
		}
		if o.ResolveRootUnit == nil {
			return fmt.Errorf("%w: no root unit resolver for %s", ErrRecoveryPending, rec.Unit)
		}
		u, err := o.ResolveRootUnit(ctx, rec.Unit)
		if err != nil {
			return fmt.Errorf("resolve %s for revert resume: %w", rec.Unit, err)
		}
		var ok bool
		ru, ok = u.(RootRevertUnit)
		if !ok {
			return fmt.Errorf("%w: %s does not support root revert resume", ErrRecoveryPending, rec.Unit)
		}
		desc, err = ru.Describe(ctx)
		if err != nil {
			return fmt.Errorf("describe %s: %w", ru.ID(), err)
		}
		if ru.ID() != rec.Unit || desc.Unit != rec.Unit {
			return ErrUnitMismatch
		}
		staged, err := e.readRootBundle(rec.PlanDigest)
		if err != nil {
			return err
		}
		p = staged.Plan
		digest, err := planDigest(p)
		if err != nil || digest != rec.PlanDigest || p.Digest != rec.PlanDigest || p.Unit != rec.Unit {
			return ErrRootInputsChanged
		}
		p, targetReceipt, err = e.checkRootRevertInputs(ctx, ru, desc, p, staged, rec.RootApproval, true, rec.CompletedSteps)
		if err != nil {
			return err
		}
		desc, err = ru.Describe(ctx)
		if err != nil {
			return fmt.Errorf("describe %s after revert resume preconditions: %w", ru.ID(), err)
		}
		if desc.Unit != rec.Unit || desc.Scope != contract.ScopeRoot {
			return ErrRootInputsChanged
		}
		return nil
	})
	if err != nil {
		return errors.Join(err, e.dropClaim(context.WithoutCancel(ctx), l, rec.RunID, self))
	}
	return e.executeRevert(ctx, l, self, rec, ru, desc, p, targetReceipt, rec.RootApproval, false)
}
