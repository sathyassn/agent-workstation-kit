package guard_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/guard/guardtest"
)

type runTx struct {
	contract.Tx
	run contract.RunID
}

func (t runTx) RunID() contract.RunID { return t.run }

func TestRequire(t *testing.T) {
	t.Parallel()
	ways := []guard.Way{guard.PrivateNetworkSSH}
	tx := runTx{run: "run-1"}
	ctx := t.Context()

	timer := &guardtest.Timer{}
	if err := guard.Require(ctx, nil, nil, tx); err != nil {
		t.Errorf("a change that blocks no way needs a timer: %v", err)
	}
	for name, g := range map[string]guard.Guard{"no timer": nil, "outside Apply": timer} {
		if err := guard.Require(ctx, g, ways, tx); !errors.Is(err, guard.ErrNotGuarded) {
			t.Errorf("%s: %v, want %v", name, err, guard.ErrNotGuarded)
		}
	}
	change := func(ctx context.Context) error { return guard.Require(ctx, timer, ways, tx) }
	w, err := timer.Apply(ctx, ways, change)
	if err != nil || w.Run != "run-1" || w.Code == "" || !slices.Equal(w.Ways, ways) {
		t.Fatalf("Apply = %+v, %v", w, err)
	}
	for name, guarded := range map[string][]guard.Way{
		"another way":  {guard.RemoteDesktop},
		"one too many": {guard.PrivateNetworkSSH, guard.Console},
	} {
		if _, err := timer.Apply(ctx, guarded, change); !errors.Is(err, guard.ErrNotGuarded) {
			t.Errorf("a run that is guarded for %s: %v, want %v", name, err, guard.ErrNotGuarded)
		}
	}
	both := []guard.Way{guard.Console, guard.PrivateNetworkSSH}
	if _, err := timer.Apply(ctx, ways, func(ctx context.Context) error {
		return guard.Require(ctx, timer, both, tx)
	}); !errors.Is(err, guard.ErrNotGuarded) {
		t.Errorf("a run that is guarded for one of two ways: %v, want %v", err, guard.ErrNotGuarded)
	}
	if _, err := timer.Apply(ctx, []guard.Way{both[1], both[0]}, func(ctx context.Context) error {
		return guard.Require(ctx, timer, both, tx)
	}); err != nil {
		t.Errorf("the same ways in another order: %v", err)
	}
	timer.Off = true
	if _, err := timer.Apply(ctx, ways, change); !errors.Is(err, guard.ErrNotGuarded) {
		t.Errorf("a timer that did not start: %v, want %v", err, guard.ErrNotGuarded)
	}
}

func TestStandInTakesBackAndThenSettles(t *testing.T) {
	t.Parallel()
	var calls []string
	timer := &guardtest.Timer{
		TakeBack: func(_ context.Context, run contract.RunID) error {
			calls = append(calls, "take back "+string(run))
			return nil
		},
		Settle: func(context.Context) error {
			calls = append(calls, "settle")
			return nil
		},
	}
	ways := []guard.Way{guard.Console}
	ctx := t.Context()
	if _, err := timer.Apply(ctx, ways, func(ctx context.Context) error {
		return guard.Require(ctx, timer, ways, runTx{run: "run-2"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := timer.Expire(ctx); err != nil || !slices.Equal(calls, []string{"take back run-2", "settle"}) {
		t.Errorf("Expire = %v, calls %q", err, calls)
	}
	if err := timer.Confirm(); !errors.Is(err, guardtest.ErrNothingWaits) {
		t.Errorf("Confirm after the end = %v", err)
	}
}
