package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// loosen makes a folder as plain mkdir makes it on Ubuntu: writable for the group.
func (h *recoveryHome) loosen(t *testing.T, name string) string {
	t.Helper()
	path := h.path(name)
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o775); err != nil { //nolint:gosec // the folder under test
		t.Fatal(err)
	}
	return path
}

// tighten does what the command in the message does.
func tighten(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.Chmod(path, 0o755); err != nil { //nolint:gosec // what the message asks for
			t.Fatal(err)
		}
	}
}

// The journal lies below ~/.local. When the group can write there, every part
// refuses. The preview already says so and names the command that helps.
func TestAccountPartsNameTheFolderToClose(t *testing.T) {
	for name, tc := range map[string]struct{ plan, preview, undo []string }{
		"shell":           {[]string{"shell", "plan"}, []string{"shell", "apply"}, revertShell},
		"agent-placement": {[]string{"agent-placement", "plan"}, []string{"agent-placement", "apply"}, []string{"agent-placement", "revert"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			local := h.loosen(t, ".local")
			state := h.loosen(t, ".local/state")
			h.loosen(t, ".local/bin") // no journal is below it
			command := "chmod g-w " + local + " " + state
			apply := append(slices.Clone(tc.preview), "--apply")
			h.unchanged(t, func() {
				for _, args := range [][]string{tc.plan, tc.preview, append(slices.Clone(tc.plan), "--json")} {
					says(t, h.ok(t, args...), command)
				}
				r := h.fails(t, contract.ExitRefused, []string{command, "wskit changed nothing"}, apply...)
				if strings.Contains(r.stderr, "open user engine") || strings.Contains(r.stderr, ".local/bin") {
					t.Errorf("the message is not the plain one:\n%s", r.stderr)
				}
			})
			tighten(t, local, state)
			if out := h.ok(t, tc.preview...); strings.Contains(out, "chmod") {
				t.Errorf("the preview still asks for a change:\n%s", out)
			}
			h.ok(t, apply...)

			// The same for the undo, when the folder is opened later.
			h.loosen(t, ".local")
			command = "chmod g-w " + local
			h.unchanged(t, func() {
				r := h.run(tc.undo...)
				if r.err != nil {
					t.Fatalf("the preview of the undo: %v", r.err)
				}
				says(t, r.stdout+r.stderr, command)
				h.fails(t, contract.ExitRefused, []string{command, "wskit changed nothing"}, append(slices.Clone(tc.undo), "--apply", "--approve-plan", h.undoValue(t, tc.undo))...)
			})
			tighten(t, local)
			h.ok(t, append(slices.Clone(tc.undo), "--apply", "--approve-plan", h.undoValue(t, tc.undo))...)
			h.atStart(t)
		})
	}
}

// ~/.local/state is still missing. mise can make it before wskit does, and then the
// group can write there too. The first preview names it, and after its command nothing
// is left to close.
func TestTheFirstPreviewNamesAMissingFolder(t *testing.T) {
	for name, preview := range map[string][]string{
		"shell": {"shell", "apply"}, "agent-placement": {"agent-placement", "apply"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			if err := os.RemoveAll(h.path(".local/state")); err != nil {
				t.Fatal(err)
			}
			local, state := h.loosen(t, ".local"), h.path(".local/state")
			command := "mkdir -p " + state + " && chmod g-w " + local + " " + state
			says(t, h.ok(t, preview...), command, state+" is not there yet")
			h.fails(t, contract.ExitRefused, []string{command, "wskit changed nothing"}, append(slices.Clone(preview), "--apply")...)
			if _, err := os.Lstat(state); err == nil {
				t.Fatal("the refused command made the folder")
			}

			h.loosen(t, ".local/state") // what the first half of the command does on Ubuntu
			tighten(t, local, state)
			if out := h.ok(t, preview...); strings.Contains(out, "chmod") {
				t.Errorf("the preview still asks for a change:\n%s", out)
			}
			h.ok(t, append(slices.Clone(preview), "--apply")...)
		})
	}
}

// undoValue is the approval value in the preview, or a made-up one while a part
// shows none.
func (h *recoveryHome) undoValue(t *testing.T, undo []string) string {
	t.Helper()
	if m := approvalValue.FindStringSubmatch(h.ok(t, undo...)); m != nil {
		return m[1]
	}
	return "000000000000"
}

// A folder that everybody can write in needs the wider command, and a path with a
// space is quoted.
func TestTheCommandFitsTheFolder(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	open := filepath.Join(base, "two words")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil { //nolint:gosec // the folder under test
		t.Fatal(err)
	}
	if got, want := unsafeFolders(filepath.Join(open, "not", "there")), "chmod go-w '"+open+"'"; !strings.HasSuffix(got, want) {
		t.Errorf("unsafeFolders = %q, want it to end with %q", got, want)
	}
	tighten(t, open)
	if got := unsafeFolders(open); got != "" {
		t.Errorf("unsafeFolders of a closed folder = %q", got)
	}
}
