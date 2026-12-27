package platform_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// TestOSCommandRunnerEndsTheWholeGroup: when the context ends, a process
// that the command started and that ignores SIGTERM ends too.
func TestOSCommandRunnerEndsTheWholeGroup(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		defer cancel()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if data, err := os.ReadFile(pidFile); err == nil && bytes.HasSuffix(data, []byte("\n")) { //nolint:gosec // test temp dir
				return
			}
		}
	}()
	// The child has its own output, so it does not hold the command's.
	const script = `trap "" TERM; sleep 60 >/dev/null 2>&1 & echo $! > "$1"; trap - TERM; wait`
	_, _ = platform.OSCommandRunner{}.Run(ctx, platform.ExecSpec{
		Argv:      []string{"/bin/sh", "-c", script, "sh", pidFile},
		Env:       []string{"PATH=/usr/bin:/bin"},
		Group:     true,
		KillAfter: 100 * time.Millisecond,
	})
	data, err := os.ReadFile(pidFile) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatalf("the command did not start its child: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d is still running after its group was stopped", pid)
		}
	}
}

func TestOSCommandRunnerWithoutCapture(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	res, err := platform.OSCommandRunner{}.Run(t.Context(), platform.ExecSpec{
		Argv:   []string{"/bin/sh", "-c", "echo out; echo err >&2; exit 4"},
		Stdout: &stdout, Stderr: &stderr, NoCapture: true,
	})
	if err != nil || res.ExitCode != 4 {
		t.Fatalf("Run = %+v, %v; want exit code 4", res, err)
	}
	if stdout.String() != "out\n" || stderr.String() != "err\n" {
		t.Errorf("streams = %q, %q", stdout.String(), stderr.String())
	}
	if res.Stdout != "" || res.Stderr != "" {
		t.Errorf("the output was also held in memory: %+v", res)
	}
}
