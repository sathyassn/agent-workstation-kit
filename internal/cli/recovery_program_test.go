//go:build faultinject

package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/cli/recoverytest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentplacement"
)

const envRecoveryProgram = "WSKIT_TEST_RECOVERY_PROGRAM"

// pidInspector identifies a process by its PID alone. It stands in for the
// boot session and start time, which a sandbox can hide.
type pidInspector struct{}

func (pidInspector) Self(context.Context) (platform.ProcessIdentity, error) {
	return platform.ProcessIdentity{BootID: "boot-1", PID: os.Getpid(), StartTime: "start-1"}, nil
}

func (pidInspector) Alive(_ context.Context, id platform.ProcessIdentity) (bool, error) {
	err := syscall.Kill(id.PID, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	return err == nil, err
}

// TestHelperRecoveryProgram is not a test: it is wskit as a child process of
// TestRecoveryCommandsAsAProgram, with only the process identity and the list
// of running processes replaced.
func TestHelperRecoveryProgram(t *testing.T) {
	if os.Getenv(envRecoveryProgram) != "1" {
		t.Skip("child process of TestRecoveryCommandsAsAProgram")
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	table := platformtest.NewProcessTable("boot-1")
	err := Execute(context.Background(), args, Options{
		Version:     testVersion,
		accountHome: os.Getenv("HOME"),
		userEngine:  &userEngineParts{inspector: pidInspector{}, containment: platformtest.NewContainment(table)},
		// A sandbox also refuses to start ps, which lists agent processes.
		AgentPlacement: &AgentPlacementHooks{Processes: func(context.Context) ([]agentplacement.Process, error) { return nil, nil }},
	})
	os.Exit(int(ExitCodeFor(err))) //nolint:forbidigo // this process is the program
}

// TestRecoveryCommandsAsAProgram runs the checks of the finished program
// (tests/recovery) against this test binary.
func TestRecoveryCommandsAsAProgram(t *testing.T) {
	recoverytest.Run(t, func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestHelperRecoveryProgram$", "--"}, args...)...) //nolint:gosec // re-runs this test binary
		cmd.Env = []string{envRecoveryProgram + "=1", "TMPDIR=" + strings.TrimSuffix(os.TempDir(), "/")}
		return cmd
	}, PutBackOffered)
}
