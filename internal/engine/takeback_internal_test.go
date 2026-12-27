package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const (
	cutHeld  = "/etc/held.conf"  // there before the run, and changed by it
	cutAdded = "/etc/added.conf" // made by the run
	cutGone  = "/etc/gone.conf"  // removed by the run

	cutOld = "old\n"
	cutNew = "new\n"
)

// cutUnit changes one file, adds one and removes one.
type cutUnit struct{ oneFileUnit }

func (u cutUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{
		Unit: u.ID(), Scope: contract.ScopeUser, OwnedPaths: []string{cutHeld, cutAdded, cutGone},
	}, nil
}

func (u cutUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	self := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	return errors.Join(
		tx.WriteFile(ctx, cutHeld, []byte(cutNew), 0o600, self),
		tx.WriteFile(ctx, cutAdded, []byte(cutNew), 0o600, self),
		tx.Remove(ctx, cutGone),
	)
}

// cutWorld is a machine on which a run can be cut off at any change of a folder.
type cutWorld struct {
	dir   string
	table *platformtest.ProcessTable
	run   contract.RunID

	providers map[contract.StateProviderName]contract.StateProvider
}

func newCutWorld(t *testing.T) *cutWorld {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &cutWorld{dir: dir, table: platformtest.NewProcessTable("boot")}
	if err := os.MkdirAll(w.path("/etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{cutHeld, cutGone} {
		w.put(t, name, cutOld, 0o600)
	}
	return w
}

func (w *cutWorld) path(name string) string { return filepath.Join(w.dir, "root", name) }

func (w *cutWorld) put(t *testing.T, name, text string, mode fs.FileMode) {
	t.Helper()
	if err := os.WriteFile(w.path(name), []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(w.path(name), mode); err != nil {
		t.Fatal(err)
	}
}

// text is the content of a file, or empty when there is none.
func (w *cutWorld) text(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(w.path(name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

// cut is the panic of a program that ends at once. The engine does nothing in
// deferred code but free its locks, as the system does for a killed program.
type cut struct{}

// program runs do with an engine of a new process, which is dead afterwards.
// It ends at the change of a folder for which stop is true, and program then
// returns true. guarded says whether the runs have a safety timer.
func (w *cutWorld) program(t *testing.T, guarded bool, stop func(op, name string) bool, do func(*Engine)) (wasCut bool) {
	t.Helper()
	self := w.table.Spawn()
	journal := filepath.Join(w.dir, "journal")
	o := Options{
		JournalDir: journal, HostLock: filepath.Join(w.dir, "host.lock"), Root: filepath.Join(w.dir, "root"),
		Scope: contract.ScopeUser, Containment: platformtest.NewContainment(w.table), Inspector: w.table.Inspector(self),
		Providers: w.providers,
	}
	if guarded {
		o.BeforeChange = func(_ context.Context, r StartingRun) error { w.run = r.RunID; return nil }
	}
	e, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	seedInternalAccountBaseline(t, journal)
	if stop != nil {
		e.opts.traceFn = func(op, dir, name string) {
			if stop(op, filepath.Join(dir, name)) {
				panic(cut{})
			}
		}
	}
	defer func() {
		w.table.Kill(self)
		if r := recover(); r != nil {
			if _, ok := r.(cut); !ok {
				panic(r)
			}
			wasCut = true
		}
	}()
	do(e)
	return false
}

// apply runs the unit and reports whether it was cut off.
func (w *cutWorld) apply(t *testing.T, guarded bool, stop func(op, name string) bool) bool {
	t.Helper()
	return w.program(t, guarded, stop, func(e *Engine) {
		if err := e.Apply(t.Context(), cutUnit{}, contract.Plan{ID: "p", Unit: contract.UnitShell, Digest: "d"}); err != nil {
			t.Fatal(err)
		}
	})
}

// takeBack takes the run back and returns the names of what it left.
func (w *cutWorld) takeBack(t *testing.T, stop func(op, name string) bool) (left []string, wasCut bool) {
	t.Helper()
	wasCut = w.program(t, false, stop, func(e *Engine) {
		if w.run == "" {
			rec, err := e.readRecord()
			if err != nil || rec == nil {
				t.Fatalf("record = %+v, %v", rec, err)
			}
			w.run = rec.RunID
		}
		res, err := e.TakeBack(t.Context(), w.run)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range res.Left {
			left = append(left, l.Target)
		}
	})
	return left, wasCut
}

// want checks that every file is as before the run, but for those in left.
func (w *cutWorld) want(t *testing.T, what string, left []string) {
	t.Helper()
	for name, was := range map[string]string{cutHeld: cutOld, cutAdded: "", cutGone: cutOld} {
		if back := w.text(t, name) == was; back == slices.Contains(left, name) {
			t.Errorf("%s: %s is back: %t, and named: %t", what, name, back, !back)
		}
	}
	names, err := os.ReadDir(w.path("/etc"))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if isTempName(n.Name()) {
			t.Errorf("%s: %s is left over", what, n.Name())
		}
	}
}

// nth stops at the nth change of a folder. The engine syncs the folder after each
// one, and a killed program leaves the same files directly before that and after.
func nth(n int) func(op, name string) bool {
	return func(op, _ string) bool {
		if op == traceSync {
			n--
		}
		return op == traceSync && n == 0
	}
}

// renamed stops when the run has put its file at path and has not noted that.
func (w *cutWorld) renamed(name string) func(op, at string) bool {
	return func(op, at string) bool { return op == traceEntry && at == w.path(name) }
}

// noted stops when the run has noted what it is about to write first, and has
// not written it.
func (w *cutWorld) noted(op, at string) bool {
	_, err := os.Stat(w.path(cutAdded))
	return op == traceSync && filepath.Base(filepath.Dir(at)) == backupsDir &&
		errors.Is(err, fs.ErrNotExist) && w.states() == 1
}

// states counts the states that the run has noted.
func (w *cutWorld) states() int {
	names, err := filepath.Glob(filepath.Join(w.dir, "journal", backupsDir, "*", afterFile))
	if err != nil || len(names) != 1 {
		return 0
	}
	var r runAfter
	if found, err := readJSON(names[0], &r); err != nil || !found {
		return 0
	}
	return len(r.Files)
}

// TestGuardedRunCutOffAnywhereGoesBack cuts a run with a safety timer off at
// every change of a folder. Everything goes back.
func TestGuardedRunCutOffAnywhereGoesBack(t *testing.T) {
	t.Parallel()
	for n := 1; ; n++ {
		w := newCutWorld(t)
		if !w.apply(t, true, nth(n)) {
			if n < 10 {
				t.Fatalf("only %d places: the run was not cut off inside", n-1)
			}
			return
		}
		if w.run == "" {
			continue // before the timer started, so nothing has changed
		}
		left, _ := w.takeBack(t, nil)
		if len(left) > 0 {
			t.Errorf("place %d: left = %v", n, left)
		}
		w.want(t, "after the take-back", left)
	}
}

// TestTakeBackCutOffAnywhereGoesOn cuts the take-back off at every change of a
// folder, for a finished run and for one that was itself cut off. The next one
// finishes the work.
func TestTakeBackCutOffAnywhereGoesOn(t *testing.T) {
	t.Parallel()
	for name, unfinished := range map[string]bool{"finished run": false, "unfinished write": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for n := 1; ; n++ {
				w := newCutWorld(t)
				var stop func(op, name string) bool
				if unfinished {
					stop = w.renamed(cutAdded)
				}
				if w.apply(t, true, stop) != unfinished {
					t.Fatal("the run did not end as planned")
				}
				if _, wasCut := w.takeBack(t, nth(n)); !wasCut {
					if n < 10 {
						t.Fatalf("only %d places: the take-back was not cut off inside", n-1)
					}
					return
				}
				left, _ := w.takeBack(t, nil)
				if len(left) > 0 {
					t.Errorf("place %d: left = %v", n, left)
				}
				w.want(t, "after the second take-back", left)
			}
		})
	}
}

// TestTakeBackThatBeganCannotBeConfirmed: an answer that comes after the first
// change of a take-back would leave the machine half way back.
func TestTakeBackThatBeganCannotBeConfirmed(t *testing.T) {
	t.Parallel()
	for n := 1; ; n++ {
		w := newCutWorld(t)
		w.apply(t, true, nil)
		if _, wasCut := w.takeBack(t, nth(n)); !wasCut {
			t.Fatal("the take-back was never cut off after its beginning")
		}
		began := false
		w.program(t, false, nil, func(e *Engine) {
			if began = e.takeBackBegan(w.run); !began {
				return
			}
			if err := e.ConfirmRun(t.Context(), w.run); !errors.Is(err, ErrRecoveryPending) {
				t.Errorf("ConfirmRun = %v", err)
			}
			if err := e.writeJSON(e.confirmedPath(w.run), confirmation{RunID: w.run}); err != nil {
				t.Fatal(err)
			}
			if ok, err := e.RunConfirmed(w.run); ok || err != nil {
				t.Errorf("RunConfirmed = %t, %v", ok, err)
			}
		})
		if began {
			left, _ := w.takeBack(t, nil)
			w.want(t, "after the second take-back", left)
			return
		}
	}
}

// TestUnfinishedWriteWithoutATimerStays: every other run keeps the strict rule.
func TestUnfinishedWriteWithoutATimerStays(t *testing.T) {
	t.Parallel()
	for name, guarded := range map[string]bool{"without a timer": false, "with a timer": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newCutWorld(t)
			if !w.apply(t, guarded, w.renamed(cutHeld)) {
				t.Fatal("the run was not cut off")
			}
			if got := w.text(t, cutHeld); got != cutNew {
				t.Fatalf("%s holds %q when the run was cut off", cutHeld, got)
			}
			left, _ := w.takeBack(t, nil)
			if named := slices.Equal(left, []string{cutHeld}); named == guarded {
				t.Errorf("left = %v", left)
			}
			w.want(t, "after the take-back", left)
		})
	}
}

// TestUnfinishedWriteThatSomebodyChangedStays: what a person does between the
// end of the program and the take-back stays, however small it is.
func TestUnfinishedWriteThatSomebodyChangedStays(t *testing.T) {
	t.Parallel()
	const mine = "mine\n"
	edits := map[string]func(t *testing.T, w *cutWorld){
		"other bytes":           func(t *testing.T, w *cutWorld) { w.put(t, cutHeld, mine, 0o600) },
		"same length":           func(t *testing.T, w *cutWorld) { w.put(t, cutHeld, "nEw\n", 0o600) },
		"cut short":             func(t *testing.T, w *cutWorld) { w.put(t, cutHeld, "", 0o600) },
		"more bytes":            func(t *testing.T, w *cutWorld) { w.put(t, cutHeld, cutNew+mine, 0o600) },
		"same bytes, more open": func(t *testing.T, w *cutWorld) { w.put(t, cutHeld, cutNew, 0o640) },
		"removed": func(t *testing.T, w *cutWorld) {
			if err := os.Remove(w.path(cutHeld)); err != nil {
				t.Fatal(err)
			}
		},
		"a link to the same bytes": func(t *testing.T, w *cutWorld) {
			if err := os.Rename(w.path(cutHeld), w.path("/etc/mine")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("mine", w.path(cutHeld)); err != nil {
				t.Fatal(err)
			}
		},
	}
	moments := map[string]func(w *cutWorld) func(op, name string) bool{
		"before the write": func(w *cutWorld) func(op, name string) bool { return w.noted },
		"after the write":  func(w *cutWorld) func(op, name string) bool { return w.renamed(cutHeld) },
	}
	for when, stop := range moments {
		for what, edit := range edits {
			t.Run(when+"/"+what, func(t *testing.T) {
				t.Parallel()
				w := newCutWorld(t)
				if !w.apply(t, true, stop(w)) {
					t.Fatal("the run was not cut off")
				}
				edit(t, w)
				look := func() (string, fs.FileMode) {
					st, err := os.Lstat(w.path(cutHeld))
					if errors.Is(err, fs.ErrNotExist) {
						return "", 0
					}
					if err != nil {
						t.Fatal(err)
					}
					return w.text(t, cutHeld), st.Mode()
				}
				text, mode := look()
				left, _ := w.takeBack(t, nil)
				if !slices.Equal(left, []string{cutHeld}) {
					t.Errorf("left = %v, want %s", left, cutHeld)
				}
				if now, nowMode := look(); now != text || nowMode != mode {
					t.Errorf("the edit %q (%v) became %q (%v)", text, mode, now, nowMode)
				}
			})
		}
	}
}

// TestUnfinishedWriteIsOnlyTheLastOne: only what the run was about to write
// counts. Its own earlier text at the same path is not that.
func TestUnfinishedWriteIsOnlyTheLastOne(t *testing.T) {
	t.Parallel()
	first := fileState{Kind: KindFile, Digest: digest([]byte("first\n")), Mode: 0o600, Inode: 1}
	last := fileState{Kind: KindFile, Digest: digest([]byte("last\n")), Mode: 0o600, Inode: 2}
	unnoted := last // as a run without a safety timer notes it, or a command wrote it
	unnoted.Inode = 0
	gone := fileState{Kind: KindAbsent}
	for name, c := range map[string]struct {
		states []fileState
		live   fileState
		inode  uint64
		left   bool
		want   bool
	}{
		"the last write":                   {states: []fileState{first, last}, live: last, inode: 2, want: true},
		"the same content in another file": {states: []fileState{first, last}, live: last, inode: 3},
		"another content in the same file": {states: []fileState{last}, live: first, inode: 2},
		"an earlier write":                 {states: []fileState{first, last}, live: first, inode: 1},
		"a removal":                        {states: []fileState{gone}, live: gone},
		"a write without a number":         {states: []fileState{unnoted}, live: last, inode: 2},
		"a file that a restore let be":     {states: []fileState{last}, live: last, inode: 2, left: true},
		"a file that the run never had":    {live: last, inode: 2, left: true},
	} {
		live := c.live.entry(cutHeld)
		live.id.ino = c.inode
		a := &afterLog{rec: runAfter{Files: []fileAfter{{Path: cutHeld, States: c.states, Left: c.left}}}}
		if got := a.owns(live); got != c.want {
			t.Errorf("%s: owns = %t", name, got)
		}
	}
}
