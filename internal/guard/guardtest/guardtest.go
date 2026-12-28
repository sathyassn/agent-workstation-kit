// Package guardtest is a stand-in for the safety timer in tests of the parts.
package guardtest

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
)

const (
	code        = "123456"
	confirmTime = 10 * time.Minute
)

// ErrNothingWaits reports that no change waits for a person.
var ErrNothingWaits = errors.New("guardtest: no change waits")

// Timer guards every change that runs in Apply. Its zero value is ready.
type Timer struct {
	// Off makes Guards say no, as for a timer that did not start.
	Off bool
	// TakeBack and Settle are what Expire calls, in this order. Either can be nil.
	TakeBack func(context.Context, contract.RunID) error
	Settle   func(context.Context) error

	mu      sync.Mutex
	active  bool
	ways    []guard.Way
	asked   []contract.RunID
	waiting guard.Waiting
}

var _ guard.Guard = (*Timer)(nil)

// Apply runs change and lets it wait. A change that asked for no run had nothing
// to do.
func (t *Timer) Apply(ctx context.Context, ways []guard.Way, change func(context.Context) error) (guard.Waiting, error) {
	t.mu.Lock()
	t.active, t.asked, t.ways = !t.Off, nil, slices.Clone(ways)
	t.mu.Unlock()
	err := change(ctx)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.active = false
	if err != nil || len(t.asked) == 0 {
		return guard.Waiting{}, err
	}
	t.waiting = guard.Waiting{
		Run: t.asked[len(t.asked)-1], Code: code, Ways: slices.Clone(ways), Left: confirmTime,
	}
	return t.waiting, nil
}

// Guards names the ways of Apply for every run inside it.
func (t *Timer) Guards(_ context.Context, run contract.RunID) ([]guard.Way, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.active {
		return nil, nil
	}
	t.asked = append(t.asked, run)
	return slices.Clone(t.ways), nil
}

// Waiting is the change that waits, or empty.
func (t *Timer) Waiting() guard.Waiting {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.waiting
}

// Confirm keeps the change that waits.
func (t *Timer) Confirm() error {
	_, err := t.end()
	return err
}

// Expire is what happens when nobody confirms.
func (t *Timer) Expire(ctx context.Context) error {
	w, err := t.end()
	if err != nil {
		return err
	}
	if t.TakeBack != nil {
		if err := t.TakeBack(ctx, w.Run); err != nil {
			return err
		}
	}
	if t.Settle != nil {
		return t.Settle(ctx)
	}
	return nil
}

func (t *Timer) end() (guard.Waiting, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.waiting
	t.waiting = guard.Waiting{}
	if w.Run == "" {
		return w, ErrNothingWaits
	}
	return w, nil
}
