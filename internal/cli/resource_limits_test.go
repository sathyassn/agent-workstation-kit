package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func TestB2ConfigExplainNewResourceSettings(t *testing.T) {
	t.Parallel()

	for _, key := range []string{
		"resources.desktop_service_ceilings",
		"resources.agent_jobs_in_ceiling",
		"resources.macos_agent_qos",
		"resources.macos_container_vm_memory_gib",
		"resources.desktop_service_overrides",
	} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			r := execute(t, "config", "explain", key)
			if r.err != nil {
				t.Fatalf("wskit config explain %s failed: err=%v stderr=%q", key, r.err, r.stderr)
			}
			if !strings.Contains(r.stdout, "key:          "+key) {
				t.Fatalf("stdout missing key %s:\n%s", key, r.stdout)
			}
		})
	}
}

func TestB2CLIResourceLimitsPreviewDefaultAndOverriddenBothPlatforms(t *testing.T) {
	t.Parallel()

	t.Run("wskit resource-limits plan linux default and overridden", func(t *testing.T) {
		t.Parallel()
		r := execute(t, "resource-limits", "plan", "--platform", "ubuntu-24.04")
		if r.err != nil {
			t.Fatalf("wskit resource-limits plan ubuntu-24.04 failed: %v stderr=%q", r.err, r.stderr)
		}
		for _, want := range []string{
			"wireplumber.service",
			"MemoryHigh=256M",
			"MemoryMax=512M",
			"docker.service",
			"podman.service",
			"agent-work.slice",
			"TSK-030",
		} {
			if !strings.Contains(r.stdout, want) {
				t.Errorf("linux default preview missing %q:\n%s", want, r.stdout)
			}
		}

		cfgPath := filepath.Join(t.TempDir(), "override.toml")
		cfgContent := "[resources]\ndesktop_service_ceilings = true\nagent_jobs_in_ceiling = false\n[resources.desktop_service_overrides]\n\"wireplumber.memory_max\" = \"768M\"\n"
		if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
			t.Fatal(err)
		}
		r2 := execute(t, "resource-limits", "plan", "--platform", "ubuntu-24.04", "--config", cfgPath)
		if r2.err != nil {
			t.Fatalf("wskit resource-limits plan overridden failed: %v stderr=%q", r2.err, r2.stderr)
		}
		if !strings.Contains(r2.stdout, "MemoryMax=768M") {
			t.Errorf("overridden preview missing wireplumber MemoryMax=768M:\n%s", r2.stdout)
		}
		if strings.Contains(r2.stdout, "docker.service -> Slice=agent-work.slice") {
			t.Errorf("opted-out agent_jobs_in_ceiling should omit container placement:\n%s", r2.stdout)
		}
	})

	t.Run("wskit resource-limits plan macos default and overridden", func(t *testing.T) {
		t.Parallel()
		r := execute(t, "resource-limits", "plan", "--platform", "macos-26")
		if r.err != nil {
			t.Fatalf("wskit resource-limits plan macos-26 failed: %v stderr=%q", r.err, r.stderr)
		}
		for _, want := range []string{
			"launchd agents cannot be memory-capped",
			"do not form one shared agent-work ceiling",
			"8 GiB (8192 MiB)",
			"Docker Desktop VM memory cap (macOS)",
			"OrbStack VM memory cap (macOS)",
		} {
			if !strings.Contains(r.stdout, want) {
				t.Errorf("macOS default preview missing %q:\n%s", want, r.stdout)
			}
		}

		cfgPath := filepath.Join(t.TempDir(), "macos-override.toml")
		cfgContent := "[resources]\nmacos_agent_qos = \"background\"\nmacos_container_vm_memory_gib = 16\n"
		if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
			t.Fatal(err)
		}
		r2 := execute(t, "resource-limits", "plan", "--platform", "macos-26", "--config", cfgPath)
		if r2.err != nil {
			t.Fatalf("wskit resource-limits plan macos overridden failed: %v stderr=%q", r2.err, r2.stderr)
		}
		for _, want := range []string{"background", "16 GiB (16384 MiB)"} {
			if !strings.Contains(r2.stdout, want) {
				t.Errorf("macOS overridden preview missing %q:\n%s", want, r2.stdout)
			}
		}
	})

	t.Run("wskit plan --unit resource-limits surfaces helper values and platform gaps", func(t *testing.T) {
		t.Parallel()
		rLin := execute(t, "plan", "--platform", "ubuntu-24.04", "--unit", "resource-limits")
		if rLin.err != nil {
			t.Fatalf("plan ubuntu-24.04 --unit resource-limits: %v stderr=%q", rLin.err, rLin.stderr)
		}
		for _, want := range []string{"wireplumber.service", "MemoryHigh=256M", "MemoryMax=512M", "docker.service"} {
			if !strings.Contains(rLin.stdout, want) {
				t.Errorf("wskit plan linux missing %q:\n%s", want, rLin.stdout)
			}
		}

		rMac := execute(t, "plan", "--platform", "macos-26", "--unit", "resource-limits")
		if rMac.err != nil {
			t.Fatalf("plan macos-26 --unit resource-limits: %v stderr=%q", rMac.err, rMac.stderr)
		}
		for _, want := range []string{
			"launchd agents cannot be memory-capped",
			"do not form one shared agent-work ceiling",
			"8 GiB (8192 MiB)",
		} {
			if !strings.Contains(rMac.stdout, want) {
				t.Errorf("wskit plan macOS missing %q:\n%s", want, rMac.stdout)
			}
		}
	})
}

func TestB2CLIRestartActionRequiresExplicitApplyAndRefusesUnlisted(t *testing.T) {
	t.Parallel()

	runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
		return platform.ExecResult{}, nil
	})
	runWithRunner := func(args ...string) result {
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), args, Options{
			Stdin:                strings.NewReader(""),
			Stdout:               &out,
			Stderr:               &errOut,
			Getenv:               func(string) string { return "" },
			Version:              testVersion,
			ResourceLimitsRunner: runner,
		})
		return result{err: err, stdout: out.String(), stderr: errOut.String()}
	}

	allowlisted := "wireplumber.service"
	forbidden := "sshd.service"
	if runtime.GOOS == platform.Darwin {
		allowlisted = "com.apple.Dock.agent"
		forbidden = "com.apple.WindowServer"
	}

	// Without --apply: preview only, runner must NOT be called.
	prev := runWithRunner("resource-limits", "restart", allowlisted)
	if prev.err != nil {
		t.Fatalf("restart preview failed: %v stderr=%q", prev.err, prev.stderr)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("preview unexpectedly ran command: %v", runner.Calls())
	}

	// System daemon must be refused even with --apply.
	refused := runWithRunner("resource-limits", "restart", forbidden, "--apply")
	if ExitCodeFor(refused.err) != contract.ExitRefused {
		t.Fatalf("%s restart exit = %d (%v), want exit 2", forbidden, ExitCodeFor(refused.err), refused.err)
	}
	if len(runner.Calls()) != 0 {
		t.Fatalf("refused system daemon unexpectedly ran command: %v", runner.Calls())
	}

	// Explicit --apply on allowlisted service reaches the platform restart command.
	applied := runWithRunner("resource-limits", "restart", allowlisted, "--apply")
	if applied.err != nil {
		t.Fatalf("explicit restart --apply failed: %v stderr=%q", applied.err, applied.stderr)
	}
	calls := runner.Calls()
	if len(calls) != 1 || (!slices.Contains(calls[0], allowlisted) && !strings.Contains(strings.Join(calls[0], " "), allowlisted)) {
		t.Fatalf("calls = %v, want restart targeting %s", calls, allowlisted)
	}
}

func TestB2AndH1CLIRunJobExplainAndInvalidConfigRefusal(t *testing.T) {
	t.Parallel()

	t.Run("explain lists defaults and prerequisite", func(t *testing.T) {
		t.Parallel()
		r := execute(t, "resource-limits", "explain")
		if r.err != nil {
			t.Fatalf("explain failed: %v stderr=%q", r.err, r.stderr)
		}
		for _, want := range []string{
			"desktop_service_ceilings = true",
			"agent_jobs_in_ceiling = true",
			"macos_agent_qos = utility",
			"macos_container_vm_memory_gib = 8",
			"wireplumber.service",
			"TSK-030",
		} {
			if !strings.Contains(r.stdout, want) {
				t.Errorf("explain missing %q:\n%s", want, r.stdout)
			}
		}
	})

	t.Run("run-job routes through runner with agent-work.slice", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
			if len(argv) > 0 && filepath.Base(argv[0]) == "systemctl" {
				return platform.ExecResult{Stdout: "LoadState=loaded\n"}, nil
			}
			return platform.ExecResult{Stdout: "job-ok\n"}, nil
		})
		var out, errOut bytes.Buffer
		err := Execute(context.Background(), []string{
			"resource-limits", "run-job", "--apply", "--scope-name", "wskit-cli-test-job.scope", "--", "go", "test", "./...",
		}, Options{
			Stdin:                strings.NewReader(""),
			Stdout:               &out,
			Stderr:               &errOut,
			Getenv:               func(string) string { return "" },
			Version:              testVersion,
			ResourceLimitsRunner: runner,
		})
		if err != nil {
			t.Fatalf("run-job failed: %v stderr=%q", err, errOut.String())
		}
		if strings.TrimSpace(out.String()) != "job-ok" {
			t.Fatalf("stdout = %q, want job-ok", out.String())
		}
		calls := runner.Calls()
		if len(calls) == 0 {
			t.Fatal("expected runner to be invoked")
		}
		last := calls[len(calls)-1]
		if !slices.Contains(last, "--slice=agent-work.slice") && !slices.Contains(last, darwin.TaskpolicyBin) {
			t.Fatalf("last call %v was not wrapped by platform job runner", last)
		}
	})

	t.Run("invalid resource config is refused with exit 2", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "bad.toml")
		if err := os.WriteFile(cfgPath, []byte("[resources]\nmacos_agent_qos = \"turbo\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := execute(t, "resource-limits", "plan", "--platform", "macos-26", "--config", cfgPath)
		if ExitCodeFor(r.err) != contract.ExitRefused {
			t.Fatalf("invalid qos exit = %d (%v), want exit 2", ExitCodeFor(r.err), r.err)
		}
	})
}
