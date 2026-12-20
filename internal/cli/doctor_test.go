package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

// TestDoctorSamplesIntoSharedBaselineStoreConsumedByPlanner proves TSK-045 M2:
// running `wskit doctor` records a non-agent memory baseline sample directly
// into the shared XDG state store that resourcelimits.NewOSHost loads by
// default without any test-only WithBaselinePath wiring.
func TestDoctorSamplesIntoSharedBaselineStoreConsumedByPlanner(t *testing.T) {
	stateHome := realTempDir(t)
	t.Setenv("XDG_STATE_HOME", stateHome)

	cgroupRoot := realTempDir(t)
	for rel, body := range map[string]string{
		"system.slice": "anon 2147483648\nfile 10737418240\nkernel 536870912\n", // 2.5 GiB
		"user.slice":   "anon 8589934592\nfile 10737418240\nkernel 536870912\n", // 8.5 GiB
		"user.slice/user-1001.slice/user@1001.service/agent.slice": "anon 3758096384\nfile 4294967296\nkernel 536870912\n", // 4.0 GiB agent -> 7.0 GiB non-agent
	} {
		dir := filepath.Join(cgroupRoot, rel)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "memory.stat"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var stdout, stderr bytes.Buffer
	opts := Options{
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: func(k string) string {
			if k == "XDG_STATE_HOME" {
				return stateHome
			}
			return os.Getenv(k)
		},
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		Doctor: &DoctorOptions{
			OS:         "linux",
			CgroupRoot: cgroupRoot,
			AgentUID:   1001,
		},
	}
	if err := Execute(t.Context(), []string{"doctor", "--plain"}, opts); err != nil {
		t.Fatalf("wskit doctor preview failed: %v (stderr=%q)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "7.00 GiB") || !strings.Contains(stdout.String(), "preview") {
		t.Fatalf("wskit doctor preview stdout = %q, want 7.00 GiB preview", stdout.String())
	}
	wantStore := filepath.Join(stateHome, "agent-workstation-kit", "memory-baseline.jsonl")
	if _, err := os.Stat(wantStore); !os.IsNotExist(err) {
		t.Fatalf("wskit doctor preview unexpectedly wrote baseline store %q (err=%v)", wantStore, err)
	}

	stdout.Reset()
	stderr.Reset()
	if err := Execute(t.Context(), []string{"doctor", "--apply", "--plain"}, opts); err != nil {
		t.Fatalf("wskit doctor --apply failed: %v (stderr=%q)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "7.00 GiB") || !strings.Contains(stdout.String(), "recorded") {
		t.Fatalf("wskit doctor --apply stdout = %q, want 7.00 GiB recorded baseline sample", stdout.String())
	}

	// Default OSHost (no WithBaselinePath, no WithRoot) reads the exact store
	// written by `wskit doctor` via XDG_STATE_HOME.
	host := resourcelimits.NewOSHost("linux",
		resourcelimits.WithCgroupRoot(cgroupRoot),
		resourcelimits.WithMetricsReader(func(context.Context) (resourcelimits.HostMetrics, error) {
			return resourcelimits.HostMetrics{
				AgentUser:     "agent-01",
				AgentUID:      1001,
				TotalRAMBytes: 64 * 1024 * 1024 * 1024,
				CPUCores:      16,
				Role:          resourcelimits.RoleDesktop,
			}, nil
		}),
	)
	u := resourcelimits.New(host)
	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("resource-limits Plan after doctor: %v", err)
	}
	sum, err := u.PlanSummary(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	const wantFixed uint64 = (7 * 1024 * 1024 * 1024 * 3) / 2 // 10.5 GiB (> 8 GiB desktop default)
	if sum.Limits.FixedReserveBytes != wantFixed || sum.Limits.FixedReserveSource != resourcelimits.SourceMeasuredP95 {
		t.Fatalf("Plan did not consume doctor baseline: fixed=%d source=%s, want %d measured-p95",
			sum.Limits.FixedReserveBytes, sum.Limits.FixedReserveSource, wantFixed)
	}
}
