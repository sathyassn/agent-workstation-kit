package engine_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// ReadHistory lists what each run found and left. After an undo it is empty.
func TestReadHistory(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	read := func() engine.History {
		t.Helper()
		h, err := engine.ReadHistory(t.Context(), w.journal, engine.JournalAccess{Inspector: w.table.Inspector(w.table.Spawn())})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if h := read(); h.Changed || len(h.Files) > 0 {
		t.Fatalf("without a journal = %+v", h)
	}
	digest := func(name string) contract.Digest {
		data, err := os.ReadFile(w.path(name))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		return contract.Digest(hex.EncodeToString(sum[:]))
	}
	w.mustApply(t, true)
	first := digest(".zshrc")
	w.mustApply(t, false)

	h := read()
	zshrc, script := h.Files[w.path(".zshrc")], h.Files[w.path(wrapper)]
	if !h.Changed || len(zshrc) != 2 || len(script) != 1 {
		t.Fatalf("after two runs = %+v", h)
	}
	if !zshrc[0].Existed || string(zshrc[0].Found) != ownZshrc || zshrc[0].Left != first {
		t.Errorf("first run = %+v", zshrc[0])
	}
	if zshrc[1].Run <= zshrc[0].Run || zshrc[1].Left != digest(".zshrc") {
		t.Errorf("second run = %+v", zshrc[1])
	}
	if script[0].Existed || len(script[0].Found) > 0 || script[0].Left != digest(wrapper) {
		t.Errorf("a new file = %+v", script[0])
	}
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	if h := read(); h.Changed || len(h.Files) > 0 {
		t.Errorf("after the undo: changed %v, %d files", h.Changed, len(h.Files))
	}
	if _, err := engine.ReadHistory(t.Context(), filepath.Base(w.journal), engine.JournalAccess{}); err == nil {
		t.Error("a relative journal folder was read")
	}
}

// An undo counts only while it holds, and a run after it starts anew.
func TestReadHistoryAfterAnUndo(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	zshrc := w.path(".zshrc")
	// steps counts the steps of .zshrc and the files that have any.
	steps := func(when string, changed bool, ofZshrc, inFiles int) {
		t.Helper()
		h, err := engine.ReadHistory(t.Context(), w.journal, engine.JournalAccess{Inspector: w.table.Inspector(w.table.Spawn())})
		if err != nil {
			t.Fatal(err)
		}
		if h.Changed != changed || len(h.Files[zshrc]) != ofZshrc || len(h.Files) != inFiles {
			t.Errorf("%s: changed %v, %d steps, %d files, want %v, %d, %d", when, h.Changed, len(h.Files[zshrc]), len(h.Files), changed, ofZshrc, inFiles)
		}
	}
	w.mustApply(t, true)
	wrote, err := os.ReadFile(zshrc) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	all := len(w.live(t))
	steps("after the first run", true, 1, all)
	if _, err := w.undo(t); err != nil {
		t.Fatal(err)
	}
	steps("after the undo", false, 0, 0)
	w.write(t, ".zshrc", ownZshrc+"a line of the person\n")
	steps("after an edit that has nothing of the kit", false, 0, 0)
	// Somebody puts back what the kit had written. Only that file counts again.
	w.write(t, ".zshrc", string(wrote))
	steps("after the undo was taken back by hand", true, 1, 1)
	w.write(t, ".zshrc", ownZshrc)
	steps("after the way back by hand", false, 0, 0)
	// The run before the undo does not count for the next one.
	w.mustApply(t, true)
	steps("after a new run", true, 1, all)
}

// A reader of the history has no provider: the desktop of a setting can be
// missing. What the journal notes about the setting is enough.
func TestReadHistoryWithoutTheProviderOfASetting(t *testing.T) {
	t.Parallel()
	w := newPlacementWorld(t)
	b := &boxes{FakeStateProvider: contracttest.NewFakeStateProvider("box", map[contract.StateKey]contract.State{outerBox: {}, innerBox: {}})}
	open := func() *engine.Engine {
		e, _ := w.engine(t, w.options, func(o *engine.Options) {
			o.Providers = map[contract.StateProviderName]contract.StateProvider{b.Name(): b}
		})
		return e
	}
	changed := func(when string, want bool) {
		t.Helper()
		h, err := engine.ReadHistory(t.Context(), w.journal, engine.JournalAccess{Inspector: w.table.Inspector(w.table.Spawn())})
		if err != nil || h.Changed != want || len(h.Files) > 0 {
			t.Errorf("%s: %+v, %v, want changed %v", when, h, err, want)
		}
	}
	e, u := open(), boxUnit{b}
	p, err := e.Plan(t.Context(), u, contract.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Apply(t.Context(), u, p); err != nil {
		t.Fatal(err)
	}
	changed("after the run", true)
	if _, err := undoWith(t, open()); err != nil {
		t.Fatal(err)
	}
	changed("after the undo", false)
}
