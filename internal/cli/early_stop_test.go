package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

// A request to stop while the command still plans ends it with the status for a stop,
// and nothing is written: at the first plan not even a folder of the journal.
func TestRuntimesStoppedInItsFirstMoments(t *testing.T) {
	for name, at := range map[string]int{"the first plan": 1, "the plan of the engine": 2} {
		t.Run(name, func(t *testing.T) {
			h := newRuntimesHome(t)
			stop, looks := make(chan struct{}), 0
			h.watch = &runtimes.Watch{Stopped: func() (<-chan struct{}, func()) { return stop, func() {} }}
			h.checkPin = func(ctx context.Context, _ runtimes.RuntimePin) error {
				if looks++; looks != at {
					return nil
				}
				close(stop)
				select {
				case <-ctx.Done():
				case <-time.After(time.Minute):
					t.Error("the command went on after the request to stop")
				}
				return ctx.Err() //nolint:wrapcheck // as the real check does
			}
			apply := func() {
				h.fails(t, contract.ExitCancelled, []string{"wskit changed nothing", "stopped by request"}, applyRuntimes...)
			}
			if at == 1 {
				h.unchanged(t, apply)
			} else {
				apply()
			}
			h.noFiles(t)
			if len(h.installs) != 0 {
				t.Errorf("%d installs were started", len(h.installs))
			}
			h.watch, h.checkPin = nil, nil
			h.ok(t, applyRuntimes...) // no run stayed open
		})
	}
}

const earlyStopChild = "WSKIT_TEST_EARLY_STOP_CHILD"

// The same with the real signal, for a program of its own: SIGTERM during the plan
// ends it with 130, and not with the status of the signal.
func TestSIGTERMDuringThePlanOfRuntimes(t *testing.T) {
	if os.Getenv(earlyStopChild) != "" {
		h := newRuntimesHome(t)
		h.checkPin = func(ctx context.Context, _ runtimes.RuntimePin) error {
			_, _ = os.Stdout.WriteString("planning\n")
			select {
			case <-ctx.Done():
				return ctx.Err() //nolint:wrapcheck // as the real check does
			case <-time.After(20 * time.Second):
				return errors.New("no signal came")
			}
		}
		_, _ = os.Stdout.WriteString("status " + strconv.Itoa(int(ExitCodeFor(h.run(applyRuntimes...).err))) + "\n")
		return
	}
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSIGTERMDuringThePlanOfRuntimes$") //nolint:gosec // this test program
	cmd.Env = append(os.Environ(), earlyStopChild+"=1", "TMPDIR="+t.TempDir())
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines, planning := bufio.NewScanner(out), false
	for !planning && lines.Scan() {
		planning = strings.Contains(lines.Text(), "planning")
	}
	if !planning {
		t.Error("the command did not come to its plan")
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Error(err)
	}
	status := ""
	for lines.Scan() { // to the end, before Wait closes the pipe
		if strings.HasPrefix(lines.Text(), "status ") {
			status = lines.Text()
		}
	}
	err = cmd.Wait()
	if want := fmt.Sprintf("status %d", contract.ExitCancelled); status != want {
		t.Errorf("the command ended with %q (%v), want %q", status, err, want)
	}
}

// The other parts do not listen: a request that is already there changes nothing for
// them, and nobody even asks for it.
func TestOtherPartsAreNotStoppable(t *testing.T) {
	h := newRecoveryHome(t)
	stop, asked := make(chan struct{}), 0
	close(stop)
	h.watch = &runtimes.Watch{Stopped: func() (<-chan struct{}, func()) { asked++; return stop, func() {} }}
	h.ok(t, "shell", "apply")
	h.ok(t, "shell", "apply", "--apply")
	says(t, h.ok(t, "shell", "status"), "in place")
	h.ok(t, h.approved(t, []string{"shell", "revert"})...)
	if got := h.read(t, ".zshrc"); got != recoveryZshrc {
		t.Errorf(".zshrc = %q, want it as before", got)
	}
	if asked != 0 {
		t.Errorf("the part asked %d times for a request to stop", asked)
	}
}
