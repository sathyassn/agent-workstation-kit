package resourcelimits

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

func extractDescriptionFlag(argv []string) string {
	for _, a := range argv {
		if v, ok := strings.CutPrefix(a, "--description="); ok {
			return v
		}
	}
	return ""
}

// TestFix6_H8UnownedScopeCollisionFailedStartAndReplacement proves TSK-045 H8:
// JobRuntime must establish fresh per-invocation ownership before attributing
// systemd scope Result=oom-kill or resetting a failed scope:
//  1. Pre-existing occupied failed oom-kill scope refuses launch with zero
//     kill records and zero resets.
//  2. Raced name collision (systemd-run exits 1, unrelated failed oom-kill
//     scope present) produces Killed=false, zero records, and zero resets.
//  3. Runner start error with unrelated failed exit-code scope returns the
//     launch error with zero records and zero resets.
//  4. Post-exit replacement by another invocation's failed scope produces
//     Killed=false, zero records, and zero resets.
//  5. Positive control: fresh owned scope with fast genuine OOM still reports
//     KillSourceKernelOOM and resets cleanly.
func TestFix6_H8UnownedScopeCollisionFailedStartAndReplacement(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-h8.scope"

	// 1. Pre-existing failed oom-kill scope -> refuse before launch, 0 resets, 0 logs.
	t.Run("preexisting_occupied_failed_scope", func(t *testing.T) {
		t.Parallel()
		launched := false
		resetCalled := false
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "h8-1.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h8-1")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			return linux.ScopeUnitResult{
				LoadState:   "loaded",
				ActiveState: "failed",
				SubState:    "failed",
				Result:      "oom-kill",
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalled = true
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
				launched = true
				return platform.ExecResult{ExitCode: 1}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s1",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
		})
		if !errors.Is(err, ErrScopeOccupied) {
			t.Fatalf("RunJob(pre-existing occupied scope) err = %v, want ErrScopeOccupied", err)
		}
		if launched || out.Killed || out.KillRecord != nil || resetCalled {
			t.Fatalf("occupied scope state: launched=%v killed=%v reset=%v, want false/false/false", launched, out.Killed, resetCalled)
		}
		if recs, rerr := rt.Reporter.logger.ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
			t.Fatalf("occupied scope wrote kill records: %+v (%v)", recs, rerr)
		}
	})

	// 2. Raced name collision: pre-launch saw inactive, systemd-run exited 1
	//    because another run grabbed the name and failed with oom-kill.
	t.Run("raced_collision_unrelated_oom_kill", func(t *testing.T) {
		t.Parallel()
		scopeCalls := 0
		resetCalled := false
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "h8-2.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h8-2")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			scopeCalls++
			if scopeCalls == 1 {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success"}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:   "loaded",
				ActiveState: "failed",
				SubState:    "failed",
				Result:      "oom-kill",
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalled = true
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
				return platform.ExecResult{ExitCode: 1, Stderr: "Unit " + scopeName + " already exists."}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s2",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
		})
		if err != nil {
			t.Fatalf("RunJob(raced collision) unexpected err: %v", err)
		}
		if out.Killed || out.KillRecord != nil || resetCalled {
			t.Fatalf("raced collision falsely attributed/reset unowned scope: killed=%v reset=%v", out.Killed, resetCalled)
		}
		if recs, rerr := rt.Reporter.logger.ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
			t.Fatalf("raced collision wrote false kill records: %+v (%v)", recs, rerr)
		}
	})

	// 3. Runner start error with an unrelated failed exit-code scope -> 0 resets, 0 logs.
	t.Run("runner_start_error_skips_cleanup", func(t *testing.T) {
		t.Parallel()
		scopeCalls := 0
		resetCalled := false
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "h8-3.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h8-3")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			scopeCalls++
			if scopeCalls == 1 {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success"}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:   "loaded",
				ActiveState: "failed",
				SubState:    "failed",
				Result:      "exit-code",
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalled = true
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
				return platform.ExecResult{}, errors.New("exec systemd-run: permission denied")
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s3",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
		})
		if err == nil {
			t.Fatalf("RunJob(start error) returned nil error, want launch error")
		}
		if out.Killed || resetCalled {
			t.Fatalf("start error triggered kill/reset: killed=%v reset=%v", out.Killed, resetCalled)
		}
	})

	// 4. Post-exit replacement by another invocation's failed oom-kill scope -> 0 resets, 0 logs.
	t.Run("post_exit_replacement_ignored", func(t *testing.T) {
		t.Parallel()
		scopeCalls := 0
		resetCalled := false
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "h8-4.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h8-4")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			scopeCalls++
			if scopeCalls == 1 {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success"}, nil
			}
			// Different invocation replaced the scope after our job exited 0.
			return linux.ScopeUnitResult{
				LoadState:   "loaded",
				ActiveState: "failed",
				SubState:    "failed",
				Result:      "oom-kill",
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalled = true
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
				return platform.ExecResult{ExitCode: 0}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s4",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
		})
		if err != nil {
			t.Fatalf("RunJob(post-exit replacement) err = %v", err)
		}
		if out.Killed || out.KillRecord != nil || resetCalled {
			t.Fatalf("post-exit replacement falsely attributed/reset: killed=%v reset=%v", out.Killed, resetCalled)
		}
	})

	// 5. Positive control: fresh owned scope (matching Description) with fast genuine OOM.
	t.Run("fresh_owned_fast_oom_preserved", func(t *testing.T) {
		t.Parallel()
		var launchedDesc string
		resetCalled := false
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "h8-5.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h8-5")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success"}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-h8-owned",
				Description:  launchedDesc,
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalled = true
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				launchedDesc = extractDescriptionFlag(spec.Argv)
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: "", Target: "agent-01", SessionID: "s5",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob(fresh owned OOM): %v", err)
		}
		if !out.Killed || out.KillRecord == nil || out.KillRecord.Source != KillSourceKernelOOM || !resetCalled {
			t.Fatalf("fresh owned OOM failed: killed=%v rec=%+v reset=%v", out.Killed, out.KillRecord, resetCalled)
		}
	})
}

// TestFix6_M8JournalLowerBoundCapturedAtActualLaunch proves TSK-045 M8:
// When time advances during pre-launch cursor capture (.000 -> .100 -> .200),
// an earlier same-scope kill timestamped .150 is rejected under BOTH missing
// and present cursors, while a post-launch kill at .250 is still accepted.
func TestFix6_M8JournalLowerBoundCapturedAtActualLaunch(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-m8-delayed.scope"
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	preLaunchKill := "2026-12-19T12:00:00.150000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 80% > 60%\n"
	postLaunchKill := "2026-12-19T12:00:00.250000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 85% > 60%\n"

	for _, cursorCase := range []struct {
		name         string
		cursorStdout string
	}{
		{"missing_cursor", ""},
		{"present_cursor", "-- cursor: s=delayed-cursor\n"},
	} {
		t.Run("reject_prelaunch_"+cursorCase.name, func(t *testing.T) {
			t.Parallel()
			var clockMu sync.Mutex
			clock := base
			rt := NewJobRuntime(filepath.Join(realTempDir(t), "m8-rej.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), contract.RunID("run-m8-"+cursorCase.name))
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
							clockMu.Lock()
							clock = clock.Add(100 * time.Millisecond)
							clockMu.Unlock()
							return platform.ExecResult{ExitCode: 0, Stdout: cursorCase.cursorStdout}, nil
						}
						return platform.ExecResult{ExitCode: 0, Stdout: preLaunchKill}, nil
					}
					return platform.ExecResult{ExitCode: 0}, nil
				}),
			}
			out, err := rt.RunJob(t.Context(), JobRunRequest{
				ScopeName: scopeName, Target: "agent-01", SessionID: "s-m8",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
			})
			if err != nil {
				t.Fatalf("RunJob(%s): %v", cursorCase.name, err)
			}
			if out.Killed || out.KillRecord != nil {
				t.Fatalf("%s falsely attributed pre-launch .150s kill to .200s launch: %+v", cursorCase.name, out)
			}
		})

		t.Run("accept_postlaunch_"+cursorCase.name, func(t *testing.T) {
			t.Parallel()
			var clockMu sync.Mutex
			clock := base
			rt := NewJobRuntime(filepath.Join(realTempDir(t), "m8-acc.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), contract.RunID("run-m8-pos-"+cursorCase.name))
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
							clockMu.Lock()
							clock = clock.Add(100 * time.Millisecond)
							clockMu.Unlock()
							return platform.ExecResult{ExitCode: 0, Stdout: cursorCase.cursorStdout}, nil
						}
						return platform.ExecResult{ExitCode: 0, Stdout: preLaunchKill + postLaunchKill}, nil
					}
					clockMu.Lock()
					clock = clock.Add(100 * time.Millisecond)
					clockMu.Unlock()
					return platform.ExecResult{ExitCode: 137}, nil
				}),
			}
			out, err := rt.RunJob(t.Context(), JobRunRequest{
				ScopeName: scopeName, Target: "agent-01", SessionID: "s-m8-pos",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
			})
			if err != nil {
				t.Fatalf("RunJob(post %s): %v", cursorCase.name, err)
			}
			if !out.Killed || out.KillRecord == nil || out.KillRecord.Source != KillSourceOOMD {
				t.Fatalf("post-launch .250s kill missed (%s): %+v", cursorCase.name, out)
			}
			if !strings.Contains(out.KillRecord.Reason, "85%") {
				t.Fatalf("matched wrong kill line: %q", out.KillRecord.Reason)
			}
		})
	}
}

// TestFix6_M11PersistBeforeResetPreserveEvidenceAndSurfaceResetError proves TSK-045 M11:
//  1. Durable kill log persistence completes BEFORE reset-failed runs.
//  2. Persistence failure skips reset-failed to preserve recoverable systemd state.
//  3. Reset callback errors and nonzero systemctl reset-failed exits are surfaced.
func TestFix6_M11PersistBeforeResetPreserveEvidenceAndSurfaceResetError(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-m11.scope"

	// 1. Adapter must return error on nonzero systemctl reset-failed exit.
	t.Run("adapter_nonzero_exit_returns_error", func(t *testing.T) {
		t.Parallel()
		err := linux.ResetFailedUserScope(t.Context(), fakeCommandRunnerFunc(func(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
			return platform.ExecResult{ExitCode: 1, Stderr: "Unit not found"}, nil
		}), "/usr/bin/systemctl", 1001, scopeName)
		if err == nil {
			t.Fatalf("ResetFailedUserScope(exit 1) = nil, want non-nil error")
		}
	})

	// 2. Ordering: kill log MUST already exist and contain the record inside ResetFailedScope.
	t.Run("log_persisted_before_reset", func(t *testing.T) {
		t.Parallel()
		logPath := filepath.Join(realTempDir(t), "m11-order.jsonl")
		var launchedDesc string
		resetSawLog := false
		resetCalled := false
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-m11-order")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success"}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-m11-order",
				Description:  launchedDesc,
			}, nil
		}
		rt.ResetFailedScope = func(ctx context.Context, name string) error {
			resetCalled = true
			recs, err := NewKillLogger(logPath).ReadAll(ctx)
			if err == nil && len(recs) == 1 && recs[0].Scope == name {
				resetSawLog = true
			}
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				launchedDesc = extractDescriptionFlag(spec.Argv)
				if launchedDesc == "" {
					launchedDesc = "launched"
				}
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: "", Target: "agent-01", SessionID: "s-m11",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob(order): %v", err)
		}
		if !out.Killed || !resetCalled {
			t.Fatalf("expected kill and reset, got killed=%v reset=%v", out.Killed, resetCalled)
		}
		if !resetSawLog {
			t.Fatalf("ResetFailedScope ran BEFORE kill log was persisted to %s", logPath)
		}
	})

	// 3. Persistence failure skips reset to preserve recoverable systemd evidence.
	t.Run("persistence_failure_preserves_failed_scope", func(t *testing.T) {
		t.Parallel()
		badDir := realTempDir(t)
		badLog := filepath.Join(badDir, "symlink.jsonl")
		if err := os.Symlink(filepath.Join(badDir, "target.jsonl"), badLog); err != nil {
			t.Fatal(err)
		}
		var launchedDesc string
		resetCalled := false
		rt := NewJobRuntime(badLog, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-m11-persist-fail")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success"}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-m11-pf",
				Description:  launchedDesc,
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalled = true
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				launchedDesc = extractDescriptionFlag(spec.Argv)
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m11-pf",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err == nil {
			t.Fatalf("RunJob(persistence failure) returned nil error, want log persistence error")
		}
		if !out.Killed {
			t.Fatalf("RunJob(persistence failure) lost Killed=true")
		}
		if resetCalled {
			t.Fatalf("ResetFailedScope was called despite kill-log persistence failure")
		}
	})

	// 4. Reset callback error is surfaced rather than discarded.
	t.Run("reset_callback_error_surfaced", func(t *testing.T) {
		t.Parallel()
		logPath := filepath.Join(realTempDir(t), "m11-reset-err.jsonl")
		var launchedDesc string
		wantErr := errors.New("reset-failed dbus timeout")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-m11-reset-err")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success"}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-m11-re",
				Description:  launchedDesc,
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			return wantErr
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				launchedDesc = extractDescriptionFlag(spec.Argv)
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		}
		_, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: "", Target: "agent-01", SessionID: "s-m11-re",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("RunJob(reset error) err = %v, want %v", err, wantErr)
		}
	})
}

// TestFix6_M13RunnerOnlyScopeLookupReportingAndOwnedCleanup proves TSK-045 M13:
// When Launcher.Runner is supplied and no ScopeResult/ResetFailedScope callbacks
// are set, JobRuntime still runs systemctl show and reset-failed through the
// configured runner (never skipping scope capture and never calling host binaries).
func TestFix6_M13RunnerOnlyScopeLookupReportingAndOwnedCleanup(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-m13.scope"
	logPath := filepath.Join(realTempDir(t), "m13.jsonl")
	var (
		showCalls    int
		resetCalls   int
		capturedDesc string
		resetSawLog  bool
	)
	rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-m13")
	rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
	rt.Launcher = linux.ScopeLauncher{
		SystemdRunBin: "/usr/bin/systemd-run",
		Runner: fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			if strings.HasSuffix(spec.Argv[0], "systemctl") {
				joined := strings.Join(spec.Argv, " ")
				if strings.Contains(joined, " show ") {
					showCalls++
					if capturedDesc == "" {
						return platform.ExecResult{
							ExitCode: 0,
							Stdout:   "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nInvocationID=\nDescription=" + scopeName + "\n",
						}, nil
					}
					return platform.ExecResult{
						ExitCode: 0,
						Stdout:   "LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=oom-kill\nInvocationID=inv-m13-fresh\nDescription=" + capturedDesc + "\n",
					}, nil
				}
				if strings.Contains(joined, " reset-failed ") {
					resetCalls++
					if recs, err := NewKillLogger(logPath).ReadAll(ctx); err == nil && len(recs) == 1 {
						resetSawLog = true
					}
					return platform.ExecResult{ExitCode: 0}, nil
				}
			}
			capturedDesc = extractDescriptionFlag(spec.Argv)
			if capturedDesc == "" {
				capturedDesc = "missing-desc"
			}
			return platform.ExecResult{ExitCode: 137}, nil
		}),
	}

	out, err := rt.RunJob(t.Context(), JobRunRequest{
		ScopeName: "", Target: "agent-01", SessionID: "s-m13",
		MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
	})
	if err != nil {
		t.Fatalf("RunJob(runner-only): %v", err)
	}
	if showCalls == 0 {
		t.Fatalf("systemctl show calls = 0, want >= 1 via configured runner")
	}
	if resetCalls != 1 {
		t.Fatalf("systemctl reset-failed calls = %d, want 1 via configured runner", resetCalls)
	}
	if !resetSawLog {
		t.Fatalf("systemctl reset-failed ran before kill log was persisted")
	}
	if !out.Killed || out.KillRecord == nil || out.KillRecord.Source != KillSourceKernelOOM {
		t.Fatalf("runner-only scope capture missed kernel OOM: %+v", out)
	}
}

// TestFix6_M14LateJournalFailurePreservesCompleteMatchAndDropsTruncatedFragment
// proves TSK-045 M14: both user and systemd-oomd journal queries retain complete
// newline-terminated post-launch matches even when journalctl exits nonzero,
// while discarding incomplete trailing fragments on failure.
func TestFix6_M14LateJournalFailurePreservesCompleteMatchAndDropsTruncatedFragment(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-m14.scope"
	launchTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	realRunner := platform.OSCommandRunner{}

	sources := []struct {
		name          string
		isOOMD        bool
		completeLine  string
		truncatedLine string
	}{
		{
			name:          "systemd_oomd_journal",
			isOOMD:        true,
			completeLine:  "2026-12-19T12:00:01.000000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 90% > 60%",
			truncatedLine: "2026-12-19T12:00:01.000000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 90% > 60%",
		},
		{
			name:          "user_scope_journal",
			isOOMD:        false,
			completeLine:  "2026-12-19T12:00:01.000000+00:00 host systemd[4523]: " + scopeName + ": Failed with result 'oom-kill'.",
			truncatedLine: "2026-12-19T12:00:01.000000+00:00 host systemd[4523]: " + scopeName + ": Failed with result 'oom-kill'.",
		},
	}

	for _, src := range sources {
		t.Run(src.name+"_complete_match_then_exit_1", func(t *testing.T) {
			t.Parallel()
			var clockMu sync.Mutex
			clock := launchTime
			sink := contracttest.NewFakeSink(16)
			rt := NewJobRuntime(filepath.Join(realTempDir(t), "m14-ok-"+src.name+".jsonl"), "", realTempDir(t), 1001, sink, contract.RunID("run-m14-"+src.name))
			rt.Now = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return clock
			}
			rt.Launcher = linux.ScopeLauncher{
				SystemdRunBin: "/usr/bin/systemd-run",
				Runner: fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
					if strings.HasSuffix(spec.Argv[0], "systemctl") {
						return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
					}
					if strings.HasSuffix(spec.Argv[0], "journalctl") {
						joined := strings.Join(spec.Argv, " ")
						if strings.Contains(joined, "--show-cursor") {
							return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=m14\n"}, nil
						}
						isThisSource := strings.Contains(joined, "systemd-oomd.service") == src.isOOMD
						if !isThisSource {
							return platform.ExecResult{ExitCode: 0}, nil
						}
						return realRunner.Run(ctx, platform.ExecSpec{
							Argv:            []string{"/bin/sh", "-c", `printf '%s\n' "$1"; echo 'journal stream failed' >&2; exit 1`, "_", src.completeLine},
							Stdout:          spec.Stdout,
							Stderr:          spec.Stderr,
							MaxCaptureBytes: spec.MaxCaptureBytes,
						})
					}
					clockMu.Lock()
					clock = launchTime.Add(2 * time.Second)
					clockMu.Unlock()
					return platform.ExecResult{ExitCode: 137}, nil
				}),
			}
			out, err := rt.RunJob(t.Context(), JobRunRequest{
				ScopeName: scopeName, Target: "agent-01", SessionID: "s-m14",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
			})
			if err != nil {
				t.Fatalf("RunJob(complete match + late error): %v", err)
			}
			if !out.Killed || out.KillRecord == nil {
				t.Fatalf("late journal error discarded complete match: %+v", out)
			}
			if recs, rerr := rt.Reporter.logger.ReadAll(t.Context()); rerr != nil || len(recs) != 1 {
				t.Fatalf("kill log = %+v (%v), want 1 record", recs, rerr)
			}
			// Verify diagnostic warning was ALSO emitted alongside the confirmed kill.
			sawDiag := false
			for _, ev := range sink.Events() {
				if strings.Contains(ev.Text, "Journal inspection failed") {
					sawDiag = true
				}
			}
			if !sawDiag {
				t.Fatalf("expected journal diagnostic warning in sink alongside kill, got %+v", sink.Events())
			}
		})

		t.Run(src.name+"_truncated_trailing_fragment_dropped_on_exit_1", func(t *testing.T) {
			t.Parallel()
			rt := NewJobRuntime(filepath.Join(realTempDir(t), "m14-trunc-"+src.name+".jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(16), contract.RunID("run-m14-tr-"+src.name))
			rt.Now = func() time.Time { return launchTime }
			rt.Launcher = linux.ScopeLauncher{
				SystemdRunBin: "/usr/bin/systemd-run",
				Runner: fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
					if strings.HasSuffix(spec.Argv[0], "systemctl") {
						return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
					}
					if strings.HasSuffix(spec.Argv[0], "journalctl") {
						joined := strings.Join(spec.Argv, " ")
						if strings.Contains(joined, "--show-cursor") {
							return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=m14\n"}, nil
						}
						isThisSource := strings.Contains(joined, "systemd-oomd.service") == src.isOOMD
						if !isThisSource {
							return platform.ExecResult{ExitCode: 0}, nil
						}
						// Emit WITHOUT trailing newline and fail with exit 1!
						return realRunner.Run(ctx, platform.ExecSpec{
							Argv:            []string{"/bin/sh", "-c", `printf '%s' "$1"; echo 'truncated' >&2; exit 1`, "_", src.truncatedLine},
							Stdout:          spec.Stdout,
							Stderr:          spec.Stderr,
							MaxCaptureBytes: spec.MaxCaptureBytes,
						})
					}
					return platform.ExecResult{ExitCode: 137}, nil
				}),
			}
			out, err := rt.RunJob(t.Context(), JobRunRequest{
				ScopeName: scopeName, Target: "agent-01", SessionID: "s-m14-tr",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
			})
			if err == nil {
				t.Fatalf("RunJob(truncated journal error) = nil, want journal inspection error")
			}
			if out.Killed || out.KillRecord != nil {
				t.Fatalf("truncated trailing fragment on exit 1 was falsely accepted as kill: %+v", out)
			}
			if recs, rerr := rt.Reporter.logger.ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
				t.Fatalf("truncated trailing fragment wrote kill records: %+v (%v)", recs, rerr)
			}
		})
	}
}
