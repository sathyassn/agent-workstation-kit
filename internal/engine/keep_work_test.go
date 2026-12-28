package engine_test

import (
	"context"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

const (
	outerBox contract.StateKey = "/outer"
	innerBox contract.StateKey = "/outer/inner"
	boxValue                   = "box"
)

// boxes is a provider with one box in another. A box can hold a person's work.
type boxes struct {
	*contracttest.FakeStateProvider
	work contract.StateKey
}

func (b *boxes) KeepReason(_ context.Context, key contract.StateKey, _ contract.State, gone []contract.StateKey) (string, error) {
	if key == b.work {
		return "it holds work", nil
	}
	if key == outerBox && !slices.Contains(gone, innerBox) {
		return "it holds the inner box", nil
	}
	return "", nil
}

// boxUnit makes both boxes.
type boxUnit struct{ provider *boxes }

func (boxUnit) ID() contract.UnitID { return contract.UnitWorkspace }

func (boxUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{Unit: contract.UnitWorkspace, Scope: contract.ScopeUser, OwnedStateKeys: []contract.StateKey{outerBox, innerBox}}, nil
}

func (boxUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: "boxes", Unit: contract.UnitWorkspace}, nil
}

func (u boxUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	for _, key := range []contract.StateKey{outerBox, innerBox} {
		if err := tx.SetState(ctx, u.provider, key, contract.State{Value: boxValue}); err != nil {
			return err
		}
	}
	return nil
}

func (boxUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: contract.UnitWorkspace, Outcome: contract.OutcomeVerified}, nil
}

func (boxUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }

func (boxUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: contract.UnitWorkspace}, nil
}

// An undo removes what the kit made, but not a setting that holds a person's
// work, nor what that setting is in. It names both, and does not refuse.
func TestUndoKeepsASettingThatHoldsWork(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		work         contract.StateKey
		outer, inner engine.TargetEffect
	}{
		"nothing in them":   {"", engine.EffectRemove, engine.EffectRemove},
		"work in the inner": {innerBox, engine.EffectKeep, engine.EffectKeep},
		"work in the outer": {outerBox, engine.EffectKeep, engine.EffectRemove},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			b := &boxes{FakeStateProvider: contracttest.NewFakeStateProvider("box", map[contract.StateKey]contract.State{outerBox: {}, innerBox: {}})}
			withBoxes := func(o *engine.Options) {
				o.Providers = map[contract.StateProviderName]contract.StateProvider{b.Name(): b}
			}
			open := func() *engine.Engine {
				e, _ := w.engine(t, w.options, withBoxes)
				return e
			}
			e, u := open(), boxUnit{b}
			p, err := e.Plan(t.Context(), u, contract.Inputs{})
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Apply(t.Context(), u, p); err != nil {
				t.Fatal(err)
			}
			b.work = tc.work
			res, err := undoWith(t, open())
			if err != nil {
				t.Fatal(err)
			}
			for key, want := range map[contract.StateKey]engine.TargetEffect{outerBox: tc.outer, innerBox: tc.inner} {
				i := slices.IndexFunc(res.Targets, func(r engine.RecoveryTarget) bool { return r.Target == "box:"+string(key) })
				if i < 0 || res.Targets[i].Effect != want || (want == engine.EffectKeep) != (res.Targets[i].Reason != "") {
					t.Errorf("%s: %+v, want %s", key, res.Targets, want)
				}
				left := boxValue
				if want == engine.EffectRemove {
					left = ""
				}
				if live, err := b.Read(t.Context(), key); err != nil || live.Value != left {
					t.Errorf("%s = %q (%v), want %q", key, live.Value, err, left)
				}
			}
			// What stayed is not from the kit any more, also when the work is gone.
			// A box that somebody made again since is not from the kit either.
			for _, work := range []contract.StateKey{tc.work, ""} {
				b.work = work
				if again, err := open().PlanUndo(t.Context()); err != nil || again.Action != engine.RecoveryNothing {
					t.Errorf("a second undo with work in %q = %+v, %v, want nothing to do", work, again, err)
				}
				for _, key := range []contract.StateKey{outerBox, innerBox} {
					if err := b.Write(t.Context(), key, contract.State{Value: boxValue}); err != nil {
						t.Fatal(err)
					}
				}
			}
			// The undo of a next run is not kept from its own work.
			for _, key := range []contract.StateKey{outerBox, innerBox} {
				if err := b.Write(t.Context(), key, contract.State{}); err != nil {
					t.Fatal(err)
				}
			}
			e = open()
			if p, err = e.Plan(t.Context(), u, contract.Inputs{}); err != nil {
				t.Fatal(err)
			}
			if err := e.Apply(t.Context(), u, p); err != nil {
				t.Fatal(err)
			}
			if _, err := undoWith(t, open()); err != nil {
				t.Fatal(err)
			}
			for _, key := range []contract.StateKey{outerBox, innerBox} {
				if live, err := b.Read(t.Context(), key); err != nil || live.Value != "" {
					t.Errorf("%s after the undo of the next run = %q, %v, want nothing", key, live.Value, err)
				}
			}
		})
	}
}
