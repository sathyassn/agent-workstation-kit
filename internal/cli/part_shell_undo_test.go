package cli

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/shell"
)

const (
	noFile       = "(absent)"
	addedFirst   = "export ADDED_FIRST=1\n"
	noFinalBreak = "alias first=1\nalias last=1"
)

// lineOf counts from 1, as a person and the messages do.
func lineOf(t *testing.T, content, text string) int {
	t.Helper()
	before, _, ok := strings.Cut(content, text)
	if !ok {
		t.Fatalf("%q is not in:\n%s", text, content)
	}
	return strings.Count(before, "\n") + 1
}

// withoutShellBlock is content without the block, as a person deletes it.
func withoutShellBlock(t *testing.T, content string) string {
	t.Helper()
	before, rest, begin := strings.Cut(content, shell.BlockBegin+"\n")
	_, after, end := strings.Cut(rest, shell.BlockEnd+"\n")
	if !begin || !end {
		t.Fatalf("there is no block in:\n%s", content)
	}
	return before + after
}

// startWith gives .zshrc this content before the first apply.
func (h *recoveryHome) startWith(t *testing.T, content string) {
	t.Helper()
	if content != noFile {
		h.write(t, ".zshrc", content)
		return
	}
	if err := os.Remove(h.path(".zshrc")); err != nil {
		t.Fatal(err)
	}
}

// The undo of an edited .zshrc takes out the block of the kit and nothing else.
func TestShellUndoKeepsAPersonsText(t *testing.T) {
	for name, tc := range map[string]struct {
		start string // .zshrc before the first apply
		edit  func(string) string
		want  string // .zshrc after the undo
	}{
		"text before": {recoveryZshrc, func(s string) string { return addedFirst + s }, addedFirst + recoveryZshrc},
		"text after":  {recoveryZshrc, func(s string) string { return s + recoveryLater }, recoveryZshrc + recoveryLater},
		"text on both sides": {
			recoveryZshrc, func(s string) string { return addedFirst + s + "\n\n" + recoveryLater }, addedFirst + recoveryZshrc + "\n\n" + recoveryLater,
		},
		"own line changed": {
			recoveryZshrc, func(s string) string { return strings.Replace(s, "ls -l'", "ls -la'", 1) }, "alias ll='ls -la'\n",
		},
		"other line breaks and bytes": {
			recoveryZshrc, func(s string) string { return "a=1\r\n\xff\x00\t \n" + s + "b=2\r\n" }, "a=1\r\n\xff\x00\t \n" + recoveryZshrc + "b=2\r\n",
		},
		"text after without a last line break": {
			recoveryZshrc, func(s string) string { return s + "export ADDED_LATER=1" }, recoveryZshrc + "export ADDED_LATER=1",
		},
		"last line break taken away": {
			recoveryZshrc, func(s string) string { return strings.TrimSuffix(s, "\n") }, recoveryZshrc,
		},
		"start without a last line break, text before": {
			noFinalBreak, func(s string) string { return addedFirst + s }, addedFirst + noFinalBreak,
		},
		"start without a last line break, text after": {
			noFinalBreak, func(s string) string { return s + recoveryLater }, noFinalBreak + "\n" + recoveryLater,
		},
		"start without a last line break, line added above the block": {
			noFinalBreak, func(s string) string { return strings.Replace(s, shell.BlockBegin, "c=3\n"+shell.BlockBegin, 1) }, noFinalBreak + "\nc=3\n",
		},
		"no file at the start": {noFile, func(s string) string { return s + recoveryLater }, recoveryLater},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			h.startWith(t, tc.start)
			h.ok(t, applyShell...)
			h.write(t, ".zshrc", tc.edit(h.read(t, ".zshrc")))
			if err := os.Chmod(h.path(".zshrc"), 0o640); err != nil { //nolint:gosec // a person's own choice of mode
				t.Fatal(err)
			}
			first := lineOf(t, h.read(t, ".zshrc"), shell.BlockBegin+"\n")
			h.unchanged(t, func() {
				says(t, h.ok(t, revertShell...), "take out  "+h.path(".zshrc")+" (only lines "+strconv.Itoa(first)+" to ",
					"every other line stays as it is", "remove    "+h.path(pluginsFile))
				says(t, h.ok(t, "shell", "status"), "can take the changes back")
			})
			says(t, h.ok(t, h.approved(t, revertShell)...), "taken out "+h.path(".zshrc"), "removed   "+h.path(pluginsFile))
			if got := h.read(t, ".zshrc"); got != tc.want {
				t.Fatalf(".zshrc after the undo = %q, want %q", got, tc.want)
			}
			info, err := os.Stat(h.path(".zshrc"))
			if err != nil || info.Mode().Perm() != 0o640 {
				t.Fatalf(".zshrc after the undo: %v, %v", info, err)
			}
			if h.read(t, pluginsFile) != noFile {
				t.Fatal("the plugin list is still there")
			}
			// A second undo finds nothing, with either command.
			h.unchanged(t, func() {
				says(t, h.ok(t, revertShell...), "Nothing to undo")
				says(t, h.ok(t, undoArgs...), "Nothing to undo")
				h.ok(t, append(slices.Clone(revertShell), "--apply", "--approve-plan", "000000000000")...)
			})
			// The edited file is the start of the next circle.
			h.ok(t, applyShell...)
			h.ok(t, h.approved(t, undoArgs)...)
			if got := h.read(t, ".zshrc"); got != tc.want {
				t.Fatalf(".zshrc after a second circle = %q, want %q", got, tc.want)
			}
		})
	}
}

// If the block is not what the kit wrote, nothing changes. The message names
// the file and the lines.
func TestShellUndoStopsAtAChangedBlock(t *testing.T) {
	const pager = "export PAGER=less\n"
	for name, tc := range map[string]struct {
		edit func(string) string
		want string // the message, with %L for the line of at
		at   string
	}{
		"line changed": {
			func(s string) string { return strings.Replace(s, pager, "export PAGER=more\n", 1) },
			"the first difference is in line %L", "export PAGER=more\n",
		},
		"line added": {
			func(s string) string { return strings.Replace(s, pager, "mine=1\n"+pager, 1) },
			"the first difference is in line %L", "mine=1\n",
		},
		"line deleted": {
			func(s string) string { return strings.Replace(s, pager, "", 1) },
			"lines 2 to %L, the block of the kit, are not as the kit wrote them", shell.BlockEnd + "\n",
		},
		"first mark deleted": {
			func(s string) string { return strings.Replace(s, shell.BlockBegin+"\n", "", 1) },
			"are not there once each and in this order, so the kit cannot tell where its block is. Look at line %L", shell.BlockEnd + "\n",
		},
		"mark changed": {
			func(s string) string { return strings.Replace(s, shell.BlockEnd+"\n", shell.BlockEnd+" here\n", 1) },
			"Look at lines 2, %L", shell.BlockEnd + " here\n",
		},
		"block there twice": {
			func(s string) string { return s + strings.TrimPrefix(s, recoveryZshrc) },
			"Look at lines 2, %L", shell.BlockEnd + "\n",
		},
		"both marks deleted": {
			func(s string) string {
				return strings.Replace(strings.Replace(s, shell.BlockBegin+"\n", "", 1), shell.BlockEnd+"\n", "", 1)
			},
			"its content is still there from line 2 on", pager,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			h.ok(t, applyShell...)
			before := h.approved(t, revertShell)
			// The person's line shows that the whole file is not brought back.
			edited := tc.edit(h.read(t, ".zshrc")) + recoveryLater
			h.write(t, ".zshrc", edited)
			h.unchanged(t, func() {
				wants := []string{
					"nothing was undone", h.path(".zshrc") + ": ", strings.ReplaceAll(tc.want, "%L", strconv.Itoa(lineOf(t, edited, tc.at))),
					"delete the block of the kit, from `" + shell.BlockBegin + "` to `" + shell.BlockEnd + "`,",
				}
				for _, args := range [][]string{revertShell, undoArgs, before} {
					h.fails(t, contract.ExitDriftFound, wants, args...)
				}
				says(t, h.ok(t, "shell", "status"), "undo: not possible now")
			})
		})
	}
	t.Run("by hand", func(t *testing.T) {
		h := newRecoveryHome(t)
		h.ok(t, applyShell...)
		edited := strings.Replace(h.read(t, ".zshrc"), pager, "", 1) + recoveryLater
		h.write(t, ".zshrc", edited)
		h.fails(t, contract.ExitDriftFound, []string{"undoes the rest and leaves the file as it is"}, revertShell...)
		h.write(t, ".zshrc", withoutShellBlock(t, edited))
		h.ok(t, h.approved(t, revertShell)...)
		if got := h.read(t, ".zshrc"); got != recoveryZshrc+recoveryLater || h.read(t, pluginsFile) != noFile {
			t.Fatalf(".zshrc = %q, plugin list %q", got, h.read(t, pluginsFile))
		}
	})
}

// If a person deleted the whole block, the file stays as it is, and the rest is
// undone. After that the part can be applied again.
func TestShellUndoAfterTheBlockWasDeleted(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyShell...)
	mine := withoutShellBlock(t, h.read(t, ".zshrc")) + recoveryLater
	h.write(t, ".zshrc", mine)
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{"wskit shell revert"}, applyShell...)
		says(t, h.ok(t, revertShell...), "no change "+h.path(".zshrc")+" (the block of the kit is not in it any more)", "remove    "+h.path(pluginsFile))
	})
	h.ok(t, h.approved(t, revertShell)...)
	if got := h.read(t, ".zshrc"); got != mine || h.read(t, pluginsFile) != noFile {
		t.Fatalf(".zshrc = %q, plugin list %q", got, h.read(t, pluginsFile))
	}
	h.unchanged(t, func() { says(t, h.ok(t, revertShell...), "Nothing to undo") })
	h.ok(t, applyShell...)
	h.ok(t, h.approved(t, revertShell)...)
	if got := h.read(t, ".zshrc"); got != mine {
		t.Fatalf(".zshrc after a second circle = %q", got)
	}
}

// A link, or a file that is gone, is not touched, and neither is the rest.
func TestShellUndoLeavesALink(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *recoveryHome)
		want   string
	}{
		"link": {func(t *testing.T, h *recoveryHome) {
			t.Helper()
			if err := os.Rename(h.path(".zshrc"), h.path("dotfiles")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("dotfiles", h.path(".zshrc")); err != nil {
				t.Fatal(err)
			}
		}, "it is a link now"},
		"file with a second name": {func(t *testing.T, h *recoveryHome) {
			t.Helper()
			if err := os.Link(h.path(".zshrc"), h.path("dotfiles")); err != nil {
				t.Fatal(err)
			}
		}, "not a plain file of its own"},
		"no file": {func(t *testing.T, h *recoveryHome) {
			t.Helper()
			if err := os.Remove(h.path(".zshrc")); err != nil {
				t.Fatal(err)
			}
		}, "it is not there any more"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			h.ok(t, applyShell...)
			tc.change(t, h)
			h.unchanged(t, func() {
				for _, args := range [][]string{revertShell, undoArgs} {
					h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(".zshrc") + ": ", tc.want}, args...)
				}
			})
		})
	}
}

// A changed plugin list holds everything back, also the block that could go.
func TestShellUndoIsAllOrNothing(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyShell...)
	h.write(t, ".zshrc", h.read(t, ".zshrc")+recoveryLater)
	h.write(t, pluginsFile, ownPlugins)
	h.unchanged(t, func() {
		r := h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(pluginsFile) + ": "}, revertShell...)
		if strings.Contains(r.stderr, h.path(".zshrc")) {
			t.Fatalf("the message names a file that holds nothing back:\n%s", r.stderr)
		}
	})
}

// The preview shows a value for one state of the file. A later edit needs a new
// preview.
func TestShellUndoNeedsAPreviewOfTheLiveFile(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyShell...)
	h.write(t, ".zshrc", h.read(t, ".zshrc")+recoveryLater)
	args := h.approved(t, revertShell)
	h.write(t, ".zshrc", h.read(t, ".zshrc")+"export LATEST=1\n")
	h.unchanged(t, func() {
		h.fails(t, contract.ExitPersonMustAct, []string{"does not name what would happen now"}, args...)
	})
	h.ok(t, h.approved(t, revertShell)...)
	if got := h.read(t, ".zshrc"); got != recoveryZshrc+recoveryLater+"export LATEST=1\n" {
		t.Fatalf(".zshrc = %q", got)
	}
}

// With a person's line in the file, neither part can bring the whole file back.
// Each one can still take its own lines out, in any order.
func TestShellUndoBesideAnEditedPlacement(t *testing.T) {
	for name, applies := range map[string][][]string{
		"placement last": {applyShell, applyPlacement},
		"shell last":     {applyPlacement, applyShell},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			for _, args := range applies {
				h.ok(t, args...)
			}
			both := h.read(t, ".zshrc") + recoveryLater
			h.write(t, ".zshrc", both)
			h.unchanged(t, func() {
				h.fails(t, contract.ExitDriftFound, []string{"wskit agent-placement revert", "Nothing holds the other parts back", h.partJournal(contract.UnitShell)}, undoArgs...)
			})
			h.ok(t, h.approved(t, revertShell)...)
			if got := h.read(t, ".zshrc"); got != withoutShellBlock(t, both) || !strings.Contains(got, "agent-work-shell") {
				t.Fatalf(".zshrc after the undo of shell = %q", got)
			}
			h.ok(t, h.approved(t, revertPlacement)...)
			if got := h.read(t, ".zshrc"); got != recoveryZshrc+recoveryLater {
				t.Fatalf(".zshrc after both = %q", got)
			}
		})
	}
}
