// Package recovery builds wskit and checks its recovery commands from
// outside, in temporary homes: interrupted runs and resume, revert to the
// baseline, and the refusals. `make go-recovery-check` runs it.
package recovery

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/cli"
	"github.com/sathyassn/agent-workstation-kit/internal/cli/recoverytest"
)

const (
	// envRun turns the checks on. They build with `go build`, which the test
	// cache cannot see, so they run only when asked.
	envRun = "WSKIT_TEST_RECOVERY"
	// envRef names a commit to build instead of this checkout. It is
	// exported to a temporary folder, so no other checkout is needed and
	// none is changed.
	envRef = "WSKIT_TEST_RECOVERY_REF"

	// notRunStatus is not 0, so that a gate never takes "not run" for a pass.
	notRunStatus = 3
	notRunText   = "skipped: no boot session number here"
)

func TestMain(m *testing.M) {
	if os.Getenv(envRun) == "1" {
		// The program needs this number to tell a dead run from a live one,
		// and a sandbox can hide it.
		if _, err := bootSession(context.Background()); err != nil {
			_, _ = os.Stderr.WriteString(notRunText + "\n")
			os.Exit(notRunStatus) //nolint:forbidigo // the exit status is the result
		}
	}
	os.Exit(m.Run()) //nolint:forbidigo // TestMain
}

// TestRecoveryCommandsOfTheFinishedProgram runs every check against the
// recovery test build (`-tags wskit_testhome`, which lets the subprocesses use
// their temporary HOME). The interruptions run in the same source built with
// `-tags faultinject,wskit_testhome`. An ordinary untagged build is also
// checked to verify that it refuses a mismatched HOME.
func TestRecoveryCommandsOfTheFinishedProgram(t *testing.T) {
	if os.Getenv(envRun) != "1" {
		t.Skipf("set %s=1 and -count=1 to run; make go-recovery-check does", envRun)
	}
	bin := t.TempDir()
	source := sourceTree(t)
	ordinary := filepath.Join(bin, "wskit-ordinary")
	release, tagged := filepath.Join(bin, "wskit"), filepath.Join(bin, "wskit-faultinject")
	command(t, source, "go", "build", "-buildvcs=false", "-o", ordinary, "./cmd/wskit")
	command(t, source, "go", "build", "-buildvcs=false", "-tags", "wskit_testhome", "-o", release, "./cmd/wskit")
	command(t, source, "go", "build", "-buildvcs=false", "-tags", "faultinject,wskit_testhome", "-o", tagged, "./cmd/wskit")

	t.Run("ordinary build refuses mismatched HOME", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("account HOME check applies to non-root accounts")
		}
		tempHome := t.TempDir()
		cmd := exec.CommandContext(t.Context(), ordinary, "resume", "--restore-only") //nolint:gosec // the ordinary binary built above
		cmd.Env = []string{"HOME=" + tempHome, "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "WSKIT_PLAIN=1", "TMPDIR=" + os.TempDir()}
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 {
			t.Fatalf("ordinary build exit = %v, want 2\n%s", err, out)
		}
		if !strings.Contains(string(out), "HOME points to "+tempHome+", but the home of this account is ") {
			t.Fatalf("ordinary build with mismatched HOME output:\n%s", out)
		}
	})

	recoverytest.Run(t, func(ctx context.Context, killAt string, args ...string) *exec.Cmd {
		program := release
		if killAt != "" {
			program = tagged
		}
		cmd := exec.CommandContext(ctx, program, args...) //nolint:gosec // the program built above
		cmd.Env = []string{"TMPDIR=" + os.TempDir()}
		return cmd
	}, cli.PutBackOffered)
}

func sourceTree(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	ref := os.Getenv(envRef)
	if ref == "" {
		return root
	}
	dir := t.TempDir()
	archive := filepath.Join(dir, "source.tar")
	command(t, root, "git", "archive", "--format=tar", "--output="+archive, "--end-of-options", ref)
	tree := filepath.Join(dir, "source")
	if err := os.Mkdir(tree, 0o750); err != nil {
		t.Fatal(err)
	}
	command(t, root, "tar", "-xf", archive, "-C", tree)
	t.Logf("checking the program built from %s", ref)
	return tree
}

func command(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), name, args...) //nolint:gosec // fixed tools and paths of this check
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
}
