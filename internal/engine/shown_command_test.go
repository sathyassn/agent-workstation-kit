package engine_test

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// These tests cover what the kit says about a file that it leaves. It shows no command,
// because the file can change before somebody types it: it says in words which copy goes
// where, with which owner and mode, and names the way back of wskit.

// wordsFor returns what err says a person does for name.
func (w *placementWorld) wordsFor(t *testing.T, err error, name string) string {
	t.Helper()
	var changed *engine.ChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("err = %v, want the changed files named", err)
	}
	for _, target := range changed.Targets {
		if target.Target == w.path(name) && target.ByHand != "" && strings.Contains(err.Error(), target.ByHand) {
			if target.Command != "" {
				t.Errorf("a command is shown for %s: %s", name, target.Command)
			}
			return target.ByHand
		}
	}
	t.Fatalf("no words are shown for %s: %v", name, err)
	return ""
}

// The words give the file back its owner, its group and all its mode bits, and a person
// who follows them gets the file from before.
func TestShownWordsRestoreOwnerAndMode(t *testing.T) {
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
	words := w.wordsFor(t, err, name)
	if owner := fmt.Sprintf(" to %s, with the owner %d:%d and the mode 4640.", w.path(name), was.Uid, was.Gid); !strings.Contains(words, owner) {
		t.Errorf("words = %s, want %q in them", words, owner)
	}
	if !strings.HasPrefix(words, "look first whether "+w.path(name)+" is a link or a folder. If it is, stop and copy nothing.") || strings.Contains(err.Error(), "run: ") {
		t.Errorf("the words do not say to look for a link first, or a command is shown: %v", err)
	}
	doByHand(t, words, "")
	if got := w.live(t)[name]; got != before {
		t.Errorf("%s = %q, want %q", name, got, before)
	}
	if now := stat(t, w.path(name)); now.Uid != was.Uid || now.Gid != was.Gid || now.Mode != was.Mode {
		t.Errorf("owner %d, group %d, mode %o; want %d, %d, %o", now.Uid, now.Gid, now.Mode, was.Uid, was.Gid, was.Mode)
	}
}
