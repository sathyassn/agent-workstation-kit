package engine_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

type (
	inWorld func(t *testing.T, w *placementWorld)
	command func(t *testing.T, w *placementWorld, e *engine.Engine) error
)

// atEveryBoundary cuts do off at each boundary in turn, each time in a new
// account, and then calls check.
func atEveryBoundary(t *testing.T, prepare inWorld, do command, check inWorld) {
	t.Helper()
	w := newPlacementWorld(t)
	prepare(t, w)
	e, total := w.open(t), 0
	w.fault = func(engine.Point) { total++ }
	if err := do(t, w, e); err != nil {
		t.Fatalf("without a crash: %v", err)
	}
	if total < 10 {
		t.Fatalf("only %d boundaries, so this would prove nothing", total)
	}
	for n := 1; n <= total; n++ {
		t.Run(fmt.Sprintf("boundary %d", n), func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			prepare(t, w)
			if !w.crashAt(t, n, func(e *engine.Engine) error { return do(t, w, e) }) {
				t.Fatal("the run ended before this boundary")
			}
			check(t, w)
		})
	}
}

// appliedHome returns what an apply leaves in the new account of any world.
func appliedHome(t *testing.T) func(w *placementWorld) map[string]string {
	t.Helper()
	other := newPlacementWorld(t)
	other.mustApply(t, true)
	applied := other.live(t)
	return func(w *placementWorld) map[string]string {
		out := maps.Clone(applied)
		for name, content := range out {
			out[name] = strings.ReplaceAll(content, other.home, w.home)
		}
		return out
	}
}

func isLink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

// doByHand does what the kit tells a person in words for a file that it leaves: copy the
// saved version into place with its owner and mode, or remove a file that was not there.
// root is put before the path of the target, or is empty.
//
//nolint:unparam // faultkill_test.go, built only with -tags faultinject, passes a root
func doByHand(t *testing.T, words, root string) {
	t.Helper()
	if rest, ok := strings.CutPrefix(words, "remove "); ok {
		path, _, found := strings.Cut(rest, ", which was not there before.")
		if !found {
			t.Fatalf("cannot read %q", words)
		}
		if err := os.Remove(filepath.Join(root, path)); err != nil {
			t.Fatal(err)
		}
		return
	}
	// The words say to look first whether the target is a link, and to stop if it is.
	look, rest, ok := strings.Cut(words, " is a link or a folder. If it is, stop and copy nothing. Otherwise copy ")
	if target, found := strings.CutPrefix(look, "look first whether "); !found || isLink(filepath.Join(root, target)) {
		t.Fatalf("the words %q, and the target is a link: %t", words, found && isLink(filepath.Join(root, target)))
	}
	saved, rest, ok2 := strings.Cut(rest, " to ")
	path, rest, ok3 := strings.Cut(rest, ", with the owner ")
	var uid, gid int
	var mode uint32
	if _, err := fmt.Sscanf(rest, "%d:%d and the mode %o", &uid, &gid, &mode); !ok || !ok2 || !ok3 || err != nil {
		t.Fatalf("cannot read %q: %v", words, err)
	}
	data, err := os.ReadFile(saved) //nolint:gosec // the copy that the kit names
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, path)
	next := filepath.Join(filepath.Dir(target), ".by-hand")
	if err := os.WriteFile(next, data, 0o600); err != nil { //nolint:gosec // beside the target that the kit names, in the test's own folder
		t.Fatal(err)
	}
	// A new file takes the group of its folder on a Mac, so the owner is
	// compared with the file, not with this process.
	var st unix.Stat_t
	if err := unix.Lstat(next, &st); err != nil {
		t.Fatal(err)
	}
	if int(st.Uid) != uid || int(st.Gid) != gid {
		if err := os.Lchown(next, uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Chmod(next, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, target); err != nil {
		t.Fatal(err)
	}
}

// putBackByHand puts the interrupted run back and then does what the message
// says. A crash leaves at most the one file that the run was working on. edited
// names a file that stays, or is empty.
func (w *placementWorld) putBackByHand(t *testing.T, edited string) {
	t.Helper()
	_, err := w.putBack(t)
	if err == nil {
		return
	}
	var changed *engine.ChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("put-back: %v", err)
	}
	commands := 0
	for _, target := range changed.Targets {
		if edited != "" && target.Target == w.path(edited) {
			continue
		}
		if commands++; commands > 1 || target.ByHand == "" || target.Command != "" || !strings.Contains(err.Error(), target.ByHand) {
			t.Fatalf("put-back: %v; want one file and what a person does, without a command", err)
		}
		doByHand(t, target.ByHand, "")
	}
}

// Wherever an apply is cut off, a put-back leaves either everything as it was
// before or, when the run had finished, everything as the run left it. The one
// file that the run was working on can need the command that is shown for it.
func TestPutBackAfterAnApplyCutOffAnywhere(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	apply := func(t *testing.T, w *placementWorld, e *engine.Engine) error {
		t.Helper()
		return w.applyWith(t, e, true)
	}
	for _, edited := range []bool{false, true} {
		t.Run(fmt.Sprintf("edited after the crash: %t", edited), func(t *testing.T) {
			t.Parallel()
			original, applied := newPlacementWorld(t).live(t), appliedHome(t)
			atEveryBoundary(t, func(*testing.T, *placementWorld) {}, apply, func(t *testing.T, w *placementWorld) {
				want := maps.Clone(original)
				if w.finished(t) {
					want = applied(w)
				}
				own := ""
				if edited {
					own = ".zshrc"
					w.edit(t, own)
					want[own] = w.live(t)[own]
				}
				w.putBackByHand(t, own)
				assertFiles(t, "after the put-back", w.live(t), want)
				w.assertClosed(t, "after the put-back")
				if edited {
					return
				}
				// The account works on: apply, then undo all of it.
				w.mustApply(t, true)
				if _, err := w.undo(t); err != nil {
					t.Fatal(err)
				}
				assertFiles(t, "after the undo", w.live(t), original)
			})
		})
	}
}

// finished reports whether the newest run has a verified result.
func (w *placementWorld) finished(t *testing.T) bool {
	t.Helper()
	rec := w.record(t)
	if rec == nil {
		return false
	}
	r := w.receipt(t, rec.RunID)
	return r != nil && r.Outcome == contract.OutcomeVerified
}

// Wherever an undo is cut off, a put-back and a new undo finish it.
func TestUndoCutOffAnywhereCanRunAgain(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	prepare := func(t *testing.T, w *placementWorld) { t.Helper(); w.mustApply(t, true) }
	undo := func(t *testing.T, _ *placementWorld, e *engine.Engine) error {
		t.Helper()
		_, err := undoWith(t, e)
		return err
	}
	before, applied := newPlacementWorld(t).live(t), appliedHome(t)
	atEveryBoundary(t, prepare, undo, func(t *testing.T, w *placementWorld) {
		undone := w.record(t).Op == engine.OpRevert && w.finished(t)
		w.putBackByHand(t, "")
		w.assertClosed(t, "after the put-back")
		if undone {
			assertFiles(t, "after closing the finished undo", w.live(t), before)
		} else {
			assertFiles(t, "after putting the undo back", w.live(t), applied(w))
		}
		if _, err := w.undo(t); err != nil {
			t.Fatal(err)
		}
		assertFiles(t, "after the second undo", w.live(t), before)
	})
}

// cutOffLate leaves an apply that wrote every file and has no result.
func cutOffLate(t *testing.T, w *placementWorld) {
	t.Helper()
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	w.fault = func(p engine.Point) {
		if p == engine.PointVerified {
			panic(errCrash)
		}
	}
	defer func() {
		w.fault = nil
		w.table.Kill(self)
		if r := recover(); r != errCrash { //nolint:errorlint // the exact value this test panics with
			t.Fatalf("the apply ended with %v", r)
		}
	}()
	_ = w.applyWith(t, e, true)
}

// Wherever a put-back is cut off, the next one finishes it.
func TestPutBackCutOffAnywhereCanRunAgain(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	before := newPlacementWorld(t).live(t)
	putBack := func(t *testing.T, _ *placementWorld, e *engine.Engine) error {
		t.Helper()
		p, err := e.PlanPutBack(t.Context())
		if err != nil {
			return err
		}
		_, err = e.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
		return err
	}
	atEveryBoundary(t, cutOffLate, putBack, func(t *testing.T, w *placementWorld) {
		w.putBackByHand(t, "")
		assertFiles(t, "after the second put-back", w.live(t), before)
		w.assertClosed(t, "after the second put-back")
	})
}

// noted reports whether the newest run has recorded the next state of name.
// The rename or removal then comes next.
func (w *placementWorld) noted(name string) bool {
	dirs, _ := filepath.Glob(filepath.Join(w.journal, "backups", "rev-*", "after.json"))
	for _, p := range dirs {
		data, err := os.ReadFile(p) //nolint:gosec // the test's own journal
		if err != nil {
			continue
		}
		var doc struct{ Files []struct{ Path string } }
		if json.Unmarshal(data, &doc) != nil {
			continue
		}
		for _, f := range doc.Files {
			if f.Path == w.path(name) {
				return true
			}
		}
	}
	return false
}

// A file that changes directly before its write stops the undo there. The
// person's version stays, and the message says what was undone and what not.
func TestUndoStopsAtAFileThatChangesInBetween(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	for _, name := range []string{".zshrc", ".bashrc", wrapper} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			before := w.live(t)
			w.mustApply(t, true)
			applied, asLeft := w.live(t), readFile(t, w.path(name))
			done := false
			w.fault = func(engine.Point) {
				if !done && w.noted(name) {
					done = true
					w.edit(t, name)
				}
			}
			res, err := w.undo(t)
			w.fault = nil
			assertExit(t, "undo", err, contract.ExitDriftFound)
			if !done {
				t.Fatal("the edit never happened")
			}
			if got := readFile(t, w.path(name)); got != asLeft+laterLine {
				t.Fatalf("%s = %q, the edit is lost", name, got)
			}
			w.assertClosed(t, "after the stopped undo")
			live := w.live(t)
			for _, target := range res.Targets {
				file, _ := filepath.Rel(w.home, target.Target)
				want := map[engine.TargetEffect]string{
					engine.EffectRestore: before[file], engine.EffectRemove: before[file],
					engine.EffectNotDone: applied[file], engine.EffectLeave: live[file],
				}[target.Effect]
				if live[file] != want {
					t.Errorf("%s is reported as %q, but is %q", file, target.Effect, live[file])
				}
				if (target.Effect == engine.EffectLeave) != (file == name) {
					t.Errorf("%s is reported as %q", file, target.Effect)
				}
			}
			// With the file back as the kit left it, the undo can finish.
			if err := os.WriteFile(w.path(name), []byte(asLeft), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := w.undo(t); err != nil {
				t.Fatal(err)
			}
			assertFiles(t, "after the second undo", w.live(t), before)
		})
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A file that changes after the plan is made and before its write stays, and
// the others are put back.
func TestPutBackLeavesAFileThatChangesInBetween(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	for _, name := range []string{".zshrc", ".bashrc", wrapper} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			want := w.live(t)
			original, existed := want[name], name != wrapper
			var content string
			if existed {
				content = readFile(t, w.path(name))
			}
			cutOffLate(t, w)
			w.fault = func(p engine.Point) {
				if p == engine.PointRestoreStart {
					w.edit(t, name)
				}
			}
			_, err := w.putBack(t)
			w.fault = nil
			assertExit(t, "put-back", err, contract.ExitDriftFound)
			if !strings.Contains(err.Error(), w.path(name)) || !strings.HasSuffix(readFile(t, w.path(name)), laterLine) {
				t.Fatalf("the edit of %s is lost or not named: %v", name, err)
			}
			want[name] = w.live(t)[name]
			assertFiles(t, "after the put-back", w.live(t), want)
			w.assertClosed(t, "after the put-back")

			// The file still holds what the kit wrote, so no undo calls the
			// account undone: neither now nor after another apply.
			refused := func() {
				t.Helper()
				live := w.live(t)
				_, err := w.undo(t)
				assertExit(t, "undo", err, contract.ExitDriftFound)
				if !strings.Contains(err.Error(), w.path(name)) {
					t.Fatalf("the undo does not name %s: %v", name, err)
				}
				assertFiles(t, "after the refused undo", w.live(t), live)
			}
			refused()
			if existed {
				w.mustApply(t, true)
			} else {
				// The whole file is the kit's, so the next apply would replace the
				// edit. It stops, says why and changes nothing.
				live := w.live(t)
				err := w.apply(t, true)
				assertExit(t, "apply", err, contract.ExitDriftFound)
				if !strings.Contains(err.Error(), "an earlier undo left "+w.path(name)) || strings.Contains(err.Error(), "no journal") {
					t.Fatalf("the apply does not say why %s is there: %v", name, err)
				}
				assertFiles(t, "after the stopped apply", w.live(t), live)
			}
			refused()

			// The person puts the original back, and the undo does the rest.
			if existed {
				err = os.WriteFile(w.path(name), []byte(content), 0o600)
			} else {
				err = os.Remove(w.path(name))
			}
			if err != nil {
				t.Fatal(err)
			}
			if !existed {
				w.mustApply(t, true) // nothing is in the way any more
			}
			if _, err := w.undo(t); err != nil {
				t.Fatal(err)
			}
			want[name] = original
			if !existed {
				delete(want, name)
			}
			assertFiles(t, "after the undo", w.live(t), want)
			if res, err := w.undo(t); err != nil || res.Action != engine.RecoveryNothing {
				t.Fatalf("a second undo = %+v, %v", res, err)
			}
		})
	}
}

func TestPutBackChangesNothingWithADamagedJournal(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	all := damages()
	all["changes: missing"] = func(t *testing.T, w *placementWorld) {
		t.Helper()
		if err := os.Remove(w.journalFile(t, "after.json")); err != nil {
			t.Fatal(err)
		}
	}
	all["record: claimed by another recovery"] = func(t *testing.T, w *placementWorld) {
		t.Helper()
		change(t, w.journalFile(t, "record.json"), func(d map[string]any) {
			d["claim"] = map[string]any{"run_id": d["run_id"], "claimant": d["executor"], "expires": time.Now()}
		})
	}
	all["result: empty"] = func(t *testing.T, w *placementWorld) {
		t.Helper()
		if err := os.WriteFile(w.journalFile(t, "receipt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A finished result without the changes that the run recorded.
	for name, doc := range map[string]map[string]any{
		"result: finished, but names no change": {"outcome": "verified", "changes": []any{}},
		"result: no outcome":                    {"outcome": "", "changes": []any{}},
		"result: unknown outcome":               {"outcome": "stale", "changes": []any{}},
	} {
		all[name] = func(t *testing.T, w *placementWorld) {
			t.Helper()
			rec := w.record(t)
			doc := maps.Clone(doc)
			doc["run_id"], doc["unit"], doc["plan_digest"], doc["time"] = rec.RunID, rec.Unit, rec.PlanDigest, time.Now()
			data, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(w.journalFile(t, "receipt"), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, damage := range all {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			cutOffLate(t, w)
			damage(t, w)
			assertUnusable(t, w, w.putBack)
		})
	}
}

func TestPutBackRefusesALiveRun(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	w := newPlacementWorld(t)
	cutOffLate(t, w)
	alive := w.table.Spawn()
	change(t, w.journalFile(t, "record.json"), func(d map[string]any) { d["executor"] = alive })
	before := w.live(t)
	_, err := w.putBack(t)
	assertExit(t, "put-back", err, contract.ExitRecoveryBlocks)
	assertFiles(t, "after the refusal", w.live(t), before)
	if _, err := w.undo(t); engine.ExitCode(err) != contract.ExitRecoveryBlocks {
		t.Fatalf("undo during a run = %v", err)
	}
}
