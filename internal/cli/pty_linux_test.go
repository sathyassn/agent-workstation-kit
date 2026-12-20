//go:build linux

package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

func openTestPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	mfd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	master = os.NewFile(uintptr(mfd), "/dev/ptmx")
	t.Cleanup(func() { _ = master.Close() })

	var unlock int32
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, master.Fd(), unix.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 { //nolint:gosec // standard Linux PTY unlock ioctl
		t.Fatalf("TIOCSPTLCK: %v", errno)
	}
	var ptn uint32
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, master.Fd(), unix.TIOCGPTN, uintptr(unsafe.Pointer(&ptn))); errno != 0 { //nolint:gosec // standard Linux PTY number ioctl
		t.Fatalf("TIOCGPTN: %v", errno)
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", ptn)
	sfd, err := unix.Open(slavePath, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open %s: %v", slavePath, err)
	}
	slave = os.NewFile(uintptr(sfd), slavePath)
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}

func runInteractivePTYCheck(t *testing.T, launch func(ctx context.Context, slave *os.File) error) {
	t.Helper()
	master, slave := openTestPTY(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- launch(ctx, slave)
	}()

	var (
		mu  sync.Mutex
		buf bytes.Buffer
	)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmp := make([]byte, 1024)
		for {
			n, err := master.Read(tmp)
			if n > 0 {
				mu.Lock()
				_, _ = buf.Write(tmp[:n])
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()

	waitFor := func(substr string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			s := buf.String()
			mu.Unlock()
			if strings.Contains(s, substr) {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		mu.Lock()
		s := buf.String()
		mu.Unlock()
		t.Fatalf("H1 PTY: timed out waiting for %q before shell exit; output so far: %q", substr, s)
	}

	// Send a command whose output ("PTY_STREAM_OK") is NOT a literal substring of
	// the input so PTY line-discipline echo cannot falsely satisfy waitFor.
	if _, err := master.Write([]byte("if [ -t 0 ] && [ -t 1 ]; then printf '%s_%s\\n' PTY_STREAM OK; else printf '%s_%s\\n' NOT_A TTY; fi\n")); err != nil {
		t.Fatalf("write to PTY master: %v", err)
	}
	waitFor("PTY_STREAM_OK")

	// Confirm the shell is still alive (did not receive EOF or buffer until exit).
	select {
	case err := <-done:
		t.Fatalf("H1 PTY: interactive shell exited before second command (EOF/buffered): err=%v", err)
	default:
	}

	if _, err := master.Write([]byte("printf '%s_%s\\n' SECOND_CMD OK; exit 0\n")); err != nil {
		t.Fatalf("write second command: %v", err)
	}
	waitFor("SECOND_CMD_OK")

	if err := <-done; err != nil {
		t.Fatalf("H1 PTY: launcher exited with error: %v", err)
	}
	_ = slave.Close()
	_ = master.Close()
	<-readDone
}

func TestFix4_H1_RunJobInteractiveTerminalIOOverPTY(t *testing.T) {
	t.Parallel()

	t.Run("CLI resource-limits run-job streams interactive shell over PTY", func(t *testing.T) {
		t.Parallel()
		runInteractivePTYCheck(t, func(ctx context.Context, slave *os.File) error {
			return Execute(ctx, []string{
				"resource-limits", "run-job", "--apply", "--", "/bin/sh",
			}, Options{
				Stdin:  slave,
				Stdout: slave,
				Stderr: slave,
				Getenv: func(k string) string {
					if k == "WSKIT_RESOURCES_AGENT_JOBS_IN_CEILING" {
						return "false"
					}
					return os.Getenv(k)
				},
				Version: testVersion,
			})
		})
	})

	t.Run("Linux CappedJobRunner with systemd-run wrapper streams interactive shell over PTY", func(t *testing.T) {
		t.Parallel()
		binDir := t.TempDir()
		fakeSystemctl := filepath.Join(binDir, "systemctl")
		fakeSystemdRun := filepath.Join(binDir, "systemd-run")
		if err := os.WriteFile(fakeSystemctl, []byte("#!/bin/sh\necho LoadState=loaded\n"), 0o700); err != nil { //nolint:gosec // test helper script
			t.Fatal(err)
		}
		// Simulate systemd-run --user --scope --quiet --slice=agent-work.slice -- CMD...
		// by verifying --slice=agent-work.slice and exec'ing everything after "--".
		fakeRunScript := `#!/bin/sh
saw_slice=0
while [ $# -gt 0 ]; do
  if [ "$1" = "--slice=agent-work.slice" ]; then saw_slice=1; fi
  if [ "$1" = "--" ]; then shift; break; fi
  shift
done
if [ "$saw_slice" -ne 1 ]; then echo "missing slice" >&2; exit 2; fi
exec "$@"
`
		if err := os.WriteFile(fakeSystemdRun, []byte(fakeRunScript), 0o700); err != nil { //nolint:gosec // test helper script
			t.Fatal(err)
		}
		jr := &linux.CappedJobRunner{
			Systemd: &linux.UserSystemd{
				UID: os.Getuid(),
				Bin: linux.Binaries{
					Systemctl:  fakeSystemctl,
					SystemdRun: fakeSystemdRun,
					Shell:      "/bin/sh",
				},
			},
			SliceName: linux.AgentWorkSlice,
		}
		runInteractivePTYCheck(t, func(ctx context.Context, slave *os.File) error {
			res, inSlice, err := jr.RunWithIO(ctx, "", []string{"/bin/sh"}, os.Environ(), "", linux.JobIO{
				Stdin:    slave,
				Stdout:   slave,
				Stderr:   slave,
				DirectIO: true,
			})
			if err != nil {
				return err
			}
			if !inSlice {
				return fmt.Errorf("expected inSlice=true")
			}
			if res.ExitCode != 0 {
				return fmt.Errorf("exit code %d", res.ExitCode)
			}
			return nil
		})
	})
}
