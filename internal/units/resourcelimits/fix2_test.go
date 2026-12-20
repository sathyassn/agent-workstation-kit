package resourcelimits_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

func TestFix2_H2_RootlessDockerConfigNotEtcDaemonJSON(t *testing.T) {
	t.Parallel()

	u := resourcelimits.New(resourcelimits.Options{
		OS:  platform.Linux,
		UID: 1001,
	})
	desc, err := u.Describe(context.Background())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if slices.Contains(desc.OwnedPaths, "/etc/docker/daemon.json") {
		t.Fatalf("H2: rootless Docker config must not target system /etc/docker/daemon.json; OwnedPaths=%v", desc.OwnedPaths)
	}
}

func TestFix2_H5_DarwinVMVerificationBindsAppAndContextIdentity(t *testing.T) {
	t.Parallel()

	t.Run("non-Desktop docker context cannot confirm Docker Desktop cap", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		if err := os.MkdirAll(filepath.Join(tmp, "Applications", "Docker.app"), 0o755); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
			if len(argv) > 0 && filepath.Base(argv[0]) == "docker" {
				// Non-Desktop context (e.g. Colima/Ubuntu remote) returns 8 GiB bytes only or non-Desktop OS.
				return platform.ExecResult{Stdout: "Ubuntu 24.04\t8360000000\n"}, nil
			}
			return platform.ExecResult{}, exec.ErrNotFound
		})
		u := resourcelimits.New(resourcelimits.Options{
			OS:     platform.Darwin,
			UID:    501,
			FSRoot: tmp,
			Runner: runner,
		})
		plan, err := u.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Darwin, Arch: "arm64"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		res, err := u.Verify(context.Background(), plan)
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if res.Outcome != contract.OutcomeDeferred {
			t.Fatalf("H5: non-Desktop context returned %s, want deferred (%+v)", res.Outcome, res.Checks)
		}
	})

	t.Run("installed Docker.app with missing docker CLI remains deferred", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		if err := os.MkdirAll(filepath.Join(tmp, "Applications", "Docker.app"), 0o755); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, exec.ErrNotFound
		})
		u := resourcelimits.New(resourcelimits.Options{
			OS:     platform.Darwin,
			UID:    501,
			FSRoot: tmp,
			Runner: runner,
		})
		plan, err := u.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Darwin, Arch: "arm64"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		res, err := u.Verify(context.Background(), plan)
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if res.Outcome != contract.OutcomeDeferred {
			t.Fatalf("H5: installed Docker.app with missing CLI returned %s, want deferred (%+v)", res.Outcome, res.Checks)
		}
	})

	t.Run("unreadable/missing Applications dir with missing CLIs remains deferred", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, exec.ErrNotFound
		})
		u := resourcelimits.New(resourcelimits.Options{
			OS:     platform.Darwin,
			UID:    501,
			FSRoot: tmp, // no Applications dir inside tmp -> unknown state
			Runner: runner,
		})
		plan, err := u.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Darwin, Arch: "arm64"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		res, err := u.Verify(context.Background(), plan)
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if res.Outcome != contract.OutcomeDeferred {
			t.Fatalf("H5: unknown installation state with missing CLIs returned %s, want deferred (%+v)", res.Outcome, res.Checks)
		}
	})
}

func TestFix2_M5_OptOutRemovesManagedFilesAndRejectsMisspelledOverrides(t *testing.T) {
	t.Parallel()

	t.Run("misspelled override key is rejected", func(t *testing.T) {
		t.Parallel()
		u := resourcelimits.New(resourcelimits.Options{
			OS:          platform.Linux,
			UID:         1001,
			PreviewOnly: true,
		})
		_, err := u.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
			Config: map[contract.ConfigKey]string{
				"resources.desktop_services.wireplumber.memory_mxa": "768M",
			},
		})
		if !errors.Is(err, resourcelimits.ErrInvalidConfig) {
			t.Fatalf("M5: Plan accepted misspelled override key: err=%v, want ErrInvalidConfig", err)
		}
	})

	t.Run("enabled to disabled opt-out removes kit-managed drop-ins", func(t *testing.T) {
		t.Parallel()
		tmp := t.TempDir()
		unitDir := filepath.Join(tmp, "systemd-user")
		dockerCfg := filepath.Join(tmp, "home", ".config", "docker", "daemon.json")
		podmanDir := filepath.Join(tmp, "home", ".config", "containers", "containers.conf.d")
		procRoot := filepath.Join(tmp, "proc")
		cgRoot := filepath.Join(tmp, "cgroup")
		if err := os.MkdirAll(procRoot, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(cgRoot, "user.slice", "user-1001.slice"), 0o750); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpu memory pids\n")
		writeTestFile(t, dockerCfg, "{\n  \"log-driver\": \"json-file\"\n}\n")

		sysd := newFakeSystemd(unitDir, "")
		appliedDocker := false
		u := resourcelimits.New(resourcelimits.Options{
			OS:               platform.Linux,
			UID:              1001,
			UserUnitDir:      unitDir,
			DockerConfigPath: dockerCfg,
			PodmanConfDir:    podmanDir,
			Runner:           sysd,
			ProcRoot:         procRoot,
			CgroupRoot:       cgRoot,
			ManagedChangeForPath: func(path string) (contract.AppliedChange, bool, error) {
				if appliedDocker && path == dockerCfg {
					return contract.AppliedChange{
						Change: contract.Change{Target: dockerCfg, Action: contract.ActionReplace},
					}, true, nil
				}
				return contract.AppliedChange{}, false, nil
			},
		})

		// First apply with both enabled.
		pOn, err := u.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		})
		if err != nil {
			t.Fatalf("Plan(on): %v", err)
		}
		tx := newMemTx()
		tx.runFunc = func(ctx context.Context, cmd contract.Command) (contract.CommandResult, error) {
			res, err := sysd.Run(ctx, platform.ExecSpec{Argv: cmd.Argv})
			return contract.CommandResult{ExitCode: res.ExitCode}, err
		}
		if err := u.Apply(context.Background(), tx, pOn); err != nil {
			t.Fatalf("Apply(on): %v", err)
		}
		appliedDocker = true

		// Now disable both and apply.
		pOff, err := u.Plan(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
			Config: map[contract.ConfigKey]string{
				resourcelimits.KeyDesktopServiceCeilings: "false",
				resourcelimits.KeyAgentJobsInCeiling:     "false",
			},
		})
		if err != nil {
			t.Fatalf("Plan(off): %v", err)
		}
		if len(pOff.Changes) == 0 {
			t.Fatalf("M5: Plan(off) planned 0 changes with existing managed files")
		}
		if err := u.Apply(context.Background(), tx, pOff); err != nil {
			t.Fatalf("Apply(off): %v", err)
		}
		wpDropIn := filepath.Join(unitDir, "wireplumber.service.d", linux.DropInFileName)
		if _, err := os.Stat(wpDropIn); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("M5: wireplumber drop-in still exists after opt-out apply: %v", err)
		}
		dockerData, err := os.ReadFile(dockerCfg) //nolint:gosec // test fixture
		if err != nil {
			t.Fatalf("read dockerCfg after opt-out: %v", err)
		}
		if strings.Contains(string(dockerData), "cgroup-parent") || !strings.Contains(string(dockerData), `"log-driver": "json-file"`) {
			t.Fatalf("M5: docker daemon.json after opt-out = %q, want cgroup-parent removed and log-driver kept", string(dockerData))
		}
	})
}
