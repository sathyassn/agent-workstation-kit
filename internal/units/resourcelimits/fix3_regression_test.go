package resourcelimits

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

func seedCgroupV2Root(t *testing.T, cgroupRoot, controllers string) { //nolint:unparam // parameterised for future controller-matrix tests
	t.Helper()
	if err := os.MkdirAll(cgroupRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgroupRoot, "cgroup.controllers"), []byte(controllers+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeFileAtomic(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp, err := os.CreateTemp(filepath.Dir(path), ".atomic-*")
	if err != nil {
		t.Fatalf("create temp for %s: %v", path, err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		t.Fatalf("write temp for %s: %v", path, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		t.Fatalf("close temp for %s: %v", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		t.Fatalf("rename temp to %s: %v", path, err)
	}
}

func makeLiveSystemctlRunner(
	lim DerivedLimits,
	uid int, //nolint:unparam // parameterised by uid for multi-UID reuse
	delegated string,
	overrides map[string]map[string]string,
	oomdOverrides map[string]string,
	oomFloorOverride string,
) platform.CommandRunner {
	userSlice := "user-" + strconv.Itoa(uid) + ".slice"
	userSvc := "user@" + strconv.Itoa(uid) + ".service"
	wantQuota := strconv.FormatInt(int64(lim.CPUQuotaPercent)*10_000, 10) + "us"
	defaults := map[string]map[string]string{
		linux.AgentWorkSliceName: {
			"MemoryHigh":         strconv.FormatUint(lim.MemoryHighBytes, 10),
			"MemoryMax":          strconv.FormatUint(lim.MemoryMaxBytes, 10),
			"TasksMax":           strconv.Itoa(lim.TasksMax),
			"CPUQuotaPerSecUSec": wantQuota,
		},
		userSlice: {
			"MemoryHigh":         strconv.FormatUint(lim.MemoryHighBytes, 10),
			"MemoryMax":          strconv.FormatUint(lim.MemoryMaxBytes, 10),
			"TasksMax":           strconv.Itoa(lim.TasksMax),
			"CPUQuotaPerSecUSec": wantQuota,
		},
		linux.AgentSliceName: {
			"CPUWeight": strconv.Itoa(lim.CPUWeight),
		},
	}
	return fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		argv := spec.Argv
		if slices.Contains(argv, "is-active") {
			return platform.ExecResult{ExitCode: 0, Stdout: "active\n"}, nil
		}
		if slices.Contains(argv, "--property=DelegateControllers") {
			return platform.ExecResult{ExitCode: 0, Stdout: delegated + "\n"}, nil
		}
		if slices.Contains(argv, "--property=MainPID,OOMScoreAdjust") {
			if oomFloorOverride != "" {
				return platform.ExecResult{ExitCode: 0, Stdout: oomFloorOverride}, nil
			}
			return platform.ExecResult{
				ExitCode: 0,
				Stdout:   "MainPID=0\nOOMScoreAdjust=" + strconv.Itoa(lim.AgentOOMScoreAdjust) + "\n",
			}, nil
		}
		if slices.Contains(argv, "--property=ManagedOOMMemoryPressure,ManagedOOMSwap") ||
			slices.Contains(argv, "--property=ManagedOOMMemoryPressure,ManagedOOMMemoryPressureLimit,ManagedOOMSwap") {
			unit := argv[len(argv)-1]
			if body, ok := oomdOverrides[unit]; ok {
				return platform.ExecResult{ExitCode: 0, Stdout: body}, nil
			}
			switch unit {
			case "-.slice", userSvc, linux.AgentWorkSliceName:
				return platform.ExecResult{ExitCode: 0, Stdout: "ManagedOOMMemoryPressure=auto\nManagedOOMSwap=auto\n"}, nil
			case linux.AgentJobsSliceName:
				return platform.ExecResult{
					ExitCode: 0,
					Stdout:   "ManagedOOMMemoryPressure=kill\nManagedOOMMemoryPressureLimit=" + strconv.Itoa(lim.OOMDPressurePercent) + "%\nManagedOOMSwap=auto\n",
				}, nil
			}
		}
		if slices.Contains(argv, "show") {
			unit := argv[len(argv)-1]
			props := map[string]string{}
			for k, v := range defaults[unit] {
				props[k] = v
			}
			for k, v := range overrides[unit] {
				props[k] = v
			}
			if len(props) > 0 {
				var b strings.Builder
				for k, v := range props {
					b.WriteString(k + "=" + v + "\n")
				}
				return platform.ExecResult{ExitCode: 0, Stdout: b.String()}, nil
			}
		}
		return platform.ExecResult{ExitCode: 1, Stderr: "unexpected command: " + strings.Join(argv, " ")}, nil
	})
}

// B2: omitted topology defaults to separate (adds root user-<uid>.slice hard
// ceiling), invalid topology fails closed, single topology omits user-<uid>.slice,
// Verify enforces effective limits/controllers/delegation and catches
// MemoryMax=infinity drift even when managed files are unchanged, default
// OSHost runs placement checks without explicit WithResourceAdapter, and an
// unavailable cgroup hierarchy fails rather than marking every slice pending.
func TestFix3_B2TopologyEffectiveLimitsDefaultPlacementAndCgroupUnavailable(t *testing.T) {
	t.Parallel()

	// 1. Unavailable / missing cgroup root MUST fail with ErrCgroupUnavailable
	//    rather than marking every slice pending and returning nil.
	missingCgroup := filepath.Join(realTempDir(t), "does-not-exist")
	if _, err := linux.VerifyMemoryLowProtectionWithPageSize(t.Context(), missingCgroup, 1001, 4096, 4096, 4096); !errors.Is(err, linux.ErrCgroupUnavailable) {
		t.Fatalf("VerifyMemoryLowProtectionWithPageSize(missing root) = %v, want ErrCgroupUnavailable", err)
	}
	emptyDir := realTempDir(t)
	if _, err := linux.VerifyMemoryLowProtectionWithPageSize(t.Context(), emptyDir, 1001, 4096, 4096, 4096); !errors.Is(err, linux.ErrCgroupUnavailable) {
		t.Fatalf("VerifyMemoryLowProtectionWithPageSize(empty dir without cgroup.controllers) = %v, want ErrCgroupUnavailable", err)
	}

	// 2. Topology handling: omitted -> separate, invalid -> ErrInvalidConfig, single -> no user-<uid>.slice ceiling.
	host := newTestLinuxHost(t)
	u := New(host)
	if _, err := u.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Topology: contract.Topology("invalid-topology"),
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Plan(invalid topology) = %v, want ErrInvalidConfig", err)
	}

	pOmitted, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Plan(omitted topology): %v", err)
	}
	hasTarget := func(p contract.Plan, target string) bool {
		for _, ch := range p.Changes {
			if ch.Target == target {
				return true
			}
		}
		return false
	}
	wantCeiling := UserSliceCeilingDropInPath(1001)
	if !hasTarget(pOmitted, wantCeiling) {
		t.Fatalf("Plan(omitted topology) missing %s; must fail closed to separate topology", wantCeiling)
	}

	pSingle, err := u.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Topology: contract.TopologySingle,
	})
	if err != nil {
		t.Fatalf("Plan(single topology): %v", err)
	}
	if hasTarget(pSingle, wantCeiling) {
		t.Fatalf("Plan(single topology) unexpectedly included %s", wantCeiling)
	}

	pSeparate, err := u.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Topology: contract.TopologySeparate,
	})
	if err != nil {
		t.Fatalf("Plan(separate topology): %v", err)
	}
	if !hasTarget(pSeparate, wantCeiling) {
		t.Fatalf("Plan(separate topology) missing %s", wantCeiling)
	}

	// 3. Ported TSK-030 effective ceiling drift + controller/delegation + default placement checks.
	root := realTempDir(t)
	cgroupRoot := filepath.Join(root, "sys", "fs", "cgroup")
	seedCgroupV2Root(t, cgroupRoot, "cpu io memory pids")
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o750); err != nil {
		t.Fatal(err)
	}

	oomdSt, oomdProv := newFakeOOMDProvider("enabled", "active")
	metricsFn := func(context.Context) (HostMetrics, error) {
		return HostMetrics{
			AgentUser:         "agent-01",
			AgentUID:          1001,
			AgentHome:         "/home/agent-01",
			TotalRAMBytes:     uint64(59.5 * float64(giB)),
			TotalSwapBytes:    16 * giB,
			CPUCores:          16,
			Role:              RoleDesktop,
			OOMDAvailable:     true,
			OOMDEnabled:       oomdSt.enabled == "enabled",
			OOMDActive:        oomdSt.active == "active",
			UserManagerActive: true,
		}, nil
	}
	lim, err := ComputeLimits(SizingInputs{
		TotalRAMBytes:  uint64(59.5 * float64(giB)),
		TotalSwapBytes: 16 * giB,
		CPUCores:       16,
		Role:           RoleDesktop,
	})
	if err != nil {
		t.Fatal(err)
	}
	populateFakeMemoryLowCgroups(t, cgroupRoot, 1001, lim)

	var runnerOverrides map[string]map[string]string
	delegated := "cpu io memory pids"
	runner := fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		return makeLiveSystemctlRunner(lim, 1001, delegated, runnerOverrides, nil, "").Run(ctx, spec)
	})

	// Note: NO WithResourceAdapter — default OSHost MUST wire placement and effective limit checks!
	osHost := NewOSHost("linux",
		WithRoot(root),
		WithCgroupRoot(cgroupRoot),
		WithOOMDProvider(oomdProv),
		WithCommandRunner(runner),
		WithMetricsReader(metricsFn),
	)
	uOS := New(osHost)
	pLive, err := uOS.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Plan(live OSHost): %v", err)
	}
	desc, err := uOS.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := uOS.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: root}, pLive); err != nil {
		t.Fatalf("Apply(live OSHost): %v", err)
	}

	resClean, err := uOS.Verify(t.Context(), pLive)
	if err != nil || resClean.Outcome != contract.OutcomeVerified {
		t.Fatalf("clean Verify = %+v (%v), want OutcomeVerified", resClean, err)
	}

	// Effective drift on user-1001.slice (e.g. later drop-in MemoryMax=infinity)
	// MUST fail Verify even though managed files are untouched!
	runnerOverrides = map[string]map[string]string{
		"user-1001.slice": {"MemoryMax": "infinity"},
	}
	resDrift, err := uOS.Verify(t.Context(), pLive)
	if err != nil || resDrift.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify with user-1001.slice MemoryMax=infinity = %+v (%v), want OutcomeFailed", resDrift, err)
	}
	sawEffFail := false
	for _, ch := range resDrift.Checks {
		if ch.Name == CheckEffectiveLimits && !ch.OK && strings.Contains(ch.Detail, "user-1001.slice") {
			sawEffFail = true
		}
	}
	if !sawEffFail {
		t.Errorf("expected CheckEffectiveLimits failure naming user-1001.slice, got %+v", resDrift.Checks)
	}

	// Missing memory delegation MUST fail CheckEffectiveLimits.
	runnerOverrides = nil
	delegated = "cpu pids"
	resDel, err := uOS.Verify(t.Context(), pLive)
	if err != nil || resDel.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify with missing memory delegation = %+v (%v), want OutcomeFailed", resDel, err)
	}
	delegated = "cpu io memory pids"

	// Default OSHost (NO WithResourceAdapter) MUST catch user-level override AND outside-slice process!
	overrideFile := filepath.Join(root, "home", "agent-01", ".config", "systemd", "user", "agent-work.slice")
	if err := os.MkdirAll(filepath.Dir(overrideFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overrideFile, []byte("[Slice]\nMemoryMax=infinity\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	procDir := filepath.Join(root, "proc", "7777")
	if err := os.MkdirAll(procDir, 0o750); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(procDir, "status"), []byte("Name:\tagent\nUid:\t1001\t1001\t1001\t1001\n"), 0o600)
	_ = os.WriteFile(filepath.Join(procDir, "cgroup"), []byte("0::/user.slice/user-1001.slice/user@1001.service/app.slice/orca_ptys_rogue.scope\n"), 0o600)
	_ = os.WriteFile(filepath.Join(procDir, "comm"), []byte("agent\n"), 0o600)
	_ = os.WriteFile(filepath.Join(procDir, "cmdline"), []byte("agent\x00"), 0o600)

	resPlace, err := uOS.Verify(t.Context(), pLive)
	if err != nil || resPlace.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify with default OSHost placement violations = %+v (%v), want OutcomeFailed", resPlace, err)
	}
	var sawOverride, sawOutside bool
	for _, ch := range resPlace.Checks {
		if ch.Name == CheckUserOverrides && !ch.OK {
			sawOverride = true
		}
		if ch.Name == CheckProcessPlacement && !ch.OK {
			sawOutside = true
		}
	}
	if !sawOverride || !sawOutside {
		t.Errorf("default OSHost missed placement violations: %+v", resPlace.Checks)
	}
}

// H2: exact `systemctl show --property=... -- -.slice` argv, complete live
// properties required on active managers, failed or incomplete queries fail
// instead of silently falling back to disk values, nil runner is refused in
// live mode, and runtime-only root swap kill fails CheckOOMDTargeting.
func TestFix3_H2ExactArgvFailedQueriesAndRuntimeOnlyConflict(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	cgroupRoot := filepath.Join(root, "sys", "fs", "cgroup")
	seedCgroupV2Root(t, cgroupRoot, "cpu io memory pids")
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o750); err != nil {
		t.Fatal(err)
	}

	// 1. Live ResolveEffectiveOOMDState MUST refuse nil runner (disk-only is
	//    reserved for explicit ResolveEffectiveOOMDStateOffline).
	if _, err := linux.ResolveEffectiveOOMDState(t.Context(), nil, "/usr/bin/systemctl", root, "agent-01", 1001, true); err == nil {
		t.Fatalf("ResolveEffectiveOOMDState(nil runner) succeeded, want error")
	}

	// 2. Strict argv checker mirroring real systemd getopt (rejecting -.slice
	//    before -- or options after --).
	var seenRootArgv []string
	strictRunner := func(rootSwap, rootPressure string, failUnit string, incompleteUnit string) platform.CommandRunner {
		wantRoot := []string{"/usr/bin/systemctl", "show", "--property=ManagedOOMMemoryPressure,ManagedOOMSwap", "--", "-.slice"}
		wantUserSvc := []string{"/usr/bin/systemctl", "show", "--property=ManagedOOMMemoryPressure,ManagedOOMSwap", "--", "user@1001.service"}
		wantWork := []string{"/usr/bin/systemctl", "--user", "--machine=agent-01@", "show", "--property=ManagedOOMMemoryPressure,ManagedOOMSwap", "--", "agent-work.slice"}
		wantJobs := []string{"/usr/bin/systemctl", "--user", "--machine=agent-01@", "show", "--property=ManagedOOMMemoryPressure,ManagedOOMMemoryPressureLimit,ManagedOOMSwap", "--", "agent-work-jobs.slice"}
		return fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if slices.Contains(spec.Argv, "-.slice") {
				seenRootArgv = append([]string(nil), spec.Argv...)
			}
			switch {
			case slices.Equal(spec.Argv, wantRoot):
				if failUnit == "-.slice" {
					return platform.ExecResult{ExitCode: 1, Stderr: "query failed"}, nil
				}
				if incompleteUnit == "-.slice" {
					return platform.ExecResult{ExitCode: 0, Stdout: "ManagedOOMMemoryPressure=auto\n"}, nil
				}
				return platform.ExecResult{ExitCode: 0, Stdout: "ManagedOOMMemoryPressure=" + rootPressure + "\nManagedOOMSwap=" + rootSwap + "\n"}, nil
			case slices.Equal(spec.Argv, wantUserSvc):
				if failUnit == "user@1001.service" {
					return platform.ExecResult{ExitCode: 1, Stderr: "query failed"}, nil
				}
				return platform.ExecResult{ExitCode: 0, Stdout: "ManagedOOMMemoryPressure=auto\nManagedOOMSwap=auto\n"}, nil
			case slices.Equal(spec.Argv, wantWork):
				if failUnit == "agent-work.slice" {
					return platform.ExecResult{ExitCode: 1, Stderr: "query failed"}, nil
				}
				return platform.ExecResult{ExitCode: 0, Stdout: "ManagedOOMMemoryPressure=auto\nManagedOOMSwap=auto\n"}, nil
			case slices.Equal(spec.Argv, wantJobs):
				if failUnit == "agent-work-jobs.slice" {
					return platform.ExecResult{ExitCode: 1, Stderr: "query failed"}, nil
				}
				if incompleteUnit == "agent-work-jobs.slice" {
					return platform.ExecResult{ExitCode: 0, Stdout: "ManagedOOMMemoryPressure=kill\nManagedOOMSwap=auto\n"}, nil
				}
				return platform.ExecResult{ExitCode: 0, Stdout: "ManagedOOMMemoryPressure=kill\nManagedOOMMemoryPressureLimit=60%\nManagedOOMSwap=auto\n"}, nil
			default:
				return platform.ExecResult{ExitCode: 1, Stderr: "invalid option or unexpected argv: " + strings.Join(spec.Argv, " ")}, nil
			}
		})
	}

	// Clean live query succeeds with exact argv.
	st, err := linux.ResolveEffectiveOOMDState(t.Context(), strictRunner("auto", "auto", "", ""), "/usr/bin/systemctl", root, "agent-01", 1001, true)
	if err != nil {
		t.Fatalf("ResolveEffectiveOOMDState(clean strict argv): %v (seenRootArgv=%v)", err, seenRootArgv)
	}
	wantRootArgv := []string{"/usr/bin/systemctl", "show", "--property=ManagedOOMMemoryPressure,ManagedOOMSwap", "--", "-.slice"}
	if !slices.Equal(seenRootArgv, wantRootArgv) {
		t.Fatalf("root slice argv = %v, want exact %v", seenRootArgv, wantRootArgv)
	}
	if st.RootSlice.Swap != "auto" || st.AgentJobsSlice.MemoryPressure != "kill" {
		t.Fatalf("unexpected clean state: %+v", st)
	}

	// Failed query on any unit MUST return an error, NOT silently fall back to disk.
	for _, failUnit := range []string{"-.slice", "user@1001.service", "agent-work.slice", "agent-work-jobs.slice"} {
		if _, err := linux.ResolveEffectiveOOMDState(t.Context(), strictRunner("auto", "auto", failUnit, ""), "/usr/bin/systemctl", root, "agent-01", 1001, true); err == nil {
			t.Errorf("ResolveEffectiveOOMDState(failUnit=%s) succeeded, want error", failUnit)
		}
	}

	// Incomplete properties MUST return an error.
	for _, incUnit := range []string{"-.slice", "agent-work-jobs.slice"} {
		if _, err := linux.ResolveEffectiveOOMDState(t.Context(), strictRunner("auto", "auto", "", incUnit), "/usr/bin/systemctl", root, "agent-01", 1001, true); err == nil {
			t.Errorf("ResolveEffectiveOOMDState(incompleteUnit=%s) succeeded, want error", incUnit)
		}
	}

	// End-to-end Verify: runtime-only root swap kill (nothing on disk) MUST fail CheckOOMDTargeting.
	oomdSt, oomdProv := newFakeOOMDProvider("enabled", "active")
	metricsFn := func(context.Context) (HostMetrics, error) {
		return HostMetrics{
			AgentUser:         "agent-01",
			AgentUID:          1001,
			AgentHome:         "/home/agent-01",
			TotalRAMBytes:     uint64(59.5 * float64(giB)),
			TotalSwapBytes:    16 * giB,
			CPUCores:          16,
			Role:              RoleDesktop,
			OOMDAvailable:     true,
			OOMDEnabled:       oomdSt.enabled == "enabled",
			OOMDActive:        oomdSt.active == "active",
			UserManagerActive: true,
		}, nil
	}
	lim, err := ComputeLimits(SizingInputs{
		TotalRAMBytes:  uint64(59.5 * float64(giB)),
		TotalSwapBytes: 16 * giB,
		CPUCores:       16,
		Role:           RoleDesktop,
	})
	if err != nil {
		t.Fatal(err)
	}
	populateFakeMemoryLowCgroups(t, cgroupRoot, 1001, lim)

	runtimeConflictRunner := makeLiveSystemctlRunner(lim, 1001, "cpu io memory pids", nil, map[string]string{
		"-.slice": "ManagedOOMMemoryPressure=auto\nManagedOOMSwap=kill\n",
	}, "")
	host := NewOSHost("linux",
		WithRoot(root),
		WithCgroupRoot(cgroupRoot),
		WithOOMDProvider(oomdProv),
		WithCommandRunner(runtimeConflictRunner),
		WithMetricsReader(metricsFn),
	)
	u := New(host)
	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: root}, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	res, err := u.Verify(t.Context(), p)
	if err != nil || res.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify with runtime-only -.slice ManagedOOMSwap=kill = %+v (%v), want OutcomeFailed", res, err)
	}
	sawOOMDFail := false
	for _, ch := range res.Checks {
		if ch.Name == CheckOOMDTargeting && !ch.OK && strings.Contains(ch.Detail, "-.slice") {
			sawOOMDFail = true
		}
	}
	if !sawOOMDFail {
		t.Errorf("expected CheckOOMDTargeting failure naming -.slice, got %+v", res.Checks)
	}
}

// B3: ScopeLauncher passes a trusted user-manager environment (XDG_RUNTIME_DIR,
// DBUS_SESSION_BUS_ADDRESS, PATH) for both LaunchSession and LaunchJob so the
// default OSCommandRunner (which clears env) connects cleanly; Verify checks
// user@<uid>.service configured and live /proc/<MainPID>/oom_score_adj, failing
// on override drift and reporting pending activation when a running manager
// still has a higher floor; and agent-work-shell stays inside agent-work.slice
// when the negative-score transient service probe fails.
func TestFix3_B3TrustedUserManagerEnvLiveOOMFloorAndShellFallback(t *testing.T) {
	t.Parallel()

	// 1. ScopeLauncher must pass explicit trusted user-manager env on both
	//    LaunchSession and LaunchJob (never nil env!).
	uid := 1001
	var capturedEnvs [][]string
	launcher := linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		ChoomBin:      linux.DefaultChoomBin,
		UID:           &uid,
		Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			capturedEnvs = append(capturedEnvs, slices.Clone(spec.Env))
			return platform.ExecResult{ExitCode: 0}, nil
		}),
	}
	if _, err := launcher.LaunchSession(t.Context(), linux.SessionScopeSpec{
		UnitName:       "agent-sess-env.service",
		OOMScoreAdjust: -200,
		Command:        []string{"/bin/true"},
	}); err != nil {
		t.Fatalf("LaunchSession: %v", err)
	}
	if _, err := launcher.LaunchJob(t.Context(), linux.JobScopeSpec{
		UnitName:        "agent-job-env.scope",
		MemoryHighBytes: 2 * giB,
		MemoryMaxBytes:  3 * giB,
		Command:         []string{"/bin/true"},
	}); err != nil {
		t.Fatalf("LaunchJob: %v", err)
	}
	if len(capturedEnvs) != 2 {
		t.Fatalf("captured %d runs, want 2", len(capturedEnvs))
	}
	for i, env := range capturedEnvs {
		if !slices.Contains(env, "XDG_RUNTIME_DIR=/run/user/1001") {
			t.Errorf("launch[%d] env missing XDG_RUNTIME_DIR=/run/user/1001: %v", i, env)
		}
		if !slices.Contains(env, "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1001/bus") {
			t.Errorf("launch[%d] env missing DBUS_SESSION_BUS_ADDRESS: %v", i, env)
		}
	}

	// 2. Verify reads configured & live OOMScoreAdjust on user@1001.service:
	//    - configured -200 + live /proc/4523/oom_score_adj=0 -> OK with "pending activation"
	//    - configured -200 + live /proc/4523/oom_score_adj=-200 -> OK with "verified live"
	//    - configured 0 (drifted) -> OutcomeFailed on CheckSessionOOMFloor
	root := realTempDir(t)
	cgroupRoot := filepath.Join(root, "sys", "fs", "cgroup")
	seedCgroupV2Root(t, cgroupRoot, "cpu io memory pids")
	procMgr := filepath.Join(root, "proc", "4523")
	if err := os.MkdirAll(procMgr, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procMgr, "oom_score_adj"), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	oomdSt, oomdProv := newFakeOOMDProvider("enabled", "active")
	metricsFn := func(context.Context) (HostMetrics, error) {
		return HostMetrics{
			AgentUser:         "agent-01",
			AgentUID:          1001,
			AgentHome:         "/home/agent-01",
			TotalRAMBytes:     uint64(59.5 * float64(giB)),
			TotalSwapBytes:    16 * giB,
			CPUCores:          16,
			Role:              RoleDesktop,
			OOMDAvailable:     true,
			OOMDEnabled:       oomdSt.enabled == "enabled",
			OOMDActive:        oomdSt.active == "active",
			UserManagerActive: true,
		}, nil
	}
	lim, err := ComputeLimits(SizingInputs{
		TotalRAMBytes:  uint64(59.5 * float64(giB)),
		TotalSwapBytes: 16 * giB,
		CPUCores:       16,
		Role:           RoleDesktop,
	})
	if err != nil {
		t.Fatal(err)
	}
	populateFakeMemoryLowCgroups(t, cgroupRoot, 1001, lim)

	oomFloorStdout := "MainPID=4523\nOOMScoreAdjust=-200\n"
	runner := fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		return makeLiveSystemctlRunner(lim, 1001, "cpu io memory pids", nil, nil, oomFloorStdout).Run(ctx, spec)
	})
	host := NewOSHost("linux",
		WithRoot(root),
		WithCgroupRoot(cgroupRoot),
		WithOOMDProvider(oomdProv),
		WithCommandRunner(runner),
		WithMetricsReader(metricsFn),
	)
	u := New(host)
	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: root}, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Case A: live manager still at 0 while configured -200 -> verified with pending activation.
	resPending, err := u.Verify(t.Context(), p)
	if err != nil || resPending.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify(live floor=0, configured=-200) = %+v (%v), want OutcomeVerified with pending activation", resPending, err)
	}
	var floorCheck *contract.CheckResult
	for i := range resPending.Checks {
		if resPending.Checks[i].Name == CheckSessionOOMFloor {
			floorCheck = &resPending.Checks[i]
		}
	}
	if floorCheck == nil || !floorCheck.OK || !strings.Contains(floorCheck.Detail, "pending activation") {
		t.Fatalf("CheckSessionOOMFloor = %+v, want OK with pending activation", floorCheck)
	}

	// Case B: live manager restarted with -200 -> verified live.
	if err := os.WriteFile(filepath.Join(procMgr, "oom_score_adj"), []byte("-200\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resLive, err := u.Verify(t.Context(), p)
	if err != nil || resLive.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify(live floor=-200, configured=-200) = %+v (%v), want OutcomeVerified", resLive, err)
	}
	floorCheck = nil
	for i := range resLive.Checks {
		if resLive.Checks[i].Name == CheckSessionOOMFloor {
			floorCheck = &resLive.Checks[i]
		}
	}
	if floorCheck == nil || !floorCheck.OK || !strings.Contains(floorCheck.Detail, "verified live") {
		t.Fatalf("CheckSessionOOMFloor = %+v, want OK with verified live", floorCheck)
	}

	// Case C: configured floor drifted to 0 -> MUST fail CheckSessionOOMFloor.
	oomFloorStdout = "MainPID=4523\nOOMScoreAdjust=0\n"
	resDrift, err := u.Verify(t.Context(), p)
	if err != nil || resDrift.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify(configured floor=0) = %+v (%v), want OutcomeFailed", resDrift, err)
	}
	floorCheck = nil
	for i := range resDrift.Checks {
		if resDrift.Checks[i].Name == CheckSessionOOMFloor {
			floorCheck = &resDrift.Checks[i]
		}
	}
	if floorCheck == nil || floorCheck.OK {
		t.Fatalf("CheckSessionOOMFloor on drifted score = %+v, want OK=false", floorCheck)
	}
}

// H3: NewJobRuntime and NewDarwinPressureMonitor default to writable private
// user state (not /var/lib for ordinary users), NewJobRuntime wires default
// journal collection, retains cgroup OOM evidence across --collect scope
// removal, does NOT misclassify a plain external exit 137 as a runner kill,
// and delivers sink warnings even when KillLogger.Log fails.
func TestFix3_H3DefaultUserStateEvidenceRetentionPlain137AndLogFailure(t *testing.T) {
	stateHome := realTempDir(t)
	t.Setenv("XDG_STATE_HOME", stateHome)

	// 1. Default log path for non-root constructors must use writable private user state.
	sink := contracttest.NewFakeSink(16)
	rt := NewJobRuntime("", "", realTempDir(t), os.Getuid(), sink, "run-h3-default")
	wantLog := filepath.Join(stateHome, "agent-workstation-kit", "memory-kills.jsonl")
	if os.Geteuid() != 0 {
		if rt.Reporter.logger.path != wantLog {
			t.Fatalf("NewJobRuntime default logPath = %q, want %q", rt.Reporter.logger.path, wantLog)
		}
		if rt.JournalLines == nil {
			t.Fatalf("NewJobRuntime left JournalLines nil; must wire default journal collector")
		}
		mon := NewDarwinPressureMonitor(nil, nil, "", sink, "run-h3-mac")
		if mon.Reporter.logger.path != wantLog {
			t.Fatalf("NewDarwinPressureMonitor default logPath = %q, want %q", mon.Reporter.logger.path, wantLog)
		}
	}

	// 2. Plain external SIGKILL (exit 137) with NO cgroup OOM, NO journal OOM/oomd,
	//    and NO runner-initiated kill MUST NOT fabricate a runner kill record!
	plainSink := contracttest.NewFakeSink(8)
	plainLog := filepath.Join(realTempDir(t), "plain137.jsonl")
	rtPlain := NewJobRuntime(plainLog, "", realTempDir(t), 1001, plainSink, "run-h3-plain137")
	rtPlain.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			return platform.ExecResult{ExitCode: 137}, nil
		}),
	}
	rtPlain.JournalLines = func(_ context.Context, _ string) ([]string, error) {
		return []string{"unrelated journal line"}, nil
	}
	plainOut, err := rtPlain.RunJob(t.Context(), JobRunRequest{
		ScopeName:       "agent-job-plain137.scope",
		Target:          "agent-01",
		SessionID:       "sess-1",
		MemoryHighBytes: 2 * giB,
		MemoryMaxBytes:  3 * giB,
		Command:         []string{"sleep", "60"},
	})
	if err != nil {
		t.Fatalf("RunJob(plain 137): %v", err)
	}
	if plainOut.Killed || plainOut.KillRecord != nil || len(plainSink.Events()) != 0 {
		t.Fatalf("plain external exit 137 falsely reported kill: outcome=%+v events=%+v", plainOut, plainSink.Events())
	}

	// 3. Cgroup OOM evidence retained across --collect scope removal: scopeDir
	//    gets oom_kill 1 mid-run and is removed before LaunchJob returns.
	cgRoot := realTempDir(t)
	scopeName := "agent-job-collected.scope"
	scopeDir := filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service",
		linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName, scopeName)
	if err := os.MkdirAll(scopeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scopeDir, "memory.events"), []byte("low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\noom_group_kill 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	colSink := contracttest.NewFakeSink(8)
	colLog := filepath.Join(realTempDir(t), "collected.jsonl")
	rtCol := NewJobRuntime(colLog, "", cgRoot, 1001, colSink, "run-h3-col")
	rtCol.EventPollInterval = 5 * time.Millisecond
	rtCol.JournalLines = func(_ context.Context, _ string) ([]string, error) { return nil, nil }
	rtCol.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			_ = os.WriteFile(filepath.Join(scopeDir, "memory.events"), []byte("low 0\nhigh 5\nmax 2\noom 1\noom_kill 1\noom_group_kill 0\n"), 0o600)
			time.Sleep(35 * time.Millisecond)
			_ = os.RemoveAll(scopeDir) // simulate systemd --collect removing the scope dir before return
			return platform.ExecResult{ExitCode: 137}, nil
		}),
	}
	colOut, err := rtCol.RunJob(t.Context(), JobRunRequest{
		ScopeName:       scopeName,
		Target:          "agent-01",
		SessionID:       "sess-col",
		MemoryHighBytes: 2 * giB,
		MemoryMaxBytes:  3 * giB,
		Command:         []string{"go", "test", "./..."},
	})
	if err != nil {
		t.Fatalf("RunJob(collected scope): %v", err)
	}
	if !colOut.Killed || colOut.KillRecord == nil || colOut.KillRecord.Source != KillSourceKernelOOM {
		t.Fatalf("collected scope OOM not retained: outcome=%+v, want KillSourceKernelOOM", colOut)
	}

	// 4. Log write error MUST NOT suppress warning delivery to contract.Sink!
	badDir := realTempDir(t)
	badLink := filepath.Join(badDir, "kills-link.jsonl")
	if err := os.Symlink(filepath.Join(badDir, "target.jsonl"), badLink); err != nil {
		t.Fatal(err)
	}
	errSink := contracttest.NewFakeSink(8)
	rep := NewKillReporter(NewKillLogger(badLink), errSink, "run-h3-logerr")
	rec, notice, logErr := rep.ReportLinuxKill(t.Context(), linux.KillEvent{
		Timestamp:     time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC),
		Source:        linux.KillSourceOOMD,
		Scope:         "agent-job-logerr.scope",
		Command:       "cargo test",
		SessionID:     "sess-err",
		ResumeCommand: "agentctl attach agent-01 sess-err",
		Reason:        "killed by systemd-oomd",
	})
	if logErr == nil {
		t.Fatalf("expected KillLogger error on symlinked log path, got nil")
	}
	if rec.Scope != "agent-job-logerr.scope" || !strings.Contains(notice, "agentctl attach agent-01 sess-err") {
		t.Fatalf("log failure cleared record/notice: rec=%+v notice=%q", rec, notice)
	}
	if evs := errSink.Events(); len(evs) != 1 || !strings.Contains(evs[0].Text, "agentctl attach agent-01 sess-err") {
		t.Fatalf("log failure suppressed sink warning: events=%+v", evs)
	}
}

// M1: JobRuntime monitors memory.pressure WHILE jobs run; with two concurrent
// jobs, pressure rises -> freezes largest job -> first job exits -> pressure
// falls BEFORE the second job exits -> monitor thaws the second job live so it
// never stays stranded frozen; cancellation also guarantees thaw.
func TestFix3_M1LiveTwoJobPressureFreezeAndThawBeforeSecondExits(t *testing.T) {
	t.Parallel()
	cgRoot := realTempDir(t)
	jobsDir := filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service",
		linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName)
	smallDir := filepath.Join(jobsDir, "agent-job-small.scope")
	largeDir := filepath.Join(jobsDir, "agent-job-large.scope")
	for _, d := range []string{smallDir, largeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(d, "cgroup.freeze"), []byte("0\n"), 0o600)
	}
	_ = os.WriteFile(filepath.Join(smallDir, "memory.current"), []byte("1073741824\n"), 0o600)
	_ = os.WriteFile(filepath.Join(largeDir, "memory.current"), []byte("8589934592\n"), 0o600)
	pressurePath := filepath.Join(jobsDir, "memory.pressure")
	_ = os.WriteFile(pressurePath, []byte("some avg10=5.00 avg60=2.00 avg300=1.00 total=10\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"), 0o600)

	policyPath := filepath.Join(realTempDir(t), "resource-limits.conf")
	_ = os.WriteFile(policyPath, linux.RenderResourcePolicyConfig(linux.ResourcePolicyConfig{
		DesktopMemoryLow:         true,
		PressureFreezeLargestJob: true,
		JobMemoryHighBytes:       4 * giB,
		JobMemoryMaxBytes:        5 * giB,
		AgentOOMScoreAdjust:      -200,
		OOMDPressurePercent:      60,
	}), 0o600)

	smallRelease := make(chan struct{})
	largeRelease := make(chan struct{})
	smallStarted := make(chan struct{})
	largeStarted := make(chan struct{})

	sink := contracttest.NewFakeSink(16)
	rt := NewJobRuntime(filepath.Join(realTempDir(t), "kills.jsonl"), policyPath, cgRoot, 1001, sink, "run-m1-live")
	rt.FreezePollInterval = 10 * time.Millisecond
	rt.EventPollInterval = 10 * time.Millisecond
	rt.JournalLines = func(_ context.Context, _ string) ([]string, error) { return nil, nil }
	rt.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			joined := strings.Join(spec.Argv, " ")
			if strings.Contains(joined, "agent-job-small.scope") {
				close(smallStarted)
				select {
				case <-smallRelease:
				case <-ctx.Done():
					return platform.ExecResult{ExitCode: 143}, ctx.Err()
				}
				return platform.ExecResult{ExitCode: 0}, nil
			}
			close(largeStarted)
			select {
			case <-largeRelease:
			case <-ctx.Done():
				return platform.ExecResult{ExitCode: 143}, ctx.Err()
			}
			return platform.ExecResult{ExitCode: 0}, nil
		}),
	}

	smallDone := make(chan error, 1)
	largeDone := make(chan error, 1)
	go func() {
		_, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: "agent-job-small.scope", Target: "agent-01", SessionID: "s1",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"go", "test"},
		})
		smallDone <- err
	}()
	go func() {
		_, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: "agent-job-large.scope", Target: "agent-01", SessionID: "s1",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "build"},
		})
		largeDone <- err
	}()

	<-smallStarted
	<-largeStarted

	// Spike pressure while both jobs run -> monitor MUST freeze agent-job-large.scope live!
	writeFileAtomic(t, pressurePath, []byte("some avg10=75.00 avg60=50.00 avg300=20.00 total=1000\nfull avg10=20.00 avg60=10.00 avg300=5.00 total=500\n"))
	waitFreezeState := func(want string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(filepath.Join(largeDir, "cgroup.freeze")); err == nil && strings.TrimSpace(string(raw)) == want { //nolint:gosec // temp dir fixture
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		raw, _ := os.ReadFile(filepath.Join(largeDir, "cgroup.freeze")) //nolint:gosec // temp dir fixture
		t.Fatalf("large scope cgroup.freeze = %q, want %q within timeout", strings.TrimSpace(string(raw)), want)
	}
	waitFreezeState("1")

	// First job exits while second job is STILL frozen and STILL running!
	close(smallRelease)
	if err := <-smallDone; err != nil {
		t.Fatalf("small job error: %v", err)
	}

	// Pressure falls BEFORE second job exits -> monitor MUST thaw second job live!
	writeFileAtomic(t, pressurePath, []byte("some avg10=10.00 avg60=15.00 avg300=12.00 total=1050\nfull avg10=0.00 avg60=1.00 avg300=1.00 total=500\n"))
	waitFreezeState("0")

	// Now let second job complete cleanly.
	close(largeRelease)
	if err := <-largeDone; err != nil {
		t.Fatalf("large job error: %v", err)
	}
	if err := rt.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Also verify cancellation of a lone frozen job guarantees thaw!
	writeFileAtomic(t, pressurePath, []byte("some avg10=80.00 avg60=50.00 avg300=20.00 total=2000\nfull avg10=30.00 avg60=10.00 avg300=5.00 total=700\n"))
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancelStarted := make(chan struct{})
	rt.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			close(cancelStarted)
			<-ctx.Done()
			return platform.ExecResult{ExitCode: 143}, ctx.Err()
		}),
	}
	cancelDone := make(chan error, 1)
	go func() {
		_, err := rt.RunJob(cancelCtx, JobRunRequest{
			ScopeName: "agent-job-large.scope", Target: "agent-01", SessionID: "s1",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "build"},
		})
		cancelDone <- err
	}()
	<-cancelStarted
	waitFreezeState("1")
	cancel()
	if err := <-cancelDone; err == nil {
		t.Fatalf("cancelled job unexpectedly returned nil error")
	}
	waitFreezeState("0")
}

// B3: scripts/agent-work-shell stays inside agent-work.slice when a running
// user manager rejects negative OOMScoreAdjust (needs fresh session), instead
// of falling outside the memory ceiling.
func TestFix3_B3AgentWorkShellStaysInSliceWhenNegativeScorePending(t *testing.T) {
	t.Parallel()
	dir := realTempDir(t)
	sliceFile := filepath.Join(dir, "agent-work.slice")
	policyFile := filepath.Join(dir, "resource-limits.conf")
	cgroupFile := filepath.Join(dir, "cgroup")
	markerFile := filepath.Join(dir, "launched-argv.txt")
	if err := os.WriteFile(sliceFile, []byte("[Slice]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policyFile, []byte("agent_oom_score_adjust=-200\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cgroupFile, []byte("0::/user.slice/user-1001.slice/user@1001.service/app.slice/term.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(fakeBin, 0o750); err != nil {
		t.Fatal(err)
	}
	// Fake systemd-run: reject OOMScoreAdjust=-200 (existing manager at 0 floor),
	// accept plain --scope --slice=agent-work.slice, and record the launched argv.
	fakeSystemdRun := `#!/bin/sh
for arg in "$@"; do
  case "$arg" in
    OOMScoreAdjust=-*) exit 1 ;;
  esac
done
for arg in "$@"; do
  if [ "$arg" = "true" ]; then
    exit 0
  fi
done
printf '%s\n' "$*" >"` + markerFile + `"
exit 0
`
	if err := os.WriteFile(filepath.Join(fakeBin, "systemd-run"), []byte(fakeSystemdRun), 0o755); err != nil { //nolint:gosec // executable test fixture
		t.Fatal(err)
	}
	wrapperPath := filepath.Join("..", "..", "..", "scripts", "agent-work-shell")
	res, err := (platform.OSCommandRunner{}).Run(t.Context(), platform.ExecSpec{
		Argv: []string{"/bin/bash", wrapperPath, "-c", "echo hi"},
		Env: []string{
			"PATH=" + fakeBin + ":/usr/bin:/bin",
			"SHELL=/bin/sh",
			"AGENT_WORK_SLICE_FILE=" + sliceFile,
			"AGENT_WORK_POLICY_FILE=" + policyFile,
			"AGENT_WORK_CGROUP_FILE=" + cgroupFile,
		},
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("agent-work-shell failed: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Stderr, "fresh user-manager session") || strings.Contains(res.Stderr, "outside the memory ceiling") {
		t.Fatalf("agent-work-shell stderr = %q, want fresh-session warning without outside-ceiling fallback", res.Stderr)
	}
	launched, err := os.ReadFile(markerFile) //nolint:gosec // temp dir test marker
	if err != nil {
		t.Fatalf("agent-work-shell did not invoke systemd-run fallback scope: %v", err)
	}
	if !strings.Contains(string(launched), "--scope") || !strings.Contains(string(launched), "--slice=agent-work.slice") {
		t.Fatalf("fallback scope argv = %q, want --scope --slice=agent-work.slice", string(launched))
	}
}

// H3 + M1: runner-initiated stop produces authentic KillSourceRunner, and a
// live pressure-monitor error thaws any frozen scope and surfaces a warning.
func TestFix3_H3RunnerStopAndM1MonitorErrorThaws(t *testing.T) {
	t.Parallel()
	cgRoot := realTempDir(t)
	jobsDir := filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service",
		linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName)
	largeDir := filepath.Join(jobsDir, "agent-job-err.scope")
	if err := os.MkdirAll(largeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(largeDir, "memory.current"), []byte("4294967296\n"), 0o600)
	_ = os.WriteFile(filepath.Join(largeDir, "cgroup.freeze"), []byte("0\n"), 0o600)
	pressurePath := filepath.Join(jobsDir, "memory.pressure")
	_ = os.WriteFile(pressurePath, []byte("some avg10=75.00 avg60=50.00 avg300=20.00 total=100\nfull avg10=10.00 avg60=5.00 avg300=2.00 total=10\n"), 0o600)

	policyPath := filepath.Join(realTempDir(t), "resource-limits.conf")
	_ = os.WriteFile(policyPath, linux.RenderResourcePolicyConfig(linux.ResourcePolicyConfig{
		DesktopMemoryLow:         true,
		PressureFreezeLargestJob: true,
		JobMemoryHighBytes:       2 * giB,
		JobMemoryMaxBytes:        3 * giB,
		AgentOOMScoreAdjust:      -200,
		OOMDPressurePercent:      60,
	}), 0o600)

	sink := contracttest.NewFakeSink(16)
	logPath := filepath.Join(realTempDir(t), "runner-stop.jsonl")
	rt := NewJobRuntime(logPath, policyPath, cgRoot, 1001, sink, "run-h3-runner")
	rt.FreezePollInterval = 10 * time.Millisecond
	rt.EventPollInterval = 10 * time.Millisecond
	rt.JournalLines = func(_ context.Context, _ string) ([]string, error) { return nil, nil }

	started := make(chan struct{})
	rt.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			close(started)
			<-ctx.Done()
			return platform.ExecResult{ExitCode: 143}, ctx.Err()
		}),
	}

	stopCh := make(chan string, 1)
	doneCh := make(chan JobRunOutcome, 1)
	errCh := make(chan error, 1)
	go func() {
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName:         "agent-job-err.scope",
			Target:            "agent-01",
			SessionID:         "sess-run",
			MemoryHighBytes:   2 * giB,
			MemoryMaxBytes:    3 * giB,
			RunnerStopTrigger: stopCh,
			Command:           []string{"go", "test", "./..."},
		})
		doneCh <- out
		errCh <- err
	}()

	<-started
	// Wait until the live monitor freezes the scope.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(filepath.Join(largeDir, "cgroup.freeze")); err == nil && strings.TrimSpace(string(raw)) == "1" { //nolint:gosec // temp dir fixture
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Corrupt memory.pressure -> monitor error MUST thaw the frozen scope and surface warning!
	_ = os.WriteFile(pressurePath, []byte("malformed\n"), 0o600)
	deadline = time.Now().Add(2 * time.Second)
	thawed := false
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(filepath.Join(largeDir, "cgroup.freeze")); err == nil && strings.TrimSpace(string(raw)) == "0" { //nolint:gosec // temp dir fixture
			thawed = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !thawed {
		t.Fatalf("frozen scope was not thawed on pressure monitor error")
	}

	// Now trigger authentic runner-initiated stop.
	stopCh <- "stopped by heavy-job runner memory guard"
	out := <-doneCh
	if err := <-errCh; err == nil {
		t.Fatalf("expected freeze monitor error to be surfaced by RunJob, got nil")
	}
	if !out.Killed || out.KillRecord == nil || out.KillRecord.Source != KillSourceRunner {
		t.Fatalf("runner stop outcome = %+v, want KillSourceRunner", out)
	}
	recs, err := rt.Reporter.logger.ReadAll(t.Context())
	if err != nil || len(recs) != 1 || recs[0].Source != KillSourceRunner {
		t.Fatalf("kill log = %+v (%v), want 1 KillSourceRunner record", recs, err)
	}
}
