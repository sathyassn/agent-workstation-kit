package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentplacement"
)

// These tests use the real agent-placement unit on real files, because a
// stand-in unit hides what happens to a person's startup files.

const (
	ownZshrc  = "alias ll='ls -l'\n"
	ownBashrc = "export EDITOR=vi\n"
	laterLine = "export ADDED_LATER=1\n"
	wrapper   = ".local/bin/agent-work-shell"
)

var errCrash = errors.New("simulated crash")

// placementWorld is one account with its own startup files.
type placementWorld struct {
	*world
	home string
	now  time.Time
	// fault sees every boundary of the engine in a faultinject build.
	fault func(engine.Point)
}

func newPlacementWorld(t *testing.T) *placementWorld {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("agent-placement runs on Linux and macOS")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &placementWorld{world: worldAt(dir), home: filepath.Join(dir, "home"), now: time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)}
	if err := os.Mkdir(w.home, 0o700); err != nil {
		t.Fatal(err)
	}
	w.write(t, ".zshrc", ownZshrc)
	w.write(t, ".bashrc", ownBashrc)
	if err := os.Chmod(w.path(".bashrc"), 0o640); err != nil { //nolint:gosec // a mode the kit must put back
		t.Fatal(err)
	}
	return w
}

func (w *placementWorld) path(name string) string { return filepath.Join(w.home, name) }

func (w *placementWorld) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(w.path(name), []byte(content), 0o600); err != nil { //nolint:gosec // the test's own home
		t.Fatal(err)
	}
}

// edit is a person's later change to a file.
func (w *placementWorld) edit(t *testing.T, name string) {
	t.Helper()
	data, err := os.ReadFile(w.path(name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	w.write(t, name, string(data)+laterLine)
}

// files returns every file below dir with its mode and content.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name, _ := filepath.Rel(dir, p)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			out[name] = "link " + target
			return err
		}
		data, err := os.ReadFile(p) //nolint:gosec // the test's own folder
		out[name] = info.Mode().String() + " " + string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (w *placementWorld) live(t *testing.T) map[string]string { t.Helper(); return files(t, w.home) }

func assertFiles(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if maps.Equal(got, want) {
		return
	}
	for name := range maps.Keys(want) {
		if got[name] != want[name] {
			t.Errorf("%s: %s = %q, want %q", what, name, got[name], want[name])
		}
	}
	for name := range maps.Keys(got) {
		if _, ok := want[name]; !ok {
			t.Errorf("%s: %s = %q, want no such file", what, name, got[name])
		}
	}
}

func (w *placementWorld) unit(t *testing.T, hook bool) *agentplacement.Unit {
	t.Helper()
	u, err := agentplacement.New(agentplacement.Options{
		Home: w.home, Topology: contract.TopologySingle, ShellHook: &hook,
		Processes: func(context.Context) ([]agentplacement.Process, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (w *placementWorld) open(t *testing.T) *engine.Engine {
	t.Helper()
	e, _ := w.engine(t, w.options)
	return e
}

func (w *placementWorld) options(o *engine.Options) {
	o.Root, o.PublicExportDir = "", ""
	engine.SetHostPackageDBPrefixesForTest(o, []string{})
	o.Now = func() time.Time { w.now = w.now.Add(time.Second); return w.now }
	o.Fault = func(p engine.Point) {
		if w.fault != nil {
			w.fault(p)
		}
	}
}

func (w *placementWorld) apply(t *testing.T, hook bool) error {
	t.Helper()
	return w.applyWith(t, w.open(t), hook)
}

func (w *placementWorld) applyWith(t *testing.T, e *engine.Engine, hook bool) error {
	t.Helper()
	u := w.unit(t, hook)
	p, err := e.Plan(t.Context(), u, contract.Inputs{})
	if err != nil {
		return err
	}
	return e.Apply(t.Context(), u, p)
}

func (w *placementWorld) mustApply(t *testing.T, hook bool) {
	t.Helper()
	if err := w.apply(t, hook); err != nil {
		t.Fatalf("apply: %v", err)
	}
}

// crashAt runs do and ends it at the n-th boundary, as a killed process
// would. It reports false when do finished before that.
func (w *placementWorld) crashAt(t *testing.T, n int, do func(e *engine.Engine) error) (crashed bool) {
	t.Helper()
	self := w.table.Spawn()
	e, _ := w.engine(t, w.options, func(o *engine.Options) { o.Inspector = w.table.Inspector(self) })
	count := 0
	w.fault = func(engine.Point) {
		if count++; count == n {
			panic(errCrash)
		}
	}
	defer func() {
		w.fault = nil
		w.table.Kill(self)
		if r := recover(); r != nil {
			if r != errCrash { //nolint:errorlint // the exact value this test panics with
				panic(r)
			}
			crashed = true
		}
	}()
	if err := do(e); err != nil {
		t.Fatalf("boundary %d: the run failed instead of being cut off: %v", n, err)
	}
	return false
}

// putBack previews and applies one put-back.
func (w *placementWorld) putBack(t *testing.T) (engine.RecoveryResult, error) {
	t.Helper()
	e := w.open(t)
	p, err := e.PlanPutBack(t.Context())
	if err != nil {
		return engine.RecoveryResult{}, err
	}
	return e.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
}

func (w *placementWorld) undo(t *testing.T) (engine.RecoveryResult, error) {
	t.Helper()
	return undoWith(t, w.open(t))
}

func undoWith(t *testing.T, e *engine.Engine) (engine.RecoveryResult, error) {
	t.Helper()
	p, err := e.PlanUndo(t.Context())
	if err != nil {
		return engine.RecoveryResult{}, err
	}
	return e.Undo(t.Context(), engine.ApprovalPhrase(p.Digest))
}

func (w *placementWorld) assertClosed(t *testing.T, what string) {
	t.Helper()
	if rec := w.record(t); rec != nil && rec.Status != engine.StatusIdle {
		t.Fatalf("%s: the run is still %s", what, rec.Status)
	}
}

func assertExit(t *testing.T, what string, err error, want contract.ExitCode) {
	t.Helper()
	if got := engine.ExitCode(err); got != want {
		t.Fatalf("%s: exit %d (%v), want %d", what, got, err, want)
	}
}

// journalFile is a file of the newest run, or of the journal itself.
func (w *placementWorld) journalFile(t *testing.T, name string) string {
	t.Helper()
	rec := w.record(t)
	switch name {
	case "record.json", "units.json":
		return filepath.Join(w.journal, name)
	case "receipt":
		return filepath.Join(w.journal, "receipts", string(rec.RunID)+".json")
	default:
		return filepath.Join(w.journal, "backups", string(rec.RunID), name)
	}
}

// change rewrites one JSON file of the journal.
func change(t *testing.T, path string, edit func(doc map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own journal
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	edit(doc)
	if data, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ownership is the owner, the group and one extended attribute of a file. The
// tests of the metadata cover access control lists.
func ownership(t *testing.T, path string) string {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		t.Fatal(err)
	}
	attr, ok := getXattrValue(t, path, xattrName())
	return fmt.Sprintf("%d %d %q %t", st.Uid, st.Gid, attr, ok)
}

func TestUndoReturnsEveryFileExactly(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	// The startup file has a group and an attribute that a new file has not.
	zshrc := w.path(".zshrc")
	setXattrValue(t, zshrc, xattrName(), []byte("mine"))
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	plain := ownership(t, w.path(".bashrc"))
	for _, gid := range groups {
		if err := os.Chown(zshrc, -1, gid); err == nil && !strings.HasPrefix(ownership(t, zshrc), plain[:strings.Index(plain, `"`)]) {
			break
		}
	}
	owned := ownership(t, zshrc)
	defer func() {
		if got := ownership(t, zshrc); got != owned {
			t.Errorf("owner, group and attribute = %s, want %s", got, owned)
		}
	}()
	before := w.live(t)
	w.mustApply(t, false)
	w.mustApply(t, true)
	if maps.Equal(w.live(t), before) {
		t.Fatal("the applies changed nothing")
	}
	res, err := w.undo(t)
	if err != nil {
		t.Fatal(err)
	}
	assertFiles(t, "after the undo", w.live(t), before)
	w.assertClosed(t, "after the undo")
	if res.Action != engine.RecoveryUndo || len(res.Targets) == 0 {
		t.Fatalf("result = %+v", res)
	}
	p, err := w.open(t).PlanUndo(t.Context())
	if err != nil || p.Action != engine.RecoveryNothing {
		t.Fatalf("a second undo = %+v, %v, want nothing to do", p, err)
	}
	// The next runs start a new history, also after a person's edit.
	w.edit(t, ".zshrc")
	edited := w.live(t)
	w.mustApply(t, true)
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, "after the second undo", w.live(t), edited)
}

func TestUndoChangesNothingWhenAFileDiffers(t *testing.T) {
	t.Parallel()
	for name, differ := range map[string]func(t *testing.T, w *placementWorld){
		"edited": func(t *testing.T, w *placementWorld) { t.Helper(); w.edit(t, ".zshrc") },
		"other permissions": func(t *testing.T, w *placementWorld) {
			t.Helper()
			if err := os.Chmod(w.path(".zshrc"), 0o644); err != nil { //nolint:gosec // the difference under test
				t.Fatal(err)
			}
		},
		"removed": func(t *testing.T, w *placementWorld) {
			t.Helper()
			if err := os.Remove(w.path(".zshrc")); err != nil {
				t.Fatal(err)
			}
		},
		"now a link": func(t *testing.T, w *placementWorld) {
			t.Helper()
			if err := os.Rename(w.path(".zshrc"), w.path("dotfiles-zshrc")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("dotfiles-zshrc", w.path(".zshrc")); err != nil {
				t.Fatal(err)
			}
		},
		"now a hard link": func(t *testing.T, w *placementWorld) {
			t.Helper()
			if err := os.Link(w.path(".zshrc"), w.path("second-name")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			w.mustApply(t, true)
			differ(t, w)
			w.edit(t, wrapper)
			before := w.live(t)

			_, err := w.undo(t)
			assertExit(t, "undo", err, contract.ExitDriftFound)
			for _, file := range []string{".zshrc", wrapper} {
				if !strings.Contains(err.Error(), w.path(file)) {
					t.Errorf("the message does not name %s: %v", file, err)
				}
			}
			if strings.Contains(err.Error(), w.path(".bashrc")) {
				t.Errorf("the message names an unchanged file: %v", err)
			}
			assertFiles(t, "after the refused undo", w.live(t), before)
			w.assertClosed(t, "after the refused undo")
		})
	}
}

// An edit between two runs is in the "before" of the later one. Going back
// past it would lose it.
func TestUndoRefusesAnEditBetweenTwoRuns(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	w.edit(t, ".zshrc")
	w.mustApply(t, false) // removes the hook and keeps the added line
	before := w.live(t)
	_, err := w.undo(t)
	assertExit(t, "undo", err, contract.ExitDriftFound)
	if !strings.Contains(err.Error(), w.path(".zshrc")) {
		t.Errorf("the message does not name the file: %v", err)
	}
	assertFiles(t, "after the refused undo", w.live(t), before)
}

func TestApprovalNamesOneRunAndItsState(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	e := w.open(t)
	p, err := e.PlanUndo(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	before := w.live(t)
	for _, phrase := range []string{"", "000000000000", string(p.Digest)} {
		_, err := e.Undo(t.Context(), phrase)
		assertExit(t, "undo with phrase "+phrase, err, contract.ExitPersonMustAct)
	}
	assertFiles(t, "after the wrong approvals", w.live(t), before)

	// Another run after the preview needs another approval.
	w.mustApply(t, false)
	before = w.live(t)
	_, err = e.Undo(t.Context(), engine.ApprovalPhrase(p.Digest))
	assertExit(t, "undo with the approval of an older plan", err, contract.ExitPersonMustAct)
	assertFiles(t, "after the old approval", w.live(t), before)
}

func TestRootJournalHasNoPutBackOrUndo(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	e, _ := w.engine(t, func(o *engine.Options) { o.Scope = contract.ScopeRoot })
	_, err := e.PlanPutBack(t.Context())
	assertExit(t, "put-back", err, contract.ExitRefused)
	_, err = e.PlanUndo(t.Context())
	assertExit(t, "undo", err, contract.ExitRefused)
}

func TestUndoReadsTheRecordOfAlpha1(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	before := w.live(t)
	w.mustApply(t, true)
	asAlpha1(t, w)
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, "after the undo", w.live(t), before)
}

// damages are journals that nothing may be concluded from.
func damages() map[string]func(t *testing.T, w *placementWorld) {
	overwrite := func(name, content string) func(t *testing.T, w *placementWorld) {
		return func(t *testing.T, w *placementWorld) {
			t.Helper()
			if err := os.WriteFile(w.journalFile(t, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	remove := func(name string) func(t *testing.T, w *placementWorld) {
		return func(t *testing.T, w *placementWorld) {
			t.Helper()
			if err := os.Remove(w.journalFile(t, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	edit := func(name string, f func(doc map[string]any)) func(t *testing.T, w *placementWorld) {
		return func(t *testing.T, w *placementWorld) { t.Helper(); change(t, w.journalFile(t, name), f) }
	}
	return map[string]func(t *testing.T, w *placementWorld){
		"record: empty":                    overwrite("record.json", ""),
		"record: no fields":                overwrite("record.json", "{}"),
		"record: unknown version":          edit("record.json", func(d map[string]any) { d["version"] = 99 }),
		"record: unknown field":            edit("record.json", func(d map[string]any) { d["new_field"] = 1 }),
		"changes: empty":                   overwrite("after.json", ""),
		"changes: no fields":               overwrite("after.json", "{}"),
		"changes: unknown version":         edit("after.json", func(d map[string]any) { d["version"] = 99 }),
		"changes: other run":               edit("after.json", func(d map[string]any) { d["run_id"] = "r0000000000000000" }),
		"changes: other unit":              edit("after.json", func(d map[string]any) { d["unit"] = "shell" }),
		"backup list: missing":             remove("manifest.json"),
		"backup list: empty":               overwrite("manifest.json", ""),
		"backup list: names no files":      edit("manifest.json", func(d map[string]any) { d["entries"] = []any{} }),
		"backup: missing":                  remove("0"),
		"backup: other content":            overwrite("0", "something else\n"),
		"backup: empty":                    overwrite("0", ""),
		"backup list: other unit":          edit("manifest.json", func(d map[string]any) { d["unit"] = "shell" }),
		"changes: a file without a backup": edit("after.json", renameFirstFile),
		"changes: the list is empty":       edit("after.json", func(d map[string]any) { d["files"] = []any{} }),
		"changes: no checksum":             edit("after.json", func(d map[string]any) { delete(d, "checksum") }),
		"changes: a mark is gone": edit("after.json", func(d map[string]any) {
			list, _ := d["files"].([]any)
			first, _ := list[0].(map[string]any)
			delete(first, "placed")
		}),
	}
}

func renameFirstFile(doc map[string]any) {
	list, _ := doc["files"].([]any)
	first, _ := list[0].(map[string]any)
	first["path"] = "/nowhere/else"
}

func resultDamages() map[string]func(doc map[string]any) {
	return map[string]func(doc map[string]any){
		"result: no fields":       func(d map[string]any) { clear(d) },
		"result: no outcome":      func(d map[string]any) { d["outcome"] = "" },
		"result: unknown outcome": func(d map[string]any) { d["outcome"] = "stale" },
		"result: no time":         func(d map[string]any) { d["time"] = time.Time{} },
		"result: other run":       func(d map[string]any) { d["run_id"] = "r0000000000000000" },
		"result: a change is missing": func(d map[string]any) {
			list, _ := d["changes"].([]any)
			target := ""
			d["changes"] = slices.DeleteFunc(list, func(c any) bool {
				m, _ := c.(map[string]any)
				name, _ := m["target"].(string)
				if target == "" {
					target = name
				}
				return name == target
			})
		},
	}
}

func assertUnusable(t *testing.T, w *placementWorld, command func(t *testing.T) (engine.RecoveryResult, error)) {
	t.Helper()
	live, journal := w.live(t), files(t, w.journal)
	delete(journal, "journal.lock")
	_, err := command(t)
	assertExit(t, "damaged journal", err, contract.ExitRecoveryBlocks)
	if !errors.Is(err, engine.ErrRecordUnusable) {
		t.Errorf("the message does not say that the journal is unusable: %v", err)
	}
	assertFiles(t, "after the refusal", w.live(t), live)
	after := files(t, w.journal)
	delete(after, "journal.lock")
	assertFiles(t, "journal after the refusal", after, journal)
}

func TestUndoChangesNothingWithADamagedJournal(t *testing.T) {
	t.Parallel()
	all := damages()
	for name, edit := range resultDamages() {
		all[name] = func(t *testing.T, w *placementWorld) { t.Helper(); change(t, w.journalFile(t, "receipt"), edit) }
	}
	all["result: missing"] = func(t *testing.T, w *placementWorld) {
		t.Helper()
		if err := os.Remove(w.journalFile(t, "receipt")); err != nil {
			t.Fatal(err)
		}
	}
	all["record: missing"] = func(t *testing.T, w *placementWorld) {
		t.Helper()
		if err := os.Remove(w.journalFile(t, "record.json")); err != nil {
			t.Fatal(err)
		}
	}
	for name, damage := range all {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newPlacementWorld(t)
			w.mustApply(t, true)
			damage(t, w)
			assertUnusable(t, w, w.undo)
		})
	}
}

func TestUndoIsNotAvailableWithoutTheRecordOfChanges(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	if err := os.Remove(w.journalFile(t, "after.json")); err != nil {
		t.Fatal(err)
	}
	before := w.live(t)
	_, err := w.undo(t)
	assertExit(t, "undo", err, contract.ExitRefused)
	assertFiles(t, "after the refused undo", w.live(t), before)
}
