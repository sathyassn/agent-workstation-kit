package linux_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestFix6_H2_DockerAndPodmanOptionsAfterGlobalSeparator(t *testing.T) {
	t.Parallel()

	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" {
			return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
		}
		return platform.ExecResult{}, nil
	})
	jr := &linux.CappedJobRunner{
		Systemd:   &linux.UserSystemd{Runner: runner, UID: 1001},
		SliceName: linux.AgentWorkSlice,
	}

	for _, tc := range []struct {
		name string
		cmd  []string
		sub  string
	}{
		{name: "docker -- -D run example", cmd: []string{"docker", "--", "-D", "run", "example"}, sub: "run"},
		{name: "docker -- -D create example", cmd: []string{"docker", "--", "-D", "create", "example"}, sub: "create"},
		{name: "docker -- --context default run example", cmd: []string{"docker", "--", "--context", "default", "run", "example"}, sub: "run"},
		{name: "docker -- --context default create example", cmd: []string{"docker", "--", "--context", "default", "create", "example"}, sub: "create"},
		{name: "docker -- -- -D run example", cmd: []string{"docker", "--", "--", "-D", "run", "example"}, sub: "run"},
		{name: "docker -- -D container run example", cmd: []string{"docker", "--", "-D", "container", "run", "example"}, sub: "run"},
		{name: "docker -- -D container create example", cmd: []string{"docker", "--", "-D", "container", "create", "example"}, sub: "create"},
		{name: "podman -- -r run example", cmd: []string{"podman", "--", "-r", "run", "example"}, sub: "run"},
		{name: "podman -- -r create example", cmd: []string{"podman", "--", "-r", "create", "example"}, sub: "create"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			argv, inSlice, err := jr.BuildArgv(context.Background(), "", tc.cmd)
			if err != nil {
				t.Fatalf("BuildArgv(%v): %v", tc.cmd, err)
			}
			if !inSlice {
				t.Fatal("expected inSlice=true")
			}
			subIdx := slices.Index(argv, tc.sub)
			imgIdx := slices.Index(argv, "example")
			if subIdx < 0 || imgIdx <= subIdx {
				t.Fatalf("unexpected argv: %v", argv)
			}
			if !slices.Contains(argv[subIdx+1:imgIdx], "--cgroup-parent=agent-work.slice") {
				t.Fatalf("H2: %v omitted runtime --cgroup-parent before image: %v", tc.cmd, argv)
			}
		})
	}

	t.Run("ambiguous or conflicting options after separator are refused for both verbs", func(t *testing.T) {
		t.Parallel()
		for _, cmd := range [][]string{
			{"docker", "--", "--unknown-global", "run", "example"},
			{"docker", "--", "--unknown-global", "create", "example"},
			{"docker", "--", "-D", "run", "--cgroup-parent=other.slice", "example"},
			{"docker", "--", "-D", "create", "--cgroup-parent", "other.slice", "example"},
			{"docker", "--", "--context", "default", "run", "--cgroup-parent=other.slice", "example"},
			{"podman", "--", "--cgroup-manager=cgroupfs", "run", "example"},
			{"podman", "--", "--cgroup-manager", "cgroupfs", "create", "example"},
		} {
			argv, _, err := jr.BuildArgv(context.Background(), "", cmd)
			if !errors.Is(err, linux.ErrConflictingCgroupParent) {
				t.Fatalf("H2: %v -> argv=%v err=%v, want ErrConflictingCgroupParent", cmd, argv, err)
			}
		}
	})
}
