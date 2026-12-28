package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

var (
	statusPlacement = []string{"agent-placement", "status"}
	undoPlacement   = []string{"agent-placement", "revert"}
)

// An account without this part is not a damaged one: status says that the part is
// not in place, and an undo has nothing to do. shell says the same.
func TestPlacementThatIsNotThere(t *testing.T) {
	h := newRecoveryHome(t)
	notThere := func() {
		t.Helper()
		h.unchanged(t, func() {
			out := h.ok(t, statusPlacement...)
			says(t, out, "agent-placement: not in place")
			if strings.Contains(out, "drift") {
				t.Errorf("status calls it a difference:\n%s", out)
			}
			var status unitStatusDocument
			if err := json.Unmarshal([]byte(h.ok(t, append(slices.Clone(statusPlacement), "--json")...)), &status); err != nil {
				t.Fatal(err)
			}
			if status.Applied || status.Drift == nil || len(status.Drift) != 0 || status.LastReceipt != nil {
				t.Errorf("status = %+v, want not applied and no differences", status)
			}
			for _, more := range [][]string{nil, {"--apply"}, {"--json"}} {
				out := h.ok(t, append(slices.Clone(undoPlacement), more...)...)
				if slices.Contains(more, "--json") {
					says(t, out, `"applied":false`, `"targets":[]`)
					continue
				}
				says(t, out, "Nothing to undo: wskit has no changes of agent-placement recorded for this account.")
			}
		})
	}
	notThere()
	h.ok(t, applyPlacement...)
	h.ok(t, h.approved(t, undoArgs)...)
	h.atStart(t)
	notThere()
}

// The undo names what really happens to each file, and it asks for the value of its
// preview like the undo of shell and runtimes.
func TestPlacementUndoSaysWhatItDoes(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	preview := h.ok(t, undoPlacement...)
	says(t, preview, "remove    "+h.path(wrapperFile)+" (it did not exist before)",
		"remove    the file "+h.path(".bashrc")+", which holds only the block of the kit", "put back  "+h.path(".zshrc"),
		"Nothing was changed yet", "wskit agent-placement revert --apply --approve-plan ")
	early := h.approved(t, undoPlacement)
	withLater := h.read(t, ".zshrc") + recoveryLater
	h.unchanged(t, func() {
		h.fails(t, contract.ExitPersonMustAct, []string{"--apply needs --approve-plan", "nothing was changed"}, append(slices.Clone(undoPlacement), "--apply")...)
		h.fails(t, contract.ExitPersonMustAct, []string{"does not name what would happen now", "Read the new preview"}, append(slices.Clone(undoPlacement), "--apply", "--approve-plan", "000000000000")...)
	})
	// An edit after the preview makes it another undo.
	h.write(t, ".zshrc", withLater)
	h.unchanged(t, func() {
		h.fails(t, contract.ExitPersonMustAct, []string{"does not name what would happen now"}, early...)
		says(t, h.ok(t, undoPlacement...), "take out  the block of the kit in "+h.path(".zshrc"), "your other lines stay")
	})
	out := h.ok(t, h.approved(t, undoPlacement)...)
	says(t, out, "removed   "+h.path(wrapperFile), "taken out the block of the kit in "+h.path(".zshrc"))
	if strings.Contains(out, "restore") {
		t.Errorf("the result still says restore:\n%s", out)
	}
	if got := h.read(t, ".zshrc"); got != recoveryZshrc+recoveryLater {
		t.Errorf(".zshrc = %q", got)
	}
	// The value is used now.
	h.ok(t, applyPlacement...)
	h.unchanged(t, func() {
		h.fails(t, contract.ExitPersonMustAct, []string{"does not name what would happen now"}, early...)
	})
}

// A file of the kit that somebody changed stops the undo at its preview.
func TestPlacementUndoStopsAtAChangedWrapper(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	h.write(t, wrapperFile, "#!/bin/sh\n"+madeUpLine)
	h.unchanged(t, func() {
		for _, more := range [][]string{nil, {"--apply", "--approve-plan", "000000000000"}} {
			h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(wrapperFile)}, append(slices.Clone(undoPlacement), more...)...)
		}
	})
}

// An edit inside the block stops the undo at its preview, and the way on that it names
// works.
func TestPlacementUndoStopsAtAChangedBlock(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	with := h.read(t, ".zshrc")
	h.write(t, ".zshrc", strings.Replace(with, "\nif [[ ", "\n"+madeUpLine+"if [[ ", 1)+recoveryLater)
	h.unchanged(t, func() {
		for _, more := range [][]string{nil, {"--apply", "--approve-plan", "000000000000"}} {
			r := h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", "edited the block of wskit in " + h.path(".zshrc")}, append(slices.Clone(undoPlacement), more...)...)
			if strings.Contains(r.stderr, strings.TrimSpace(madeUpLine)) {
				t.Errorf("the message shows what is in the file:\n%s", r.stderr)
			}
		}
	})
	h.write(t, ".zshrc", recoveryZshrc+recoveryLater) // without the block
	h.ok(t, h.approved(t, undoPlacement)...)
	if got := h.read(t, ".zshrc"); got != recoveryZshrc+recoveryLater {
		t.Errorf(".zshrc = %q", got)
	}
	if _, err := os.Lstat(h.path(wrapperFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the wrapper is still there: %v", err)
	}
}

// An apply that ends between the check of the approval and the undo is not in the
// approved list. The undo stops, and the new preview has everything.
func TestPlacementUndoChecksItsListUnderTheLock(t *testing.T) {
	launcher := "sync.service"
	if runtime.GOOS == "darwin" {
		launcher = "/Applications/Sync.app/Contents/MacOS/Sync"
	}
	h := newRecoveryHome(t)
	h.write(t, "wskit.toml", "topology = 'separate'\n[agent_placement]\nlaunchers = ['"+launcher+"']\n")
	h.ok(t, applyPlacement...)
	early := h.approved(t, undoPlacement)

	release := h.holdLock(t)
	self := h.table.Spawn()
	defer h.table.Kill(self)
	opts := h.options(self)
	// The undo has checked its approval and waits. Before it gets the lock, another
	// command adds the launcher.
	between := false
	opts.Stdout, opts.Stderr = io.Discard, &firstWrite{then: sync.OnceFunc(func() {
		release()
		h.ok(t, "agent-placement", "apply", "--config", h.path("wskit.toml"), "--apply")
		between = true
	})}
	err := Execute(t.Context(), early, opts)
	if !between {
		t.Fatalf("the undo did not wait for the lock: %v", err)
	}
	if ExitCodeFor(err) != contract.ExitPersonMustAct || !strings.Contains(err.Error(), "does not name what would happen now") {
		t.Fatalf("the early undo = %v, want a refusal of its value", err)
	}
	h.ok(t, "agent-placement", "verify") // everything is still in place
	h.ok(t, h.approved(t, undoPlacement)...)
	h.unchanged(t, func() { says(t, h.ok(t, statusPlacement...), "not in place") })
	if got := h.read(t, ".zshrc"); got != recoveryZshrc {
		t.Errorf("after the undo: .zshrc = %q", got)
	}
	for _, folder := range []string{"Library/LaunchAgents", ".config/systemd/user/sync.service.d"} {
		if left, err := os.ReadDir(h.path(folder)); err == nil && len(left) != 0 {
			t.Errorf("%s still holds %v", folder, left)
		}
	}
}

// While a run is cut off, that is the answer, and not that there is nothing to undo.
func TestPlacementUndoNamesTheInterruption(t *testing.T) {
	h := newRecoveryHome(t)
	h.crash(t, applyPlacement...)
	h.unchanged(t, func() {
		for _, args := range [][]string{undoPlacement, append(slices.Clone(undoPlacement), "--apply")} {
			h.fails(t, contract.ExitRecoveryBlocks, []string{"an interrupted run must be resumed first", "wskit resume --restore-only"}, args...)
		}
	})
}
