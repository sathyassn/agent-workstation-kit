package engine_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// These tests cover the rule for every interrupted run: what the journal does
// not prove as the kit's own finished work stays as it is and is named.

// cutOffApply ends an apply at point as a killed process would.
func cutOffApply(t *testing.T, w *placementWorld, hook bool, point engine.Point) {
	t.Helper()
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	w.fault = func(p engine.Point) {
		if p == point {
			panic(crashSentinel{})
		}
	}
	crashed := runCrashing(func() { _ = w.applyWith(t, e, hook) })
	w.fault = nil
	w.table.Kill(self)
	if !crashed {
		t.Fatalf("the apply did not reach %s", point)
	}
}

// A put-back creates a file that the run had removed, and is cut off. The
// person then deletes the file. The next put-back must not create it again.
func TestPutBackDoesNotRepeatAFileThatWasDeleted(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	const name = ".zprofile"
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	if _, err := os.Lstat(w.path(name)); err != nil {
		t.Fatal(err)
	}
	cutOffApply(t, w, false, engine.PointVerified)
	if _, err := os.Lstat(w.path(name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the apply did not remove the file: %v", err)
	}
	w.cutOffPutBack(t, func(engine.Point) bool {
		_, err := os.Lstat(w.path(name))
		return err == nil
	})
	if err := os.Remove(w.path(name)); err != nil {
		t.Fatal(err)
	}
	_, err := w.putBack(t)
	if _, live := w.live(t)[name]; live {
		t.Errorf("the put-back made the deleted file again")
	}
	assertExit(t, "the next put-back", err, contract.ExitDriftFound)
	if !strings.Contains(err.Error(), w.path(name)) {
		t.Errorf("the message does not name the file: %v", err)
	}
}

// An undo is about to remove a file and sees that the person has deleted it.
// It is cut off before it closes. The deletion is not the undo's work, so the
// put-back of the undo must not create the file.
func TestPutBackOfAnUndoKeepsADeletionThatItSaw(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	deleted := false
	w.fault = func(engine.Point) {
		if deleted {
			panic(crashSentinel{}) // the comparison came before this
		}
		if w.noted(wrapper) {
			deleted = true
			if err := os.Remove(w.path(wrapper)); err != nil {
				t.Error(err)
			}
		}
	}
	crashed := runCrashing(func() { _, _ = undoWith(t, e) })
	w.fault = nil
	w.table.Kill(self)
	if !crashed {
		t.Fatal("the undo was not cut off")
	}
	_, err := w.putBack(t)
	if _, live := w.live(t)[wrapper]; live {
		t.Errorf("the put-back made the deleted file again")
	}
	assertExit(t, "the put-back", err, contract.ExitDriftFound)
	if !strings.Contains(err.Error(), w.path(wrapper)) {
		t.Errorf("the message does not name the file: %v", err)
	}
}

// A rollback has put a setting back and is cut off. The person then changes the
// setting. The recovery by the engine must not write over it.
func TestRecoveryKeepsASettingThatChangedAfterItWasBack(t *testing.T) {
	w := newWorld(t)
	host := faultHostnameProvider(t, w)
	providers := func(o *engine.Options) {
		o.Providers = map[contract.StateProviderName]contract.StateProvider{contract.ProviderHostname: host}
	}
	requireFaultInjection(t)
	u := &testUnit{root: w.root, hostProv: host, verifyOutcome: contract.OutcomeFailed}
	e, self := w.engine(t, providers, func(o *engine.Options) { o.Fault = crashAt(engine.PointRestoreEntry) })
	if !runCrashing(func() { _ = e.Apply(t.Context(), u, testPlan()) }) {
		t.Fatal("the rollback did not put the setting back")
	}
	w.table.Kill(self)
	value := func() string {
		got, err := host.Read(t.Context(), platform.HostnameKeyStatic)
		if err != nil {
			t.Fatal(err)
		}
		return got.Value
	}
	if value() != testOrigHostname {
		t.Fatalf("hostname = %q, want it put back", value())
	}
	const own = "lab-person"
	if err := host.Write(t.Context(), platform.HostnameKeyStatic, contract.State{Value: own}); err != nil {
		t.Fatal(err)
	}
	next, _ := w.engine(t, providers)
	_, err := next.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true})
	if value() != own {
		t.Errorf("hostname = %q, the person's %q is lost", value(), own)
	}
	if !errors.Is(err, engine.ErrFilesLeft) || !strings.Contains(err.Error(), string(platform.HostnameKeyStatic)) {
		t.Errorf("err = %v, want the setting named", err)
	}
	w.assertState(t, originalState(), "after the recovery")
}

// A list of changes that lost one entry is still valid JSON.
func TestPutBackRefusesAListThatLostAnEntry(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	cutOffLate(t, w)
	change(t, w.journalFile(t, "after.json"), func(doc map[string]any) {
		list, _ := doc["files"].([]any)
		if len(list) < 2 {
			t.Fatalf("the run lists only %d files", len(list))
		}
		doc["files"] = list[1:]
	})
	assertUnusable(t, w, w.putBack)
}

// failingSync is an engine that cannot sync the folder of the wrapper while
// broken is true.
func (w *placementWorld) failingSync(t *testing.T, broken func() bool) *engine.Engine {
	t.Helper()
	e, _ := w.engine(t, w.options, func(o *engine.Options) {
		engine.SetFailSyncForTest(o, func(dir string) error {
			if dir == filepath.Dir(w.path(wrapper)) && broken() {
				return errors.New("the folder cannot be synced")
			}
			return nil
		})
	})
	return e
}

func (w *placementWorld) hasWrapper() bool {
	_, err := os.Lstat(w.path(wrapper))
	return err == nil
}

// An undo removes a file and cannot sync the folder. The next undo finds the
// file gone and has nothing to do there. It must not count the file as undone
// while a power cut could still bring it back.
func TestUndoAgainNeedsTheFolderSync(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	before := w.live(t)
	w.mustApply(t, true)
	e := w.failingSync(t, func() bool { return !w.hasWrapper() })
	if _, err := undoWith(t, e); err == nil || w.hasWrapper() {
		t.Fatalf("the first undo = %v; want the file removed and a failed sync", err)
	}
	if res, err := undoWith(t, e); err == nil {
		t.Fatalf("the second undo succeeded without the sync: %+v", res)
	}
	w.assertClosed(t, "after the second undo")
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, "after the third undo", w.live(t), before)
	if res, err := w.undo(t); err != nil || res.Action != engine.RecoveryNothing {
		t.Errorf("one more undo = %+v, %v; want nothing to do", res, err)
	}
}

// The same for an apply: the next one finds the file as it should be.
func TestApplyAgainNeedsTheFolderSync(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	e := w.failingSync(t, func() bool { return w.hasWrapper() })
	if err := w.applyWith(t, e, true); err == nil || !w.hasWrapper() {
		t.Fatalf("the first apply = %v; want the file written and a failed sync", err)
	}
	w.assertClosed(t, "after the first apply")
	was := w.live(t)
	if err := w.applyWith(t, e, true); err == nil {
		t.Fatal("the second apply succeeded without the sync")
	}
	assertFiles(t, "after the second apply", w.live(t), was)
	w.assertClosed(t, "after the second apply")
	w.mustApply(t, true)
}

// The sync of the folder fails after an undo replaced a file, and a power cut
// then takes the replacement back. The next undo must do it again.
func TestUndoCountsAFileOnlyAfterTheFolderSync(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	before := w.live(t)
	w.mustApply(t, true)
	applied, was := readFile(t, w.path(".zshrc")), stat(t, w.path(".zshrc"))
	failed := false
	e, _ := w.engine(t, w.options, func(o *engine.Options) {
		engine.SetFailSyncForTest(o, func(dir string) error {
			if failed || dir != w.home || readFile(t, w.path(".zshrc")) == applied {
				return nil
			}
			failed = true
			return errors.New("the folder cannot be synced")
		})
	})
	res, err := undoWith(t, e)
	if err == nil || !failed {
		t.Fatalf("undo = %+v, %v; want a failed sync", res, err)
	}
	if got := w.live(t)[".zshrc"]; got != before[".zshrc"] {
		t.Fatalf(".zshrc = %q, want it replaced already", got)
	}
	for _, target := range res.Targets {
		if target.Target == w.path(".zshrc") && target.Effect != engine.EffectRestore {
			t.Errorf(".zshrc is reported as %q, and it is in place", target.Effect)
		}
	}
	makeAgain(t, w.path(".zshrc"), applied, was)
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, "after the next undo", w.live(t), before)
}
