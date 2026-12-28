// Package guard is what a part needs from the safety timer. A part whose change
// can shut a person out names the ways in that it can block. The shared path
// then makes the change under the timer, and the part refuses a run that the
// timer does not guard.
//
// The timer puts the files and settings back when nobody confirms the change
// over a new connection. After that, the shared path calls Settle of the part,
// which checks the files and reloads the service. Settle can run again after it
// was cut off.
package guard

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// ErrNotGuarded reports a change that can shut a person out in a run without the
// safety timer.
var ErrNotGuarded = errors.New("this change can shut you out and the safety timer does not guard it, so nothing was changed")

// ErrActive reports a change while the timer guards another one.
var ErrActive = errors.New("the safety timer still guards another change")

// Way is a way in that a change can block. The values are those of the timer.
type Way string

// Ways in.
const (
	PrivateNetworkSSH Way = "private-network-ssh"
	RemoteDesktop     Way = "remote-desktop"
	Console           Way = "console"
)

// Waiting is a change that is made and waits for a person. Empty Run means that
// there was nothing to change.
type Waiting struct {
	Run  contract.RunID
	Unit contract.UnitID
	// Code is what the person types over a new connection.
	Code string
	Ways []Way
	// Left is the time until the timer puts everything back.
	Left time.Duration
}

// Guard is the safety timer as the shared path and the parts see it.
type Guard interface {
	// Apply makes change under the timer. A change that fails is taken back
	// before it returns. change must pass its context on.
	Apply(ctx context.Context, ways []Way, change func(context.Context) error) (Waiting, error)
	// Guards returns the ways in that the timer guards run for while run makes its
	// change. It returns none for every other run.
	Guards(ctx context.Context, run contract.RunID) ([]Way, error)
}

// SameWays reports whether a and b name the same ways in, in any order.
func SameWays(a, b []Way) bool {
	in := func(all []Way) func(Way) bool { return func(w Way) bool { return !slices.Contains(all, w) } }
	return !slices.ContainsFunc(a, in(b)) && !slices.ContainsFunc(b, in(a))
}

// Require is the first step of an apply and of an undo that can block ways. It
// returns ErrNotGuarded unless g guards the run of tx for exactly these ways. A
// way that is missing there would be blocked without a timer, and over a way too
// many a person could confirm a change that they did not test.
func Require(ctx context.Context, g Guard, ways []Way, tx contract.Tx) error {
	if len(ways) == 0 {
		return nil
	}
	run, ok := tx.(interface{ RunID() contract.RunID })
	if g == nil || !ok {
		return ErrNotGuarded
	}
	guarded, err := g.Guards(ctx, run.RunID())
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotGuarded, err)
	}
	switch {
	case len(guarded) == 0:
		return ErrNotGuarded
	case !SameWays(guarded, ways):
		return fmt.Errorf("%w: it guards %q, and the change can block %q", ErrNotGuarded, guarded, ways)
	}
	return nil
}
