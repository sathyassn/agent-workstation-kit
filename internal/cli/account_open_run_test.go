package cli

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// A preview whose apply cannot start names the open run first, also when the run is of
// another part that can write the same files.
func TestPreviewNamesAnOpenRunFirst(t *testing.T) {
	h := newRecoveryHome(t)
	h.crash(t, applyPlacement...)
	h.unchanged(t, func() {
		for _, part := range []string{"agent-placement", "shell", "runtimes"} {
			for _, verb := range []string{"plan", "apply"} {
				r := h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume --restore-only"}, part, verb)
				if r.stdout != "" {
					t.Errorf("wskit %s %s shows a plan too:\n%s", part, verb, r.stdout)
				}
			}
		}
	})
}

// Somebody ended wskit hard, and mise goes on. The preview says so and shows no plan,
// as the apply does. Once mise has ended, it names the way on.
func TestPreviewNamesAToolThatStillWorks(t *testing.T) {
	for part, home := range map[string]func(*testing.T) *recoveryHome{
		"tools":    func(t *testing.T) *recoveryHome { t.Helper(); return newToolsHome(t).recoveryHome },
		"runtimes": func(t *testing.T) *recoveryHome { t.Helper(); return newRuntimesHome(t).recoveryHome },
	} {
		t.Run(part, func(t *testing.T) {
			h := home(t)
			h.onRun = func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) { panic(errRecoveryCrash) }
			h.crash(t, part, "apply", "--apply")
			h.unchanged(t, func() {
				for _, args := range [][]string{{part, "plan"}, {part, "apply"}} {
					r := h.fails(t, contract.ExitRecoveryBlocks, []string{"is still running", "Wait until it has ended", "wskit resume --restore-only"}, args...)
					if r.stdout != "" {
						t.Errorf("wskit %v shows a plan too:\n%s", args, r.stdout)
					}
				}
				h.table = platformtest.NewProcessTable("boot-2") // mise has ended
				r := h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume --restore-only"}, part, "apply")
				if strings.Contains(r.stderr, "still running") {
					t.Errorf("mise has ended, and wskit %s apply says:\n%s", part, r.stderr)
				}
			})
		})
	}
}

// The status of agent-placement names its open run like that of the other parts, and
// says no state that can be wrong.
func TestStatusOfPlacementNamesTheOpenRun(t *testing.T) {
	h := newRecoveryHome(t)
	h.crash(t, applyPlacement...)
	h.unchanged(t, func() {
		r := h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume --restore-only"}, "agent-placement", "status")
		if r.stdout != "" {
			t.Errorf("status shows a state too:\n%s", r.stdout)
		}
	})
}

// A full disk is the first thing that the message says, and then what became of the files.
func TestAFullDiskIsNamedFirst(t *testing.T) {
	h := newRuntimesHome(t)
	works := h.onRun
	h.onRun = func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
		return contract.CommandResult{}, &fs.PathError{Op: "write", Path: "made-up", Err: syscall.ENOSPC}
	}
	r := h.fails(t, contract.ExitFailed, nil, applyRuntimes...)
	if got := r.err.Error(); !strings.HasPrefix(got, "The disk is full. The files of the account are as before. ") {
		t.Errorf("the message begins with %q", got)
	}
	h.noFiles(t)
	h.onRun = works
	h.ok(t, applyRuntimes...)
}

// With an open run the message does not promise that the files are as before.
func TestAFullDiskWithAnOpenRun(t *testing.T) {
	h := newRecoveryHome(t)
	h.crash(t, applyPlacement...)
	self := h.table.Spawn()
	defer h.table.Kill(self)
	err := diskFull(t.Context(), h.options(self), contract.UnitAgentPlacement, NewError(ClassRecovery, syscall.ENOSPC))
	if got := err.Error(); !strings.HasPrefix(got, "The disk is full. wskit could not put everything back. Make room first, and then run `wskit resume --restore-only`") {
		t.Errorf("with an open run the message begins with %q", got)
	}
	if got := ExitCodeFor(err); got != contract.ExitRecoveryBlocks {
		t.Errorf("exit %d, want the one of the cause", got)
	}
}

// All parts keep their journals in one folder. The message names the part that stopped.
func TestTheStateFolderErrorNamesItsPart(t *testing.T) {
	for _, part := range []string{"agent-placement", "shell"} {
		t.Run(part, func(t *testing.T) {
			h := newRecoveryHome(t)
			if err := os.Mkdir(h.path(".local"), 0o500); err != nil { //nolint:gosec // the folder cannot be written on purpose
				t.Fatal(err)
			}
			h.fails(t, contract.ExitFailed, []string{part + " was not changed", "the state folder of wskit cannot be made"}, part, "apply", "--apply")
		})
	}
}

// A command that waits for another one says so. Its plan can be out of date after that.
func TestAWaitingCommandSaysWhy(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyPlacement...)
	release := h.holdLock(t)
	self := h.table.Spawn()
	defer h.table.Kill(self)
	opts := h.options(self)
	stderr := &firstWrite{then: release}
	opts.Stdout, opts.Stderr = io.Discard, stderr
	if err := Execute(t.Context(), applyShell, opts); err != nil {
		t.Fatalf("shell apply after the wait: %v", err)
	}
	says(t, stderr.shown.String(), "Another wskit command is changing this account now. shell waits for it.")
}

// holdLock takes the lock of the account, as another command does. It is free again
// after release, and at the latest after a minute, so that no test waits for ever.
func (h *recoveryHome) holdLock(t *testing.T) (release func()) {
	t.Helper()
	lock, err := os.OpenFile(filepath.Join(h.home, ".local/state/agent-workstation-kit", apHostLockFileName), os.O_RDWR, 0) //nolint:gosec // test home
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() { _ = lock.Close() })
	t.Cleanup(release)
	timer := time.AfterFunc(time.Minute, release)
	t.Cleanup(func() { timer.Stop() })
	return release
}

// firstWrite keeps what is written, and calls then after each write.
// The buffer is not embedded: its other methods would write past then.
type firstWrite struct {
	shown bytes.Buffer
	then  func()
}

func (w *firstWrite) Write(p []byte) (int, error) {
	defer w.then()
	return w.shown.Write(p)
}
