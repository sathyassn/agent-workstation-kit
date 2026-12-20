package linux_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestFix3_H2_PodmanContainersConfOmitsUnsupportedCgroupParent(t *testing.T) {
	t.Parallel()

	raw, err := linux.RenderPodmanContainersConfDropIn(linux.AgentWorkSlice)
	if err != nil {
		t.Fatalf("RenderPodmanContainersConfDropIn: %v", err)
	}
	text := string(raw)
	if strings.Contains(text, "cgroup_parent") {
		t.Fatalf("H2: containers.conf drop-in must not emit unsupported cgroup_parent key:\n%s", text)
	}
	if !strings.Contains(text, `cgroup_manager = "systemd"`) || !strings.Contains(text, `cgroups = "enabled"`) {
		t.Fatalf("H2: containers.conf drop-in missing supported systemd cgroup keys:\n%s", text)
	}
}

func TestFix3_H2_InjectContainerCgroupParentParsesOnlyRuntimeFlags(t *testing.T) {
	t.Parallel()

	runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
		return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
	})
	jr := &linux.CappedJobRunner{
		Systemd: &linux.UserSystemd{Runner: runner, UID: 1001},
	}

	t.Run("payload arg matching cgroup-parent after image still injects runtime flag", func(t *testing.T) {
		t.Parallel()
		argv, inSlice, err := jr.BuildArgv(context.Background(), "", []string{
			"podman", "run", "example", "echo", "--cgroup-parent=agent-work.slice",
		})
		if err != nil || !inSlice {
			t.Fatalf("BuildArgv: argv=%v inSlice=%t err=%v", argv, inSlice, err)
		}
		runIdx := slices.Index(argv, "run")
		imgIdx := slices.Index(argv, "example")
		if runIdx < 0 || imgIdx < 0 || imgIdx <= runIdx {
			t.Fatalf("unexpected argv layout: %v", argv)
		}
		runtimeFlags := argv[runIdx+1 : imgIdx]
		if !slices.Contains(runtimeFlags, "--cgroup-parent=agent-work.slice") {
			t.Fatalf("H2: runtime flags before image missing --cgroup-parent=agent-work.slice; argv=%v", argv)
		}
	})

	t.Run("payload arg with conflicting cgroup-parent after image is not mistaken for runtime flag", func(t *testing.T) {
		t.Parallel()
		argv, inSlice, err := jr.BuildArgv(context.Background(), "", []string{
			"podman", "run", "--rm", "-it", "-e", "FOO=bar", "example", "echo", "--cgroup-parent=other.slice",
		})
		if err != nil || !inSlice {
			t.Fatalf("BuildArgv: argv=%v inSlice=%t err=%v", argv, inSlice, err)
		}
		runIdx := slices.Index(argv, "run")
		imgIdx := slices.Index(argv, "example")
		runtimeFlags := argv[runIdx+1 : imgIdx]
		if !slices.Contains(runtimeFlags, "--cgroup-parent=agent-work.slice") {
			t.Fatalf("H2: runtime flags before image missing --cgroup-parent=agent-work.slice; argv=%v", argv)
		}
	})

	t.Run("conflicting runtime flag before image is still refused", func(t *testing.T) {
		t.Parallel()
		_, _, err := jr.BuildArgv(context.Background(), "", []string{
			"podman", "run", "--rm", "-it", "--cgroup-parent=other.slice", "example", "echo", "hi",
		})
		if !errors.Is(err, linux.ErrConflictingCgroupParent) {
			t.Fatalf("BuildArgv err = %v, want ErrConflictingCgroupParent", err)
		}
	})
}
