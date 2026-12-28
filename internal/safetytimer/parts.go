package safetytimer

import (
	"context"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
)

// ForParts is the timer as the shared path and the parts see it.
func (t *Timer) ForParts() guard.Guard { return forParts{t} }

type forParts struct{ t *Timer }

// Apply makes the change under the timer.
func (p forParts) Apply(ctx context.Context, ways []guard.Way, change func(context.Context) error) (guard.Waiting, error) {
	s, err := p.t.Apply(ctx, ways, change)
	if s.Phase != PhaseWaiting {
		return guard.Waiting{}, err
	}
	left, clockErr := p.t.Remaining(ctx, s)
	if clockErr != nil {
		left = 0 // only for the message; the check reads the clock itself
	}
	return guard.Waiting{Run: s.Run, Unit: s.Unit, Code: s.Code, Ways: s.Ways, Left: left}, err
}

// Guards returns the ways in for the run that makes its change now.
func (p forParts) Guards(ctx context.Context, run contract.RunID) ([]guard.Way, error) {
	s, err := p.t.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("ask the safety timer: %w", err)
	}
	if s.Phase != PhaseChanging || s.Run != run {
		return nil, nil
	}
	return s.Ways, nil
}
