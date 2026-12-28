package engine_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// These tests cover a restore that is cut off and runs again, and what it may
// take for the kit's own on the second time.

// cutOffPutBack ends a put-back at the first boundary where reached is true,
// as a killed process would.
func (w *placementWorld) cutOffPutBack(t *testing.T, reached func(p engine.Point) bool) {
	t.Helper()
	w.fault = func(p engine.Point) {
		if reached(p) {
			panic(errCrash)
		}
	}
	self := w.table.Spawn()
	defer func() {
		w.fault = nil
		w.table.Kill(self)
		if r := recover(); r != errCrash { //nolint:errorlint // the exact value this test panics with
			t.Fatalf("the put-back ended with %v", r)
		}
	}()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	p, err := e.PlanPutBack(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = e.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
}

// placed reads whether the newest run has noted that path is its own finished
// work. A put-back takes that note away before it changes the file.
func (w *world) placed(t *testing.T, path string) bool {
	t.Helper()
	data, err := os.ReadFile(w.afterPath(w.record(t).RunID))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Files []struct {
			Path   string
			Placed bool
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for _, f := range doc.Files {
		if f.Path == path {
			return f.Placed
		}
	}
	return false
}

// A file that is there again after the put-back removed or replaced it is
// somebody's, also when it equals what the kit had written.
func TestPutBackLeavesAFileThatIsThereAgain(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	for _, name := range []string{wrapper, ".zshrc"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			want := w.live(t)
			cutOffLate(t, w)
			applied, info := readFile(t, w.path(name)), stat(t, w.path(name))
			w.cutOffPutBack(t, func(engine.Point) bool {
				data, err := os.ReadFile(w.path(name))
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Error(err)
				}
				return string(data) != applied
			})
			makeAgain(t, w.path(name), applied, info)
			want[name] = w.live(t)[name]

			_, err := w.putBack(t)
			assertExit(t, "the next put-back", err, contract.ExitDriftFound)
			if !strings.Contains(err.Error(), w.path(name)) {
				t.Fatalf("the message does not name the file: %v", err)
			}
			assertFiles(t, "after the next put-back", w.live(t), want)
			w.assertClosed(t, "after the next put-back")
		})
	}
}

func stat(t *testing.T, path string) unix.Stat_t {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// makeAgain writes a file with the content, permissions, owner and group of
// the kit's own, so that nothing but the file itself is different.
func makeAgain(t *testing.T, path, content string, was unix.Stat_t) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Chown(path, int(was.Uid), int(was.Gid)), unix.Chmod(path, uint32(was.Mode)&0o7777)); err != nil {
		t.Fatal(err)
	}
	if now := stat(t, path); now.Mode != was.Mode || now.Uid != was.Uid || now.Gid != was.Gid {
		t.Fatalf("the new file has mode %o and group %d, want %o and %d", now.Mode, now.Gid, was.Mode, was.Gid)
	}
}

// The same for a file that was gone before the put-back began.
func TestPutBackLeavesAFileThatWasGoneAndIsThereAgain(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	want := w.live(t)
	cutOffLate(t, w)
	applied, info := readFile(t, w.path(wrapper)), stat(t, w.path(wrapper))
	if err := os.Remove(w.path(wrapper)); err != nil {
		t.Fatal(err)
	}
	w.cutOffPutBack(t, func(p engine.Point) bool { return p == engine.PointRestoreEntry })
	makeAgain(t, w.path(wrapper), applied, info)
	want[wrapper] = w.live(t)[wrapper]
	_, err := w.putBack(t)
	assertExit(t, "the next put-back", err, contract.ExitDriftFound)
	assertFiles(t, "after the next put-back", w.live(t), want)
	w.assertClosed(t, "after the next put-back")
}

// The rollback of a failed apply follows the same rule, and so does the
// recovery that finishes it.
func TestRecoveryLeavesAFileThatIsThereAgain(t *testing.T) {
	requireFaultInjection(t)
	for _, restoreOnly := range []bool{false, true} {
		w := newWorld(t)
		u := &testUnit{root: w.root, verifyOutcome: contract.OutcomeFailed}
		target := filepath.Join(w.root, pathD)
		restoring := false
		var was unix.Stat_t
		e, self := w.engine(t, func(o *engine.Options) {
			o.Fault = func(p engine.Point) {
				if p == engine.PointRestoreStart {
					restoring, was = true, stat(t, target)
				}
				if restoring && w.state(t)[pathD] == nil {
					panic(crashSentinel{})
				}
			}
		})
		if !runCrashing(func() { _ = e.Apply(t.Context(), u, testPlan()) }) {
			t.Fatal("the rollback never removed the file")
		}
		w.table.Kill(self)
		applied := *appliedState()[pathD]
		makeAgain(t, target, applied, was)
		next, _ := w.engine(t)
		_, err := next.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: restoreOnly})
		want := originalState()
		want[pathD] = ptr(applied)
		w.assertState(t, want, "after the recovery")
		assertLeft(t, w, err, pathD)
	}
}

// ownNames are files of a person whose names begin like the kit's temporary
// files beside base. The last two have the random part too, and one of them the
// ID of another run.
func ownNames(base string) []string {
	prefix := "." + base + ".wskit-tmp-"
	return []string{prefix + "notes", prefix, prefix + "0123456789abcdef", prefix + "r00000000deadbeef-0123456789abcdef"}
}

func TestPutBackRemovesOnlyItsOwnUnfinishedCopies(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	for _, base := range []string{".zshrc", ".bashrc"} {
		for _, name := range ownNames(base) {
			w.write(t, name, "mine\n")
		}
	}
	want := w.live(t)
	copies := func() []string {
		all, err := filepath.Glob(filepath.Join(w.home, "..zshrc.wskit-tmp-*"))
		if err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(all, func(p string) bool { _, own := want[filepath.Base(p)]; return own })
	}
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	w.fault = func(engine.Point) {
		if len(copies()) > 0 {
			panic(crashSentinel{})
		}
	}
	if !runCrashing(func() { _ = w.applyWith(t, e, true) }) {
		t.Fatal("the apply wrote no temporary file")
	}
	w.fault = nil
	w.table.Kill(self)
	left := copies()
	if len(left) != 1 || !strings.Contains(left[0], string(w.record(t).RunID)) {
		t.Fatalf("the kit's unfinished copies are %q", left)
	}

	shown := func(what string, targets []engine.RecoveryTarget) {
		t.Helper()
		var temps []string
		for _, target := range targets {
			if !strings.Contains(target.Target, ".wskit-tmp-") {
				continue
			}
			temps = append(temps, target.Target)
			if target.Effect != engine.EffectRemove || target.Reason == "" {
				t.Errorf("%s: %+v, want a removal with its reason", what, target)
			}
		}
		if !slices.Equal(temps, left) {
			t.Errorf("%s names %q, want %q", what, temps, left)
		}
	}
	p, err := w.open(t).PlanPutBack(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	shown("the preview", p.Targets)
	res, err := w.putBack(t)
	if err != nil {
		t.Fatal(err)
	}
	shown("the result", res.Targets)
	assertFiles(t, "after the put-back", w.live(t), want)
}

func TestRollbackKeepsFilesNamedLikeItsCopies(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	names := ownNames(filepath.Base(pathA))
	for _, name := range names {
		if err := w.save(filepath.Join(filepath.Dir(pathA), name), "mine\n"); err != nil {
			t.Fatal(err)
		}
	}
	err := e.Apply(t.Context(), &testUnit{root: w.root, verifyOutcome: contract.OutcomeFailed}, testPlan())
	assertExit(t, "apply", err, contract.ExitFailed)
	w.assertState(t, originalState(), "after the rollback")
	for _, name := range names {
		if got := readFile(t, filepath.Join(w.root, filepath.Dir(pathA), name)); got != "mine\n" {
			t.Errorf("%s = %q", name, got)
		}
	}
}

// A run that was cut off before its first write says so, and closes.
func TestPutBackClosesARunThatWroteNothing(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	w.fault = func(p engine.Point) {
		if p == engine.PointIntent {
			panic(crashSentinel{})
		}
	}
	if !runCrashing(func() { _ = w.applyWith(t, e, true) }) {
		t.Fatal("the apply did not reach its start")
	}
	w.fault = nil
	w.table.Kill(self)
	if text := readFile(t, w.journalFile(t, "after.json")); !strings.Contains(text, `"entries": 0,`) {
		t.Fatalf("the run does not say that it wrote nothing: %s", text)
	}
	w.edit(t, ".zshrc")
	want := w.live(t)
	if _, err := w.putBack(t); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, "after the put-back", w.live(t), want)
	w.assertClosed(t, "after the put-back")
}

// asAlpha1 turns the record of the newest run into one of alpha.1, which has
// version 1 and no field of version 2.
func asAlpha1(t *testing.T, w *placementWorld) {
	t.Helper()
	change(t, w.journalFile(t, "after.json"), func(doc map[string]any) {
		for name := range doc {
			if !slices.Contains([]string{"version", "run_id", "unit", "files"}, name) {
				delete(doc, name)
			}
		}
		files, _ := doc["files"].([]any)
		for _, f := range files {
			if entry, ok := f.(map[string]any); ok {
				delete(entry, "placed")
			}
		}
		doc["version"] = 1
	})
}

// The list of an interrupted run of alpha.1 proves nothing, whether it is whole,
// lacks a file or is empty. Every file that differs from before stays and is
// named, and the shown commands put all of them back.
func TestPutBackReadsTheRecordOfAlpha1(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	for name, edit := range map[string]func(t *testing.T, w *placementWorld){
		"whole":          asAlpha1,
		"without a file": func(t *testing.T, w *placementWorld) { t.Helper(); dropFromRecord(t, w, ".zshrc") },
		"empty": func(t *testing.T, w *placementWorld) {
			t.Helper()
			asAlpha1(t, w)
			change(t, w.journalFile(t, "after.json"), func(doc map[string]any) { doc["files"] = []any{} })
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			before := w.live(t)
			cutOffLate(t, w)
			edit(t, w)
			applied := w.live(t)
			_, err := w.putBack(t)
			assertExit(t, "the put-back", err, contract.ExitDriftFound)
			assertFiles(t, "after the put-back", w.live(t), applied)
			w.assertClosed(t, "after the put-back")
			// The files still hold the kit's lines, so the account is not undone.
			_, undoErr := w.undo(t)
			assertExit(t, "the undo", undoErr, contract.ExitDriftFound)
			var changed *engine.ChangedError
			if !errors.As(err, &changed) {
				t.Fatal(err)
			}
			for _, target := range changed.Targets {
				if target.ByHand == "" || target.Command != "" || !strings.Contains(err.Error(), target.ByHand) {
					t.Errorf("the message does not show %q, or shows a command: %v", target.ByHand, err)
				}
				doByHand(t, target.ByHand, "")
			}
			assertFiles(t, "after what the message says", w.live(t), before)
			if _, err := w.undo(t); err != nil {
				t.Fatal(err)
			}
		})
	}
}
