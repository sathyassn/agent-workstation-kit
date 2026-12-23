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
		for _, args := range [][]string{{"doctor"}, {"doctor", "verify"}} {
			if plain := wskit(t, args...); !strings.HasPrefix(plain, "SKIP doctor.var_crash:") {
				t.Errorf("wskit %v = %q, want SKIP", args, plain)
			}
			asJSON := wskit(t, append(args, "--json")...)
			for _, want := range []string{`"schema_version":2`, `"status":"skipped"`, `"ok":null`} {
				if !strings.Contains(asJSON, want) {
					t.Errorf("wskit %v --json = %s, want %s", args, asJSON, want)
				}
			}
			if strings.Contains(asJSON, `"ok":true`) {
				t.Errorf("wskit %v --json reports a skipped check as healthy: %s", args, asJSON)
			}
		}
	})

	t.Run("macOS plan does not offer indexing", func(t *testing.T) {
		t.Parallel()
		if plain := wskit(t, "plan", "--platform", "macos-26"); !strings.Contains(plain, "indexing skipped. Not available in this version") {
			t.Errorf("wskit plan does not show indexing as not available:\n%s", plain)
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
			if unit.Outcome == nil || *unit.Outcome != contract.OutcomeSkipped {
				t.Errorf("JSON plan offers indexing: %+v", unit)
			}
		}
		if !found || len(plan.Phases) == 0 {
			t.Fatalf("JSON plan has %d phases, indexing listed = %t", len(plan.Phases), found)
		}
		for _, phase := range plan.Phases {
			if slices.Contains(phase.Units, contract.UnitIndexing) {
				t.Errorf("a phase still runs indexing: %v", phase.Units)
			}
		}
	})
}
