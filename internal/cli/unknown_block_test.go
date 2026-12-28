package cli

import (
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/shell"
)

// kitShellBlock is the block exactly as the kit writes it.
func kitShellBlock(t *testing.T) string {
	t.Helper()
	b, err := shell.ManagedBlock(shell.PromptDefault)
	if err != nil {
		t.Fatal(err)
	}
	return b.Begin + "\n" + b.Body + b.End + "\n"
}

// A block with the marks of the kit and other contents, which no journal knows,
// is not replaced. The message names the lines and never shows what is in them.
func TestShellPartLeavesABlockItDidNotWrite(t *testing.T) {
	const madeUp = "made-up-value-1234"
	for name, tc := range map[string]struct {
		block func(t *testing.T) string
		lines string // the block begins in line 2, after one line of the person
	}{
		"only a person's line": {func(*testing.T) string {
			return shell.BlockBegin + "\nexport TOKEN=" + madeUp + "\n" + shell.BlockEnd + "\n"
		}, "lines 2 to 4"},
		"nothing in it": {func(*testing.T) string { return shell.BlockBegin + "\n" + shell.BlockEnd + "\n" }, "lines 2 to 3"},
		"a line added to the block of the kit": {func(t *testing.T) string {
			t.Helper()
			return strings.Replace(kitShellBlock(t), shell.BlockEnd, "export TOKEN="+madeUp+"\n"+shell.BlockEnd, 1)
		}, "lines 2 to "},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			start := recoveryZshrc + tc.block(t)
			h.write(t, ".zshrc", start+recoveryLater)
			wants := []string{h.path(".zshrc") + " holds a block with the marks of wskit in " + tc.lines, "wskit does not replace it", "delete these lines"}
			h.unchanged(t, func() {
				for _, args := range [][]string{{"shell", "plan"}, {"shell", "apply"}} {
					out := h.ok(t, args...)
					says(t, out, append([]string{"blocked: "}, wants...)...)
					if strings.Contains(out, madeUp) || strings.Contains(out, "TOKEN") {
						t.Errorf("the output shows a line of the person:\n%s", out)
					}
				}
				r := h.fails(t, contract.ExitRefused, append([]string{"wskit changed nothing"}, wants...), applyShell...)
				if text := r.stdout + r.stderr; strings.Contains(text, madeUp) || strings.Contains(text, "TOKEN") {
					t.Errorf("the output shows a line of the person:\n%s", text)
				}
			})
			// The way that the message names works, and the undo ends there.
			h.write(t, ".zshrc", recoveryZshrc+recoveryLater)
			h.ok(t, applyShell...)
			h.ok(t, h.approved(t, revertShell)...)
			if got := h.read(t, ".zshrc"); got != recoveryZshrc+recoveryLater {
				t.Fatalf(".zshrc after the undo = %q", got)
			}
		})
	}
}

// The usual case without a journal: the block is exactly what the kit writes. It
// is taken over without a stop, and the undo leaves it, because it was there.
func TestShellPartTakesOverItsOwnBlock(t *testing.T) {
	h := newRecoveryHome(t)
	start := recoveryZshrc + kitShellBlock(t) + recoveryLater
	h.write(t, ".zshrc", start)
	says(t, h.ok(t, applyShell...), "Applied shell")
	says(t, h.ok(t, "shell", "verify"), "shell: verified")
	if got := h.read(t, ".zshrc"); got != start {
		t.Fatalf(".zshrc after the apply = %q", got)
	}
	// From now on an edit of the block is an edit of what the kit left.
	h.write(t, ".zshrc", strings.Replace(start, "PAGER=less", "PAGER=more", 1))
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{"shell was not applied, and wskit changed nothing"}, applyShell...)
	})
	h.write(t, ".zshrc", start)
	h.ok(t, h.approved(t, revertShell)...)
	if got := h.read(t, ".zshrc"); got != start || h.read(t, pluginsFile) != noFile {
		t.Fatalf("after the undo: .zshrc = %q, plugin list %q", got, h.read(t, pluginsFile))
	}
}
