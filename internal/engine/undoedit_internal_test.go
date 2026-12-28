package engine

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// These tests let a person edit a file around and during an undo. They run for
// the take-back of the safety timer, and for Undo, which the commands use.

const personText = "the person wrote this\n"

// quietUnit names two files and changes only cutHeld.
type quietUnit struct{ oneFileUnit }

func (u quietUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{Unit: u.ID(), Scope: contract.ScopeUser, OwnedPaths: []string{cutHeld, cutGone}}, nil
}

func (u quietUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return tx.WriteFile(ctx, cutHeld, []byte(cutNew), 0o600, contract.Owner{UID: os.Getuid(), GID: os.Getgid()})
}

// newQuietWorld is a machine on which the quiet unit is applied.
func newQuietWorld(t *testing.T) *cutWorld {
	t.Helper()
	w := newCutWorld(t)
	w.program(t, true, nil, func(e *Engine) {
		if err := e.Apply(t.Context(), quietUnit{}, contract.Plan{ID: "p", Unit: contract.UnitShell, Digest: "d"}); err != nil {
			t.Fatal(err)
		}
	})
	return w
}

// undoWay is one undo. It returns what it left.
type undoWay func(e *Engine, run contract.RunID) ([]RecoveryTarget, error)

func undoWays(t *testing.T) map[string]undoWay {
	t.Helper()
	return map[string]undoWay{
		"take-back": func(e *Engine, run contract.RunID) ([]RecoveryTarget, error) {
			res, err := e.TakeBack(t.Context(), run)
			return res.Left, err
		},
		"undo": func(e *Engine, _ contract.RunID) ([]RecoveryTarget, error) {
			p, err := e.PlanUndo(t.Context())
			if err != nil {
				return nil, err
			}
			res, err := e.Undo(t.Context(), ApprovalPhrase(p.Digest))
			return res.with(EffectLeave), err
		},
	}
}

// wantEdit checks that the text of the person is still at name, or in a saved
// copy that the undo named.
func (w *cutWorld) wantEdit(t *testing.T, name, when string, left []RecoveryTarget) {
	t.Helper()
	if w.text(t, name) == personText {
		return
	}
	for _, l := range left {
		for _, saved := range append([]string{l.Saved}, l.Kept...) {
			data, err := os.ReadFile(saved) //nolint:gosec // test root in a temp dir
			if l.Target == name && err == nil && string(data) == personText {
				return
			}
		}
	}
	t.Errorf("%s: the edit of %s is gone, or nobody is told where it is; left = %+v", when, name, left)
}

// TestUndoLeavesAFileThatTheRunDidNotChange: the part names the file, and only
// the person changed it.
func TestUndoLeavesAFileThatTheRunDidNotChange(t *testing.T) {
	t.Parallel()
	for name, undo := range undoWays(t) {
		w := newQuietWorld(t)
		w.put(t, cutGone, personText, 0o600)
		var left []RecoveryTarget
		w.program(t, false, nil, func(e *Engine) {
			var err error
			if left, err = undo(e, w.run); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
		if got := w.text(t, cutGone); got != personText {
			t.Errorf("%s: the file of the person holds %q", name, got)
		}
		if got := w.text(t, cutHeld); got != cutOld {
			t.Errorf("%s: the file of the run holds %q", name, got)
		}
		if name == "take-back" && (len(left) != 1 || left[0].Target != cutGone || left[0].Saved == "") {
			t.Errorf("%s: left = %+v, want %s with its saved copy", name, left, cutGone)
		}
	}
}

// TestEditDuringAnUndoIsNotLost: the person saves the file at each change of a
// folder during the undo. How far the undo is then decides whether the file
// goes back, but the edit is never lost.
func TestEditDuringAnUndoIsNotLost(t *testing.T) {
	t.Parallel()
	for name, undo := range undoWays(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for n := 1; ; n++ {
				w := newQuietWorld(t)
				var left []RecoveryTarget
				edited, stop, where := false, nth(n), ""
				w.program(t, false, func(op, at string) bool {
					if stop(op, at) {
						edited, where = true, strings.TrimPrefix(at, w.dir)
						w.put(t, cutHeld, personText, 0o600)
					}
					return false
				}, func(e *Engine) {
					var err error
					var changed *ChangedError
					if left, err = undo(e, w.run); err != nil && !errors.As(err, &changed) {
						t.Errorf("edit at change %d (%s): %v", n, where, err)
					}
				})
				if !edited {
					if n < 8 {
						t.Fatalf("only %d moments: the edit did not come inside", n-1)
					}
					return
				}
				w.wantEdit(t, cutHeld, where, left)
			}
		})
	}
}

// TestDamagedListStopsATakeBack: the take-back was cut off directly after it put
// the file back, and then a list in its backup is damaged or gone. The next one
// says so and changes nothing, however often it is called.
func TestDamagedListStopsATakeBack(t *testing.T) {
	t.Parallel()
	for _, list := range []string{manifestFile, afterFile} {
		for what, damage := range map[string]func(path string) error{
			"damaged": func(path string) error { return os.WriteFile(path, []byte("{"), 0o600) },
			"gone":    os.Remove,
		} {
			t.Run(list+" "+what, func(t *testing.T) {
				t.Parallel()
				w := newCutWorld(t)
				if w.apply(t, true, nil) {
					t.Fatal("the run was cut off")
				}
				w.put(t, cutHeld, personText, 0o600)
				if _, wasCut := w.takeBack(t, w.renamed(cutGone)); !wasCut {
					t.Fatal("the take-back was not cut off")
				}
				backup := filepath.Join(w.dir, "journal", backupsDir, string(w.run))
				if err := damage(filepath.Join(backup, list)); err != nil {
					t.Fatal(err)
				}
				was := w.disk(t)
				for range 2 {
					w.program(t, false, nil, func(e *Engine) {
						if _, err := e.TakeBack(t.Context(), w.run); !errors.Is(err, ErrRecordUnusable) {
							t.Errorf("TakeBack = %v, want ErrRecordUnusable", err)
						}
					})
				}
				if now := w.disk(t); !maps.Equal(was, now) {
					t.Errorf("a refused take-back changed something:\n%v\n%v", was, now)
				}
			})
		}
	}
}

// disk holds the content of every file of the machine and of the journal.
func (w *cutWorld) disk(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(w.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // test root in a temp dir
		out[path] = string(data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}
