package cli

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// withUndoNotes gives the shell part these undoNotes. asked collects the home
// folders that the command asks for.
func (h *recoveryHome) withUndoNotes(notes []string, err error) (asked *[]string) {
	asked = &[]string{}
	h.changePart = func(part accountPart) accountPart {
		if part.id == contract.UnitShell {
			part.undoNotes = func(home string) ([]string, error) {
				*asked = append(*asked, home)
				return notes, err
			}
		}
		return part
	}
	return asked
}

// undoPreviews are the two commands that show the preview of the undo.
func undoPreviews() [][]string { return [][]string{revertShell, undoArgs} }

func TestUndoPreviewShowsTheNotesOfThePart(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyShell...)
	notes := []string{"These programs stay on the machine: one, two.", "Remove them yourself."}
	asked := h.withUndoNotes(notes, nil)
	h.unchanged(t, func() {
		for _, args := range undoPreviews() {
			says(t, h.ok(t, args...), "\n"+strings.Join(notes, "\n")+"\nNothing was changed yet. To do this, run:\n")
			var wire struct{ Notes []string }
			if err := json.Unmarshal([]byte(h.ok(t, append(slices.Clone(args), "--json")...)), &wire); err != nil || !slices.Equal(wire.Notes, notes) {
				t.Errorf("%v --json gives the notes %q, %v", args, wire.Notes, err)
			}
		}
	})
	if want := []string{h.home, h.home, h.home, h.home}; !slices.Equal(*asked, want) {
		t.Errorf("the part was asked for the homes %q, want %q", *asked, want)
	}
	h.ok(t, h.approved(t, revertShell)...)
	if got := h.read(t, ".zshrc"); got != recoveryZshrc {
		t.Errorf(".zshrc after the undo = %q", got)
	}
	before := len(*asked)
	says(t, h.ok(t, revertShell...), "Nothing to undo")
	if len(*asked) != before {
		t.Error("the part was asked although there is nothing to undo")
	}
}

func TestUndoPreviewStopsWhenTheNotesFail(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyShell...)
	cause := errors.New("the list of programs cannot be read")
	h.withUndoNotes([]string{"half of the list"}, cause)
	h.unchanged(t, func() {
		for _, args := range undoPreviews() {
			for _, form := range [][]string{args, append(slices.Clone(args), "--json")} {
				r := h.fails(t, contract.ExitFailed, nil, form...)
				if !errors.Is(r.err, cause) {
					t.Errorf("%v: the error does not name its cause: %v", form, r.err)
				}
				says(t, r.err.Error(), "the preview of the undo of shell stopped, and nothing was changed")
				if strings.Contains(r.stdout, "half of the list") || approvalValue.MatchString(r.stdout) || strings.Contains(r.stdout, `"digest"`) {
					t.Errorf("%v shows a preview although it stopped:\n%s", form, r.stdout)
				}
			}
		}
	})
}

func TestUndoPreviewOfAPartWithoutNotes(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyShell...)
	h.unchanged(t, func() {
		for _, args := range undoPreviews() {
			says(t, h.ok(t, args...), "can be lost.\nNothing was changed yet. To do this, run:\n")
			if out := h.ok(t, append(slices.Clone(args), "--json")...); strings.Contains(out, `"notes"`) {
				t.Errorf("%v --json has notes:\n%s", args, out)
			}
		}
	})
}
