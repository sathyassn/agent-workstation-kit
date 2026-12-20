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

func TestFix4_H2_PodmanAndDockerGlobalOptionsAndAmbiguousRefusal(t *testing.T) {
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

	t.Run("podman --config /tmp run example injects cgroup-parent before image", func(t *testing.T) {
		t.Parallel()
		argv, inSlice, err := jr.BuildArgv(context.Background(), "", []string{"podman", "--config", "/tmp", "run", "example"})
		if err != nil {
			t.Fatalf("BuildArgv: %v", err)
		}
		if !inSlice {
			t.Fatal("expected inSlice=true")
		}
		runIdx := slices.Index(argv, "run")
		imgIdx := slices.Index(argv, "example")
		if runIdx < 0 || imgIdx <= runIdx {
			t.Fatalf("unexpected argv: %v", argv)
		}
		if !slices.Contains(argv[runIdx+1:imgIdx], "--cgroup-parent=agent-work.slice") {
			t.Fatalf("H2: podman --config /tmp run omitted runtime --cgroup-parent before image: %v", argv)
		}
	})

	t.Run("podman --tls-ca /ca.pem container run example injects cgroup-parent", func(t *testing.T) {
		t.Parallel()
		argv, _, err := jr.BuildArgv(context.Background(), "", []string{"podman", "--tls-ca", "/ca.pem", "container", "run", "example"})
		if err != nil {
			t.Fatalf("BuildArgv: %v", err)
		}
		runIdx := slices.Index(argv, "run")
		imgIdx := slices.Index(argv, "example")
		if runIdx < 0 || imgIdx <= runIdx || !slices.Contains(argv[runIdx+1:imgIdx], "--cgroup-parent=agent-work.slice") {
			t.Fatalf("H2: podman --tls-ca container run omitted runtime --cgroup-parent: %v", argv)
		}
	})

	t.Run("unknown global option without equals is refused instead of skipping cgroup-parent", func(t *testing.T) {
		t.Parallel()
		for _, cmd := range [][]string{
			{"podman", "--unknown-global", "/tmp", "run", "example"},
			{"docker", "--unknown-global", "/tmp", "run", "example"},
			{"podman", "-Z", "/tmp", "run", "example"},
		} {
			argv, _, err := jr.BuildArgv(context.Background(), "", cmd)
			if !errors.Is(err, linux.ErrConflictingCgroupParent) {
				t.Fatalf("H2: %v -> argv=%v err=%v, want ErrConflictingCgroupParent refusal", cmd, argv, err)
			}
		}
	})

	t.Run("unknown global option with equals form stays unambiguous", func(t *testing.T) {
		t.Parallel()
		argv, _, err := jr.BuildArgv(context.Background(), "", []string{"podman", "--future-opt=/tmp", "run", "example"})
		if err != nil {
			t.Fatalf("BuildArgv(--future-opt=/tmp): %v", err)
		}
		runIdx := slices.Index(argv, "run")
		imgIdx := slices.Index(argv, "example")
		if runIdx < 0 || imgIdx <= runIdx || !slices.Contains(argv[runIdx+1:imgIdx], "--cgroup-parent=agent-work.slice") {
			t.Fatalf("H2: --future-opt=/tmp omitted runtime --cgroup-parent: %v", argv)
		}
	})
}

func TestFix4_M5_RenderDockerDaemonConfigPreservesCompactMatchingJSON(t *testing.T) {
	t.Parallel()

	for _, existing := range []string{
		`{"cgroup-parent":"agent-work.slice"}`,
		`{"cgroup-parent":"agent-work.slice","log-driver":"json-file"}`,
	} {
		out, err := linux.RenderDockerDaemonConfig([]byte(existing), linux.AgentWorkSlice)
		if err != nil {
			t.Fatalf("RenderDockerDaemonConfig(%s): %v", existing, err)
		}
		if string(out) != existing {
			t.Fatalf("M5: compact daemon.json was reformatted:\n got: %q\nwant: %q", string(out), existing)
		}
	}
}
