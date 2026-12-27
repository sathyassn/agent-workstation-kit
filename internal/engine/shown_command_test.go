package engine_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// These tests cover the command that the kit shows for a file that it leaves.

// commandFor returns the command that err shows for name.
func (w *placementWorld) commandFor(t *testing.T, err error, name string) string {
	t.Helper()
	var changed *engine.ChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("err = %v, want the changed files named", err)
	}
	for _, target := range changed.Targets {
		if target.Target == w.path(name) && target.Command != "" && strings.Contains(err.Error(), target.Command) {
			return target.Command
		}
	}
	t.Fatalf("no command is shown for %s: %v", name, err)
	return ""
}

// replacedDuringUndo undoes an apply while somebody replaces name directly
// before its turn, and returns the command that is shown for it.
func replacedDuringUndo(t *testing.T, w *placementWorld, name string, replace func(path string) error) string {
	t.Helper()
	w.mustApply(t, true)
	done := false
	w.fault = func(engine.Point) {
		if !done && w.noted(name) {
			done = true
			if err := errors.Join(os.Remove(w.path(name)), replace(w.path(name))); err != nil {
				t.Error(err)
			}
		}
	}
	_, err := w.undo(t)
	w.fault = nil
	if !done {
		t.Fatal("nobody replaced the file")
	}
	assertExit(t, "undo", err, contract.ExitDriftFound)
	return w.commandFor(t, err, name)
}

// A folder that appeared at the place of a file stops the command. It must not
// write the saved file into the folder.
func TestShownCommandStopsAtAFolder(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	const name = ".zshrc"
	w := newPlacementWorld(t)
	line := replacedDuringUndo(t, w, name, func(path string) error { return os.Mkdir(path, 0o700) })
	out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", line).CombinedOutput() //nolint:gosec // the command under test
	if err == nil {
		t.Errorf("%s succeeded: %s", line, out)
	}
	if inside, err := os.ReadDir(w.path(name)); err != nil || len(inside) > 0 {
		t.Errorf("the folder holds %v (%v), want it empty", inside, err)
	}
}

// A link to a folder is replaced, and the folder stays as it is.
func TestShownCommandReplacesALinkToAFolder(t *testing.T) {
	requireFaultInjection(t)
	t.Parallel()
	const name = ".zshrc"
	w := newPlacementWorld(t)
	before := w.live(t)[name]
	folder := filepath.Join(w.dir, "folder")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	runShown(t, replacedDuringUndo(t, w, name, func(path string) error { return os.Symlink(folder, path) }))
	if got := w.live(t)[name]; got != before {
		t.Errorf("%s = %q, want %q", name, got, before)
	}
	if inside, err := os.ReadDir(folder); err != nil || len(inside) > 0 {
		t.Errorf("the folder holds %v (%v), want it empty", inside, err)
	}
}

// The command gives the file back its owner, its group and all its mode bits.
func TestShownCommandRestoresOwnerAndMode(t *testing.T) {
	t.Parallel()
	const name = ".bashrc"
	w := newPlacementWorld(t)
	if err := os.Chmod(w.path(name), 0o640|os.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	before, was := w.live(t)[name], stat(t, w.path(name))
	if was.Mode&unix.S_ISUID == 0 {
		t.Skip("this place drops the setuid bit, as a sandbox can, so the test proves nothing here")
	}
	w.mustApply(t, true)
	w.edit(t, name)
	_, err := w.undo(t)
	assertExit(t, "undo", err, contract.ExitDriftFound)
	line := w.commandFor(t, err, name)
	if owner := fmt.Sprintf("-o %d -g %d -m 4640 ", was.Uid, was.Gid); !strings.Contains(line, owner) {
		t.Errorf("command = %s, want %q in it", line, owner)
	}
	runShown(t, line)
	if got := w.live(t)[name]; got != before {
		t.Errorf("%s = %q, want %q", name, got, before)
	}
	if now := stat(t, w.path(name)); now.Uid != was.Uid || now.Gid != was.Gid || now.Mode != was.Mode {
		t.Errorf("owner %d, group %d, mode %o; want %d, %d, %o", now.Uid, now.Gid, now.Mode, was.Uid, was.Gid, was.Mode)
	}
}

// Without the saved copy the command removes nothing.
func TestShownCommandNeedsTheSavedCopy(t *testing.T) {
	t.Parallel()
	const name = ".bashrc"
	w := newPlacementWorld(t)
	w.mustApply(t, true)
	w.edit(t, name)
	_, err := w.undo(t)
	line := w.commandFor(t, err, name)
	if err := os.RemoveAll(filepath.Join(w.journal, "backups")); err != nil {
		t.Fatal(err)
	}
	was := w.live(t)
	if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", line).CombinedOutput(); err == nil { //nolint:gosec // the command under test
		t.Errorf("%s succeeded without the saved copy: %s", line, out)
	}
	assertFiles(t, "after the command", w.live(t), was)
}
