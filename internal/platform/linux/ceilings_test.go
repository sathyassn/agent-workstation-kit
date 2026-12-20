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

func TestRenderServiceCeilingDropIn(t *testing.T) {
	t.Parallel()

	data, err := linux.RenderServiceCeilingDropIn(linux.ServiceCeiling{
		Unit:       "wireplumber.service",
		MemoryHigh: "256M",
		MemoryMax:  "512M",
		CPUQuota:   "50%",
		Restart:    linux.RestartOnFailure,
	})
	if err != nil {
		t.Fatalf("RenderServiceCeilingDropIn: %v", err)
	}
	got := string(data)
	for _, want := range []string{
		"[Service]",
		"MemoryHigh=256M",
		"MemoryMax=512M",
		"CPUQuota=50%",
		"Restart=on-failure",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("drop-in missing %q:\n%s", want, got)
		}
	}
}

func TestRenderServiceCeilingDropInRejectsInvalidInputs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		c    linux.ServiceCeiling
		err  error
	}{
		{
			name: "invalid unit name traversal",
			c:    linux.ServiceCeiling{Unit: "../sshd.service", MemoryHigh: "256M", MemoryMax: "512M", CPUQuota: "50%", Restart: linux.RestartOnFailure},
			err:  linux.ErrInvalidUnitName,
		},
		{
			name: "memory high exceeds memory max",
			c:    linux.ServiceCeiling{Unit: "wireplumber.service", MemoryHigh: "1G", MemoryMax: "512M", CPUQuota: "50%", Restart: linux.RestartOnFailure},
			err:  linux.ErrInvalidCeilingValue,
		},
		{
			name: "invalid cpu quota",
			c:    linux.ServiceCeiling{Unit: "wireplumber.service", MemoryHigh: "256M", MemoryMax: "512M", CPUQuota: "0%", Restart: linux.RestartOnFailure},
			err:  linux.ErrInvalidCeilingValue,
		},
		{
			name: "newline injection in restart",
			c:    linux.ServiceCeiling{Unit: "wireplumber.service", MemoryHigh: "256M", MemoryMax: "512M", CPUQuota: "50%", Restart: "on-failure\nExecStart=/bin/sh"},
			err:  linux.ErrInvalidCeilingValue,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := linux.RenderServiceCeilingDropIn(tc.c)
			if !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want %v", err, tc.err)
			}
		})
	}
}

func TestRenderContainerSliceDropIn(t *testing.T) {
	t.Parallel()

	for _, unit := range []string{"docker.service", "podman.service"} {
		data, err := linux.RenderContainerSliceDropIn(unit, linux.AgentWorkSlice)
		if err != nil {
			t.Fatalf("RenderContainerSliceDropIn(%s): %v", unit, err)
		}
		got := string(data)
		if !strings.Contains(got, "[Service]\nSlice=agent-work.slice\n") {
			t.Errorf("%s drop-in missing Slice=agent-work.slice:\n%s", unit, got)
		}
	}
}

func TestCappedJobRunnerAddsSliceWhenPresentAndOmitsWhenAbsent(t *testing.T) {
	t.Parallel()

	t.Run("slice exists and enabled", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
			if slices.Contains(argv, "show") && slices.Contains(argv, linux.AgentWorkSlice) {
				return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
			}
			return platform.ExecResult{}, nil
		})
		sysd := &linux.UserSystemd{Runner: runner, UID: 1001, RunUserRoot: "/run/user"}
		jr := &linux.CappedJobRunner{Systemd: sysd, SliceName: linux.AgentWorkSlice}

		argv, inSlice, err := jr.BuildArgv(context.Background(), "wskit-job-1.scope", []string{"/usr/bin/env", "true"})
		if err != nil {
			t.Fatalf("BuildArgv: %v", err)
		}
		if !inSlice {
			t.Fatal("expected inSlice=true when agent-work.slice is loaded")
		}
		if !slices.Contains(argv, "--slice=agent-work.slice") {
			t.Fatalf("argv = %v, want --slice=agent-work.slice", argv)
		}
		if !slices.Contains(argv, "--user") || !slices.Contains(argv, "--scope") {
			t.Fatalf("argv = %v, want --user and --scope", argv)
		}
	})

	t.Run("slice absent", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
			if slices.Contains(argv, "show") {
				return platform.ExecResult{Stdout: "LoadState=not-found\n"}, nil
			}
			return platform.ExecResult{}, nil
		})
		sysd := &linux.UserSystemd{Runner: runner, UID: 1001, RunUserRoot: "/run/user"}
		jr := &linux.CappedJobRunner{Systemd: sysd, SliceName: linux.AgentWorkSlice}

		argv, inSlice, err := jr.BuildArgv(context.Background(), "wskit-job-2.scope", []string{"/usr/bin/env", "true"})
		if err != nil {
			t.Fatalf("BuildArgv: %v", err)
		}
		if inSlice {
			t.Fatal("expected inSlice=false when agent-work.slice does not exist")
		}
		for _, arg := range argv {
			if strings.HasPrefix(arg, "--slice=") {
				t.Fatalf("argv = %v, must not pass --slice when slice is absent", argv)
			}
		}
	})

	t.Run("agent_jobs_in_ceiling opted out", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
		})
		sysd := &linux.UserSystemd{Runner: runner, UID: 1001, RunUserRoot: "/run/user"}
		jr := &linux.CappedJobRunner{Systemd: sysd, SliceName: linux.AgentWorkSlice, Disabled: true}

		argv, inSlice, err := jr.BuildArgv(context.Background(), "wskit-job-3.scope", []string{"/usr/bin/env", "true"})
		if err != nil {
			t.Fatalf("BuildArgv: %v", err)
		}
		if inSlice {
			t.Fatal("expected inSlice=false when opted out")
		}
		if !slices.Equal(argv, []string{"/usr/bin/env", "true"}) {
			t.Fatalf("argv = %v, want direct command when opted out", argv)
		}
	})
}

func TestUserSystemdRestartAllowlistedOnlyWhenTriggered(t *testing.T) {
	t.Parallel()

	allowlist := []string{"pipewire.service", "wireplumber.service", "ibus-daemon.service"}

	t.Run("triggered and allowlisted runs systemctl --user restart", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, nil
		})
		sysd := &linux.UserSystemd{Runner: runner, UID: 1001, RunUserRoot: "/run/user"}
		if err := sysd.RestartAllowlistedService(context.Background(), "wireplumber.service", allowlist, true); err != nil {
			t.Fatalf("RestartAllowlistedService: %v", err)
		}
		calls := runner.Calls()
		if len(calls) != 1 {
			t.Fatalf("calls = %v, want 1", calls)
		}
		want := []string{"/usr/bin/systemctl", "--user", "restart", "wireplumber.service"}
		if !slices.Equal(calls[0], want) {
			t.Fatalf("argv = %v, want %v", calls[0], want)
		}
	})

	t.Run("untriggered is refused without running systemctl", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, nil
		})
		sysd := &linux.UserSystemd{Runner: runner, UID: 1001, RunUserRoot: "/run/user"}
		err := sysd.RestartAllowlistedService(context.Background(), "wireplumber.service", allowlist, false)
		if !errors.Is(err, linux.ErrRestartNotTriggered) {
			t.Fatalf("error = %v, want ErrRestartNotTriggered", err)
		}
		if len(runner.Calls()) != 0 {
			t.Fatalf("expected 0 calls, got %v", runner.Calls())
		}
	})

	t.Run("unlisted service is refused", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, nil
		})
		sysd := &linux.UserSystemd{Runner: runner, UID: 1001, RunUserRoot: "/run/user"}
		err := sysd.RestartAllowlistedService(context.Background(), "gnome-shell.service", allowlist, true)
		if !errors.Is(err, linux.ErrServiceNotAllowlisted) {
			t.Fatalf("error = %v, want ErrServiceNotAllowlisted", err)
		}
		if len(runner.Calls()) != 0 {
			t.Fatalf("expected 0 calls, got %v", runner.Calls())
		}
	})

	t.Run("system daemon is refused even if caller passes it", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, nil
		})
		sysd := &linux.UserSystemd{Runner: runner, UID: 1001, RunUserRoot: "/run/user"}
		err := sysd.RestartAllowlistedService(context.Background(), "sshd.service", []string{"sshd.service"}, true)
		if !errors.Is(err, linux.ErrSystemDaemonRefused) {
			t.Fatalf("error = %v, want ErrSystemDaemonRefused", err)
		}
		if len(runner.Calls()) != 0 {
			t.Fatalf("expected 0 calls, got %v", runner.Calls())
		}
	})
}

func TestCgroupVerifierDockerAndPodmanInsideAndOutsideSlice(t *testing.T) {
	t.Parallel()

	writeFile := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	writeProc := func(t *testing.T, procRoot, pid, uid, comm, cmdline, cgPath string) {
		t.Helper()
		dir := filepath.Join(procRoot, pid)
		writeFile(t, filepath.Join(dir, "status"), "Name:\t"+comm+"\nUid:\t"+uid+"\t"+uid+"\t"+uid+"\t"+uid+"\n")
		writeFile(t, filepath.Join(dir, "comm"), comm+"\n")
		writeFile(t, filepath.Join(dir, "cmdline"), cmdline)
		writeFile(t, filepath.Join(dir, "cgroup"), "0::"+cgPath+"\n")
	}

	t.Run("docker and podman containers under agent-work.slice with aggregate memory limit pass", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		procRoot := filepath.Join(tmp, "proc")
		cgRoot := filepath.Join(tmp, "cgroup")

		sliceRel := "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"
		dockerCG := sliceRel + "/docker.service/docker-abc123.scope"
		podmanCG := sliceRel + "/libpod-def456.scope"

		writeFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpuset cpu io memory pids\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "cgroup.controllers"), "cpu memory pids\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "cgroup.subtree_control"), "cpu memory pids\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "memory.max"), "42949672960\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "memory.current"), "1073741824\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "docker.service", "cgroup.subtree_control"), "cpu memory pids\n")
		writeFile(t, filepath.Join(cgRoot, dockerCG, "cgroup.procs"), "2101\n")
		writeFile(t, filepath.Join(cgRoot, dockerCG, "memory.current"), "536870912\n")
		writeFile(t, filepath.Join(cgRoot, podmanCG, "cgroup.procs"), "2202\n")
		writeFile(t, filepath.Join(cgRoot, podmanCG, "memory.current"), "268435456\n")

		writeProc(t, procRoot, "2101", "1001", "containerd-shim", "containerd-shim-runc-v2\x00-namespace\x00moby\x00", dockerCG)
		writeProc(t, procRoot, "2202", "1001", "conmon", "conmon\x00--cid\x00def456\x00", podmanCG)
		// Transient CLI command outside the slice must NOT be misclassified as an escaped container.
		writeProc(t, procRoot, "2303", "1001", "podman", "podman\x00ps\x00", "/user.slice/user-1001.slice/session-2.scope")

		v := &linux.CgroupVerifier{
			ProcRoot:   procRoot,
			CgroupRoot: cgRoot,
			TargetUID:  1001,
			SliceName:  linux.AgentWorkSlice,
		}
		rep, err := v.VerifyContainerWorkloads(context.Background())
		if err != nil {
			t.Fatalf("VerifyContainerWorkloads: %v", err)
		}
		if !rep.OK {
			t.Fatalf("expected OK=true, got issues: %v", rep.Issues)
		}
		if len(rep.Processes) != 2 {
			t.Fatalf("len(Processes) = %d, want 2 (ignoring transient podman ps): %+v", len(rep.Processes), rep.Processes)
		}
		if !rep.SliceMemoryLimited || !rep.MemoryControllerEnabled {
			t.Fatalf("expected slice memory limited and memory controller enabled: %+v", rep)
		}
	})

	t.Run("runtime-created container scope outside agent-work.slice is reported", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		procRoot := filepath.Join(tmp, "proc")
		cgRoot := filepath.Join(tmp, "cgroup")

		sliceRel := "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"
		escapedPodman := "/user.slice/user-1001.slice/user@1001.service/app.slice/libpod-escaped99.scope"
		escapedDocker := "/user.slice/user-1001.slice/user@1001.service/docker-escaped88.scope"

		writeFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpuset cpu io memory pids\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "cgroup.controllers"), "cpu memory pids\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "memory.max"), "42949672960\n")
		writeFile(t, filepath.Join(cgRoot, escapedPodman, "cgroup.procs"), "3101\n")
		writeFile(t, filepath.Join(cgRoot, escapedDocker, "cgroup.procs"), "3102\n")

		writeProc(t, procRoot, "3101", "1001", "sleep", "sleep\x003600\x00", escapedPodman)
		writeProc(t, procRoot, "3102", "1001", "containerd-shim", "containerd-shim-runc-v2\x00", escapedDocker)

		v := &linux.CgroupVerifier{
			ProcRoot:   procRoot,
			CgroupRoot: cgRoot,
			TargetUID:  1001,
			SliceName:  linux.AgentWorkSlice,
		}
		rep, err := v.VerifyContainerWorkloads(context.Background())
		if err != nil {
			t.Fatalf("VerifyContainerWorkloads: %v", err)
		}
		if rep.OK {
			t.Fatalf("expected OK=false when container scopes run outside agent-work.slice")
		}
		if len(rep.OutsideSlice) != 2 {
			t.Fatalf("len(OutsideSlice) = %d, want 2: %+v", len(rep.OutsideSlice), rep.OutsideSlice)
		}
		joined := strings.Join(rep.Issues, "\n")
		if !strings.Contains(joined, "libpod-escaped99.scope") || !strings.Contains(joined, "docker-escaped88.scope") {
			t.Fatalf("issues should name both escaped scopes, got:\n%s", joined)
		}
	})

	t.Run("container inside slice fails verify when slice memory.max is unlimited or memory controller missing", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		procRoot := filepath.Join(tmp, "proc")
		cgRoot := filepath.Join(tmp, "cgroup")

		sliceRel := "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"
		dockerCG := sliceRel + "/docker.service/docker-uncharged.scope"

		writeFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpuset cpu io memory pids\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "cgroup.controllers"), "cpu pids\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "memory.max"), "max\n")
		writeFile(t, filepath.Join(cgRoot, dockerCG, "cgroup.procs"), "4101\n")
		writeProc(t, procRoot, "4101", "1001", "containerd-shim", "containerd-shim-runc-v2\x00", dockerCG)

		v := &linux.CgroupVerifier{
			ProcRoot:   procRoot,
			CgroupRoot: cgRoot,
			TargetUID:  1001,
			SliceName:  linux.AgentWorkSlice,
		}
		rep, err := v.VerifyContainerWorkloads(context.Background())
		if err != nil {
			t.Fatalf("VerifyContainerWorkloads: %v", err)
		}
		if rep.OK {
			t.Fatalf("expected OK=false when slice has no finite memory.max or lacks memory controller")
		}
		if len(rep.Uncharged) == 0 {
			t.Fatalf("expected uncharged container to be reported: %+v", rep)
		}
	})
}

func TestH3NestedSubordinateUIDPayloadsAndEvidenceErrors(t *testing.T) {
	t.Parallel()

	writeFile := func(t *testing.T, p, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	t.Run("nested subordinate-UID podman and docker payloads under empty parent scope are detected", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		procRoot := filepath.Join(tmp, "proc")
		cgRoot := filepath.Join(tmp, "cgroup")

		sliceRel := "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"
		writeFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpuset cpu io memory pids\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "cgroup.controllers"), "cpu memory pids\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "memory.max"), "42949672960\n")
		writeFile(t, filepath.Join(cgRoot, sliceRel, "memory.current"), "1048576\n")

		// Parent scopes have EMPTY cgroup.procs; actual payloads live in nested "container" child cgroup with subordinate UID 165536 and no supervisor.
		podmanScope := "/user.slice/user-1001.slice/user@1001.service/app.slice/libpod-subuid1.scope"
		dockerScope := "/user.slice/user-1001.slice/user@1001.service/app.slice/docker-subuid2.scope"
		writeFile(t, filepath.Join(cgRoot, podmanScope, "cgroup.procs"), "")
		writeFile(t, filepath.Join(cgRoot, podmanScope, "container", "cgroup.procs"), "9101\n")
		writeFile(t, filepath.Join(cgRoot, dockerScope, "cgroup.procs"), "")
		writeFile(t, filepath.Join(cgRoot, dockerScope, "container", "cgroup.procs"), "9102\n")

		// Subordinate UID 165536 processes in /proc.
		writeFile(t, filepath.Join(procRoot, "9101", "status"), "Name:\tnginx\nUid:\t165536\t165536\t165536\t165536\n")
		writeFile(t, filepath.Join(procRoot, "9101", "comm"), "nginx\n")
		writeFile(t, filepath.Join(procRoot, "9101", "cmdline"), "nginx\x00")
		writeFile(t, filepath.Join(procRoot, "9101", "cgroup"), "0::"+podmanScope+"/container\n")

		writeFile(t, filepath.Join(procRoot, "9102", "status"), "Name:\tredis\nUid:\t165536\t165536\t165536\t165536\n")
		writeFile(t, filepath.Join(procRoot, "9102", "comm"), "redis\n")
		writeFile(t, filepath.Join(procRoot, "9102", "cmdline"), "redis-server\x00")
		writeFile(t, filepath.Join(procRoot, "9102", "cgroup"), "0::"+dockerScope+"/container\n")

		// Also include a disappearing PID directory (status/cgroup vanished).
		if err := os.MkdirAll(filepath.Join(procRoot, "9999"), 0o750); err != nil {
			t.Fatal(err)
		}

		v := &linux.CgroupVerifier{ProcRoot: procRoot, CgroupRoot: cgRoot, TargetUID: 1001, SliceName: linux.AgentWorkSlice}
		rep, err := v.VerifyContainerWorkloads(context.Background())
		if err != nil {
			t.Fatalf("VerifyContainerWorkloads: %v", err)
		}
		if rep.OK {
			t.Fatalf("expected OK=false for nested subordinate-UID payloads outside slice, got %+v", rep)
		}
		if len(rep.OutsideSlice) != 2 {
			t.Fatalf("OutsideSlice = %+v, want 2 nested payloads", rep.OutsideSlice)
		}
	})

	t.Run("missing proc or cgroup root fails instead of returning OK", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		existing := filepath.Join(tmp, "exists")
		if err := os.MkdirAll(existing, 0o750); err != nil {
			t.Fatal(err)
		}
		v1 := &linux.CgroupVerifier{ProcRoot: filepath.Join(tmp, "missing-proc"), CgroupRoot: existing, TargetUID: 1001}
		if rep, err := v1.VerifyContainerWorkloads(context.Background()); err == nil && rep.OK {
			t.Fatalf("expected error for missing proc root, got rep=%+v err=nil", rep)
		}
		v2 := &linux.CgroupVerifier{ProcRoot: existing, CgroupRoot: filepath.Join(tmp, "missing-cgroup"), TargetUID: 1001}
		if rep, err := v2.VerifyContainerWorkloads(context.Background()); err == nil && rep.OK {
			t.Fatalf("expected error for missing cgroup root, got rep=%+v err=nil", rep)
		}
	})

	t.Run("unreadable cgroup.procs fails instead of returning OK", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 0000 read checks")
		}
		tmp := t.TempDir()
		procRoot := filepath.Join(tmp, "proc")
		cgRoot := filepath.Join(tmp, "cgroup")
		if err := os.MkdirAll(procRoot, 0o750); err != nil {
			t.Fatal(err)
		}
		scopeProcs := filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service", "app.slice", "libpod-locked.scope", "cgroup.procs")
		writeFile(t, scopeProcs, "5555\n")
		if err := os.Chmod(scopeProcs, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(scopeProcs, 0o600) })

		v := &linux.CgroupVerifier{ProcRoot: procRoot, CgroupRoot: cgRoot, TargetUID: 1001}
		if rep, err := v.VerifyContainerWorkloads(context.Background()); err == nil && rep.OK {
			t.Fatalf("expected error on unreadable cgroup.procs, got rep=%+v err=nil", rep)
		}
	})
}

func TestH6AggregateSharedCeilingEnforcement(t *testing.T) {
	t.Parallel()

	writeFile := func(t *testing.T, p, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	writeProc := func(t *testing.T, procRoot, pid, uid, comm, cgPath string) {
		t.Helper()
		dir := filepath.Join(procRoot, pid)
		writeFile(t, filepath.Join(dir, "status"), "Name:\t"+comm+"\nUid:\t"+uid+"\t"+uid+"\t"+uid+"\t"+uid+"\n")
		writeFile(t, filepath.Join(dir, "comm"), comm+"\n")
		writeFile(t, filepath.Join(dir, "cmdline"), comm+"\x00")
		writeFile(t, filepath.Join(dir, "cgroup"), "0::"+cgPath+"\n")
	}

	t.Run("two same-named agent-work.slice trees cannot both pass", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		procRoot, cgRoot := filepath.Join(tmp, "proc"), filepath.Join(tmp, "cgroup")

		authSlice := "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"
		fakeSlice := "/user.slice/user-1001.slice/user@1001.service/other.slice/agent-work.slice"
		writeFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpuset cpu io memory pids\n")
		for _, s := range []string{authSlice, fakeSlice} {
			writeFile(t, filepath.Join(cgRoot, s, "cgroup.controllers"), "cpu memory pids\n")
			writeFile(t, filepath.Join(cgRoot, s, "memory.max"), "42949672960\n")
			writeFile(t, filepath.Join(cgRoot, s, "memory.current"), "1073741824\n")
		}
		cg1 := authSlice + "/docker-one.scope"
		cg2 := fakeSlice + "/docker-two.scope"
		writeFile(t, filepath.Join(cgRoot, cg1, "cgroup.procs"), "7001\n")
		writeFile(t, filepath.Join(cgRoot, cg2, "cgroup.procs"), "7002\n")
		writeProc(t, procRoot, "7001", "1001", "containerd-shim", cg1)
		writeProc(t, procRoot, "7002", "1001", "containerd-shim", cg2)

		v := &linux.CgroupVerifier{ProcRoot: procRoot, CgroupRoot: cgRoot, TargetUID: 1001, SliceName: linux.AgentWorkSlice}
		rep, err := v.VerifyContainerWorkloads(context.Background())
		if err != nil {
			t.Fatalf("VerifyContainerWorkloads: %v", err)
		}
		if rep.OK {
			t.Fatalf("expected OK=false when a workload sits in a second same-named slice tree: %+v", rep)
		}
		if rep.SlicePath != authSlice {
			t.Fatalf("SlicePath = %q, want authoritative %q", rep.SlicePath, authSlice)
		}
		if len(rep.OutsideSlice) != 1 || rep.OutsideSlice[0].PID != 7002 {
			t.Fatalf("OutsideSlice = %+v, want pid 7002 in fake tree", rep.OutsideSlice)
		}
	})

	t.Run("malformed or missing memory.current fails aggregate accounting", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		procRoot, cgRoot := filepath.Join(tmp, "proc"), filepath.Join(tmp, "cgroup")

		authSlice := "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"
		writeFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpuset cpu io memory pids\n")
		writeFile(t, filepath.Join(cgRoot, authSlice, "cgroup.controllers"), "cpu memory pids\n")
		writeFile(t, filepath.Join(cgRoot, authSlice, "memory.max"), "42949672960\n")
		writeFile(t, filepath.Join(cgRoot, authSlice, "memory.current"), "not-a-number\n")
		cg1 := authSlice + "/docker-badcur.scope"
		writeFile(t, filepath.Join(cgRoot, cg1, "cgroup.procs"), "7101\n")
		writeProc(t, procRoot, "7101", "1001", "containerd-shim", cg1)

		v := &linux.CgroupVerifier{ProcRoot: procRoot, CgroupRoot: cgRoot, TargetUID: 1001, SliceName: linux.AgentWorkSlice}
		rep, err := v.VerifyContainerWorkloads(context.Background())
		if err == nil && rep.OK {
			t.Fatalf("expected failure for malformed memory.current, got rep=%+v", rep)
		}
	})

	t.Run("valid unsplit subtree with empty child subtree_control passes", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		procRoot, cgRoot := filepath.Join(tmp, "proc"), filepath.Join(tmp, "cgroup")

		authSlice := "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"
		writeFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpuset cpu io memory pids\n")
		writeFile(t, filepath.Join(cgRoot, authSlice, "cgroup.controllers"), "cpu memory pids\n")
		writeFile(t, filepath.Join(cgRoot, authSlice, "cgroup.subtree_control"), "\n")
		writeFile(t, filepath.Join(cgRoot, authSlice, "memory.max"), "42949672960\n")
		writeFile(t, filepath.Join(cgRoot, authSlice, "memory.current"), "536870912\n")
		cg1 := authSlice + "/docker.service/docker-unsplit.scope"
		writeFile(t, filepath.Join(cgRoot, authSlice, "docker.service", "cgroup.subtree_control"), "\n")
		writeFile(t, filepath.Join(cgRoot, cg1, "cgroup.procs"), "7201\n")
		writeProc(t, procRoot, "7201", "1001", "containerd-shim", cg1)

		v := &linux.CgroupVerifier{ProcRoot: procRoot, CgroupRoot: cgRoot, TargetUID: 1001, SliceName: linux.AgentWorkSlice}
		rep, err := v.VerifyContainerWorkloads(context.Background())
		if err != nil {
			t.Fatalf("VerifyContainerWorkloads: %v", err)
		}
		if !rep.OK {
			t.Fatalf("expected valid unsplit subtree below capped ancestor to pass, got issues: %v", rep.Issues)
		}
	})

	t.Run("unlimited parent slice fails even when child scope has finite limit", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		procRoot, cgRoot := filepath.Join(tmp, "proc"), filepath.Join(tmp, "cgroup")

		authSlice := "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"
		writeFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpuset cpu io memory pids\n")
		writeFile(t, filepath.Join(cgRoot, authSlice, "cgroup.controllers"), "cpu memory pids\n")
		writeFile(t, filepath.Join(cgRoot, authSlice, "memory.max"), "max\n")
		writeFile(t, filepath.Join(cgRoot, authSlice, "memory.current"), "536870912\n")
		cg1 := authSlice + "/docker-childcap.scope"
		writeFile(t, filepath.Join(cgRoot, cg1, "memory.max"), "1073741824\n")
		writeFile(t, filepath.Join(cgRoot, cg1, "cgroup.procs"), "7301\n")
		writeProc(t, procRoot, "7301", "1001", "containerd-shim", cg1)

		v := &linux.CgroupVerifier{ProcRoot: procRoot, CgroupRoot: cgRoot, TargetUID: 1001, SliceName: linux.AgentWorkSlice}
		rep, err := v.VerifyContainerWorkloads(context.Background())
		if err != nil {
			t.Fatalf("VerifyContainerWorkloads: %v", err)
		}
		if rep.OK {
			t.Fatalf("expected OK=false when parent agent-work.slice memory.max is unlimited")
		}
	})
}

func TestH2DockerDaemonConfigAndPodmanContainersConfAndRunnerParent(t *testing.T) {
	t.Parallel()

	t.Run("docker daemon.json merges cgroup-parent while preserving existing keys", func(t *testing.T) {
		t.Parallel()
		existing := []byte("{\n  \"log-driver\": \"json-file\",\n  \"storage-driver\": \"overlay2\"\n}\n")
		out, err := linux.RenderDockerDaemonConfig(existing, linux.AgentWorkSlice)
		if err != nil {
			t.Fatalf("RenderDockerDaemonConfig: %v", err)
		}
		got := string(out)
		for _, want := range []string{`"cgroup-parent": "agent-work.slice"`, `"log-driver": "json-file"`, `"storage-driver": "overlay2"`} {
			if !strings.Contains(got, want) {
				t.Errorf("daemon.json missing %s:\n%s", want, got)
			}
		}
	})

	t.Run("podman containers.conf drop-in configures systemd cgroup manager", func(t *testing.T) {
		t.Parallel()
		out, err := linux.RenderPodmanContainersConfDropIn(linux.AgentWorkSlice)
		if err != nil {
			t.Fatalf("RenderPodmanContainersConfDropIn: %v", err)
		}
		got := string(out)
		for _, want := range []string{`cgroup_manager = "systemd"`, `cgroups = "enabled"`} {
			if !strings.Contains(got, want) {
				t.Errorf("containers.conf drop-in missing %s:\n%s", want, got)
			}
		}
		if strings.Contains(got, "cgroup_parent") {
			t.Errorf("containers.conf drop-in must not emit unsupported cgroup_parent:\n%s", got)
		}
	})

	t.Run("capped runner injects --cgroup-parent for podman run and docker run when slice exists", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
			if slices.Contains(argv, "show") && slices.Contains(argv, linux.AgentWorkSlice) {
				return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
			}
			return platform.ExecResult{}, nil
		})
		sysd := &linux.UserSystemd{Runner: runner, UID: 1001, RunUserRoot: "/run/user"}
		jr := &linux.CappedJobRunner{Systemd: sysd, SliceName: linux.AgentWorkSlice}

		for _, cmd := range [][]string{
			{"/usr/bin/podman", "run", "--rm", "alpine", "true"},
			{"/usr/bin/docker", "run", "--rm", "alpine", "true"},
		} {
			argv, inSlice, err := jr.BuildArgv(context.Background(), "", cmd)
			if err != nil || !inSlice {
				t.Fatalf("BuildArgv(%v) = (%v, %v, %v)", cmd, argv, inSlice, err)
			}
			if !slices.Contains(argv, "--cgroup-parent=agent-work.slice") {
				t.Fatalf("BuildArgv(%v) = %v, want --cgroup-parent=agent-work.slice", cmd, argv)
			}
		}
	})
}
