package cli

import (
	"context"
	"errors"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

// Each signal closes the channel, and a second one does not end the program. It is not
// parallel, because the signals go to the whole test program.
func TestStopSignals(t *testing.T) { //nolint:paralleltest // see above
	for _, s := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		stop, release := stopSignals()
		for range 2 {
			if err := syscall.Kill(os.Getpid(), s); err != nil {
				t.Fatal(err)
			}
			select {
			case <-stop:
			case <-time.After(10 * time.Second):
				t.Fatalf("%s did not arrive", s)
			}
		}
		release()
	}
	stop, release := stopSignals()
	release()
	select {
	case <-stop:
		t.Error("the channel closed without a signal")
	default:
	}
}

// A closed terminal, a shutdown and Ctrl-C during the install: the tool is ended, both
// files are as before, no run stays open, and the exit status is the one for a stop.
func TestRuntimesPartPutsTheFilesBackWhenStopped(t *testing.T) {
	h := newRuntimesHome(t)
	works, stop := h.onRun, make(chan struct{})
	h.watch = &runtimes.Watch{Stopped: func() (<-chan struct{}, func()) { return stop, func() {} }}
	h.onRun = func(ctx context.Context, _ platform.LaunchSpec) (contract.CommandResult, error) {
		if h.read(t, miseConfig) == "(absent)" {
			t.Error("the install started before the files were written")
		}
		close(stop)
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Second):
			t.Error("the tool was not told to stop")
		}
		return contract.CommandResult{ExitCode: 143}, nil
	}
	h.fails(t, contract.ExitCancelled, []string{"stopped by request"}, applyRuntimes...)
	h.noFiles(t)
	h.unchanged(t, func() { says(t, h.ok(t, "runtimes", "status"), "not in place") })
	h.watch, h.onRun = nil, works
	h.ok(t, applyRuntimes...)
}

// While nothing arrives, the program says so once, and the message after the failure
// names the network when there is a sign for it.
func TestRuntimesPartNamesTheNetwork(t *testing.T) {
	for name, sourceGone := range map[string]bool{"nothing arrives": false, "the source is gone": true} {
		t.Run(name, func(t *testing.T) {
			h := newRuntimesHome(t)
			const quiet = 100 * time.Millisecond
			// The watcher starts its quiet time before its second look. When a look
			// comes quiet after the second one, the watcher warns right after it, so
			// the warning is out at the next look.
			var looks int
			var second time.Time
			var quietSeen bool
			var once sync.Once
			warned := make(chan struct{})
			received := func() int64 {
				looks++
				switch {
				case looks == 2:
					second = time.Now()
				case quietSeen:
					once.Do(func() { close(warned) })
				case looks > 2 && time.Since(second) >= quiet:
					quietSeen = true
				}
				return 7
			}
			h.watch = &runtimes.Watch{Received: received, Quiet: quiet}
			installed := false
			h.onRun = func(context.Context, platform.LaunchSpec) (contract.CommandResult, error) {
				select {
				case <-warned:
				case <-time.After(time.Minute):
					t.Error("the warning of no progress did not come within a minute")
				}
				installed = true
				return contract.CommandResult{ExitCode: 1}, nil
			}
			h.checkPin = func(context.Context, runtimes.RuntimePin) error {
				if sourceGone && installed {
					return errors.New("dial: no route")
				}
				return nil
			}
			wants := []string{"wskit has seen no progress of mise for 100ms", "mise install --locked exited 1"}
			if sourceGone {
				wants = append(wants, "The likely cause is the network", "dial: no route")
			} else {
				wants = append(wants, "The network may be the cause, because wskit saw no progress")
			}
			h.fails(t, contract.ExitFailed, wants, applyRuntimes...)
			h.noFiles(t)
		})
	}
}
