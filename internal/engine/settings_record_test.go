package engine

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
)

// refusingProvider fails each write while refuse is set.
type refusingProvider struct {
	*contracttest.FakeStateProvider
	refuse error
}

func (p *refusingProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if p.refuse != nil {
		return p.refuse
	}
	return p.FakeStateProvider.Write(ctx, key, want) //nolint:wrapcheck // a stand-in passes the error on
}

// interruptedProvider changes a key and then reports a failure, as gsettings can.
// Before the failure a person changes the settings in person.
type interruptedProvider struct {
	*contracttest.FakeStateProvider
	err    error
	person map[contract.StateKey]string
}

func (p *interruptedProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if err := p.FakeStateProvider.Write(ctx, key, want); err != nil {
		return err //nolint:wrapcheck // a stand-in passes the error on
	}
	for key, value := range p.person {
		if err := p.FakeStateProvider.Write(ctx, key, contract.State{Value: value}); err != nil {
			return err //nolint:wrapcheck // a stand-in passes the error on
		}
	}
	p.person = nil
	return p.err
}

// A failed write gives only its own key the earlier value again. What a person
// set in the meantime stays, for another key of the provider and for this one.
func TestFailedSettingWriteKeepsAPersonsSettings(t *testing.T) {
	const (
		key   = contract.StateKey("lab.setting")
		other = contract.StateKey("lab.other")
	)
	failed := errors.New("reported a failure")
	for _, tc := range []struct {
		name   string
		person map[contract.StateKey]string
		// key and other are the values afterwards.
		key, other string
		edited     bool
		listed     []string
	}{
		{name: "nobody", key: "0", other: "0"},
		{name: "another key", person: map[contract.StateKey]string{other: "own"}, key: "0", other: "own"},
		{name: "the same key", person: map[contract.StateKey]string{key: "own"}, key: "own", other: "0", edited: true, listed: []string{"0", "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &interruptedProvider{
				FakeStateProvider: contracttest.NewFakeStateProvider("lab", map[contract.StateKey]contract.State{key: {Value: "0"}, other: {Value: "0"}}),
				err:               failed, person: tc.person,
			}
			tx := newContractTestEngineTx(t, contract.Description{
				Unit: contract.UnitShell, Scope: contract.ScopeUser, OwnedStateKeys: []contract.StateKey{key, other},
			})
			err := tx.SetState(t.Context(), p, key, contract.State{Value: "1"})
			if !errors.Is(err, failed) || errors.Is(err, errEditedMeanwhile) != tc.edited || errors.Is(err, ErrStateRestoreFailed) {
				t.Errorf("the failed write = %v, want the failure, and a change by somebody else: %v", err, tc.edited)
			}
			for k, want := range map[contract.StateKey]string{key: tc.key, other: tc.other} {
				if live, err := p.Read(t.Context(), k); err != nil || live.Value != want {
					t.Errorf("%s = %q (%v), want %q", k, live.Value, err, want)
				}
			}
			a, err := tx.e.loadAfter(tx.m.RunID)
			if err != nil {
				t.Fatal(err)
			}
			var listed []string
			for _, s := range a.Settings {
				listed = append(listed, s.Values...)
				if s.Placed {
					t.Errorf("%s counts as the run's own work after a failed write", s.label())
				}
			}
			if !slices.Equal(listed, tc.listed) {
				t.Errorf("recorded values = %v, want %v", listed, tc.listed)
			}
		})
	}
}

// A step back to a restore point lists its settings too. When it was cut off,
// its next try goes back to the state before the step by this list.
func TestRevertStepListsItsSettings(t *testing.T) {
	const key = contract.StateKey("lab.setting")
	p := contracttest.NewFakeStateProvider("lab", map[contract.StateKey]contract.State{key: {Value: "0"}})
	tx := newContractTestEngineTx(t, contract.Description{
		Unit: contract.UnitShell, Scope: contract.ScopeUser, OwnedStateKeys: []contract.StateKey{key},
	})
	tx.staged = true
	if err := tx.SetState(t.Context(), p, key, contract.State{Value: "1"}); err != nil {
		t.Fatal(err)
	}
	a, err := tx.e.loadAfter(tx.m.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Settings) != 1 || !slices.Equal(a.Settings[0].Values, []string{"0", "1"}) || !a.Settings[0].Placed {
		t.Fatalf("recorded settings = %+v, want 0 and 1, and that 1 is in place", a.Settings)
	}
}

// A setting whose write failed has its earlier value again. The record must say
// so, or a second try takes that value for somebody's change.
func TestFailedSettingWriteLeavesTheRecord(t *testing.T) {
	const key = contract.StateKey("lab.setting")
	refused := errors.New("refused")
	p := &refusingProvider{FakeStateProvider: contracttest.NewFakeStateProvider("lab", map[contract.StateKey]contract.State{key: {Value: "0"}})}
	tx := newContractTestEngineTx(t, contract.Description{
		Unit: contract.UnitShell, Scope: contract.ScopeUser, OwnedStateKeys: []contract.StateKey{key},
	})
	set := func(value string, refuse, want error) {
		t.Helper()
		p.refuse = refuse
		if err := tx.SetState(t.Context(), p, key, contract.State{Value: value}); !errors.Is(err, want) {
			t.Fatalf("set %q = %v, want %v", value, err, want)
		}
	}
	recorded := func(want ...string) {
		t.Helper()
		a, err := tx.e.loadAfter(tx.m.RunID)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		if len(a.Settings) > 0 {
			got = a.Settings[0].Values
		}
		if !slices.Equal(got, want) {
			t.Fatalf("recorded values = %v, want %v", got, want)
		}
	}
	set("1", refused, refused)
	recorded()
	set("1", nil, nil)
	set("2", refused, refused)
	recorded("0", "1")
	set("2", nil, nil)
	recorded("0", "1", "2")

	// Somebody's change is still noticed.
	if err := p.FakeStateProvider.Write(t.Context(), key, contract.State{Value: "own"}); err != nil {
		t.Fatal(err)
	}
	set("3", nil, errEditedMeanwhile)
}
