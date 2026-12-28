package engine

import (
	"context"
	"fmt"
	"slices"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// AfterRestore says that the change of Cause failed and was put back. Otherwise Cause
// was undone.
func (s StaleUnit) AfterRestore() bool { return s.Reason == staleReasonRestore }

// StaleBlockers returns the applied units with a stale mark that an apply of unit waits
// for, in the order in which to check them: what a unit depends on comes before it. unit
// itself is one of them when it has a mark. It only reads.
func (e *Engine) StaleBlockers(unit contract.UnitID) ([]StaleUnit, error) {
	idx, err := e.readUnitIndex()
	if err != nil {
		return nil, err
	}
	return e.staleInOrder(idx, unit, nil)
}

func (e *Engine) staleInOrder(idx *unitIndex, unit contract.UnitID, deps []contract.UnitID) ([]StaleUnit, error) {
	catalog := e.catalogGraph("")
	ids, err := dependencyOrder(idx, idx.staleBlockers(unit, deps, catalog), catalog)
	if err != nil {
		return nil, err
	}
	out := make([]StaleUnit, 0, len(ids))
	for _, id := range ids {
		out = append(out, *idx.markOf(id))
	}
	return out, nil
}

// markOf returns the stale mark of the unit, and nil without one.
func (idx *unitIndex) markOf(id contract.UnitID) *StaleUnit {
	en := idx.find(id)
	if en == nil || en.Stale == nil {
		return nil
	}
	return &StaleUnit{Unit: id, Cause: en.Stale.Cause, CauseRunID: en.Stale.CauseRunID, MarkedAt: en.Stale.MarkedAt, Reason: en.Stale.Reason}
}

// CheckAfterApply sets the whole look at a unit that has a stale mark of its own. It runs at
// the end of an apply with this engine, also of one that a resume makes again, and in
// ReverifyStale, while the execution lock is held. partial says that the check of the unit
// itself could not look at everything. It returns true only when it looked at everything and
// found it in order. An apply counts all the same. Without it the mark stays, and only
// CheckStale takes it away.
func (e *Engine) CheckAfterApply(check func(ctx context.Context, mark StaleUnit, partial bool) bool) {
	e.afterApply = check
}

// wholeLook decides whether an apply, a resume or ReverifyStale may take the mark away. In
// doubt it stays: after a partial check, without a look, after one that is not good, and
// when somebody cut it off. A mark too many costs a person one check. With one too few,
// nobody learns that the unit was never checked.
func (e *Engine) wholeLook(ctx context.Context, mark StaleUnit, partial bool) bool {
	return e.afterApply != nil && e.afterApply(ctx, mark, partial) && !partial && ctx.Err() == nil
}

// checkOwnMark ends an apply of a unit that waits for a check itself. The mark goes away
// only when the check saw everything and found it in order. A change under the safety timer
// keeps it, because the timer can still take that change back. The caller holds the host
// lock.
func (e *Engine) checkOwnMark(ctx context.Context, l *locks, unit contract.UnitID, partial bool) error {
	if e.opts.BeforeChange != nil {
		return nil
	}
	bk := context.WithoutCancel(ctx) // the apply is finished
	var mark *StaleUnit
	if err := l.withJournal(bk, func() error {
		idx, err := e.readUnitIndex()
		if err == nil {
			mark = idx.markOf(unit)
		}
		return err
	}); err != nil {
		return fmt.Errorf("%s is applied, but wskit cannot read whether it waits for a check: %w", unit, err)
	}
	if mark == nil || !e.wholeLook(ctx, *mark, partial) {
		return nil
	}
	if _, err := e.clearMark(bk, l, *mark); err != nil {
		return fmt.Errorf("%s is applied and checked, but it still waits for a check: %w", unit, err)
	}
	return nil
}

// isPartial says that the check could not look at everything.
func isPartial(res contract.Result) bool {
	return slices.ContainsFunc(res.Checks, func(c contract.CheckResult) bool { return c.Partial })
}

// staleBefore returns what StaleBlockers does for the unit of desc. The caller holds the
// host lock.
func (e *Engine) staleBefore(ctx context.Context, l *locks, desc contract.Description) (waiting []StaleUnit, err error) {
	err = l.withJournal(ctx, func() error {
		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		waiting, err = e.staleInOrder(idx, desc.Unit, desc.DependsOn)
		return err
	})
	return waiting, err
}

// clearMark takes the mark away. cleared is false when the unit does not have this mark any
// more, because another process changed it: the check was not about the new one.
func (e *Engine) clearMark(ctx context.Context, l *locks, mark StaleUnit) (cleared bool, err error) {
	err = l.withJournal(ctx, func() error {
		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		if now := idx.markOf(mark.Unit); now == nil || now.CauseRunID != mark.CauseRunID {
			return nil
		}
		idx.find(mark.Unit).Stale, cleared = nil, true
		return e.writeUnitIndex(idx)
	})
	return cleared && err == nil, err
}

// UndoneDependencies returns the units that unit depends on, directly or not, and that
// were applied here once and are not any more. It only reads.
func (e *Engine) UndoneDependencies(unit contract.UnitID) ([]contract.UnitID, error) {
	idx, err := e.readUnitIndex()
	if err != nil {
		return nil, err
	}
	catalog := e.catalogGraph("")
	seen, queue := map[contract.UnitID]bool{unit: true}, idx.effectiveDeps(unit, catalog)
	var out []contract.UnitID
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		if en := idx.find(id); en != nil && !en.applied() && !en.Unmanaged {
			out = append(out, id)
		}
		queue = append(queue, idx.effectiveDeps(id, catalog)...)
	}
	slices.Sort(out)
	return out, nil
}

// CheckStale takes the stale mark from u when check looked at everything and found it in
// order. It holds the execution lock for the whole check, so no other change of the kit
// runs beside it. The mark stays when check returns false or an error and when ctx ends.
// While a unit that u depends on has a mark, or a run is not closed, check does not run.
// cleared is false for a unit without a mark.
func (e *Engine) CheckStale(ctx context.Context, u contract.Unit, check func(context.Context) (bool, error)) (cleared bool, err error) {
	defer redactReturnedError(&err)
	desc, err := u.Describe(ctx)
	if err != nil {
		return false, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	if desc.Unit != u.ID() {
		return false, fmt.Errorf("%w: unit %q, description %q", ErrUnitMismatch, u.ID(), desc.Unit)
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return false, err
	}
	defer l.releaseHost()
	var rec *Record
	var waiting []StaleUnit
	if err := l.withJournal(ctx, func() error {
		if rec, err = e.readRecord(); err != nil || rec.unfinished() {
			return err
		}
		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		waiting, err = e.staleInOrder(idx, desc.Unit, desc.DependsOn)
		return err
	}); err != nil {
		return false, err
	}
	switch {
	case rec.unfinished():
		return false, e.blockedBy(ctx, rec)
	case !slices.ContainsFunc(waiting, func(s StaleUnit) bool { return s.Unit == desc.Unit }):
		return false, nil
	case len(waiting) > 1:
		return false, fmt.Errorf("%w: %s comes before %s", ErrStaleDependant, waiting[0].Unit, desc.Unit)
	}
	good, err := false, ctx.Err()
	if err == nil {
		good, err = check(ctx)
	}
	if err == nil {
		err = ctx.Err() // a check that was cut off proves nothing
	}
	if err != nil {
		return false, fmt.Errorf("check %s: %w", desc.Unit, err)
	}
	if !good {
		return false, nil
	}
	return e.clearMark(ctx, l, waiting[0])
}
