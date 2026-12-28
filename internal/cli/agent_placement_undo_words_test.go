package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/agentplacement"
)

// The preview of the undo says what goes from a startup file: only the block of the
// kit, or the file that holds nothing else.
func TestThePlacementUndoNamesWhatGoes(t *testing.T) {
	// The home folder is built from parts, so that no line holds an absolute home path.
	home := filepath.Join(string(filepath.Separator), "home", "agent")
	zshrc := filepath.Join(home, ".zshrc")
	zprofile := filepath.Join(home, ".zprofile")
	workShell := filepath.Join(home, ".local", "bin", "agent-work-shell")
	steps := []agentplacement.RevertStep{
		{Path: zshrc, Effect: agentplacement.RevertTakeOut, Block: true},
		{Path: zprofile, Effect: agentplacement.RevertRemove, Block: true},
		{Path: workShell, Effect: agentplacement.RevertRemove},
	}
	got := formatPlacementUndo("Undo:", steps, false)
	for _, want := range []string{
		"take out  the block of the kit in " + zshrc + "; your other lines stay\n",
		"remove    the file " + zprofile + ", which holds only the block of the kit\n",
		"remove    " + workShell + " (it did not exist before)\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the preview %q lacks %q", got, want)
		}
	}
	if done := formatPlacementUndo("Done:", steps, true); !strings.Contains(done, "removed   the file "+zprofile+", which held only the block of the kit\n") {
		t.Errorf("after the undo: %q", done)
	}
}
