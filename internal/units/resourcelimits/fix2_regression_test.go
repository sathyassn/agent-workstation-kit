package resourcelimits

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// B2: clean first install with cgroup verification enabled and NO active
// agent-work.slice workload activates slices in Apply and passes Verify while
// explicitly distinguishing pending activation from verified live protection.
func TestFix2_B2CleanInstallVerifyNoActiveWorkloadAndTSK030(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	cgroupRoot := filepath.Join(root, "sys", "fs", "cgroup")
	oomdSt, oomdProv := newFakeOOMDProvider("disabled", "inactive")
	host := &fakeHost{
		osName:     "linux",
		root:       root,
		cgroupRoot: cgroupRoot,
		metrics: HostMetrics{
			AgentUser:         "agent-01",
			AgentUID:          1001,
			TotalRAMBytes:     uint64(59.5 * float64(giB)),
			TotalSwapBytes:    16 * giB,
			CPUCores:          16,
			Role:              RoleDesktop,
			OOMDAvailable:     true,
			UserManagerActive: true,
		},
		researchNote: validResearchNoteFixture(),
		oomdState:    oomdSt,
		oomdProv:     oomdProv,
	}
	u := New(host)
	p, err := u.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Topology: contract.TopologySeparate,
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	summary, err := u.PlanSummary(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: root}, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Verify Apply activated agent-work.slice and agent-work-jobs.slice on the active user manager.
	sawSliceStart := false
	for _, cmd := range ftx.Commands() {
		if slices.Contains(cmd.Argv, "start") && slices.Contains(cmd.Argv, linux.AgentWorkSliceName) && slices.Contains(cmd.Argv, linux.AgentJobsSliceName) {
			sawSliceStart = true
		}
	}
	if !sawSliceStart {
		t.Errorf("Apply did not start %s and %s: commands=%+v", linux.AgentWorkSliceName, linux.AgentJobsSliceName, ftx.Commands())
	}

	// Verify TSK-030 separate-topology hard ceiling drop-in on user-1001.slice was written.
	userSliceCeiling, err := os.ReadFile(filepath.Join(root, UserSliceCeilingDropInPath(1001))) //nolint:gosec // temp dir test root
	if err != nil || !strings.Contains(string(userSliceCeiling), "MemoryMax=") {
		t.Fatalf("missing TSK-030 separate-topology user-1001.slice ceiling drop-in: %q (%v)", userSliceCeiling, err)
	}

	// Populate ancestor and desktop slice cgroups as realised on a clean host,
	// with NO active agent-work.slice workload directory yet.
	seedCgroupV2Root(t, cgroupRoot, "cpu io memory pids")
	userSlice := filepath.Join(cgroupRoot, "user.slice")
	userUIDSlice := filepath.Join(userSlice, "user-1001.slice")
	userService := filepath.Join(userUIDSlice, "user@1001.service")
	for _, pair := range []struct {
		dir string
		val string
	}{
		{userSlice, formatUint(summary.Limits.AncestorMemoryLowBytes) + "\n"},
		{userUIDSlice, formatUint(summary.Limits.AncestorMemoryLowBytes) + "\n"},
		{userService, formatUint(summary.Limits.AncestorMemoryLowBytes) + "\n"},
		{filepath.Join(userService, linux.SessionSliceName), formatUint(summary.Limits.SessionMemoryLowBytes) + "\n"},
		{filepath.Join(userService, linux.AppSliceName), formatUint(summary.Limits.AppMemoryLowBytes) + "\n"},
	} {
		if err := os.MkdirAll(pair.dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pair.dir, "memory.low"), []byte(pair.val), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	res, err := u.Verify(t.Context(), p)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("clean install Verify with no active workload = %+v (%v), want verified", res, err)
	}
	sawPending := false
	for _, ch := range res.Checks {
		if ch.Name == CheckMemoryLowCgroups && strings.Contains(ch.Detail, "pending activation") && strings.Contains(ch.Detail, linux.AgentWorkSliceName) {
			sawPending = true
		}
	}
	if !sawPending {
		t.Errorf("CheckMemoryLowCgroups did not distinguish pending activation for %s: %+v", linux.AgentWorkSliceName, res.Checks)
	}

	// Verify TSK-030 AC-3: user-level slice override and outside-slice agent process are caught when ResourceAdapter is wired.
	adapterRoot := realTempDir(t)
	agentHome := "/home/agent-01"
	overridePath := filepath.Join(adapterRoot, agentHome, ".config", "systemd", "user", "agent-work.slice")
	if err := os.MkdirAll(filepath.Dir(overridePath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overridePath, []byte("[Slice]\nMemoryMax=infinity\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed a fake agent process outside agent-work.slice under /proc/5555.
	procDir := filepath.Join(adapterRoot, "proc", "5555")
	if err := os.MkdirAll(procDir, 0o750); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(procDir, "status"), []byte("Name:\tagent-cli\nUid:\t1001\t1001\t1001\t1001\n"), 0o600)
	_ = os.WriteFile(filepath.Join(procDir, "cgroup"), []byte("0::/user.slice/user-1001.slice/user@1001.service/app.slice/orca_ptys_rogue.scope\n"), 0o600)
	_ = os.WriteFile(filepath.Join(procDir, "comm"), []byte("agent-cli\n"), 0o600)
	_ = os.WriteFile(filepath.Join(procDir, "cmdline"), []byte("agent-cli\x00"), 0o600)

	oomdSt2, oomdProv2 := newFakeOOMDProvider("enabled", "active")
	osHost := NewOSHost("linux",
		WithRoot(root),
		WithCgroupRoot(cgroupRoot),
		WithOfflineChecks(true),
		WithOOMDProvider(oomdProv2),
		WithResourceAdapter(&linux.ResourceAdapter{Root: adapterRoot}),
		WithMetricsReader(func(context.Context) (HostMetrics, error) {
			return HostMetrics{
				AgentUser:         "agent-01",
				AgentUID:          1001,
				AgentHome:         agentHome,
				TotalRAMBytes:     uint64(59.5 * float64(giB)),
				TotalSwapBytes:    16 * giB,
				CPUCores:          16,
				Role:              RoleDesktop,
				OOMDAvailable:     true,
				OOMDEnabled:       oomdSt2.enabled == "enabled",
				OOMDActive:        oomdSt2.active == "active",
				UserManagerActive: true,
			}, nil
		}),
	)
	uAdapter := New(osHost)
	p2, err := uAdapter.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Plan with ResourceAdapter: %v", err)
	}
	resAdapter, err := uAdapter.Verify(t.Context(), p2)
	if err != nil || resAdapter.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify with user override + outside process = %+v (%v), want OutcomeFailed", resAdapter, err)
	}
	var sawOverrideCheck, sawPlacementCheck bool
	for _, ch := range resAdapter.Checks {
		if ch.Name == CheckUserOverrides && !ch.OK {
			sawOverrideCheck = true
		}
		if ch.Name == CheckProcessPlacement && !ch.OK {
			sawPlacementCheck = true
		}
	}
	if !sawOverrideCheck || !sawPlacementCheck {
		t.Errorf("expected both CheckUserOverrides and CheckProcessPlacement failures, got %+v", resAdapter.Checks)
	}
}

// B3: root-owned OOMScoreAdjust floor on user@<uid>.service, transient session
// service launcher (never unprivileged choom -n -200), and agentctl-session +
// agent-work-shell wiring.
func TestFix2_B3AgentctlSessionAndUnprivilegedSessionFloor(t *testing.T) {
	t.Parallel()
	argv, err := linux.SessionScopeArgv("/usr/bin/systemd-run", linux.SessionScopeSpec{
		UnitName:       "agent-session-1.service",
		OOMScoreAdjust: -200,
		Command:        []string{"/bin/sh", "-c", "true"},
	})
	if err != nil {
		t.Fatalf("SessionScopeArgv: %v", err)
	}
	joined := strings.Join(argv, " ")
	if strings.Contains(joined, "choom -n -200") || slices.Contains(argv, "--scope") {
		t.Fatalf("SessionScopeArgv must launch a transient .service without unprivileged choom -n -200: %v", argv)
	}
	for _, want := range []string{"--slice=agent-work.slice", "OOMPolicy=continue", "ManagedOOMPreference=avoid", "OOMScoreAdjust=-200"} {
		if !slices.Contains(argv, want) {
			t.Errorf("SessionScopeArgv missing %q: %v", want, argv)
		}
	}

	for _, rel := range []string{
		filepath.Join("..", "..", "..", "agentctl", "agentctl-session"),
		filepath.Join("..", "..", "..", "scripts", "agent-work-shell"),
	} {
		raw, err := os.ReadFile(rel) //nolint:gosec // repo script verification test
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		for _, want := range []string{"OOMPolicy=continue", "ManagedOOMPreference=avoid", "OOMScoreAdjust="} {
			if !strings.Contains(text, want) {
				t.Errorf("%s missing %q", rel, want)
			}
		}
	}
}

// H1: AC-2 works on both 4 KiB pages (x86_64 / arm64-4k) and 64 KiB pages
// (arm64-64k, where kernel rounding produces 3435921408 vs 3435970560).
func TestFix2_H1MemoryLowBoth4KiBAnd64KiBPageSizes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		pageSize    uint64
		wantSession uint64
		wantApp     uint64
	}{
		{name: "4KiB", pageSize: 4096, wantSession: 3435970560, wantApp: 5153959936},
		{name: "64KiB_arm64", pageSize: 65536, wantSession: 3435921408, wantApp: 5153947648},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lim, err := ComputeLimits(SizingInputs{
				TotalRAMBytes: uint64(59.5 * float64(giB)),
				PageSize:      tc.pageSize,
				CPUCores:      16,
				Role:          RoleDesktop,
			})
			if err != nil {
				t.Fatalf("ComputeLimits(%s): %v", tc.name, err)
			}
			if lim.SessionMemoryLowBytes != tc.wantSession {
				t.Fatalf("SessionMemoryLowBytes = %d, want %d", lim.SessionMemoryLowBytes, tc.wantSession)
			}
			if lim.AppMemoryLowBytes != tc.wantApp {
				t.Fatalf("AppMemoryLowBytes = %d, want %d", lim.AppMemoryLowBytes, tc.wantApp)
			}
			if lim.SessionMemoryLowBytes%tc.pageSize != 0 || lim.AppMemoryLowBytes%tc.pageSize != 0 {
				t.Fatalf("MemoryLow values not aligned to %d bytes", tc.pageSize)
			}

			root := realTempDir(t)
			cgroupRoot := filepath.Join(root, "sys", "fs", "cgroup")
			populateFakeMemoryLowCgroups(t, cgroupRoot, 1001, lim)

			oomdSt, oomdProv := newFakeOOMDProvider("enabled", "active")
			host := NewOSHost("linux",
				WithRoot(root),
				WithCgroupRoot(cgroupRoot),
				WithOfflineChecks(true),
				WithPageSize(tc.pageSize),
				WithOOMDProvider(oomdProv),
				WithMetricsReader(func(context.Context) (HostMetrics, error) {
					return HostMetrics{
						AgentUser:         "agent-01",
						AgentUID:          1001,
						TotalRAMBytes:     uint64(59.5 * float64(giB)),
						TotalSwapBytes:    16 * giB,
						CPUCores:          16,
						Role:              RoleDesktop,
						OOMDAvailable:     true,
						OOMDEnabled:       oomdSt.enabled == "enabled",
						OOMDActive:        oomdSt.active == "active",
						UserManagerActive: true,
					}, nil
				}),
			)
			u := New(host)
			p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
			if err != nil {
				t.Fatalf("Plan(%s): %v", tc.name, err)
			}
			desc, err := u.Describe(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			ftx := contracttest.NewFakeTx(desc, nil)
			if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: root}, p); err != nil {
				t.Fatalf("Apply(%s): %v", tc.name, err)
			}
			res, err := u.Verify(t.Context(), p)
			if err != nil || res.Outcome != contract.OutcomeVerified {
				t.Fatalf("Verify(%s) = %+v (%v), want verified", tc.name, res, err)
			}
		})
	}
}

// H2: default OSHost discovers vendor oomd drop-ins automatically AND Verify
// catches both conflicting later drop-ins and live systemctl show overrides.
func TestFix2_H2DefaultVendorDiscoveryAndConflictingDropInDetection(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	cgroupRoot := filepath.Join(root, "sys", "fs", "cgroup")
	vendorUserSvc := filepath.Join(root, "usr", "lib", "systemd", "system", "user@.service.d", "10-oomd-user-service-defaults.conf")
	vendorRootSlice := filepath.Join(root, "usr", "lib", "systemd", "system", "-.slice.d", "10-oomd-root-slice-defaults.conf")
	for p, body := range map[string]string{
		vendorUserSvc:   "[Service]\nManagedOOMMemoryPressure=kill\n",
		vendorRootSlice: "[Slice]\nManagedOOMSwap=kill\n",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil { //nolint:gosec // synthetic vendor drop-in fixture
			t.Fatal(err)
		}
	}

	oomdSt, oomdProv := newFakeOOMDProvider("disabled", "inactive")
	// Notice: NO WithVendorOOMDDropIns() option — default discovery MUST find both vendor drop-ins!
	host := NewOSHost("linux",
		WithRoot(root),
		WithCgroupRoot(cgroupRoot),
		WithOfflineChecks(true),
		WithOOMDProvider(oomdProv),
		WithMetricsReader(func(context.Context) (HostMetrics, error) {
			oomdSt.mu.Lock()
			en := oomdSt.enabled == "enabled"
			ac := oomdSt.active == "active"
			oomdSt.mu.Unlock()
			return HostMetrics{
				AgentUser:         "agent-01",
				AgentUID:          1001,
				TotalRAMBytes:     uint64(59.5 * float64(giB)),
				TotalSwapBytes:    16 * giB,
				CPUCores:          16,
				Role:              RoleDesktop,
				OOMDAvailable:     true,
				OOMDEnabled:       en,
				OOMDActive:        ac,
				UserManagerActive: true,
			}, nil
		}),
	)
	gotVendor := host.VendorOOMDDropIns()
	if len(gotVendor) != 2 {
		t.Fatalf("default OSHost.VendorOOMDDropIns() = %+v, want 2 discovered drop-ins", gotVendor)
	}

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
	summary, _ := u.PlanSummary(p.ID)
	populateFakeMemoryLowCgroups(t, cgroupRoot, 1001, summary.Limits)

	// Clean effective state passes Verify.
	resOK, err := u.Verify(t.Context(), p)
	if err != nil || resOK.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify clean = %+v (%v), want verified", resOK, err)
	}

	// Add a higher-priority conflicting drop-in re-enabling broad kills on user@.service:
	// Verify MUST fail CheckOOMDTargeting even though managed files are unchanged!
	conflictDropIn := filepath.Join(root, "etc", "systemd", "system", "user@.service.d", "99-broad-kill.conf")
	if err := os.WriteFile(conflictDropIn, []byte("[Service]\nManagedOOMMemoryPressure=kill\n"), 0o644); err != nil { //nolint:gosec // synthetic drop-in fixture
		t.Fatal(err)
	}
	resConflict, err := u.Verify(t.Context(), p)
	if err != nil || resConflict.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify with conflicting 99-broad-kill.conf = %+v (%v), want OutcomeFailed", resConflict, err)
	}
	if err := os.Remove(conflictDropIn); err != nil {
		t.Fatal(err)
	}

	// Also verify live systemctl show runner reporting broad kill fails CheckOOMDTargeting.
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o750); err != nil {
		t.Fatal(err)
	}
	hostLiveConflict := NewOSHost("linux",
		WithRoot(root),
		WithCgroupRoot(cgroupRoot),
		WithOOMDProvider(oomdProv),
		WithCommandRunner(makeLiveSystemctlRunner(summary.Limits, 1001, "cpu io memory pids", nil, map[string]string{
			"-.slice": "ManagedOOMMemoryPressure=auto\nManagedOOMSwap=kill\n",
		}, "")),
		WithMetricsReader(host.metricsReader),
	)
	uLive := New(hostLiveConflict)
	staged := contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}}
	pStaged := p
	pStaged.StagedInputs = &staged
	resLiveFail, err := uLive.Verify(t.Context(), pStaged)
	if err != nil || resLiveFail.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify with live systemctl show -.slice ManagedOOMSwap=kill = %+v (%v), want OutcomeFailed", resLiveFail, err)
	}
}

// H3: production callers JobRuntime (Linux) and DarwinPressureMonitor (macOS)
// connect real launch metadata and event sources to BOTH 0600 KillLogger and
// contract.Sink.
func TestFix2_H3ProductionCallersLinuxJobRuntimeAndDarwinMonitor(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 21, 0, 0, 0, time.UTC)

	// 1. Linux JobRuntime: RunJob launches scope, correlates systemd-oomd journal line,
	//    writes 0600 JSONL kill log, and surfaces warning to contract.Sink.
	linuxLog := filepath.Join(realTempDir(t), "linux-kills.jsonl")
	linuxSink := contracttest.NewFakeSink(16)
	rt := NewJobRuntime(linuxLog, "", realTempDir(t), 1001, linuxSink, "run-rt-linux")
	rt.Now = func() time.Time { return now }
	rt.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			return platform.ExecResult{ExitCode: 137}, nil
		}),
	}
	rt.JournalLines = func(_ context.Context, scopeName string) ([]string, error) {
		return []string{
			"systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 71.20% > 60.00% for > 20s",
		}, nil
	}
	out, err := rt.RunJob(t.Context(), JobRunRequest{
		ScopeName:       "agent-job-rt-9.scope",
		Target:          "agent-01",
		SessionID:       "sess-rt-1",
		MemoryHighBytes: 4 * giB,
		MemoryMaxBytes:  5 * giB,
		Command:         []string{"go", "test", "-race", "./..."},
	})
	if err != nil || !out.Killed || out.KillRecord == nil {
		t.Fatalf("JobRuntime.RunJob = (%+v, %v), want killed=true", out, err)
	}
	if out.KillRecord.Source != KillSourceOOMD || out.KillRecord.Command != "go test" || out.KillRecord.ResumeCommand != "agentctl attach agent-01 sess-rt-1" {
		t.Fatalf("unexpected Linux JobRuntime record: %+v", out.KillRecord)
	}
	if recs, err := rt.Reporter.logger.ReadAll(t.Context()); err != nil || len(recs) != 1 {
		t.Fatalf("Linux kill log records = %+v (%v), want 1", recs, err)
	}
	if evs := linuxSink.Events(); len(evs) != 1 || !strings.Contains(evs[0].Text, "agentctl attach agent-01 sess-rt-1") {
		t.Fatalf("Linux sink events = %+v, want 1 warning with resume command", evs)
	}

	// Also exercise ProcessJournalStream through JobRuntime.
	rt.Reporter.RegisterJob(linux.JobMetadata{
		Scope:         "agent-job-stream-2.scope",
		Command:       "cargo build --release",
		SessionID:     "sess-rt-2",
		ResumeCommand: "agentctl attach agent-01 sess-rt-2",
	})
	stream := bytes.NewBufferString("systemd[4523]: agent-job-stream-2.scope: The kernel OOM killer killed some processes in this unit.\n")
	streamRecs, err := rt.ProcessJournalStream(t.Context(), stream)
	if err != nil || len(streamRecs) != 1 || streamRecs[0].Source != KillSourceKernelOOM || streamRecs[0].Command != "cargo build" {
		t.Fatalf("ProcessJournalStream = (%+v, %v), want 1 kernel-oom cargo build record", streamRecs, err)
	}

	// 2. macOS DarwinPressureMonitor: wires SysctlPressureSource + SignalJobStopper + KillReporter.
	macLog := filepath.Join(realTempDir(t), "darwin-kills.jsonl")
	macSink := contracttest.NewFakeSink(16)
	var signalled []unix.Signal
	src := darwin.SysctlPressureSource{
		SysctlBin: "/usr/sbin/sysctl",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
			return platform.ExecResult{ExitCode: 0, Stdout: "4\n"}, nil // 4 = critical
		}),
	}
	alive := true
	stopper := darwin.SignalJobStopper{
		GracePeriod: 10 * time.Millisecond,
		Lookup: fakeDarwinProcessLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
			if !alive || pid != 99123 {
				return darwin.ProcessIdentity{}, false, nil
			}
			return darwin.ProcessIdentity{
				PID:       99123,
				StartedAt: now.Add(-time.Minute),
				Command:   "xcodebuild test -scheme App",
			}, true, nil
		}),
		Signal: func(_ int, sig unix.Signal) error {
			signalled = append(signalled, sig)
			if sig == unix.SIGTERM {
				alive = false
			}
			return nil
		},
	}
	mon := NewDarwinPressureMonitor(src, stopper, macLog, macSink, "run-rt-darwin")
	mon.Runner.Now = func() time.Time { return now }
	dec, err := mon.Admit(t.Context())
	if err != nil || dec.Admitted || dec.Level != darwin.PressureCritical {
		t.Fatalf("DarwinPressureMonitor.Admit = (%+v, %v), want critical not admitted", dec, err)
	}
	macRec, macNotice, err := mon.CheckAndEnforce(t.Context(), []darwin.TrackedJob{
		{
			JobID:         "dev.agent-workstation-kit.job.mac-7",
			Command:       "xcodebuild test -scheme App",
			PID:           99123,
			StartedAt:     now.Add(-time.Minute),
			SessionID:     "sess-mac-7",
			ResumeCommand: "orca resume sess-mac-7",
		},
	})
	if err != nil || macRec == nil || len(signalled) != 1 || signalled[0] != unix.SIGTERM {
		t.Fatalf("DarwinPressureMonitor.CheckAndEnforce = (%+v, %q, %v, signalled=%v)", macRec, macNotice, err, signalled)
	}
	if recs, err := mon.Reporter.logger.ReadAll(t.Context()); err != nil || len(recs) != 1 || recs[0].Command != "xcodebuild test" {
		t.Fatalf("Darwin kill log records = %+v (%v)", recs, err)
	}
	if evs := macSink.Events(); len(evs) != 1 || !strings.Contains(evs[0].Text, "orca resume sess-mac-7") {
		t.Fatalf("Darwin sink events = %+v, want 1 warning with resume command", evs)
	}
}

// H4: Revert refuses dropped OS-protected #xattr: entries and refuses restoring
// captured xattrs/ACLs when the transaction lacks metadata-preserving restore,
// with zero disk mutations.
func TestFix2_H4RevertRefusesDroppedXattrReceipt(t *testing.T) {
	t.Parallel()
	host := newTestLinuxHost(t)
	u := New(host)
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rcpt := contract.Receipt{
		RunID:   "run-xattr-1",
		Unit:    u.ID(),
		Outcome: contract.OutcomeVerified,
		Changes: []contract.AppliedChange{
			{Change: contract.Change{Target: PathSessionLowDropIn + "#xattr:com.apple.provenance", Action: contract.ActionRemove}},
		},
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := u.Revert(t.Context(), &diskSyncTx{FakeTx: ftx, root: host.root}, rcpt); !errors.Is(err, ErrBackupMissing) {
		t.Fatalf("Revert on #xattr: entry = %v, want ErrBackupMissing", err)
	}
}

// H5: safe command summaries keep `curl --user name:VALUE` out of both JSON
// logs and event text/data, and directory-descriptor walks refuse symlinked
// ancestors above an existing directory before any mkdir/chmod occurs.
func TestFix2_H5SafeCommandSummaryAndLinkedAncestorNoFollow(t *testing.T) {
	t.Parallel()
	logPath := filepath.Join(realTempDir(t), "kills.jsonl")
	logger := NewKillLogger(logPath)
	sink := contracttest.NewFakeSink(8)
	pair := "user01" + ":" + "SuperSecretPass99"
	target := "https://example.invalid/api"
	rec := KillRecord{
		Timestamp:     time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC),
		Platform:      "linux",
		Source:        KillSourceOOMD,
		Scope:         "agent-job-curl.scope",
		Command:       "curl --user " + pair + " " + target,
		ResumeCommand: "agentctl attach agent-01 sess-1",
		Reason:        "killed by systemd-oomd",
	}
	if err := logger.Log(t.Context(), rec); err != nil {
		t.Fatalf("Log: %v", err)
	}
	rawDisk, err := os.ReadFile(logPath) //nolint:gosec // temp dir kill log
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawDisk), "SuperSecretPass99") || strings.Contains(string(rawDisk), "user01:") || !strings.Contains(string(rawDisk), `"command":"curl"`) {
		t.Errorf("JSON kill log leaked credential or lacked safe summary: %s", rawDisk)
	}
	notice := SurfaceKill(rec, sink, "run-h5-1")
	if strings.Contains(notice, "SuperSecretPass99") || strings.Contains(notice, "user01:") {
		t.Errorf("surfaced notice leaked curl --user credential: %s", notice)
	}
	for _, ev := range sink.Events() {
		if strings.Contains(ev.Text, "SuperSecretPass99") || strings.Contains(ev.Data[contract.DataArgv0], "SuperSecretPass99") || ev.Data[contract.DataArgv0] != "curl" {
			t.Errorf("event leaked credential or wrong argv0 summary: %+v", ev)
		}
	}

	// Linked ancestor above an existing directory must fail BEFORE any mutation.
	base := realTempDir(t)
	outside := filepath.Join(base, "outside")
	outsideExisting := filepath.Join(outside, "existing")
	if err := os.MkdirAll(outsideExisting, 0o750); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(outside, linkDir); err != nil {
		t.Fatal(err)
	}
	nestedThroughLink := filepath.Join(linkDir, "existing", "created-through-link", "kills.jsonl")
	if err := NewKillLogger(nestedThroughLink).Log(t.Context(), rec); err == nil {
		t.Errorf("KillLogger.Log succeeded through symlinked ancestor above existing dir")
	}
	if _, err := os.Lstat(filepath.Join(outsideExisting, "created-through-link")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ensureDirNoFollowFromRoot created directory through symlinked ancestor!")
	}

	hostRoot := filepath.Join(base, "hostroot")
	if err := os.MkdirAll(hostRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(hostRoot, "etc")); err != nil {
		t.Fatal(err)
	}
	h := NewOSHost("linux", WithRoot(hostRoot))
	if err := h.EnsureDir(t.Context(), "/etc/existing/created-by-host", 0o755); err == nil {
		t.Errorf("OSHost.EnsureDir succeeded through symlinked ancestor!")
	}
	if _, err := os.Lstat(filepath.Join(outsideExisting, "created-by-host")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("OSHost.EnsureDir created directory through symlinked ancestor above existing dir!")
	}
}

// M1: PressureFreezeController reads saved opt-in from resource-limits.conf,
// freezes the largest job scope under high memory.pressure, and thaws on recovery.
func TestFix2_M1PolicyDrivenPressureFreezeAndThawRecovery(t *testing.T) {
	t.Parallel()
	host := newTestLinuxHost(t)
	u := New(host)
	pOn, err := u.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config:   map[contract.ConfigKey]string{ConfigPressureFreeze: "true"},
	})
	if err != nil {
		t.Fatalf("Plan freeze=true: %v", err)
	}
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: host.root}, pOn); err != nil {
		t.Fatalf("Apply freeze=true: %v", err)
	}

	jobsDir := realTempDir(t)
	setupScope := func(name, mem string) string {
		t.Helper()
		dir := filepath.Join(jobsDir, name)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, "memory.current"), []byte(mem+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, "cgroup.freeze"), []byte("0\n"), 0o600)
		return dir
	}
	smallDir := setupScope("agent-job-small.scope", "1073741824")
	largeDir := setupScope("agent-job-large.scope", "8589934592")
	pressureFile := filepath.Join(jobsDir, "memory.pressure")

	policyPath := filepath.Join(host.root, PathResourcePolicyConf)
	ctrl, err := linux.NewPressureFreezeControllerFromPolicy(policyPath, jobsDir)
	if err != nil {
		t.Fatalf("NewPressureFreezeControllerFromPolicy: %v", err)
	}

	// Normal pressure -> no freeze.
	_ = os.WriteFile(pressureFile, []byte("some avg10=5.00 avg60=4.00 avg300=2.00 total=100\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"), 0o600)
	if act, scope, err := ctrl.Reconcile(t.Context()); err != nil || act != linux.FreezeActionNone || scope != "" {
		t.Fatalf("Reconcile normal = (%q, %q, %v)", act, scope, err)
	}

	// High pressure (>= 60%) -> freezes largest job scope only.
	_ = os.WriteFile(pressureFile, []byte("some avg10=72.50 avg60=45.00 avg300=20.00 total=5000\nfull avg10=30.00 avg60=10.00 avg300=5.00 total=1000\n"), 0o600)
	if act, scope, err := ctrl.Reconcile(t.Context()); err != nil || act != linux.FreezeActionFrozen || scope != "agent-job-large.scope" {
		t.Fatalf("Reconcile high = (%q, %q, %v), want frozen agent-job-large.scope", act, scope, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(largeDir, "cgroup.freeze")); strings.TrimSpace(string(raw)) != "1" { //nolint:gosec // temp dir fixture
		t.Fatalf("large scope cgroup.freeze = %q, want 1", raw)
	}
	if raw, _ := os.ReadFile(filepath.Join(smallDir, "cgroup.freeze")); strings.TrimSpace(string(raw)) != "0" { //nolint:gosec // temp dir fixture
		t.Fatalf("small scope cgroup.freeze = %q, want 0", raw)
	}

	// Pressure recovers (<= 30%) -> thaws frozen job scope.
	_ = os.WriteFile(pressureFile, []byte("some avg10=12.00 avg60=20.00 avg300=15.00 total=5200\nfull avg10=0.00 avg60=2.00 avg300=1.00 total=1000\n"), 0o600)
	if act, scope, err := ctrl.Reconcile(t.Context()); err != nil || act != linux.FreezeActionThawed || scope != "agent-job-large.scope" {
		t.Fatalf("Reconcile recovery = (%q, %q, %v), want thawed agent-job-large.scope", act, scope, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(largeDir, "cgroup.freeze")); strings.TrimSpace(string(raw)) != "0" { //nolint:gosec // temp dir fixture
		t.Fatalf("large scope cgroup.freeze after thaw = %q, want 0", raw)
	}
}

// M2: SampleDoctorBaseline writes to OSHost's default baseline store path, and
// a default OSHost (WITHOUT WithBaselinePath) reads it automatically in Plan.
func TestFix2_M2DoctorSampleFeedsDefaultOSHostPlan(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	cgroupRoot := filepath.Join(root, "sys", "fs", "cgroup")
	for rel, body := range map[string]string{
		"system.slice": "anon 2147483648\nfile 10737418240\nkernel 536870912\n", // 2.5 GiB non-reclaimable
		"user.slice":   "anon 8589934592\nfile 10737418240\nkernel 536870912\n", // 8.5 GiB total user
		"user.slice/user-1001.slice/user@1001.service/agent.slice": "anon 3758096384\nfile 4294967296\nkernel 536870912\n", // 4.0 GiB agent (subtracted -> 7.0 GiB non-agent)
	} {
		dir := filepath.Join(cgroupRoot, rel)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "memory.stat"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Default OSHost without WithBaselinePath derives root + DefaultBaselineStoreRelPath.
	host := NewOSHost("linux",
		WithRoot(root),
		WithCgroupRoot(cgroupRoot),
		WithMetricsReader(func(context.Context) (HostMetrics, error) {
			return HostMetrics{
				AgentUser:     "agent-01",
				AgentUID:      1001,
				TotalRAMBytes: 64 * giB,
				CPUCores:      16,
				Role:          RoleDesktop,
			}, nil
		}),
	)
	if host.BaselinePath() != filepath.Join(root, DefaultBaselineStoreRelPath) {
		t.Fatalf("default OSHost.BaselinePath() = %q, want %q", host.BaselinePath(), filepath.Join(root, DefaultBaselineStoreRelPath))
	}

	// Record samples through the production SampleDoctorBaseline entry point.
	for range 20 {
		sample, err := SampleDoctorBaseline(t.Context(), DoctorBaselineOptions{
			OS:         "linux",
			StorePath:  host.BaselinePath(),
			CgroupRoot: cgroupRoot,
			AgentUID:   1001,
		})
		if err != nil {
			t.Fatalf("SampleDoctorBaseline: %v", err)
		}
		if sample.Bytes != 7*giB {
			t.Fatalf("SampleDoctorBaseline = %d, want 7 GiB", sample.Bytes)
		}
	}

	// Plan automatically reads the doctor's baseline store: 7 GiB * 1.5 = 10.5 GiB (> 8 GiB desktop default).
	u := New(host)
	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	sum, err := u.PlanSummary(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantFixed := (7 * giB * 3) / 2 // 10.5 GiB
	if sum.Limits.FixedReserveBytes != wantFixed || sum.Limits.FixedReserveSource != SourceMeasuredP95 {
		t.Fatalf("Plan fixed reserve = %d (%s), want %d (%s)",
			sum.Limits.FixedReserveBytes, sum.Limits.FixedReserveSource, wantFixed, SourceMeasuredP95)
	}
}

type fakeDarwinProcessLookup func(ctx context.Context, pid int) (darwin.ProcessIdentity, bool, error)

func (f fakeDarwinProcessLookup) Lookup(ctx context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
	return f(ctx, pid)
}
