package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/catalog"
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
)

// The other tests call the CLI inside the test process. This one builds wskit
// and runs the binary, with nothing replaced.
func TestBuiltBinaryReportsOnlyWhatItDoes(t *testing.T) {
	t.Parallel()
	binary := filepath.Join(t.TempDir(), "wskit")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, ".").CombinedOutput(); err != nil { //nolint:gosec // fixed go build into a temp dir
		t.Fatalf("go build: %v\n%s", err, out)
	}
	home := t.TempDir()
	wskit := func(t *testing.T, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		cmd := exec.CommandContext(t.Context(), binary, args...) //nolint:gosec // binary built above, fixed arguments
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("wskit %v: %v (stderr=%q)", args, err, stderr.String())
		}
		return stdout.String()
	}

	t.Run("doctor reports a skipped check as skipped", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "linux" {
			_, err := os.Lstat(doctor.DefaultCrashDir)
			if err == nil {
				t.Skipf("%s exists on this host, so doctor does not skip the check", doctor.DefaultCrashDir)
			}
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("cannot tell whether %s exists: %v", doctor.DefaultCrashDir, err)
			}
		}
		// The exit code says how this machine is, so only the answer counts here.
		answer := func(args ...string) string {
			cmd := exec.CommandContext(t.Context(), binary, args...) //nolint:gosec // binary built above, fixed arguments
			cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
			out, err := cmd.Output()
			if exit := new(exec.ExitError); err != nil && !errors.As(err, &exit) {
				t.Fatalf("wskit %v: %v", args, err)
			}
			return string(out)
		}
		for _, args := range [][]string{{"doctor"}, {"doctor", "verify"}} {
			if plain := answer(args...); !strings.Contains(plain, "NOT CHECKED  doctor.var_crash:") {
				t.Errorf("wskit %v = %q, want the check as not checked", args, plain)
			}
			var doc doctor.Health
			if err := json.Unmarshal([]byte(answer(append(args, "--json")...)), &doc); err != nil {
				t.Fatal(err)
			}
			if doc.SchemaVersion != 3 || len(doc.Checks) != 2 || doc.Checks[1].State != doctor.CheckSkipped {
				t.Errorf("wskit %v --json = %+v, want the check as skipped", args, doc)
			}
			if want := len(catalog.Entries()) - 1; len(doc.Parts) != want { // all but doctor
				t.Errorf("wskit %v --json names %d parts, want %d", args, len(doc.Parts), want)
			}
		}
	})

	// Inside another heavy job, and on Linux, the program becomes the job.
	// The variable makes this the same on both systems and reads no pressure.
	t.Run("a heavy job passes through", func(t *testing.T) {
		t.Parallel()
		var stdout, stderr bytes.Buffer
		cmd := exec.CommandContext(t.Context(), binary, "resource-limits", "run", "--", "/bin/sh", "-c", "cat; echo problem >&2; exit 7") //nolint:gosec // binary built above, fixed arguments
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "WSKIT_HEAVY_JOB=1"}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader("in\n"), &stdout, &stderr
		var exit *exec.ExitError
		if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 7 {
			t.Errorf("exit = %v, want the job's own 7", err)
		}
		if stdout.String() != "in\n" || stderr.String() != "problem\n" {
			t.Errorf("stdout %q, stderr %q; want only the job's own output", stdout.String(), stderr.String())
		}
	})

	t.Run("macOS plan offers indexing", func(t *testing.T) {
		t.Parallel()
		if plain := wskit(t, "plan", "--platform", "macos-26"); strings.Contains(plain, "indexing skipped") {
			t.Errorf("wskit plan shows indexing as not available:\n%s", plain)
		}
		var plan struct {
			Units []struct {
				ID      contract.UnitID   `json:"id"`
				Outcome *contract.Outcome `json:"outcome"`
			} `json:"units"`
			Phases []struct {
				Units []contract.UnitID `json:"units"`
			} `json:"phases"`
		}
		if err := json.Unmarshal([]byte(wskit(t, "plan", "--platform", "macos-26", "--json")), &plan); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, unit := range plan.Units {
			if unit.ID != contract.UnitIndexing {
				continue
			}
			found = true
			if unit.Outcome != nil {
				t.Errorf("JSON plan does not offer indexing: %+v", unit)
			}
		}
		if !found || len(plan.Phases) == 0 {
			t.Fatalf("JSON plan has %d phases, indexing listed = %t", len(plan.Phases), found)
		}
		runs := 0
		for _, phase := range plan.Phases {
			if slices.Contains(phase.Units, contract.UnitIndexing) {
				runs++
			}
		}
		if runs != 1 {
			t.Errorf("%d phases run indexing, want 1", runs)
		}
	})
}
