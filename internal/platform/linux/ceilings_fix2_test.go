package linux_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestFix2_H2_DockerGlobalOptionsConflictingParentsAndPodmanParent(t *testing.T) {
	t.Parallel()

	t.Run("podman containers.conf drop-in enforces supported systemd cgroup keys only", func(t *testing.T) {
		t.Parallel()
		out, err := linux.RenderPodmanContainersConfDropIn(linux.AgentWorkSlice)
		if err != nil {
			t.Fatalf("RenderPodmanContainersConfDropIn: %v", err)
		}
		text := string(out)
		if !strings.Contains(text, `cgroup_manager = "systemd"`) || !strings.Contains(text, `cgroups = "enabled"`) {
			t.Fatalf("H2: podman drop-in missing supported systemd cgroup keys:\n%s", text)
		}
		if strings.Contains(text, "cgroup_parent") {
			t.Fatalf("H2: podman drop-in must not emit unsupported cgroup_parent key:\n%s", text)
		}
	})

	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if slices.Contains(argv, "show") && slices.Contains(argv, linux.AgentWorkSlice) {
			return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
		}
		return platform.ExecResult{}, nil
	})
	sysd := &linux.UserSystemd{Runner: runner, UID: 1001, RunUserRoot: "/run/user"}
	jr := &linux.CappedJobRunner{Systemd: sysd, SliceName: linux.AgentWorkSlice}

	t.Run("docker global option with value before run still gets --cgroup-parent", func(t *testing.T) {
		t.Parallel()
		for _, cmd := range [][]string{
			{"/usr/bin/docker", "--context", "rootless", "run", "--rm", "alpine", "true"},
			{"/usr/bin/docker", "-H", "unix:///run/user/1001/docker.sock", "create", "alpine"},
			{"/usr/bin/docker", "--context", "rootless", "container", "run", "alpine", "true"},
			{"/usr/bin/podman", "--root", "/tmp/podman", "run", "--rm", "alpine", "true"},
		} {
			argv, inSlice, err := jr.BuildArgv(context.Background(), "", cmd)
			if err != nil || !inSlice {
				t.Fatalf("BuildArgv(%v) = (%v, %v, %v)", cmd, argv, inSlice, err)
			}
			if !slices.Contains(argv, "--cgroup-parent=agent-work.slice") {
				t.Fatalf("H2: BuildArgv(%v) = %v, missing --cgroup-parent=agent-work.slice", cmd, argv)
			}
		}
	})

	t.Run("conflicting --cgroup-parent or --cgroups is refused", func(t *testing.T) {
		t.Parallel()
		for _, cmd := range [][]string{
			{"/usr/bin/docker", "run", "--cgroup-parent=app.slice", "alpine", "true"},
			{"/usr/bin/docker", "run", "--cgroup-parent", "app.slice", "alpine", "true"},
			{"/usr/bin/podman", "run", "--cgroup-parent=user.slice", "alpine", "true"},
			{"/usr/bin/podman", "run", "--cgroups=disabled", "alpine", "true"},
			{"/usr/bin/podman", "run", "--cgroups=split", "alpine", "true"},
		} {
			if argv, _, err := jr.BuildArgv(context.Background(), "", cmd); err == nil {
				t.Fatalf("H2: BuildArgv(%v) succeeded with %v, want refusal for conflicting cgroup parent/mode", cmd, argv)
			}
		}
	})
}

func TestFix2_M6_LegacyOnlyCgroupsFailsSeparatelyFromHealthyIdleV2(t *testing.T) {
	t.Parallel()

	writeFile := func(t *testing.T, p, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("legacy cgroup v1 only fails with ErrCgroupEvidenceUnavailable", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		procRoot := filepath.Join(tmp, "proc")
		cgRoot := filepath.Join(tmp, "cgroup")
		// Legacy v1 hierarchy: memory/ and cpu/ dirs, NO root cgroup.controllers, legacy /proc/<pid>/cgroup lines.
		if err := os.MkdirAll(filepath.Join(cgRoot, "memory"), 0o750); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(procRoot, "1234", "status"), "Name:\tbash\nUid:\t1001\t1001\t1001\t1001\n")
		writeFile(t, filepath.Join(procRoot, "1234", "comm"), "bash\n")
		writeFile(t, filepath.Join(procRoot, "1234", "cmdline"), "bash\x00")
		writeFile(t, filepath.Join(procRoot, "1234", "cgroup"), "2:memory:/user.slice\n1:name=systemd:/user.slice\n")

		v := &linux.CgroupVerifier{ProcRoot: procRoot, CgroupRoot: cgRoot, TargetUID: 1001}
		rep, err := v.VerifyContainerWorkloads(context.Background())
		if !errors.Is(err, linux.ErrCgroupEvidenceUnavailable) {
			t.Fatalf("M6: legacy-only cgroups returned (rep=%+v, err=%v), want ErrCgroupEvidenceUnavailable", rep, err)
		}
	})

	t.Run("healthy idle v2 host returns OK", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		procRoot := filepath.Join(tmp, "proc")
		cgRoot := filepath.Join(tmp, "cgroup")
		writeFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpuset cpu io memory pids\n")
		if err := os.MkdirAll(filepath.Join(cgRoot, "user.slice", "user-1001.slice"), 0o750); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(procRoot, "2001", "status"), "Name:\tbash\nUid:\t1001\t1001\t1001\t1001\n")
		writeFile(t, filepath.Join(procRoot, "2001", "comm"), "bash\n")
		writeFile(t, filepath.Join(procRoot, "2001", "cmdline"), "bash\x00")
		writeFile(t, filepath.Join(procRoot, "2001", "cgroup"), "0::/user.slice/user-1001.slice/session-1.scope\n")

		v := &linux.CgroupVerifier{ProcRoot: procRoot, CgroupRoot: cgRoot, TargetUID: 1001}
		rep, err := v.VerifyContainerWorkloads(context.Background())
		if err != nil || !rep.OK {
			t.Fatalf("M6: healthy idle v2 host returned (rep=%+v, err=%v), want OK", rep, err)
		}
	})
}
