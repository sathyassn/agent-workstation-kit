package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

func newRootResourceSystemdRunner(unitDir, fsRoot string) platform.CommandRunner {
	return platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) < 2 {
			return platform.ExecResult{ExitCode: 1}, nil
		}
		var cmd, unit string
		for i := 1; i < len(argv); i++ {
			if argv[i] == "--user" || strings.HasPrefix(argv[i], "--property=") {
				continue
			}
			if cmd == "" {
				cmd = argv[i]
			} else {
				unit = argv[i]
			}
		}
		if cmd == "daemon-reload" {
			return platform.ExecResult{}, nil
		}
		if cmd == "show" && unit == linux.AgentWorkSlice {
			return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\n"}, nil
		}
		if cmd == "show" {
			dropIn := filepath.Join(fsRoot, unitDir, unit+".d", linux.DropInFileName)
			// Simulate distinct user manager UID readability: require traversable
			// drop-in directory (o+rx) and readable file (o+r) when newly created.
			var data []byte
			var err error
			if dirInfo, derr := os.Stat(filepath.Dir(dropIn)); derr == nil && dirInfo.Mode().Perm()&0o005 == 0o005 {
				if fileInfo, ferr := os.Stat(dropIn); ferr == nil && fileInfo.Mode().Perm()&0o004 == 0o004 {
					data, err = os.ReadFile(dropIn) //nolint:gosec // test temp dir
				} else {
					err = os.ErrPermission
				}
			} else {
				err = os.ErrPermission
			}
			memHigh, memMax, cpuQuota, restart, slice := "infinity", "infinity", "infinity", "no", "app.slice"
			if err == nil {
				for _, line := range strings.Split(string(data), "\n") {
					k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
					if !ok {
						continue
					}
					switch k {
					case "MemoryHigh":
						if b, perr := linux.ParseSystemdSize(v); perr == nil {
							memHigh = formatUint(b)
						}
					case "MemoryMax":
						if b, perr := linux.ParseSystemdSize(v); perr == nil {
							memMax = formatUint(b)
						}
					case "CPUQuota":
						if pct, perr := linux.ParseCPUQuotaPercent(v); perr == nil {
							cpuQuota = formatInt(pct*10) + "ms"
						}
					case "Restart":
						restart = v
					case "Slice":
						slice = v
					}
				}
			}
			return platform.ExecResult{
				Stdout: "LoadState=loaded\nActiveState=active\nMemoryCurrent=16777216\nCPUUsageNSec=100000000\n" +
					"MemoryHigh=" + memHigh + "\nMemoryMax=" + memMax + "\nCPUQuotaPerSecUSec=" + cpuQuota +
					"\nRestart=" + restart + "\nSlice=" + slice + "\n",
			}, nil
		}
		return platform.ExecResult{ExitCode: 1}, nil
	})
}

func formatUint(v uint64) string { return strconv.FormatUint(v, 10) }

func formatInt(v int) string { return strconv.Itoa(v) }

func TestB1ResourceLimitsRootStageApplyDriftAndResumeAcrossInstances(t *testing.T) {
	t.Parallel()

	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // engine private dir requirement
		t.Fatal(err)
	}
	fsRoot := filepath.Join(tmp, "rootfs")
	journalDir := filepath.Join(tmp, "journal")
	procRoot := filepath.Join(tmp, "proc")
	cgRoot := filepath.Join(tmp, "cgroup")
	for _, d := range []string{
		filepath.Join(fsRoot, "etc", "systemd", "user"),
		filepath.Join(fsRoot, "srv", "lab-user"),
		procRoot,
		filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service", "agent.slice", "agent-work.slice"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // test fixture root
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cgRoot, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	unitDir := linux.DefaultUserUnitDir
	dockerCfg := linux.RootlessDockerDaemonConfigPath("/srv/lab-user", "")
	podmanConfDir := linux.RootlessPodmanConfDir("/srv/lab-user", "")

	runner := newRootResourceSystemdRunner(unitDir, fsRoot)
	newUnit := func() *resourcelimits.Unit {
		return resourcelimits.New(resourcelimits.Options{
			OS:               platform.Linux,
			Scope:            contract.ScopeRoot,
			UID:              1001,
			UserUnitDir:      unitDir,
			DockerConfigPath: dockerCfg,
			PodmanConfDir:    podmanConfDir,
			FSRoot:           fsRoot,
			Runner:           runner,
			ProcRoot:         procRoot,
			CgroupRoot:       cgRoot,
			Owner:            &contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
		})
	}

	// Compile-time check: resourcelimits.Unit must satisfy engine.RootUnit.
	var _ RootUnit = newUnit()

	table := platformtest.NewProcessTable("boot-b1")
	cont := platformtest.NewContainment(table)
	eng, err := New(Options{
		Root:        fsRoot,
		JournalDir:  journalDir,
		HostLock:    filepath.Join(tmp, "host.lock"),
		Scope:       contract.ScopeRoot,
		Containment: cont,
		Inspector:   table.Inspector(table.Spawn()),
		isRoot:      func() bool { return true },
		LookupEnv:   func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		Config: map[contract.ConfigKey]string{
			"resources.desktop_services.wireplumber.memory_max": "768M",
		},
		Files: map[string][]byte{
			"profile.toml": []byte("schema_version = 3\n"),
		},
	}

	// Stage on instance 1.
	u1 := newUnit()
	stagedPlan, err := eng.StageRootPlan(t.Context(), u1, in, "commit-b1")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// Drift before ApplyRoot must fail preconditions without writing anything.
	wpDropIn := filepath.Join(fsRoot, unitDir, "wireplumber.service.d", linux.DropInFileName)
	if err := os.MkdirAll(filepath.Dir(wpDropIn), 0o755); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := os.WriteFile(wpDropIn, []byte("[Service]\nMemoryMax=999M\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	uDrift := newUnit()
	if err := eng.ApplyRoot(t.Context(), uDrift, stagedPlan, ApprovalPhrase(stagedPlan.Digest)); !errors.Is(err, ErrRootInputsChanged) {
		t.Fatalf("ApplyRoot with drifted target = %v, want ErrRootInputsChanged", err)
	}
	// Remove drift to continue.
	if err := os.Remove(wpDropIn); err != nil {
		t.Fatal(err)
	}

	// Apply on a brand-new instance 2, interrupted right after PointApplied.
	interrupt := errors.New("simulated-crash")
	eng.opts.Fault = func(pt Point) {
		if pt == PointApplied {
			panic(interrupt)
		}
	}
	u2 := newUnit()
	func() {
		defer func() {
			got, ok := recover().(error)
			if !ok || !errors.Is(got, interrupt) {
				t.Fatalf("expected simulated crash at PointApplied, got %v", got)
			}
		}()
		_ = eng.ApplyRoot(t.Context(), u2, stagedPlan, ApprovalPhrase(stagedPlan.Digest))
	}()

	// Resume on a brand-new instance 3 with fault cleared.
	eng.opts.Fault = func(Point) {}
	res, err := eng.Resume(t.Context(), nil, ResumeOptions{
		ResolveRootUnit: func(_ context.Context, id contract.UnitID) (RootUnit, error) {
			if id != contract.UnitResourceLimits {
				t.Fatalf("resolved %s, want %s", id, contract.UnitResourceLimits)
			}
			return newUnit(), nil
		},
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res.Action != ResumeReapplied {
		t.Fatalf("Resume action = %s, want %s", res.Action, ResumeReapplied)
	}
	data, err := os.ReadFile(wpDropIn) //nolint:gosec // test temp dir
	if err != nil || !strings.Contains(string(data), "MemoryMax=768M") {
		t.Fatalf("wireplumber drop-in after resume = %q err=%v", string(data), err)
	}
}
