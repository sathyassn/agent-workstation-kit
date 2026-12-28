package engine_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

var errInUse = errors.New("somebody works with it")

// orderProvider takes an instruction and not a value: after "make it" it reads
// "it is there". It goes back only as a whole.
type orderProvider struct {
	made, inUse bool
	// fail makes a write fail after it has made the thing.
	fail error
}

func (p *orderProvider) RestoresOnlyItsOwnWork() {}

func (p *orderProvider) Name() contract.StateProviderName { return contract.ProviderHostname }

func (p *orderProvider) Read(context.Context, contract.StateKey) (contract.State, error) {
	if p.made {
		return contract.State{Value: "it is there"}, nil
	}
	return contract.State{Value: testOrigHostname}, nil
}

func (p *orderProvider) Write(context.Context, contract.StateKey, contract.State) error {
	p.made = true
	return p.fail
}

func (p *orderProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	now, err := p.Read(ctx, "")
	return contract.Snapshot{Provider: p.Name(), Data: []byte(now.Value)}, err
}

func (p *orderProvider) Restore(_ context.Context, s contract.Snapshot) error {
	if p.inUse {
		return errInUse
	}
	p.made = string(s.Data) != testOrigHostname
	return nil
}

func TestRollbackOfAProviderThatTakesInstructions(t *testing.T) {
	failed := errors.New("failed halfway")
	for _, tc := range []struct {
		name string
		prov *orderProvider
		want error
	}{
		{name: "the check fails", prov: &orderProvider{}, want: engine.ErrApplyFailed},
		{name: "the write fails halfway", prov: &orderProvider{fail: failed}, want: failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			e, _ := w.engine(t, func(o *engine.Options) {
				o.Providers = map[contract.StateProviderName]contract.StateProvider{contract.ProviderHostname: tc.prov}
			})
			u := &testUnit{root: w.root, hostProv: tc.prov, verifyOutcome: contract.OutcomeFailed}
			err := e.Apply(t.Context(), u, testPlan())
			if !errors.Is(err, tc.want) || errors.Is(err, engine.ErrRestoreFailed) || errors.Is(err, engine.ErrFilesLeft) {
				t.Errorf("apply = %v, want %v and a full rollback", err, tc.want)
			}
			if tc.prov.made {
				t.Error("the rollback left what the run made")
			}
			w.assertState(t, originalState(), "after the rollback")
			if rec := w.record(t); rec.Status != engine.StatusIdle {
				t.Errorf("the run is still %s", rec.Status)
			}
		})
	}
}

// keepingProvider lets what the run made stay, as the provider of the accounts can.
type keepingProvider struct{ orderProvider }

func (p *keepingProvider) Restore(context.Context, contract.Snapshot) error {
	return &platform.KeptError{Kept: []string{"The new account alice stays."}}
}

// A step after the accounts can fail too. Then the run is open, and nothing says that it is
// closed. The next restore says it, when it is true.
func TestARestoreThatFailsAfterAnAccountStaysIsNotCalledClosed(t *testing.T) {
	const closed = "the run is closed, but this stays:\n  The new account alice stays."
	w := newWorld(t)
	prov, refused := &keepingProvider{}, errors.New("configuration refused")
	options := func(o *engine.Options) {
		o.Providers = map[contract.StateProviderName]contract.StateProvider{contract.ProviderHostname: prov}
		o.Validators = []engine.RestoreValidator{engine.NewValidator("test-check", func(context.Context) error { return refused })}
	}
	e, self := w.engine(t, options)
	u := &testUnit{root: w.root, hostProv: prov, verifyOutcome: contract.OutcomeFailed}
	err := e.Apply(t.Context(), u, testPlan())
	assertExit(t, "the rollback", err, contract.ExitRecoveryBlocks)
	if !errors.Is(err, refused) || strings.Contains(err.Error(), "is closed") || strings.Contains(err.Error(), "is put back") {
		t.Errorf("apply = %v, want the failed check and nothing about a closed run", err)
	}
	if rec := w.record(t); rec.Status != engine.StatusRestoring {
		t.Errorf("the run is %s, want it open", rec.Status)
	}

	w.table.Kill(self)
	refused = nil
	next, _ := w.engine(t, options)
	if _, err := next.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true}); err == nil || !strings.Contains(err.Error(), closed) {
		t.Errorf("the next restore = %v, want %q", err, closed)
	}
	if rec := w.record(t); rec.Status != engine.StatusIdle {
		t.Errorf("the run is still %s", rec.Status)
	}
}

// What somebody works with stays and the run stays open. The put-back by hand
// cannot return such a thing, so it says so and must not close the run.
func TestRollbackKeepsWhatSomebodyWorksWith(t *testing.T) {
	w := newWorld(t)
	prov := &orderProvider{inUse: true}
	providers := func(o *engine.Options) {
		o.Providers = map[contract.StateProviderName]contract.StateProvider{contract.ProviderHostname: prov}
	}
	e, self := w.engine(t, providers)
	u := &testUnit{root: w.root, hostProv: prov, verifyOutcome: contract.OutcomeFailed}
	err := e.Apply(t.Context(), u, testPlan())
	assertExit(t, "the rollback", err, contract.ExitRecoveryBlocks)
	if !errors.Is(err, errInUse) || !prov.made {
		t.Fatalf("apply = %v, made %t; want the refusal and the thing kept", err, prov.made)
	}
	w.table.Kill(self)
	next, _ := w.engine(t, providers)
	if _, err := next.PlanPutBack(t.Context()); !errors.Is(err, engine.ErrRecordUnusable) || !strings.Contains(err.Error(), "a put-back cannot return that") {
		t.Errorf("the put-back = %v, want a refusal", err)
	}

	prov.inUse = false
	if _, err := next.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true}); err != nil {
		t.Fatal(err)
	}
	if prov.made {
		t.Error("the next restore left what the run made")
	}
	w.assertState(t, originalState(), "after the next restore")
}
