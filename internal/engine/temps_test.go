package engine_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// assertThere checks which of the names are in dir.
func assertThere(t *testing.T, dir string, want map[string]bool) {
	t.Helper()
	for name, there := range want {
		_, err := os.Lstat(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		if (err == nil) != there {
			t.Errorf("%s is there: %t, want %t", name, err == nil, there)
		}
	}
}

// TestRollbackRemovesOnlyItsOwnUnfinishedCopies: a file of a person whose name
// begins like a temporary file of the kit stays, and so does a link under a name
// of the run, because the kit makes only regular files.
func TestRollbackRemovesOnlyItsOwnUnfinishedCopies(t *testing.T) {
	w := newWorld(t)
	dir, base := filepath.Dir(filepath.Join(w.root, pathA)), filepath.Base(pathA)
	want := map[string]bool{}
	for _, name := range ownNames(base) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("mine\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		want[name] = true
	}
	e, _ := w.engine(t)
	u := &fileApplyUnit{apply: func(ctx context.Context, tx contract.FileTx) error {
		prefix := "." + base + ".wskit-tmp-" + string(w.record(t).RunID) + "-"
		link, unfinished := prefix+"0123456789abcdef", prefix+"fedcba9876543210"
		want[link], want[unfinished] = true, false
		return errors.Join(
			os.Symlink("somewhere", filepath.Join(dir, link)),
			os.WriteFile(filepath.Join(dir, unfinished), []byte("half\n"), 0o600),
			tx.(contract.Tx).WriteFile(ctx, pathA, []byte("kit\n"), 0o600, contract.Owner{UID: os.Getuid(), GID: os.Getgid()}),
			errNotRestored,
		)
	}}
	if err := e.Apply(t.Context(), u, testPlan()); !errors.Is(err, engine.ErrApplyFailed) {
		t.Fatalf("err = %v, want ErrApplyFailed", err)
	}
	w.assertState(t, originalState(), "after the rollback")
	assertThere(t, dir, want)
}

// TestJournalKeepsForeignNames: in its own folders too, the kit removes only
// what it can have made.
func TestJournalKeepsForeignNames(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	apply := func() {
		t.Helper()
		u := &fileApplyUnit{apply: func(context.Context, contract.FileTx) error { return nil }}
		if err := e.Apply(t.Context(), u, testPlan()); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	want := map[string]bool{
		".record.json.wskit-tmp-notes":            true,
		"notes.wskit-tmp-0123456789abcdef":        true,
		".record.json.wskit-tmp-0123456789abcdef": false,
	}
	for name := range want {
		if err := os.WriteFile(filepath.Join(w.journal, name), []byte("text\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	assertThere(t, w.journal, want)
}
