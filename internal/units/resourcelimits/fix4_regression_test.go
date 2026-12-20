package resourcelimits

import (
	"bytes"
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

// TestFix4_H2LiveUserManagerStateAndProbeErrors proves TSK-045 H2:
//  1. A plan created while user@<uid>.service is inactive still catches live
//     user-manager oomd and effective-limit regressions once user@<uid>.service
//     starts (Verify resolves live manager activity instead of reading stale
//     b.metrics.UserManagerActive).
//  2. A probe failure on `systemctl is-active` FAILS Verify rather than being
//     silently treated as genuine inactivity ("pending user-manager activation").
//  3. A genuinely inactive user@<uid>.service (`inactive`, exit 3) still passes
//     with "pending user-manager activation".
//  4. Apply refuses a plan whose UserManagerActive drifted since Plan.
func TestFix4_H2LiveUserManagerStateAndProbeErrors(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o750); err != nil {
		t.Fatal(err)
	}
	cgroupRoot := realTempDir(t)
	seedCgroupV2Root(t, cgroupRoot, "cpu memory pids")

	lim, err := ComputeLimits(SizingInputs{
		TotalRAMBytes:  64 * giB,
		TotalSwapBytes: 16 * giB,
		CPUCores:       16,
		Role:           RoleDesktop,
	})
	if err != nil {
		t.Fatal(err)
	}
	populateFakeMemoryLowCgroups(t, cgroupRoot, 1001, lim)

	oomdSt, oomdProv := newFakeOOMDProvider("disabled", "inactive")
	userMgrMetricActive := false
	metricsFn := func(context.Context) (HostMetrics, error) {
		return HostMetrics{
			AgentUser:         "agent-01",
			AgentUID:          1001,
			TotalRAMBytes:     64 * giB,
			TotalSwapBytes:    16 * giB,
			CPUCores:          16,
			Role:              RoleDesktop,
			OOMDAvailable:     true,
			OOMDEnabled:       oomdSt.enabled == "enabled",
			OOMDActive:        oomdSt.active == "active",
			UserManagerActive: userMgrMetricActive,
		}, nil
	}

	// Mutable systemctl runner so we can transition user@1001.service across states
	// AFTER planning and applying while inactive.
	userSvcState := "inactive"
	userSvcExit := 3
	userSvcStderr := ""
	var userSvcErr error
	workOverrides := map[string]map[string]string{}
	oomdOverrides := map[string]string{}

	makeDynamicRunner := func() platform.CommandRunner {
		return fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if slices.Contains(spec.Argv, "is-active") {
				if userSvcErr != nil {
					return platform.ExecResult{}, userSvcErr
				}
				return platform.ExecResult{ExitCode: userSvcExit, Stdout: userSvcState + "\n", Stderr: userSvcStderr}, nil
			}
			base := makeLiveSystemctlRunner(lim, 1001, "cpu io memory pids", workOverrides, oomdOverrides, "")
			return base.Run(ctx, spec)
		})
	}

	host := NewOSHost("linux",
		WithRoot(root),
		WithCgroupRoot(cgroupRoot),
		WithOOMDProvider(oomdProv),
		WithCommandRunner(makeDynamicRunner()),
		WithMetricsReader(metricsFn),
	)
	u := New(host)

	// Plan and Apply while user@1001.service is inactive (UserManagerActive=false).
	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Plan(inactive): %v", err)
	}
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: root}, p); err != nil {
		t.Fatalf("Apply(inactive): %v", err)
	}

	// 1. Genuinely inactive user manager -> passes with pending user-manager activation.
	resInactive, err := u.Verify(t.Context(), p)
	if err != nil || resInactive.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify(genuinely inactive) = %+v (%v), want OutcomeVerified", resInactive, err)
	}
	sawPending := false
	for _, ch := range resInactive.Checks {
		if ch.Name == CheckEffectiveLimits && strings.Contains(ch.Detail, "pending user-manager activation") {
			sawPending = true
		}
	}
	if !sawPending {
		t.Fatalf("Verify(genuinely inactive) missing pending detail: %+v", resInactive.Checks)
	}

	// 2. Now user@1001.service starts AFTER plan/apply, AND has both a broad
	//    agent-work.slice oomd kill AND a lifted MemoryMax=infinity ceiling!
	//    Verify MUST catch BOTH even though cached plan p had UserManagerActive=false!
	userSvcState = "active"
	userSvcExit = 0
	oomdOverrides = map[string]string{
		linux.AgentWorkSliceName: "ManagedOOMMemoryPressure=kill\nManagedOOMSwap=auto\n",
	}
	workOverrides = map[string]map[string]string{
		linux.AgentWorkSliceName: {"MemoryMax": "infinity"},
	}
	resActiveBroken, err := u.Verify(t.Context(), p)
	if err != nil || resActiveBroken.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify(activated with broken oomd+limits) = %+v (%v), want OutcomeFailed", resActiveBroken, err)
	}
	var oomdFailed, limitsFailed bool
	for _, ch := range resActiveBroken.Checks {
		if ch.Name == CheckOOMDTargeting && !ch.OK {
			oomdFailed = true
		}
		if ch.Name == CheckEffectiveLimits && !ch.OK && strings.Contains(ch.Detail, "MemoryMax") {
			limitsFailed = true
		}
	}
	if !oomdFailed || !limitsFailed {
		t.Fatalf("Verify(activated with broken oomd+limits) did not fail both checks (oomdFailed=%v limitsFailed=%v): %+v",
			oomdFailed, limitsFailed, resActiveBroken.Checks)
	}

	// 3. Probe error on `systemctl is-active` MUST fail Verify (never silently
	//    treated as genuine inactivity / pending!).
	oomdOverrides = map[string]string{}
	workOverrides = map[string]map[string]string{}
	userSvcErr = errors.New("dbus connection refused")
	resProbeErr, err := u.Verify(t.Context(), p)
	if err != nil || resProbeErr.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify(probe error) = %+v (%v), want OutcomeFailed", resProbeErr, err)
	}
	oomdFailed, limitsFailed = false, false
	for _, ch := range resProbeErr.Checks {
		if ch.Name == CheckOOMDTargeting && !ch.OK && strings.Contains(ch.Detail, "probe user@1001.service") {
			oomdFailed = true
		}
		if ch.Name == CheckEffectiveLimits && !ch.OK && strings.Contains(ch.Detail, "probe user@1001.service") {
			limitsFailed = true
		}
	}
	if !oomdFailed || !limitsFailed {
		t.Fatalf("Verify(probe error) must fail both oomd and effective limits checks: %+v", resProbeErr.Checks)
	}

	// 4. Plan drift check: UserManagerActive toggling between Plan and Apply
	//    causes Apply to refuse with ErrPlanDrifted.
	userSvcErr = nil
	userMgrMetricActive = false
	root2 := realTempDir(t)
	if err := os.MkdirAll(filepath.Join(root2, "proc"), 0o750); err != nil {
		t.Fatal(err)
	}
	oomdSt2, oomdProv2 := newFakeOOMDProvider("enabled", "active")
	host2 := NewOSHost("linux",
		WithRoot(root2),
		WithCgroupRoot(cgroupRoot),
		WithOOMDProvider(oomdProv2),
		WithCommandRunner(makeDynamicRunner()),
		WithMetricsReader(func(context.Context) (HostMetrics, error) {
			return HostMetrics{
				AgentUser:         "agent-01",
				AgentUID:          1001,
				TotalRAMBytes:     64 * giB,
				TotalSwapBytes:    16 * giB,
				CPUCores:          16,
				Role:              RoleDesktop,
				OOMDAvailable:     true,
				OOMDEnabled:       oomdSt2.enabled == "enabled",
				OOMDActive:        oomdSt2.active == "active",
				UserManagerActive: userMgrMetricActive,
			}, nil
		}),
	)
	u2 := New(host2)
	p2, err := u2.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Plan2: %v", err)
	}
	userMgrMetricActive = true // drifted before Apply!
	desc2, _ := u2.Describe(t.Context())
	ftx2 := contracttest.NewFakeTx(desc2, nil)
	if err := u2.Apply(t.Context(), &diskSyncTx{FakeTx: ftx2, root: root2}, p2); !errors.Is(err, ErrPlanDrifted) {
		t.Fatalf("Apply after UserManagerActive drift = %v, want ErrPlanDrifted", err)
	}
}

// TestFix4_H3CursorBoundJournalAndImmediateScopeRemoval proves TSK-045 H3:
//  1. Reusing the same scope name after an earlier historical kill passes
//     --after-cursor (bound to this launch) and NEVER attributes historical
//     kills to a later exit-0 or plain-exit-137 run.
//  2. System-wide oomd/kernel lines naming the same .scope under ANOTHER
//     account (user-2002.slice) are rejected.
//  3. Inaccessible journal (non-zero journalctl exit) surfaces a warning on
//     contract.Sink and returns an error on non-zero job exit instead of
//     silently discarding it.
//  4. Immediate 0ms scope removal at the default poll interval retains kernel
//     OOM counters via the held memory.events fd.
func TestFix4_H3CursorBoundJournalAndImmediateScopeRemoval(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-reused.scope"

	// 1. Reused scope name after historical OOM kill: launch 2 exits 0 and
	//    launch 3 gets plain exit 137 -> ZERO false kills!
	var sawAfterCursor []string
	historicalLine := "systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 80% > 60%\n"
	sink := contracttest.NewFakeSink(16)
	logPath := filepath.Join(realTempDir(t), "reused.jsonl")
	rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-h3-reused")
	exitCode := 0
	rt.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			if strings.HasSuffix(spec.Argv[0], "journalctl") {
				joined := strings.Join(spec.Argv, " ")
				if strings.Contains(joined, "--show-cursor") {
					return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=launch-cursor-1\n"}, nil
				}
				if strings.Contains(joined, "--after-cursor=s=launch-cursor-1") {
					sawAfterCursor = append(sawAfterCursor, joined)
					// Historical kill was BEFORE cursor, so post-cursor query is empty.
					return platform.ExecResult{ExitCode: 0, Stdout: "-- No entries --\n"}, nil
				}
				// Unbounded query would erroneously return the historical kill!
				return platform.ExecResult{ExitCode: 0, Stdout: historicalLine}, nil
			}
			return platform.ExecResult{ExitCode: exitCode}, nil
		}),
	}
	out0, err := rt.RunJob(t.Context(), JobRunRequest{
		ScopeName: scopeName, Target: "agent-01", SessionID: "s1",
		MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
	})
	if err != nil || out0.Killed {
		t.Fatalf("reused scope exit-0 run = (%+v, %v), want killed=false err=nil", out0, err)
	}
	if len(sawAfterCursor) < 2 {
		t.Fatalf("expected --after-cursor on both user and oomd journal queries, saw %v", sawAfterCursor)
	}

	exitCode = 137
	out137, err := rt.RunJob(t.Context(), JobRunRequest{
		ScopeName: scopeName, Target: "agent-01", SessionID: "s1",
		MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"sleep", "5"},
	})
	if err != nil || out137.Killed {
		t.Fatalf("reused scope plain-137 run = (%+v, %v), want killed=false err=nil", out137, err)
	}
	if recs, err := rt.Reporter.logger.ReadAll(t.Context()); err != nil || len(recs) != 0 {
		t.Fatalf("reused scope logged false historical kills: %+v (%v)", recs, err)
	}

	// 2. Same .scope basename under a DIFFERENT account (UID 2002 vs 1001) is ignored!
	otherUserSink := contracttest.NewFakeSink(8)
	otherUserLog := filepath.Join(realTempDir(t), "other-user.jsonl")
	rtOther := NewJobRuntime(otherUserLog, "", realTempDir(t), 1001, otherUserSink, "run-h3-other")
	rtOther.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			if strings.HasSuffix(spec.Argv[0], "journalctl") {
				if strings.Contains(strings.Join(spec.Argv, " "), "--show-cursor") {
					return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=c2\n"}, nil
				}
				return platform.ExecResult{
					ExitCode: 0,
					Stdout:   "systemd-oomd[412]: Killed /user.slice/user-2002.slice/user@2002.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 80% > 60%\n",
				}, nil
			}
			return platform.ExecResult{ExitCode: 137}, nil
		}),
	}
	outOther, err := rtOther.RunJob(t.Context(), JobRunRequest{
		ScopeName: scopeName, Target: "agent-01", SessionID: "s1",
		MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"sleep", "5"},
	})
	if err != nil || outOther.Killed {
		t.Fatalf("other-account same-scope kill was misattributed: (%+v, %v)", outOther, err)
	}

	// 3. Inaccessible journal (non-zero journalctl exit) surfaces warning to sink
	//    AND returns error on non-zero job exit.
	inaccSink := contracttest.NewFakeSink(8)
	inaccLog := filepath.Join(realTempDir(t), "inacc.jsonl")
	rtInacc := NewJobRuntime(inaccLog, "", realTempDir(t), 1001, inaccSink, "run-h3-inacc")
	rtInacc.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			if strings.HasSuffix(spec.Argv[0], "journalctl") {
				return platform.ExecResult{ExitCode: 1, Stderr: "Hint: You are currently not seeing messages from other users and the system."}, nil
			}
			return platform.ExecResult{ExitCode: 137}, nil
		}),
	}
	if _, err := rtInacc.RunJob(t.Context(), JobRunRequest{
		ScopeName: scopeName, Target: "agent-01", SessionID: "s1",
		MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"sleep", "5"},
	}); err == nil {
		t.Fatalf("RunJob with inaccessible journal on exit 137 returned nil error, want journal error")
	}
	if evs := inaccSink.Events(); len(evs) == 0 || !strings.Contains(evs[0].Text, "Journal inspection failed") {
		t.Fatalf("inaccessible journal did not emit warning to sink: %+v", evs)
	}

	// 4. Immediate 0ms scope removal at default poll interval: held fd catches
	//    kernel OOM even with ZERO sleep before os.RemoveAll(scopeDir)!
	cgRoot := realTempDir(t)
	immScope := "agent-job-immediate.scope"
	scopeDir := filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service",
		linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName, immScope)
	if err := os.MkdirAll(scopeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scopeDir, "memory.events"), []byte("low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\noom_group_kill 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	immSink := contracttest.NewFakeSink(8)
	immLog := filepath.Join(realTempDir(t), "immediate.jsonl")
	rtImm := NewJobRuntime(immLog, "", cgRoot, 1001, immSink, "run-h3-imm")
	// Note: DO NOT shrink rtImm.EventPollInterval — prove the default works!
	rtImm.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
	rtImm.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			if err := os.WriteFile(filepath.Join(scopeDir, "memory.events"), []byte("low 0\nhigh 1\nmax 1\noom 1\noom_kill 1\noom_group_kill 0\n"), 0o600); err != nil {
				t.Errorf("write memory.events: %v", err)
			}
			// Zero sleep: remove scopeDir immediately!
			_ = os.RemoveAll(scopeDir)
			return platform.ExecResult{ExitCode: 137}, nil
		}),
	}
	immOut, err := rtImm.RunJob(t.Context(), JobRunRequest{
		ScopeName: immScope, Target: "agent-01", SessionID: "s1",
		MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"go", "test"},
	})
	if err != nil {
		t.Fatalf("RunJob(immediate removal): %v", err)
	}
	if !immOut.Killed || immOut.KillRecord == nil || immOut.KillRecord.Source != KillSourceKernelOOM {
		t.Fatalf("immediate 0ms removal missed kernel OOM at default poll interval: %+v", immOut)
	}
}

// TestFix4_M5RunJobRequiresResumeMetadata proves TSK-045 M5 on Linux JobRuntime.
func TestFix4_M5RunJobRequiresResumeMetadata(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		req  JobRunRequest
	}{
		{"all omitted", JobRunRequest{ScopeName: "agent-job-m5.scope", MemoryHighBytes: giB, MemoryMaxBytes: 2 * giB, Command: []string{"true"}}},
		{"target only", JobRunRequest{ScopeName: "agent-job-m5.scope", Target: "agent-01", MemoryHighBytes: giB, MemoryMaxBytes: 2 * giB, Command: []string{"true"}}},
		{"session only", JobRunRequest{ScopeName: "agent-job-m5.scope", SessionID: "s1", MemoryHighBytes: giB, MemoryMaxBytes: 2 * giB, Command: []string{"true"}}},
		{"whitespace explicit", JobRunRequest{ScopeName: "agent-job-m5.scope", ResumeCommand: "   ", MemoryHighBytes: giB, MemoryMaxBytes: 2 * giB, Command: []string{"true"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			called := false
			rt := NewJobRuntime(filepath.Join(realTempDir(t), "k.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(4), "run-m5")
			rt.Launcher = linux.ScopeLauncher{
				SystemdRunBin: "/usr/bin/systemd-run",
				Runner: fakeCommandRunnerFunc(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
					called = true
					return platform.ExecResult{ExitCode: 0}, nil
				}),
			}
			if _, err := rt.RunJob(t.Context(), tc.req); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("RunJob(%s) = %v, want ErrInvalidConfig", tc.name, err)
			}
			if called {
				t.Fatalf("RunJob(%s) invoked runner despite missing resume metadata", tc.name)
			}
		})
	}
}

// TestFix4_M6BoundedCaptureAndLiveStreaming proves TSK-045 M6:
// OSCommandRunner streams 100% of stdout and stderr live while bounding the
// in-memory ExecResult capture to MaxCaptureBytes.
func TestFix4_M6BoundedCaptureAndLiveStreaming(t *testing.T) {
	t.Parallel()
	const (
		stdoutBytes = 256 * 1024
		stderrBytes = 128 * 1024
		capLimit    = 8 * 1024
	)
	var streamedOut, streamedErr bytes.Buffer
	runner := platform.OSCommandRunner{}
	script := "head -c " + strconv.Itoa(stdoutBytes) + " /dev/zero | tr '\\0' 'A'; " +
		"head -c " + strconv.Itoa(stderrBytes) + " /dev/zero | tr '\\0' 'E' >&2; exit 7"
	res, err := runner.Run(t.Context(), platform.ExecSpec{
		Argv:            []string{"/bin/sh", "-c", script},
		Stdout:          &streamedOut,
		Stderr:          &streamedErr,
		MaxCaptureBytes: capLimit,
	})
	if err != nil {
		t.Fatalf("OSCommandRunner.Run: %v", err)
	}
	if res.ExitCode != 7 {
		t.Fatalf("ExitCode = %d, want 7", res.ExitCode)
	}
	if streamedOut.Len() != stdoutBytes {
		t.Fatalf("streamed stdout len = %d, want %d", streamedOut.Len(), stdoutBytes)
	}
	if streamedErr.Len() != stderrBytes {
		t.Fatalf("streamed stderr len = %d, want %d", streamedErr.Len(), stderrBytes)
	}
	if len(res.Stdout) > capLimit {
		t.Fatalf("captured ExecResult.Stdout len = %d, exceeds MaxCaptureBytes %d", len(res.Stdout), capLimit)
	}
	if len(res.Stderr) > capLimit {
		t.Fatalf("captured ExecResult.Stderr len = %d, exceeds MaxCaptureBytes %d", len(res.Stderr), capLimit)
	}
	_ = time.Second
}
