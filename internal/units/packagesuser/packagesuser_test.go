package packagesuser_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/packagesuser"
)

func TestUndoNotesNameTheProgramsThatStay(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		file string
		want string
	}{
		"two programs": {"# head\ngit-lfs\ncask ghostty\n", "These stay: the programs that wskit installed with Homebrew: git-lfs, ghostty. `brew uninstall NAME` removes one."},
		"none":         {"# head\n", "wskit installed no program here, so none stays because of it."},
		"no file":      {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			if tc.file != "" {
				if err := os.WriteFile(filepath.Join(home, packagesuser.RecordFilename), []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := packagesuser.UndoNotes(home); err != nil || strings.Join(got, "\n") != tc.want {
				t.Errorf("notes = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
	// Without its lines the undo must not be approved, so an unreadable file is an
	// error.
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, packagesuser.RecordFilename), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := packagesuser.UndoNotes(home); err == nil {
		t.Errorf("a folder in place of the file gives %q", got)
	}
}
