package resourcelimits

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// TestFix5_M7CancellingOneJobKeepsSurvivorMonitored proves TSK-045 M7:
// Cancelling one of two concurrent jobs on a shared JobRuntime (either via
// context cancellation or RunnerStopTrigger) must thaw the cancelling job if
// needed while keeping pressure monitoring active for the surviving job. After
// pressure returns to normal and rises again, the surviving job MUST still
// freeze and thaw.
func TestFix5_M7CancellingOneJobKeepsSurvivorMonitored(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"context-cancel", "runner-stop-trigger"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			cgRoot := realTempDir(t)
			jobsDir := filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service",
				linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName)
			cancelDir := filepath.Join(jobsDir, "agent-job-cancel.scope")
			survivorDir := filepath.Join(jobsDir, "agent-job-survivor.scope")
			for _, d := range []string{cancelDir, survivorDir} {
				if err := os.MkdirAll(d, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "cgroup.freeze"), []byte("0\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// Make cancel scope larger initially so it freezes first, then remove
			// cancelDir when it exits so survivor becomes the largest remaining job.
			if err := os.WriteFile(filepath.Join(cancelDir, "memory.current"), []byte("8589934592\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(survivorDir, "memory.current"), []byte("2147483648\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			pressurePath := filepath.Join(jobsDir, "memory.pressure")
			writeFileAtomic(t, pressurePath, []byte("some avg10=5.00 avg60=2.00 avg300=1.00 total=10\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"))

			policyPath := filepath.Join(realTempDir(t), "resource-limits.conf")
			if err := os.WriteFile(policyPath, linux.RenderResourcePolicyConfig(linux.ResourcePolicyConfig{
				DesktopMemoryLow:         true,
				PressureFreezeLargestJob: true,
				JobMemoryHighBytes:       4 * giB,
				JobMemoryMaxBytes:        5 * giB,
				AgentOOMScoreAdjust:      -200,
				OOMDPressurePercent:      60,
			}), 0o600); err != nil {
				t.Fatal(err)
			}

			cancelStarted := make(chan struct{})
			survivorStarted := make(chan struct{})
			survivorRelease := make(chan struct{})

			rt := NewJobRuntime(filepath.Join(realTempDir(t), "kills.jsonl"), policyPath, cgRoot, 1001, contracttest.NewFakeSink(16), contract.RunID("run-m7-"+mode))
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
					if strings.Contains(joined, "agent-job-cancel.scope") {
						close(cancelStarted)
						<-ctx.Done()
						_ = os.RemoveAll(cancelDir)
						return platform.ExecResult{ExitCode: 143}, ctx.Err()
					}
					close(survivorStarted)
					select {
					case <-survivorRelease:
						return platform.ExecResult{ExitCode: 0}, nil
					case <-ctx.Done():
						return platform.ExecResult{ExitCode: 143}, ctx.Err()
					}
				}),
			}

			waitFreeze := func(dir, want string) {
				t.Helper()
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					if raw, err := os.ReadFile(filepath.Join(dir, "cgroup.freeze")); err == nil && strings.TrimSpace(string(raw)) == want { //nolint:gosec // temp fixture
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
				raw, _ := os.ReadFile(filepath.Join(dir, "cgroup.freeze")) //nolint:gosec // temp fixture
				t.Fatalf("%s cgroup.freeze = %q, want %q within timeout", filepath.Base(dir), strings.TrimSpace(string(raw)), want)
			}

			jobACtx, cancelJobA := context.WithCancel(t.Context())
			defer cancelJobA()
			stopTrigger := make(chan string, 1)

			jobADone := make(chan error, 1)
			jobBDone := make(chan error, 1)
			go func() {
				req := JobRunRequest{
					ScopeName: "agent-job-cancel.scope", Target: "agent-01", SessionID: "s-a",
					MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "build"},
				}
				if mode == "runner-stop-trigger" {
					req.RunnerStopTrigger = stopTrigger
				}
				_, err := rt.RunJob(jobACtx, req)
				jobADone <- err
			}()
			go func() {
				_, err := rt.RunJob(t.Context(), JobRunRequest{
					ScopeName: "agent-job-survivor.scope", Target: "agent-01", SessionID: "s-b",
					MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"go", "test"},
				})
				jobBDone <- err
			}()

			<-cancelStarted
			<-survivorStarted

			// 1. Spike pressure -> cancel scope freezes first.
			writeFileAtomic(t, pressurePath, []byte("some avg10=80.00 avg60=50.00 avg300=20.00 total=1000\nfull avg10=20.00 avg60=10.00 avg300=5.00 total=500\n"))
			waitFreeze(cancelDir, "1")

			// 2. Cancel or runner-stop job A while job B survives.
			if mode == "context-cancel" {
				cancelJobA()
			} else {
				stopTrigger <- "operator requested stop"
			}
			if jobAErr := <-jobADone; mode == "context-cancel" && jobAErr == nil {
				t.Fatalf("cancelled job A returned nil error")
			}

			// 3. Restore normal pressure -> survivor must be thawed (0).
			writeFileAtomic(t, pressurePath, []byte("some avg10=5.00 avg60=10.00 avg300=10.00 total=1050\nfull avg10=0.00 avg60=1.00 avg300=1.00 total=500\n"))
			waitFreeze(survivorDir, "0")

			// 4. Raise pressure again -> surviving job B MUST still freeze!
			writeFileAtomic(t, pressurePath, []byte("some avg10=85.00 avg60=60.00 avg300=25.00 total=2000\nfull avg10=25.00 avg60=15.00 avg300=5.00 total=700\n"))
			waitFreeze(survivorDir, "1")

			// 5. Lower pressure again -> surviving job B MUST thaw!
			writeFileAtomic(t, pressurePath, []byte("some avg10=10.00 avg60=12.00 avg300=12.00 total=2050\nfull avg10=0.00 avg60=1.00 avg300=1.00 total=700\n"))
			waitFreeze(survivorDir, "0")

			close(survivorRelease)
			if err := <-jobBDone; err != nil {
				t.Fatalf("survivor job failed: %v", err)
			}
			if err := rt.Close(t.Context()); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}

// TestFix5_M8SubSecondJournalFallbackRejectsPreLaunchEvents proves TSK-045 M8:
// When no journal cursor is available (missing cursor or failed --show-cursor),
// two same-name runs within the same wall-clock second preserve sub-second
// timestamp precision and reject earlier kills predating launch (for both exit 0
// and plain exit 137), while still accepting post-launch kills in the same second.
func TestFix5_M8SubSecondJournalFallbackRejectsPreLaunchEvents(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-subsec.scope"
	launchTime := time.Date(2026, 12, 19, 12, 0, 0, 900_000_000, time.UTC)
	earlierKillLine := "2026-12-19T12:00:00.100000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 80% > 60%\n"
	laterKillLine := "2026-12-19T12:00:00.950000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 82% > 60%\n"

	for _, cursorCase := range []struct {
		name         string
		cursorExit   int
		cursorStdout string
	}{
		{"missing cursor", 0, ""},
		{"failed cursor", 1, ""},
	} {
		for _, exitCode := range []int{0, 137} {
			name := cursorCase.name + "_exit_" + strconv.Itoa(exitCode)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				var sinceArgs []string
				var outputArgs []string
				logPath := filepath.Join(realTempDir(t), "subsec.jsonl")
				rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), contract.RunID("run-m8-"+name))
				rt.Now = func() time.Time { return launchTime }
				rt.Launcher = linux.ScopeLauncher{
					SystemdRunBin: "/usr/bin/systemd-run",
					Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
						if strings.HasSuffix(spec.Argv[0], "systemctl") {
							return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
						}
						if strings.HasSuffix(spec.Argv[0], "journalctl") {
							joined := strings.Join(spec.Argv, " ")
							if strings.Contains(joined, "--show-cursor") {
								return platform.ExecResult{ExitCode: cursorCase.cursorExit, Stdout: cursorCase.cursorStdout}, nil
							}
							for _, a := range spec.Argv {
								if strings.HasPrefix(a, "--since=") {
									sinceArgs = append(sinceArgs, a)
								}
								if strings.HasPrefix(a, "--output=") {
									outputArgs = append(outputArgs, a)
								}
							}
							// Simulate a journal query returning the earlier kill from 12:00:00.100.
							return platform.ExecResult{ExitCode: 0, Stdout: earlierKillLine}, nil
						}
						return platform.ExecResult{ExitCode: exitCode}, nil
					}),
				}
				out, _ := rt.RunJob(t.Context(), JobRunRequest{
					ScopeName: scopeName, Target: "agent-01", SessionID: "s1",
					MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
				})
				if out.Killed || out.KillRecord != nil {
					t.Fatalf("%s falsely attributed earlier kill at .100s to launch at .900s: %+v", name, out)
				}
				if recs, err := rt.Reporter.logger.ReadAll(t.Context()); err != nil || len(recs) != 0 {
					t.Fatalf("%s logged false kill: %+v (%v)", name, recs, err)
				}
				if len(sinceArgs) == 0 || !strings.Contains(sinceArgs[0], ".900000") {
					t.Fatalf("%s --since args = %v, want microsecond precision .900000", name, sinceArgs)
				}
				if len(outputArgs) == 0 || outputArgs[0] != "--output=short-iso-precise" {
					t.Fatalf("%s --output args = %v, want --output=short-iso-precise", name, outputArgs)
				}
			})
		}
	}

	// Positive control: a kill at .950s (within the same second, AFTER launch at .900s) MUST still match!
	t.Run("post_launch_same_second_accepted", func(t *testing.T) {
		t.Parallel()
		var clockMu sync.Mutex
		clock := launchTime
		logPath := filepath.Join(realTempDir(t), "subsec-pos.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-m8-pos")
		rt.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return clock
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					if strings.Contains(strings.Join(spec.Argv, " "), "--show-cursor") {
						return platform.ExecResult{ExitCode: 0, Stdout: ""}, nil
					}
					return platform.ExecResult{ExitCode: 0, Stdout: earlierKillLine + laterKillLine}, nil
				}
				clockMu.Lock()
				clock = launchTime.Add(60 * time.Millisecond)
				clockMu.Unlock()
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s1",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob(post-launch same second): %v", err)
		}
		if !out.Killed || out.KillRecord == nil || out.KillRecord.Source != KillSourceOOMD {
			t.Fatalf("post-launch same-second kill missed: %+v", out)
		}
		if !strings.Contains(out.KillRecord.Reason, "82%") {
			t.Fatalf("expected later 82%% kill, got reason=%q", out.KillRecord.Reason)
		}
	})
}

// TestFix5_M9BoundedStreamingJournalCapturesEarlyMatch proves TSK-045 M9:
// Post-job journal queries stream stdout through a bounded capture rather than
// buffering unbounded output, so a large noisy synthetic journal (>512 KiB)
// with an early matching kill on line 1 still detects the kill while keeping
// ExecResult capture strictly bounded.
func TestFix5_M9BoundedStreamingJournalCapturesEarlyMatch(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-m9.scope"
	realRunner := platform.OSCommandRunner{}
	logPath := filepath.Join(realTempDir(t), "m9.jsonl")
	var clockMu sync.Mutex
	clock := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-m9")
	rt.Now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clock
	}
	sawBoundedCapture := false
	rt.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
			}
			if strings.HasSuffix(spec.Argv[0], "journalctl") {
				joined := strings.Join(spec.Argv, " ")
				if strings.Contains(joined, "--show-cursor") {
					return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=m9-cursor\n"}, nil
				}
				if spec.MaxCaptureBytes <= 0 || spec.MaxCaptureBytes > 16*1024 {
					t.Errorf("journalctl MaxCaptureBytes = %d, want positive bounded limit <= 16 KiB", spec.MaxCaptureBytes)
				} else {
					sawBoundedCapture = true
				}
				if spec.Stdout == nil {
					t.Errorf("journalctl ExecSpec.Stdout is nil; expected streaming writer")
				}
				// Emit an early matching systemd-oomd kill line on line 1, followed by
				// ~512 KiB of unrelated journal noise through real OSCommandRunner!
				matchLine := "2026-12-19T12:00:01.000000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 90% > 60%"
				script := "printf '%s\\n' '" + matchLine + "'; i=0; while [ $i -lt 4096 ]; do printf '2026-12-19T12:00:02.000000+00:00 host noise: %0120d\\n' \"$i\"; i=$((i+1)); done"
				res, err := realRunner.Run(ctx, platform.ExecSpec{
					Argv:            []string{"/bin/sh", "-c", script},
					Stdout:          spec.Stdout,
					Stderr:          spec.Stderr,
					MaxCaptureBytes: spec.MaxCaptureBytes,
				})
				if len(res.Stdout) > spec.MaxCaptureBytes && spec.MaxCaptureBytes > 0 {
					t.Errorf("journalctl captured %d bytes, exceeds MaxCaptureBytes %d", len(res.Stdout), spec.MaxCaptureBytes)
				}
				return res, err
			}
			clockMu.Lock()
			clock = clock.Add(2 * time.Second)
			clockMu.Unlock()
			return platform.ExecResult{ExitCode: 137}, nil
		}),
	}

	out, err := rt.RunJob(t.Context(), JobRunRequest{
		ScopeName: scopeName, Target: "agent-01", SessionID: "s-m9",
		MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
	})
	if err != nil {
		t.Fatalf("RunJob(large noisy journal): %v", err)
	}
	if !sawBoundedCapture {
		t.Fatalf("journalctl was not invoked with bounded MaxCaptureBytes")
	}
	if !out.Killed || out.KillRecord == nil || out.KillRecord.Source != KillSourceOOMD {
		t.Fatalf("large noisy journal missed early match: %+v", out)
	}
}

// TestFix5_H3CgroupAbsencePostLaunchCreationAndScopeResult proves TSK-045 H3:
//  1. ReadCgroupMemoryState distinguishes absent memory.events (HasEvents=false)
//     from present zero counters (HasEvents=true).
//  2. JobScopeArgv omits --collect so failed OOM-killed transient scopes retain
//     Result=oom-kill after the kernel removes the cgroup directory.
//  3. A scope created AFTER launch and removed immediately between polls with
//     no journal result is reliably classified as KillSourceKernelOOM via
//     systemd scope Result=oom-kill and cleaned up with reset-failed, while a
//     plain exit 137 (Result=success) is NOT misclassified.
func TestFix5_H3CgroupAbsencePostLaunchCreationAndScopeResult(t *testing.T) {
	t.Parallel()

	// 1. Distinguish absent vs present-zero memory.events.
	missingDir := filepath.Join(realTempDir(t), "does-not-exist.scope")
	stMissing, err := linux.ReadCgroupMemoryState(t.Context(), missingDir)
	if err != nil {
		t.Fatalf("ReadCgroupMemoryState(missing): %v", err)
	}
	if stMissing.HasEvents {
		t.Fatalf("ReadCgroupMemoryState(missing).HasEvents = true, want false")
	}

	presentDir := realTempDir(t)
	if err := os.WriteFile(filepath.Join(presentDir, "memory.events"), []byte("low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\noom_group_kill 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stPresent, err := linux.ReadCgroupMemoryState(t.Context(), presentDir)
	if err != nil {
		t.Fatalf("ReadCgroupMemoryState(present): %v", err)
	}
	if !stPresent.HasEvents {
		t.Fatalf("ReadCgroupMemoryState(present).HasEvents = false, want true")
	}

	// 2. JobScopeArgv must omit --collect so failed scopes preserve Result=oom-kill.
	argv, err := linux.JobScopeArgv("/usr/bin/systemd-run", linux.JobScopeSpec{
		UnitName:        "agent-job-h3-nocollect.scope",
		MemoryHighBytes: 2 * giB,
		MemoryMaxBytes:  3 * giB,
		Command:         []string{"true"},
	})
	if err != nil {
		t.Fatalf("JobScopeArgv: %v", err)
	}
	for _, a := range argv {
		if a == "--collect" {
			t.Fatalf("JobScopeArgv must omit --collect to retain Result=oom-kill: %v", argv)
		}
	}

	// 3. Scope created AFTER launch and removed immediately between polls with
	//    no journal result: systemd scope Result=oom-kill still reports kernel OOM
	//    and invokes reset-failed cleanup.
	cgRoot := realTempDir(t)
	jobsBase := filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service",
		linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName)
	// Ensure parent exists, but scopeDir does NOT exist before launch!
	if err := os.MkdirAll(jobsBase, 0o750); err != nil {
		t.Fatal(err)
	}

	resetCalled := false
	var postDesc string
	var postUnit string
	rt := NewJobRuntime(filepath.Join(realTempDir(t), "postlaunch.jsonl"), "", cgRoot, 1001, contracttest.NewFakeSink(8), "run-h3-post")
	rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
	rt.ScopeResult = func(_ context.Context, _ string) (linux.ScopeUnitResult, error) {
		if postDesc == "" {
			return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success"}, nil
		}
		return linux.ScopeUnitResult{
			LoadState:    "loaded",
			ActiveState:  "failed",
			SubState:     "failed",
			Result:       "oom-kill",
			InvocationID: "inv-h3-post",
			Description:  postDesc,
		}, nil
	}
	rt.ResetFailedScope = func(_ context.Context, name string) error {
		if name == postUnit && postUnit != "" {
			resetCalled = true
		}
		return nil
	}
	rt.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			postDesc = extractDescriptionFlag(spec.Argv)
			postUnit = extractUnitFlag(spec.Argv)
			scopeDir := filepath.Join(jobsBase, postUnit)
			// Create, write OOM, and immediately remove scopeDir within microseconds
			// (simulating real Linux cgroup2fs removal where held fd would return ENODEV).
			_ = os.MkdirAll(scopeDir, 0o750)
			_ = os.WriteFile(filepath.Join(scopeDir, "memory.events"), []byte("oom_kill 1\n"), 0o600)
			_ = os.RemoveAll(scopeDir)
			return platform.ExecResult{ExitCode: 137}, nil
		}),
	}
	out, err := rt.RunJob(t.Context(), JobRunRequest{
		ScopeName: "", Target: "agent-01", SessionID: "s-post",
		MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
	})
	if err != nil {
		t.Fatalf("RunJob(post-launch immediate removal): %v", err)
	}
	if !out.Killed || out.KillRecord == nil || out.KillRecord.Source != KillSourceKernelOOM {
		t.Fatalf("post-launch immediate removal missed kernel OOM: %+v", out)
	}
	if !resetCalled {
		t.Fatalf("ResetFailedScope was not called after recording Result=oom-kill")
	}

	// 4. Plain external exit 137 (Result=success, no cgroup OOM, no journal) MUST NOT report a kill.
	rtPlain := NewJobRuntime(filepath.Join(realTempDir(t), "plain137.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h3-plain")
	rtPlain.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
	rtPlain.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
		return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success"}, nil
	}
	rtPlain.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
			return platform.ExecResult{ExitCode: 137}, nil
		}),
	}
	outPlain, err := rtPlain.RunJob(t.Context(), JobRunRequest{
		ScopeName: "agent-job-plain137.scope", Target: "agent-01", SessionID: "s-plain",
		MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"sleep", "5"},
	})
	if err != nil {
		t.Fatalf("RunJob(plain 137): %v", err)
	}
	if outPlain.Killed || outPlain.KillRecord != nil {
		t.Fatalf("plain external exit 137 misclassified as kill: %+v", outPlain)
	}
}
