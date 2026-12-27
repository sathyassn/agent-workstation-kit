package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/units/shell"
)

const (
	placementBegin = "# BEGIN wskit agent-placement\n"
	placementEnd   = "# END wskit agent-placement\n"
	madeUpLine     = "export TOKEN=made-up-value-1234\n"
)

var previewPlacement = applyPlacement[:len(applyPlacement)-1]

// What no journal knows and what differs from what the kit writes is not
// replaced. The message names the file, and the lines of a block, and never shows
// what is in them.
func TestPlacementLeavesWhatItDidNotWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		file, text string
		wants      []string
	}{
		"a block with a person's line": {".zshrc", recoveryZshrc + placementBegin + madeUpLine + placementEnd, []string{"lines 2 to 4", "wskit does not replace it"}},
		"an empty block":               {".bashrc", placementBegin + placementEnd, []string{"lines 1 to 2", "wskit does not replace it"}},
		"another wrapper":              {wrapperFile, "#!/bin/sh\n" + madeUpLine, []string{"wskit does not replace it"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			if err := os.MkdirAll(filepath.Dir(h.path(tc.file)), 0o700); err != nil {
				t.Fatal(err)
			}
			h.write(t, tc.file, tc.text)
			wants := append([]string{h.path(tc.file)}, tc.wants...)
			h.unchanged(t, func() {
				for _, args := range [][]string{
					{"agent-placement", "plan", "--topology", "separate"}, previewPlacement, append(slices.Clone(previewPlacement), "--json"),
				} {
					out := h.ok(t, args...)
					says(t, out, wants...)
					if strings.Contains(out, "TOKEN") {
						t.Errorf("the output shows a line of the person:\n%s", out)
					}
				}
				r := h.fails(t, contract.ExitRefused, append([]string{"wskit changed nothing"}, wants...), applyPlacement...)
				if strings.Contains(r.stdout+r.stderr, "TOKEN") {
					t.Errorf("the output shows a line of the person:\n%s", r.stderr)
				}
			})
			// The way that the message names works.
			if err := os.Remove(h.path(tc.file)); err != nil {
				t.Fatal(err)
			}
			h.ok(t, applyPlacement...)
			h.ok(t, applyPlacement...)
			h.ok(t, h.approved(t, undoArgs)...)
			if got := h.read(t, tc.file); got != "(absent)" {
				t.Errorf("%s after the undo = %q", tc.file, got)
			}
		})
	}
}

// What the kit wrote is taken over also when its journal is gone, with the hook
// on and with the hook off.
func TestPlacementTakesOverItsOwnFiles(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	wrote := h.read(t, ".zshrc")
	if err := os.Rename(h.journal(), h.path("moved")); err != nil {
		t.Fatal(err)
	}
	says(t, h.ok(t, applyPlacement...), "no file changes needed")
	if got := h.read(t, ".zshrc"); got != wrote {
		t.Fatalf(".zshrc = %q, want %q", got, wrote)
	}
	h.ok(t, "agent-placement", "apply", "--topology", "single", "--apply")
	if got := h.read(t, ".zshrc"); got != recoveryZshrc {
		t.Fatalf(".zshrc without the hook = %q, want %q", got, recoveryZshrc)
	}
	h.ok(t, h.approved(t, undoArgs)...)
	if got := h.read(t, ".zshrc"); got != wrote {
		t.Fatalf(".zshrc after the undo = %q, want %q", got, wrote)
	}
}

// After an interruption the way out of it comes first, not a file that is in the
// way.
func TestPlacementNamesAnInterruptionFirst(t *testing.T) {
	h := newRecoveryHome(t)
	h.crash(t, applyPlacement...)
	h.write(t, ".zshrc", recoveryZshrc+placementBegin+madeUpLine+placementEnd)
	for _, args := range [][]string{applyPlacement, previewPlacement, {"agent-placement", "plan", "--topology", "separate"}} {
		h.fails(t, contract.ExitRecoveryBlocks, []string{"an interrupted run must be resumed first"}, args...)
	}
}

// editAfterCrash changes a file that a cut-off run of unit wrote, and puts that run
// back. The put-back leaves the file. The engine does it here, because `resume` puts
// nothing back in this version. A failed apply leaves the same behind.
func (h *recoveryHome) editAfterCrash(t *testing.T, unit contract.UnitID, name, content string) {
	t.Helper()
	h.write(t, name, content)
	self := h.table.Spawn()
	defer h.table.Kill(self)
	opts := h.options(self)
	journals, err := recoverySelection{opts: opts, part: unit}.journals()
	if err != nil || len(journals) != 1 {
		t.Fatalf("journals of %s = %v, %v, want one", unit, journals, err)
	}
	eng, err := newUserEngine(t.Context(), opts, journals[0])
	if err != nil {
		t.Fatal(err)
	}
	p, err := eng.PlanPutBack(t.Context())
	if err == nil {
		_, err = eng.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest))
	}
	if engine.ExitCode(err) != contract.ExitDriftFound || !strings.Contains(err.Error(), h.path(name)) {
		t.Fatalf("put-back = %v, want it to leave %s", err, name)
	}
	if got := h.read(t, name); got != content {
		t.Fatalf("%s after the put-back = %q, want %q", name, got, content)
	}
}

// An apply was cut off, a person added a line to a file that it had written, and
// the put-back left the file. The journal knows it, so the next apply says that,
// and it does not replace the line.
func TestPlacementSaysThatAnUndoLeftTheFile(t *testing.T) {
	const reason = "it was changed after wskit wrote it"
	for name, tc := range map[string]struct {
		file  string
		edit  func(wrote string) string
		wants []string
	}{
		"the wrapper": {wrapperFile, func(wrote string) string { return wrote + madeUpLine }, []string{"an earlier undo left ", "Move it away"}},
		"the block": {".zshrc", func(wrote string) string {
			return strings.Replace(wrote, placementEnd, madeUpLine+placementEnd, 1)
		}, []string{"An earlier undo left this file", "delete these lines"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			h.crash(t, applyPlacement...)
			h.editAfterCrash(t, contract.UnitAgentPlacement, tc.file, tc.edit(h.read(t, tc.file)))
			wants := append([]string{h.path(tc.file), reason, "wskit does not replace it"}, tc.wants...)
			h.unchanged(t, func() {
				texts := []string{h.fails(t, contract.ExitRefused, append([]string{"wskit changed nothing"}, wants...), applyPlacement...).stderr}
				for _, args := range [][]string{previewPlacement, {"agent-placement", "plan", "--topology", "separate"}} {
					texts = append(texts, h.ok(t, args...))
				}
				for _, text := range texts {
					says(t, text, wants...)
					if strings.Contains(text, "no journal") || strings.Contains(text, "TOKEN") {
						t.Errorf("the text calls the file unknown or shows a line of the person:\n%s", text)
					}
				}
			})
			// The way that the message names works.
			if tc.file == wrapperFile {
				if err := os.Remove(h.path(tc.file)); err != nil {
					t.Fatal(err)
				}
			} else {
				h.write(t, tc.file, recoveryZshrc)
			}
			h.ok(t, applyPlacement...)
			h.ok(t, h.approved(t, undoArgs)...)
			h.atStart(t)
		})
	}
}

// The same for the shell part: its next apply does not replace the added line.
func TestShellPartKeepsAnEditThatAnUndoLeft(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyShell...)
	h.openRun(t, contract.UnitShell)
	h.editAfterCrash(t, contract.UnitShell, ".zshrc", strings.Replace(h.read(t, ".zshrc"), shell.BlockEnd, madeUpLine+shell.BlockEnd, 1))
	h.unchanged(t, func() {
		r := h.fails(t, contract.ExitDriftFound, []string{"wskit changed nothing", h.path(".zshrc")}, applyShell...)
		if text := r.stdout + r.stderr; strings.Contains(text, "no journal") || strings.Contains(text, "TOKEN") {
			t.Errorf("the text calls the file unknown or shows a line of the person:\n%s", text)
		}
	})
}
