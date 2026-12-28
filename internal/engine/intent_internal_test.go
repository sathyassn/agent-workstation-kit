package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
)

// These tests cut a run off between a change and the note that it is made. What
// the change wrote is active and nobody confirmed it, so a take-back returns it.

// stepUnit does the steps of a test.
type stepUnit struct {
	oneFileUnit
	keys []contract.StateKey
	do   func(ctx context.Context, tx contract.Tx) error
}

func (u stepUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{Unit: u.ID(), Scope: contract.ScopeUser, OwnedPaths: []string{cutHeld}, OwnedStateKeys: u.keys}, nil
}

func (u stepUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return u.do(ctx, tx)
}

// applySteps applies do under a safety timer and reports whether it was cut off.
func (w *cutWorld) applySteps(t *testing.T, stop func(op, name string) bool, do func(ctx context.Context, tx contract.Tx) error, keys ...contract.StateKey) bool {
	t.Helper()
	return w.program(t, true, stop, func(e *Engine) {
		if err := e.Apply(t.Context(), stepUnit{keys: keys, do: do}, contract.Plan{ID: "p", Unit: contract.UnitShell, Digest: "d"}); err != nil {
			t.Fatal(err)
		}
	})
}

// takeBackAll is one take-back with its whole result.
func (w *cutWorld) takeBackAll(t *testing.T, stop func(op, name string) bool) (res TakenBack, wasCut bool) {
	t.Helper()
	wasCut = w.program(t, false, stop, func(e *Engine) {
		var err error
		if res, err = e.TakeBack(t.Context(), w.run); err != nil {
			t.Fatal(err)
		}
	})
	return res, wasCut
}

// wantCopy checks that the result names one saved copy, of target, with text.
func wantCopy(t *testing.T, res TakenBack, target, text string) {
	t.Helper()
	if len(res.Left) != 0 || len(res.Copies) != 1 || res.Copies[0].Target != target {
		t.Fatalf("result = %+v, want one copy of %s and nothing left", res, target)
	}
	if data, err := os.ReadFile(res.Copies[0].Copy); err != nil || string(data) != text {
		t.Fatalf("the copy holds %q, %v; want %q", data, err, text)
	}
}

// TestSameContentGoesBackWithACopy: a file with exactly the content that the run
// noted goes back, although a person put it there. A copy of it is named, also
// after a take-back that was cut off anywhere, and when it is asked for again.
func TestSameContentGoesBackWithACopy(t *testing.T) {
	t.Parallel()
	replace := func(t *testing.T, w *cutWorld) {
		t.Helper()
		w.put(t, "/etc/mine", cutNew, 0o600)
		// A new file can get the group of its folder. Only the number may differ.
		if err := os.Chown(w.path("/etc/mine"), -1, os.Getgid()); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(w.path("/etc/mine"), w.path(cutHeld)); err != nil {
			t.Fatal(err)
		}
	}
	for when, stop := range map[string]func(w *cutWorld) func(op, name string) bool{
		"before the write":    func(w *cutWorld) func(op, name string) bool { return w.noted },
		"after the write":     func(w *cutWorld) func(op, name string) bool { return w.renamed(cutHeld) },
		"after the whole run": nil,
	} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			for n := 1; ; n++ {
				w := newCutWorld(t)
				var at func(op, name string) bool
				if stop != nil {
					at = stop(w)
				}
				if w.apply(t, true, at) != (stop != nil) {
					t.Fatal("the run did not end as planned")
				}
				replace(t, w)
				_, wasCut := w.takeBackAll(t, nth(n))
				res, _ := w.takeBackAll(t, nil)
				wantCopy(t, res, cutHeld, cutNew)
				w.want(t, "after the take-back", nil)
				if !wasCut {
					return
				}
			}
		})
	}
}

// TestEarlierWriteGoesBack: the run has noted its second write of a file and was
// cut off before it. The first one is active.
func TestEarlierWriteGoesBack(t *testing.T) {
	t.Parallel()
	self := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	w := newCutWorld(t)
	temps := 0
	if !w.applySteps(t, func(op, at string) bool {
		if op == traceSync && w.lastNoted() == 2 {
			temps++
		}
		return temps == 1
	}, func(ctx context.Context, tx contract.Tx) error {
		return errors.Join(tx.WriteFile(ctx, cutHeld, []byte("first\n"), 0o600, self), tx.WriteFile(ctx, cutHeld, []byte("second\n"), 0o600, self))
	}) {
		t.Fatal("the run was not cut off")
	}
	if got := w.text(t, cutHeld); got != "first\n" {
		t.Fatalf("the file holds %q when the run was cut off", got)
	}
	res, _ := w.takeBackAll(t, nil)
	if got := w.text(t, cutHeld); got != cutOld || len(res.Left) != 0 || len(res.Copies) != 0 {
		t.Fatalf("the file holds %q, and the result is %+v", got, res)
	}
}

// lastNoted counts the states of cutHeld that the run has noted.
func (w *cutWorld) lastNoted() int {
	var r runAfter
	if found, err := readJSON(w.dir+"/journal/"+backupsDir+"/"+string(w.run)+"/"+afterFile, &r); err != nil || !found || len(r.Files) == 0 {
		return 0
	}
	return len(r.Files[0].States)
}

// cutSettings is a provider that ends the program directly after a write.
type cutSettings struct {
	*contracttest.FakeStateProvider
	before, after string // the values whose write ends the program
}

func (p *cutSettings) SavedValues(snapshot []byte) (map[contract.StateKey]string, error) {
	var states map[contract.StateKey]contract.State
	if err := json.Unmarshal(snapshot, &states); err != nil {
		return nil, err //nolint:wrapcheck // a stand-in passes the error on
	}
	out := map[contract.StateKey]string{}
	for k, s := range states {
		out[k] = s.Value
	}
	return out, nil
}

func (p *cutSettings) SetCommand(contract.StateKey, contract.State) string { return "" }

func (p *cutSettings) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if want.Value == p.before {
		panic(cut{})
	}
	if err := p.FakeStateProvider.Write(ctx, key, want); err != nil {
		return err //nolint:wrapcheck // a stand-in passes the error on
	}
	if want.Value == p.after {
		panic(cut{})
	}
	return nil
}

// TestSettingOfARunCutOffGoesBack: a setting that the run wrote, or was about to
// write, goes back, and its value is saved. Any other value is a person's.
func TestSettingOfARunCutOffGoesBack(t *testing.T) {
	t.Parallel()
	const key, label = contract.StateKey("lab.setting"), "lab:lab.setting"
	for name, tc := range map[string]struct {
		before, after string
		person        string
		found         string // what the take-back finds
		stays         bool
	}{
		"after the write":              {after: "1", found: "1"},
		"before the second write":      {before: "2", found: "1"},
		"after the second write":       {after: "2", found: "2"},
		"a person wrote another value": {after: "1", person: "own", found: "own", stays: true},
		"a person wrote the same":      {before: "1", person: "1", found: "1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := &cutSettings{
				FakeStateProvider: contracttest.NewFakeStateProvider("lab", map[contract.StateKey]contract.State{key: {Value: "0"}}),
				before:            tc.before, after: tc.after,
			}
			w := newCutWorld(t)
			w.providers = map[contract.StateProviderName]contract.StateProvider{"lab": p}
			if !w.applySteps(t, nil, func(ctx context.Context, tx contract.Tx) error {
				return errors.Join(tx.SetState(ctx, p, key, contract.State{Value: "1"}), tx.SetState(ctx, p, key, contract.State{Value: "2"}))
			}, key) {
				t.Fatal("the run was not cut off")
			}
			p.before, p.after = "", ""
			if tc.person != "" {
				if err := p.Write(t.Context(), key, contract.State{Value: tc.person}); err != nil {
					t.Fatal(err)
				}
			}
			if now, err := p.Read(t.Context(), key); err != nil || now.Value != tc.found {
				t.Fatalf("the take-back finds %q, %v", now.Value, err)
			}
			res, _ := w.takeBackAll(t, nil)
			now, err := p.Read(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			if tc.stays {
				if now.Value != tc.found || !slices.ContainsFunc(res.Left, func(l RecoveryTarget) bool { return l.Target == label }) {
					t.Fatalf("the setting is %q, and the result is %+v", now.Value, res)
				}
				return
			}
			if now.Value != "0" {
				t.Fatalf("the setting is %q", now.Value)
			}
			wantCopy(t, res, label, tc.found)
		})
	}
}
