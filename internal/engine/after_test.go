package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const personEdit = "a person's edit\n"

// editUnit applies as testUnit does and lets a person act in Verify, which
// then fails.
type editUnit struct {
	testUnit
	edit func() error
}

func (u *editUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	if err := u.edit(); err != nil {
		return contract.Result{}, err
	}
	return contract.Result{Unit: contract.UnitShell, Outcome: contract.OutcomeFailed}, nil
}

// save writes a declared path as an editor does, outside the transaction.
func (w *world) save(path, content string) error {
	// #nosec G703 -- this path is under the test's temporary root.
	return os.WriteFile(filepath.Join(w.root, path), []byte(content), 0o600)
}

type afterFile struct {
	Version int             `json:"version"`
	RunID   contract.RunID  `json:"run_id"`
	Unit    contract.UnitID `json:"unit"`
	Files   []struct {
		Path   string                 `json:"path"`
		States []engine.ManifestEntry `json:"states"`
		Placed bool                   `json:"placed"`
		Left   bool                   `json:"left"`
	} `json:"files"`
	Settings []struct {
		Left bool `json:"left"`
	} `json:"settings"`
}

func (w *world) afterPath(id contract.RunID) string {
	return filepath.Join(w.journal, "backups", string(id), "after.json")
}

func (w *world) after(t *testing.T, id contract.RunID) afterFile {
	t.Helper()
	data, err := os.ReadFile(w.afterPath(id))
	if err != nil {
		t.Fatal(err)
	}
	var a afterFile
	if err := json.Unmarshal(data, &a); err != nil {
		t.Fatal(err)
	}
	return a
}

// assertLeft checks the outcome of a run that left exactly the given files:
// the error names each with its saved copy, the run is closed with a failed
// receipt, and the record marks them.
func assertLeft(t *testing.T, w *world, err error, paths ...string) {
	t.Helper()
	var left *engine.FilesLeftError
	if !errors.As(err, &left) || !errors.Is(err, engine.ErrFilesLeft) {
		t.Fatalf("err = %v, want FilesLeftError", err)
	}
	if errors.Is(err, engine.ErrApplyFailed) || errors.Is(err, engine.ErrRestoreFailed) || engine.ExitCode(err) != contract.ExitFailed {
		t.Fatalf("err = %v (exit %d), want exit 1 without a claim that all was restored", err, engine.ExitCode(err))
	}
	if strings.Contains(err.Error(), engine.ErrApplyFailed.Error()) {
		t.Fatalf("message says that the run was restored: %v", err)
	}
	rec := w.record(t)
	if rec == nil || rec.Status != engine.StatusIdle || rec.Claim != nil {
		t.Fatalf("record = %+v, want idle without a claim", rec)
	}
	if r := w.receipt(t, rec.RunID); r == nil || r.Outcome != contract.OutcomeFailed {
		t.Fatalf("receipt = %+v, want failed", r)
	}
	if len(left.Files) != len(paths) {
		t.Fatalf("left = %+v, want %v", left.Files, paths)
	}
	for _, p := range paths {
		found := false
		for _, f := range left.Files {
			if f.Path != p {
				continue
			}
			found = true
			want := originalState()[p]
			if (f.Saved == "") != (want == nil) {
				t.Errorf("%s: saved copy = %q, state before = %v", p, f.Saved, want)
			}
			if want != nil {
				if got, rerr := os.ReadFile(f.Saved); rerr != nil || string(got) != *want {
					t.Errorf("%s: saved copy holds %q, %v; want %q", p, got, rerr, *want)
				}
			}
		}
		if !found || !strings.Contains(err.Error(), p) {
			t.Errorf("%s is not named in %v", p, err)
		}
	}
	marked, after := 0, w.after(t, rec.RunID)
	for _, f := range after.Files {
		if f.Left {
			marked++
		}
	}
	for _, s := range after.Settings {
		if s.Left {
			marked++
		}
	}
	if marked != len(paths) {
		t.Errorf("after.json marks %d targets as left, want %d", marked, len(paths))
	}
	w.assertNoTemps(t)
}

// TestRollbackLeavesPersonsEdit: a failed apply puts back what it wrote, and
// leaves and names a file that somebody else changed meanwhile.
func TestRollbackLeavesPersonsEdit(t *testing.T) {
	tests := []struct {
		name string
		edit func(w *world) error
		left map[string]*string
	}{
		{"edit after our write", func(w *world) error { return w.save(pathA, personEdit) },
			map[string]*string{pathA: ptr(personEdit)}},
		{"edit of a file we created", func(w *world) error { return w.save(pathD, personEdit) },
			map[string]*string{pathD: ptr(personEdit)}},
		{"file put where we removed one", func(w *world) error { return w.save(pathC, personEdit) },
			map[string]*string{pathC: ptr(personEdit)}},
		{"our file deleted", func(w *world) error { return os.Remove(filepath.Join(w.root, pathA)) },
			map[string]*string{pathA: nil}},
		{"two files", func(w *world) error {
			return errors.Join(w.save(pathA, personEdit), w.save(pathB, personEdit))
		}, map[string]*string{pathA: ptr(personEdit), pathB: ptr(personEdit)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			e, _ := w.engine(t)
			u := &editUnit{testUnit: testUnit{root: w.root}, edit: func() error { return tc.edit(w) }}
			err := e.Apply(t.Context(), u, testPlan())
			want := originalState()
			var paths []string
			for p, content := range tc.left {
				want[p] = content
				paths = append(paths, p)
			}
			w.assertState(t, want, "after the rollback")
			assertLeft(t, w, err, paths...)
			if !errors.Is(err, engine.ErrVerifyFailed) {
				t.Errorf("err = %v, want the cause kept", err)
			}
		})
	}
}

// TestRollbackLeavesChangedMode: a mode that a person set after our write is
// an edit too.
func TestRollbackLeavesChangedMode(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	target := filepath.Join(w.root, pathD)
	u := &editUnit{testUnit: testUnit{root: w.root}, edit: func() error { return os.Chmod(target, 0o400) }}
	err := e.Apply(t.Context(), u, testPlan())
	want := originalState()
	want[pathD] = appliedState()[pathD]
	w.assertState(t, want, "after the rollback")
	assertLeft(t, w, err, pathD)
	if info, serr := os.Stat(target); serr != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("mode = %v, %v; want 0400 kept", info, serr)
	}
}

// writeInTurn writes each content to pathA, one after the other.
func writeInTurn(contents ...string) func(context.Context, contract.FileTx) error {
	return func(ctx context.Context, tx contract.FileTx) error {
		for _, c := range contents {
			if err := tx.(contract.Tx).WriteFile(ctx, pathA, []byte(c), 0o600, contract.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
				return err
			}
		}
		return nil
	}
}

// TestRollbackLeavesSupersededState: a run that writes a file in two steps
// takes only the second one for its own. A person who sets the mode back to the
// one in between has made an edit.
func TestRollbackLeavesSupersededState(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	target := filepath.Join(w.root, pathA)
	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
		full := tx.(contract.Tx)
		return errors.Join(
			full.WriteFile(ctx, pathA, []byte("script\n"), 0o600, owner),
			full.WriteFile(ctx, pathA, []byte("script\n"), 0o700, owner),
			os.Chmod(target, 0o600),
			errNotRestored,
		)
	}}
	err := e.Apply(t.Context(), u, testPlan())
	want := originalState()
	want[pathA] = ptr("script\n")
	w.assertState(t, want, "after the rollback")
	assertLeft(t, w, err, pathA)
	if info, serr := os.Stat(target); serr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v; want 0600 kept", info, serr)
	}
}

// TestRollbackAfterRepeatedState: a content that the run writes again later is
// its last state, not a superseded one.
func TestRollbackAfterRepeatedState(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
		return errors.Join(writeInTurn("first\n", "second\n", "first\n")(ctx, tx), errNotRestored)
	}}
	err := e.Apply(t.Context(), u, testPlan())
	if !errors.Is(err, engine.ErrApplyFailed) || errors.Is(err, engine.ErrFilesLeft) {
		t.Fatalf("err = %v, want ErrApplyFailed and no file left", err)
	}
	w.assertState(t, originalState(), "after the rollback")
	if files := w.after(t, w.record(t).RunID).Files; len(files) != 1 || len(files[0].States) != 3 {
		t.Fatalf("after.json = %+v, want three states of pathA", files)
	}
}

// TestRollbackAfterUnfinishedWrite: when the last write did not end, nothing
// proves whose the file is, whether the new content is in place or not. It
// stays and is named.
func TestRollbackAfterUnfinishedWrite(t *testing.T) {
	requireFaultInjection(t)
	for _, reached := range []bool{false, true} {
		w := newWorld(t)
		target := filepath.Join(w.root, pathA)
		writes := 0
		e, _ := w.engine(t, func(o *engine.Options) {
			o.Fault = func(p engine.Point) {
				temps, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".a.conf.wskit-tmp-*"))
				if p != engine.PointAtomicTemp || len(temps) != 1 {
					return
				}
				// Each write is seen twice: at the note about its new state, and
				// directly before its rename.
				if writes++; writes != 4 {
					return
				}
				// The rename of the second write finds no temporary file and
				// fails, with the new content in place or not.
				var err error
				if reached {
					err = os.Rename(temps[0], target)
				} else {
					err = os.Remove(temps[0])
				}
				if err != nil {
					t.Error(err)
				}
			}
		})
		u := &fileApplyUnit{apply: writeInTurn("first\n", "second\n")}
		err := e.Apply(t.Context(), u, testPlan())
		if writes < 4 {
			t.Fatalf("reached %v: only %d writes: %v", reached, writes, err)
		}
		want := originalState()
		want[pathA] = ptr("first\n")
		if reached {
			want[pathA] = ptr("second\n")
		}
		w.assertState(t, want, "after the rollback")
		assertLeft(t, w, err, pathA)
	}
}

// TestRecoveryAcceptsOnlyTheLastState: a file in an earlier state of the run
// was set back by somebody else.
func TestRecoveryAcceptsOnlyTheLastState(t *testing.T) {
	for _, tc := range []struct {
		content string
		left    bool
	}{{"third\n", false}, {"second\n", true}, {"first\n", true}} {
		w := newWorld(t)
		u := &fileApplyUnit{apply: writeInTurn("first\n", "second\n", "third\n")}
		w.abandon(t, engine.PointApplied, u)
		if err := w.save(pathA, tc.content); err != nil {
			t.Fatal(err)
		}
		e, _ := w.engine(t)
		_, err := e.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true})
		want := originalState()
		if tc.left {
			want[pathA] = ptr(tc.content)
			w.assertState(t, want, "after the recovery")
			assertLeft(t, w, err, pathA)
			continue
		}
		if err != nil {
			t.Fatalf("%q: %v, want it put back", tc.content, err)
		}
		w.assertState(t, want, "after the recovery")
	}
}

// TestRollbackLeavesLink: a link that a person put in place of a file stays,
// and so does the file it points to.
func TestRollbackLeavesLink(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	target, elsewhere := filepath.Join(w.root, pathA), filepath.Join(w.dir, "elsewhere")
	u := &editUnit{testUnit: testUnit{root: w.root}, edit: func() error {
		return errors.Join(os.WriteFile(elsewhere, []byte(personEdit), 0o600), os.Remove(target), os.Symlink(elsewhere, target))
	}}
	err := e.Apply(t.Context(), u, testPlan())
	if got, lerr := os.Readlink(target); lerr != nil || got != elsewhere {
		t.Fatalf("link = %q, %v; want %q", got, lerr, elsewhere)
	}
	want := originalState()
	want[pathA] = ptr(personEdit)
	w.assertState(t, want, "after the rollback")
	assertLeft(t, w, err, pathA)
}

// TestRollbackLeavesUntouchedTargets: a declared file that the run never
// changed has no state but the one before the run.
func TestRollbackLeavesUntouchedTargets(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
		if err := tx.ReplaceFile(ctx, pathA, fileDigest("old-a\n"), []byte("updated\n")); err != nil {
			return err
		}
		// pathB existed before, pathD did not; the run touches neither.
		return errors.Join(w.save(pathB, personEdit), w.save(pathD, personEdit), errNotRestored)
	}}
	err := e.Apply(t.Context(), u, testPlan())
	want := originalState()
	want[pathB], want[pathD] = ptr(personEdit), ptr(personEdit)
	w.assertState(t, want, "after the rollback")
	assertLeft(t, w, err, pathB, pathD)
}

// TestRollbackLeavesEditInsideOurWrite: an edit saved before our managed block
// went in is part of what we wrote. Putting the old file back would lose it.
func TestRollbackLeavesEditInsideOurWrite(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	u := &testUnit{root: w.root, verifyOutcome: contract.OutcomeFailed, afterRun: func(context.Context) error {
		return w.save(pathB, personEdit)
	}}
	err := e.Apply(t.Context(), u, testPlan())
	if got := w.state(t)[pathB]; got == nil || !strings.HasPrefix(*got, personEdit) {
		t.Fatalf("pathB = %v, want the edit kept", got)
	}
	assertLeft(t, w, err, pathB)
}

// TestRollbackAfterCommand: what a command of the run changes is the run's own
// change. An edit from before the command is not, even if the command changes
// the file further.
func TestRollbackAfterCommand(t *testing.T) {
	for _, edited := range []bool{false, true} {
		w := newWorld(t)
		w.cont.SetRun(func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
			data, err := os.ReadFile(filepath.Join(w.root, pathB))
			if err != nil {
				return contract.CommandResult{}, err
			}
			return contract.CommandResult{}, w.save(pathB, string(data)+"line of the command\n")
		})
		e, _ := w.engine(t)
		u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
			if edited {
				if err := w.save(pathB, personEdit); err != nil {
					return err
				}
			}
			if _, err := tx.(contract.Tx).Run(ctx, contract.Command{Argv: []string{"/usr/bin/true"}}); err != nil {
				return err
			}
			return errNotRestored
		}}
		err := e.Apply(t.Context(), u, testPlan())
		want := originalState()
		if edited {
			want[pathB] = ptr(personEdit + "line of the command\n")
			w.assertState(t, want, "edit before the command")
			assertLeft(t, w, err, pathB)
			continue
		}
		w.assertState(t, want, "no edit")
		if !errors.Is(err, engine.ErrApplyFailed) || errors.Is(err, engine.ErrFilesLeft) {
			t.Fatalf("err = %v, want ErrApplyFailed and no file left", err)
		}
	}
}

// TestRollbackKeepsAnEditDuringACommand: nobody can tell an edit that a person
// makes while a command runs from the command's own change. The rollback puts the
// file back, and what was there is saved and named.
func TestRollbackKeepsAnEditDuringACommand(t *testing.T) {
	const newFile = "a file that a person made\n"
	w := newWorld(t)
	w.cont.SetRun(func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
		return contract.CommandResult{}, errors.Join(w.save(pathB, personEdit), w.save(pathD, newFile))
	})
	e, _ := w.engine(t)
	u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
		if _, err := tx.(contract.Tx).Run(ctx, contract.Command{Argv: []string{"/usr/bin/true"}}); err != nil {
			return err
		}
		return errNotRestored
	}}
	err := e.Apply(t.Context(), u, testPlan())
	if !errors.Is(err, engine.ErrApplyFailed) || engine.ExitCode(err) != contract.ExitFailed {
		t.Fatalf("err = %v (exit %d), want ErrApplyFailed and exit 1", err, engine.ExitCode(err))
	}
	w.assertState(t, originalState(), "after the rollback")
	for path, want := range map[string]string{pathB: personEdit, pathD: newFile} {
		named := false
		for line := range strings.Lines(err.Error()) {
			_, copied, ok := strings.Cut(strings.TrimSpace(line), "your edit is in ")
			if !ok || !strings.HasPrefix(line, path+" ") {
				continue
			}
			named = true
			// #nosec G304 -- the copy is in the journal of the test.
			if data, rerr := os.ReadFile(copied); rerr != nil || string(data) != want {
				t.Errorf("the copy of %s holds %q, %v; want %q", path, data, rerr, want)
			}
		}
		if !named {
			t.Errorf("the message names no copy of %s:\n%v", path, err)
		}
	}
}

// TestLeftFileDoesNotBlockNextApply: after a rollback that left a file the
// next apply starts, takes that file as its own "before", and its rollback
// keeps it.
func TestLeftFileDoesNotBlockNextApply(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	u := &editUnit{testUnit: testUnit{root: w.root}, edit: func() error { return w.save(pathA, personEdit) }}
	assertLeft(t, w, e.Apply(t.Context(), u, testPlan()), pathA)

	next := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
		if err := tx.ReplaceFile(ctx, pathA, fileDigest(personEdit), []byte("updated\n")); err != nil {
			return err
		}
		return errNotRestored
	}}
	err := e.Apply(t.Context(), next, testPlan())
	if !errors.Is(err, engine.ErrApplyFailed) || !errors.Is(err, errNotRestored) {
		t.Fatalf("next apply = %v, want it to run and to be restored", err)
	}
	want := originalState()
	want[pathA] = ptr(personEdit)
	w.assertState(t, want, "after the next apply")
}

// TestValidatorAfterLeftFile: a check that fails while a file was left is told
// with it. It does not become a second fault that keeps the run open.
func TestValidatorAfterLeftFile(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t, func(o *engine.Options) {
		o.Validators = []engine.RestoreValidator{engine.NewValidator("test-check", func(context.Context) error {
			return errors.New("configuration refused")
		})}
	})
	u := &editUnit{testUnit: testUnit{root: w.root}, edit: func() error { return w.save(pathA, personEdit) }}
	err := e.Apply(t.Context(), u, testPlan())
	assertLeft(t, w, err, pathA)
	if !strings.Contains(err.Error(), "test-check") || !strings.Contains(err.Error(), "configuration refused") {
		t.Fatalf("err = %v, want the failed check named", err)
	}
}

// TestRecoveryLeavesPersonsEdit: after a crash the states come from after.json.
func TestRecoveryLeavesPersonsEdit(t *testing.T) {
	for _, restoreOnly := range []bool{true, false} {
		w := newWorld(t)
		u := &testUnit{root: w.root}
		w.abandon(t, engine.PointApplied, u)
		if err := w.save(pathA, personEdit); err != nil {
			t.Fatal(err)
		}
		e, _ := w.engine(t)
		res, err := e.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: restoreOnly})
		if res.Action != engine.ResumeRestored {
			t.Fatalf("action = %q, want restored and never reapplied", res.Action)
		}
		want := originalState()
		want[pathA] = ptr(personEdit)
		w.assertState(t, want, "after the recovery")
		assertLeft(t, w, err, pathA)
		// Nothing is left to recover, so nothing can write over the file later.
		again, err := e.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{})
		if err != nil || again.Action != engine.ResumeNothing {
			t.Fatalf("second resume = %+v, %v; want nothing", again, err)
		}
		w.assertState(t, want, "after the second resume")
	}
}

// TestRecoveryHonoursLeft: a rollback leaves the state that a person set back to
// the first of two writes, and stops before it closed the run. The recovery
// would accept that state, but the record says that the file was left.
func TestRecoveryHonoursLeft(t *testing.T) {
	requireFaultInjection(t)
	for _, point := range []engine.Point{engine.PointRestoreEntry, engine.PointRestored} {
		for _, restoreOnly := range []bool{true, false} {
			w := newWorld(t)
			u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
				return errors.Join(writeInTurn("first\n", "second\n")(ctx, tx), w.save(pathA, "first\n"), errNotRestored)
			}}
			e, self := w.engine(t, func(o *engine.Options) {
				o.Fault = func(p engine.Point) {
					if p != point {
						return
					}
					for _, f := range w.after(t, w.record(t).RunID).Files {
						if f.Left {
							panic(crashSentinel{})
						}
					}
				}
			})
			if !runCrashing(func() { _ = e.Apply(t.Context(), u, testPlan()) }) {
				t.Fatalf("the rollback did not reach %s with a file marked as left", point)
			}
			w.table.Kill(self)
			if rec := w.record(t); rec.Status != engine.StatusRestoring {
				t.Fatalf("record = %+v, want an open run", rec)
			}
			next, _ := w.engine(t)
			res, err := next.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: restoreOnly})
			if res.Action != engine.ResumeRestored {
				t.Fatalf("action = %q, want restored and never reapplied", res.Action)
			}
			want := originalState()
			want[pathA] = ptr("first\n")
			w.assertState(t, want, "after the recovery")
			assertLeft(t, w, err, pathA)
		}
	}
}

// TestRecoveryWithoutUsableRecord: with a missing, damaged or unknown
// after.json the recovery changes nothing and the run stays open.
func TestRecoveryWithoutUsableRecord(t *testing.T) {
	tests := []struct {
		name  string
		spoil func(path string) error
	}{
		{"missing", os.Remove},
		{"damaged", func(p string) error {
			return os.WriteFile(p, []byte(`{"version": 1,`), 0o600) //nolint:gosec // test temp journal
		}},
		{"data after the record", func(p string) error {
			data, err := os.ReadFile(p) //nolint:gosec // test temp journal
			if err != nil {
				return err
			}
			return os.WriteFile(p, append(data, "{}\n"...), 0o600) //nolint:gosec // test temp journal
		}},
		{"unknown version", func(p string) error {
			data, err := os.ReadFile(p) //nolint:gosec // test temp journal
			if err != nil {
				return err
			}
			return os.WriteFile(p, []byte(strings.Replace(string(data), `"version": 2`, `"version": 99`, 1)), 0o600) //nolint:gosec // test temp journal
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			u := &testUnit{root: w.root}
			w.abandon(t, engine.PointApplied, u)
			path := w.afterPath(w.record(t).RunID)
			if err := tc.spoil(path); err != nil {
				t.Fatal(err)
			}
			spoiled, _ := os.ReadFile(path) //nolint:gosec // test temp journal
			e, _ := w.engine(t)
			_, err := e.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true})
			w.assertState(t, appliedState(), "after the recovery")
			assertExit(t, "recovery", err, contract.ExitRecoveryBlocks)
			if rec := w.record(t); rec.Status == engine.StatusIdle {
				t.Fatalf("record = %+v, want an open run", rec)
			}
			if now, _ := os.ReadFile(path); string(now) != string(spoiled) { //nolint:gosec // test temp journal
				t.Fatalf("the unusable record was replaced")
			}
		})
	}
}

// TestCrashBetweenRecordAndChange: after.json names a state that was never
// reached. The file is still as before the run, and that is no fault.
func TestCrashBetweenRecordAndChange(t *testing.T) {
	requireFaultInjection(t)
	w := newWorld(t)
	u := &testUnit{root: w.root}
	target := filepath.Join(w.root, pathA)
	e, self := w.engine(t, func(o *engine.Options) {
		o.Fault = func(p engine.Point) {
			if p != engine.PointAtomicTemp {
				return
			}
			// Stop once the state of pathA is recorded and its temporary file
			// waits for the rename.
			temps, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".a.conf.wskit-tmp-*"))
			if len(temps) > 0 && len(w.after(t, w.record(t).RunID).Files) > 0 {
				panic(crashSentinel{})
			}
		}
	})
	if !runCrashing(func() { _ = e.Apply(t.Context(), u, testPlan()) }) {
		t.Fatal("apply did not reach the rename of pathA")
	}
	w.table.Kill(self)
	w.assertState(t, originalState(), "at the crash")
	rec := w.after(t, w.record(t).RunID)
	if rec.Version != 2 || rec.Unit != contract.UnitShell || len(rec.Files) != 1 || rec.Files[0].Path != pathA || len(rec.Files[0].States) != 1 {
		t.Fatalf("after.json = %+v, want the one state planned for pathA", rec)
	}
	next, _ := w.engine(t)
	res, err := next.Resume(t.Context(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true})
	if err != nil || res.Action != engine.ResumeRestored {
		t.Fatalf("resume = %+v, %v; want restored without a fault", res, err)
	}
	w.assertState(t, originalState(), "after the recovery")
	w.assertNoTemps(t)
}

// TestRestoreComparesDirectlyBeforeRename: an edit that lands while the
// restore prepares its temporary file is still seen.
func TestRestoreComparesDirectlyBeforeRename(t *testing.T) {
	requireFaultInjection(t)
	w := newWorld(t)
	target := filepath.Join(w.root, pathA)
	restoring := false
	e, _ := w.engine(t, func(o *engine.Options) {
		o.Fault = func(p engine.Point) {
			restoring = restoring || p == engine.PointRestoreStart
			if !restoring || p != engine.PointAtomicTemp {
				return
			}
			if temps, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".a.conf.wskit-tmp-*")); len(temps) > 0 {
				if err := w.save(pathA, personEdit); err != nil {
					t.Error(err)
				}
			}
		}
	})
	err := e.Apply(t.Context(), &testUnit{root: w.root, verifyOutcome: contract.OutcomeFailed}, testPlan())
	want := originalState()
	want[pathA] = ptr(personEdit)
	w.assertState(t, want, "after the rollback")
	assertLeft(t, w, err, pathA)
}

// TestAfterRecordContent: the record holds every state in order and starts as
// an empty list.
func TestAfterRecordContent(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
		if data, err := os.ReadFile(w.afterPath(w.record(t).RunID)); err != nil || !strings.Contains(string(data), `"files": []`) {
			t.Errorf("record before the first write = %s, %v; want an empty list", data, err)
		}
		full := tx.(contract.Tx)
		return errors.Join(
			full.WriteFile(ctx, pathA, []byte("first\n"), 0o644, owner),
			full.WriteFile(ctx, pathA, []byte("second\n"), 0o600, owner),
			full.Remove(ctx, pathC),
		)
	}}
	if err := e.Apply(t.Context(), u, testPlan()); err != nil {
		t.Fatal(err)
	}
	a := w.after(t, w.record(t).RunID)
	if len(a.Files) != 2 || a.Files[0].Path != pathA || a.Files[1].Path != pathC {
		t.Fatalf("files = %+v, want pathA then pathC", a.Files)
	}
	if len(a.Files[0].States) != 2 {
		t.Fatalf("states of pathA = %+v, want two", a.Files[0].States)
	}
	first, second := a.Files[0].States[0], a.Files[0].States[1]
	if first.Digest != fileDigest("first\n") || first.Mode != 0o644 ||
		second.Digest != fileDigest("second\n") || second.Mode != 0o600 || second.UID != owner.UID {
		t.Fatalf("states of pathA = %+v", a.Files[0].States)
	}
	if st := a.Files[1].States; len(st) != 1 || st[0].Kind != engine.KindAbsent || st[0].Digest != "" {
		t.Fatalf("states of pathC = %+v, want one removal", st)
	}
}
