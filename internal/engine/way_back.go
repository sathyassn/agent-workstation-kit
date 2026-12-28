package engine

import (
	"context"
	"slices"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// WayBack is how the units of this journal differ from a point. Nothing in it says that
// anything was done.
type WayBack struct {
	Point RestorePoint
	// Undo are the units that were first applied after the point, in the order in which
	// they are undone. The undo of such a unit leads to the point.
	Undo []contract.UnitID
	// Again are units of the point that were applied again since, and Gone those that
	// were taken out. No undo leads them to the point.
	Again, Gone []contract.UnitID
}

// WayBack compares the units with the point id, a name or an alias. It changes nothing.
// The host lock keeps every other change out while ready asks whether one is open and
// while the units are compared. Its error ends the comparison. ready can be nil.
func (e *Engine) WayBack(ctx context.Context, id PointID, ready func(context.Context) error) (WayBack, error) {
	var way WayBack
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return way, err
	}
	defer l.releaseHost()
	if ready != nil {
		if err := ready(ctx); err != nil {
			return way, err
		}
	}
	err := l.withJournal(ctx, func() error {
		if err := e.refuseUnfinished(ctx); err != nil {
			return err
		}
		points, err := e.readPointsLocked()
		if err != nil {
			return err
		}
		point, err := resolvePointFromList(points, id)
		if err != nil {
			return err
		}
		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		way.Point = *point
		since, latest := map[contract.UnitID][]contract.RunID{}, map[contract.UnitID]time.Time{}
		for i := range idx.Units {
			en := &idx.Units[i]
			if !en.applied() || point.receiptsOf(en.Unit) != nil {
				continue
			}
			since[en.Unit] = en.Receipts
			for _, run := range en.Receipts {
				receipt, err := e.readReceipt(run)
				if err != nil {
					return err
				}
				if receipt != nil && receipt.Time.After(latest[en.Unit]) {
					latest[en.Unit] = receipt.Time
				}
			}
		}
		for _, was := range point.Units {
			switch en := idx.find(was.Unit); {
			case !en.applied():
				way.Gone = append(way.Gone, was.Unit)
			case !slices.Equal(en.Receipts, was.Receipts):
				way.Again = append(way.Again, was.Unit)
			}
		}
		way.Undo, err = orderRevertUnits(idx, since, latest, e.catalogGraph(""))
		return err
	})
	return way, err
}
