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

func TestFix5_H2_DockerAndPodmanGlobalSeparatorSubcommands(t *testing.T) {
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
		{name: "docker -- run example", cmd: []string{"docker", "--", "run", "example"}, sub: "run"},
		{name: "docker -- create example", cmd: []string{"docker", "--", "create", "example"}, sub: "create"},
		{name: "docker -- container run example", cmd: []string{"docker", "--", "container", "run", "example"}, sub: "run"},
		{name: "docker -- container create example", cmd: []string{"docker", "--", "container", "create", "example"}, sub: "create"},
		{name: "docker --context default -- run --rm example", cmd: []string{"docker", "--context", "default", "--", "run", "--rm", "example"}, sub: "run"},
		{name: "docker -- run -- example", cmd: []string{"docker", "--", "run", "--", "example"}, sub: "run"},
		{name: "podman -- run example", cmd: []string{"podman", "--", "run", "example"}, sub: "run"},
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

	t.Run("docker -- run with conflicting cgroup-parent is refused", func(t *testing.T) {
		t.Parallel()
		for _, cmd := range [][]string{
			{"docker", "--", "run", "--cgroup-parent=other.slice", "example"},
			{"docker", "--", "create", "--cgroup-parent", "other.slice", "example"},
		} {
			argv, _, err := jr.BuildArgv(context.Background(), "", cmd)
			if !errors.Is(err, linux.ErrConflictingCgroupParent) {
				t.Fatalf("H2: %v -> argv=%v err=%v, want ErrConflictingCgroupParent", cmd, argv, err)
			}
		}
	})

	t.Run("docker -- run payload containing --cgroup-parent is not misread", func(t *testing.T) {
		t.Parallel()
		cmd := []string{"docker", "--", "run", "example", "echo", "--cgroup-parent=other.slice"}
		argv, _, err := jr.BuildArgv(context.Background(), "", cmd)
		if err != nil {
			t.Fatalf("BuildArgv(%v): %v", cmd, err)
		}
		runIdx := slices.Index(argv, "run")
		imgIdx := slices.Index(argv, "example")
		if runIdx < 0 || imgIdx <= runIdx || !slices.Contains(argv[runIdx+1:imgIdx], "--cgroup-parent=agent-work.slice") {
			t.Fatalf("H2: expected --cgroup-parent before image, got %v", argv)
		}
	})
}

func TestFix5_M5_RestoreDockerCgroupParentPreservesUnrelatedEdits(t *testing.T) {
	t.Parallel()

	priorRaw, ok := linux.DockerDaemonCgroupParentRaw([]byte(`{"cgroup-parent":"other.slice","log-driver":"json-file"}`))
	if !ok || string(priorRaw) != `"other.slice"` {
		t.Fatalf("DockerDaemonCgroupParentRaw = (%q, %v), want (\"other.slice\", true)", string(priorRaw), ok)
	}

	live := []byte("{\n  \"cgroup-parent\": \"agent-work.slice\",\n  \"log-driver\": \"json-file\",\n  \"storage-driver\": \"overlay2\"\n}\n")
	out, changed, err := linux.RestoreDockerCgroupParent(live, linux.AgentWorkSlice, priorRaw)
	if err != nil || !changed {
		t.Fatalf("RestoreDockerCgroupParent(managed): changed=%v err=%v", changed, err)
	}
	want := "{\n  \"cgroup-parent\": \"other.slice\",\n  \"log-driver\": \"json-file\",\n  \"storage-driver\": \"overlay2\"\n}\n"
	if string(out) != want {
		t.Fatalf("RestoreDockerCgroupParent output:\n got:\n%s\nwant:\n%s", out, want)
	}

	// Idempotent when already restored or manually edited to another slice.
	out2, changed2, err2 := linux.RestoreDockerCgroupParent(out, linux.AgentWorkSlice, priorRaw)
	if err2 != nil || changed2 || string(out2) != string(out) {
		t.Fatalf("RestoreDockerCgroupParent(already restored): changed=%v err=%v out=%q", changed2, err2, string(out2))
	}
}
