package cli

import (
	"context"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
)

// TimerHost connects the safety timer to the administrator parts of one machine.
type TimerHost struct {
	// Options gives the timer what belongs to the machine: Dir, Job, Sessions and
	// Processes. It is called only with administrator rights.
	Options func(ctx context.Context) (safetytimer.Options, error)
	// Open opens the engine for u, or for no part when u is nil. set changes the
	// options of the engine and can be nil.
	Open func(ctx context.Context, u engine.RootUnit, set func(*engine.Options)) (*engine.Engine, error)
	// OptionsToRead is Options for a command that changes nothing. It creates no
	// folder, and returns nil when the timer has never run here.
	OptionsToRead func(ctx context.Context) (*safetytimer.Options, error)
	// OpenToRead and Fresh are those of RootParts.
	OpenToRead func(ctx context.Context, u engine.RootUnit) (*engine.Engine, error)
	Fresh      func() (bool, error)
	// Parts lists the administrator parts. A part that can shut a person out asks g
	// before its first change.
	Parts func(g guard.Guard) map[contract.UnitID]RootPart
}

// Connect returns the administrator parts with the safety timer around each change
// that can shut a person out. While the timer guards a change, no other one is
// made.
func (h TimerHost) Connect() RootParts {
	g := &timedParts{host: h}
	g.parts = h.Parts(g)
	r := RootParts{
		Open: func(ctx context.Context, u engine.RootUnit) (*engine.Engine, error) {
			return h.Open(ctx, u, func(o *engine.Options) { o.UnderLock = g.refuseWhileActive })
		},
		OpenGuarded: g.openGuarded, Timer: g.timer, Parts: g.parts,
		OpenToRead: h.OpenToRead, Fresh: h.Fresh,
	}
	if h.OptionsToRead != nil {
		r.TimerToRead = g.timerToRead
	}
	return r
}

// timedParts is the guard.Guard of the parts. It opens the timer for each
// question, because without administrator rights there is none to open.
type timedParts struct {
	host  TimerHost
	parts map[contract.UnitID]RootPart
}

var _ guard.Guard = (*timedParts)(nil)

func (g *timedParts) Apply(ctx context.Context, ways []guard.Way, change func(context.Context) error) (guard.Waiting, error) {
	t, err := g.timer(ctx)
	if err != nil {
		return guard.Waiting{}, err
	}
	w, err := t.ForParts().Apply(ctx, ways, change)
	if err != nil {
		return w, fmt.Errorf("change under the safety timer: %w", err)
	}
	return w, nil
}

func (g *timedParts) Guards(ctx context.Context, run contract.RunID) ([]guard.Way, error) {
	t, err := g.timer(ctx)
	if err != nil {
		return nil, err
	}
	ways, err := t.ForParts().Guards(ctx, run)
	if err != nil {
		return nil, fmt.Errorf("ways in of run %s: %w", run, err)
	}
	return ways, nil
}

func (g *timedParts) refuseWhileActive(ctx context.Context) error {
	t, err := g.timer(ctx)
	if err != nil {
		return err
	}
	if err := t.RefuseWhileActive(ctx); err != nil {
		return fmt.Errorf("before a change: %w", err)
	}
	return nil
}

func (g *timedParts) openGuarded(ctx context.Context, u engine.RootUnit, ways []guard.Way, waits func(guard.Waiting)) (*engine.Engine, error) {
	t, err := g.timer(ctx)
	if err != nil {
		return nil, err
	}
	return g.host.Open(ctx, u, func(o *engine.Options) {
		o.BeforeChange, o.UnderLock = t.Start, t.RefuseWhileActive
		o.Around = func(ctx context.Context, change func(context.Context) error) error {
			w, err := g.Apply(ctx, ways, change)
			if w.Run != "" {
				waits(w)
			}
			return err
		}
	})
}

// timer opens the safety timer. The engine that takes a change back has none of
// the hooks of the timer, because it works while the timer is active.
func (g *timedParts) timer(ctx context.Context) (*safetytimer.Timer, error) {
	o, err := g.host.Options(ctx)
	if err != nil {
		return nil, fmt.Errorf("set up the safety timer: %w", err)
	}
	journal, err := g.host.Open(ctx, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("open the journal for the safety timer: %w", err)
	}
	return g.connect(o, journal)
}

// timerToRead is timer for a command that only asks whether a change is guarded.
func (g *timedParts) timerToRead(ctx context.Context) (*safetytimer.Timer, error) {
	o, err := g.host.OptionsToRead(ctx)
	if err != nil {
		return nil, fmt.Errorf("look at the safety timer: %w", err)
	}
	if o == nil {
		return nil, nil
	}
	journal, err := g.host.OpenToRead(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("open the journal for the safety timer: %w", err)
	}
	return g.connect(*o, journal)
}

func (g *timedParts) connect(o safetytimer.Options, journal *engine.Engine) (*safetytimer.Timer, error) {
	o.Confirm, o.OpenRun = journal.ConfirmRun, journal.OpenGuardedRun
	o.Confirmed = func(_ context.Context, run contract.RunID) (bool, error) { return journal.RunConfirmed(run) }
	o.TakeBack = func(ctx context.Context, run contract.RunID) (engine.TakenBack, error) {
		eng := journal
		id, err := journal.RunUnit(run)
		if err != nil {
			return engine.TakenBack{}, fmt.Errorf("find the part of run %s: %w", run, err)
		}
		if id != "" {
			u, err := g.unit(id)
			if err != nil {
				return engine.TakenBack{}, err
			}
			if eng, err = g.host.Open(ctx, u, nil); err != nil {
				return engine.TakenBack{}, fmt.Errorf("open the journal for %s: %w", id, err)
			}
		}
		back, err := eng.TakeBack(ctx, run)
		if err != nil {
			return back, fmt.Errorf("take back run %s: %w", run, err)
		}
		return back, nil
	}
	o.Settle = func(ctx context.Context, _ contract.RunID, id contract.UnitID) error {
		u, err := g.unit(id)
		if err != nil {
			return err
		}
		if s, ok := u.(interface{ Settle(context.Context) error }); ok {
			if err := s.Settle(ctx); err != nil {
				return fmt.Errorf("after the take-back: %w", err)
			}
		}
		return nil
	}
	t, err := safetytimer.New(o)
	if err != nil {
		return nil, fmt.Errorf("open the safety timer: %w", err)
	}
	return t, nil
}

func (g *timedParts) unit(id contract.UnitID) (engine.RootUnit, error) {
	part, ok := g.parts[id]
	if !ok || part.New == nil {
		return nil, fmt.Errorf("this version of wskit does not have the part %s", id)
	}
	u, err := part.New()
	if err != nil {
		return nil, fmt.Errorf("set up %s: %w", id, err)
	}
	return u, nil
}
