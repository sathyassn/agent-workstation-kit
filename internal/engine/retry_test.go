package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// These tests cover a restore whose change fails for a passing reason, such as
// a full disk. The target is still the run's own work, so the next restore must
// finish it and must not take it for somebody's change.

// lockedProvider refuses to write the value back while locked is true.
type lockedProvider struct {
	contract.StateProvider
	back   string
	locked bool
	tries  int
}

func (p *lockedProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if p.locked && want.Value == p.back {
		p.tries++
		return errors.New("the setting is locked")
	}
	return p.StateProvider.Write(ctx, key, want) //nolint:wrapcheck // a stand-in passes the error on
}

func TestRecoveryFinishesASettingThatCouldNotGoBack(t *testing.T) {
	const own = "lab-person"
	for _, tc := range []struct {
		name string
		// person is what somebody sets between the two restores.
		person, want string
	}{
		{name: "nobody changed it", want: testOrigHostname},
		{name: "a person changed it", person: own, want: own},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			host := &lockedProvider{StateProvider: faultHostnameProvider(t, w), back: testOrigHostname, locked: true}
			providers := func(o *engine.Options) {
				o.Providers = map[contract.StateProviderName]contract.StateProvider{contract.ProviderHostname: host}
			}
			u := &testUnit{root: w.root, hostProv: host, verifyOutcome: contract.OutcomeFailed}
			e, self := w.engine(t, providers)
			err := e.Apply(t.Context(), u, testPlan())
			assertExit(t, "the first restore", err, contract.ExitRecoveryBlocks)
			if host.tries != 1 {
				t.Fatalf("%d writes were refused, want 1", host.tries)
			}
			w.table.Kill(self)
			host.locked = false
			if tc.person != "" {
				if err := host.Write(t.Context(), platform.HostnameKeyStatic, contract.State{Value: tc.person}); err != nil {
					t.Fatal(err)
				}
			}
			next, _ := w.engine(t, providers)
			_, err = next.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true})
			if left := errors.Is(err, engine.ErrFilesLeft); left != (tc.person != "") || !left && err != nil {
				t.Errorf("the next restore = %v, want the setting named only when a person changed it", err)
			}
			got, err := host.Read(t.Context(), platform.HostnameKeyStatic)
			if err != nil || got.Value != tc.want {
				t.Errorf("hostname = %q (%v), want %q", got.Value, err, tc.want)
			}
			w.assertState(t, originalState(), "after the next restore")
		})
	}
}

// readOnlyFolder takes the write permission of dir away and returns a function
// that gives it back.
func readOnlyFolder(t *testing.T, dir string) (end func()) {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // the read-only folder under test
		t.Fatal(err)
	}
	return func() {
		if err := os.Chmod(dir, info.Mode().Perm()); err != nil { //nolint:gosec // as it was
			t.Error(err)
		}
	}
}

func TestRecoveryFinishesAFileThatCouldNotGoBack(t *testing.T) {
	requireFaultInjection(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder modes")
	}
	w := newWorld(t)
	applied, rollback := map[string]*string{}, false
	var end func()
	u := &editUnit{testUnit: testUnit{root: w.root}, edit: func() error {
		applied, rollback = w.state(t), true
		return nil
	}}
	e, self := w.engine(t, func(o *engine.Options) {
		o.Fault = func(engine.Point) {
			if !rollback || end != nil {
				return
			}
			for _, f := range w.after(t, w.record(t).RunID).Files {
				if !f.Placed {
					end = readOnlyFolder(t, filepath.Dir(filepath.Join(w.root, pathA)))
					return
				}
			}
		}
	})
	err := e.Apply(t.Context(), u, testPlan())
	if end == nil {
		t.Fatal("the rollback did not come to a file")
	}
	end()
	assertExit(t, "the first restore", err, contract.ExitRecoveryBlocks)
	w.assertState(t, applied, "after the first restore")

	w.table.Kill(self)
	next, _ := w.engine(t)
	if _, err := next.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true}); err != nil {
		t.Errorf("the next restore: %v", err)
	}
	w.assertState(t, originalState(), "after the next restore")
}

func TestPutBackFinishesAFileThatCouldNotGoBack(t *testing.T) {
	requireFaultInjection(t)
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder modes")
	}
	t.Parallel()
	for _, name := range []string{".zshrc", wrapper} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			original := w.live(t)
			cutOffLate(t, w)
			applied := w.live(t)[name]
			var end func()
			w.fault = func(engine.Point) {
				if end == nil && !w.placed(t, w.path(name)) {
					end = readOnlyFolder(t, filepath.Dir(w.path(name)))
				}
			}
			_, err := w.putBackAndEnd(t)
			w.fault = nil
			if end == nil {
				t.Fatal("the put-back never came to this file")
			}
			end()
			assertExit(t, "the first put-back", err, contract.ExitRecoveryBlocks)
			if got := w.live(t)[name]; got != applied {
				t.Fatalf("%s = %q, want it unchanged", name, got)
			}
			if _, err := w.putBack(t); err != nil {
				t.Errorf("the next put-back: %v", err)
			}
			assertFiles(t, "after the next put-back", w.live(t), original)
			w.assertClosed(t, "after the next put-back")
		})
	}
}
