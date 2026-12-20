package resourcelimits_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

func TestFix3_M5_FirstRunOptOutPreservesOperatorPrivateDockerConfig(t *testing.T) {
	t.Parallel()

	fsRoot := t.TempDir()
	userHome := "/srv/lab-agent"
	dockerHostPath := filepath.Join(fsRoot, "srv/lab-agent/.config/docker/daemon.json")
	if err := os.MkdirAll(filepath.Dir(dockerHostPath), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	orig := []byte("{\n  \"cgroup-parent\": \"agent-work.slice\"\n}\n")
	if err := os.WriteFile(dockerHostPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}

	runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
		return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\n"}, nil
	})
	u := resourcelimits.New(resourcelimits.Options{
		OS:       platform.Linux,
		UID:      1001,
		UserHome: userHome,
		FSRoot:   fsRoot,
		Runner:   runner,
	})
	plan, err := u.Plan(context.Background(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		Config: map[contract.ConfigKey]string{
			resourcelimits.KeyDesktopServiceCeilings: "false",
			resourcelimits.KeyAgentJobsInCeiling:     "false",
		},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	for _, ch := range plan.Changes {
		if ch.Target == "/srv/lab-agent/.config/docker/daemon.json" {
			t.Fatalf("M5: first-run opt-out without kit ownership evidence planned %s on pre-existing daemon.json", ch.Action)
		}
	}
}
