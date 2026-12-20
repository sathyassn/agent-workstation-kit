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

// TestFix7_H8CompetingEvidenceExcludedOnCollisionReplacementAndStartError proves
// TSK-045 H8: failed starts and conflicting owners exclude ALL evidence sources
// (user journal, systemd-oomd journal, cgroup counters, and scope result) with
// zero records, notices, or resets, while authentic evidence on owned or cleanly
// disappeared scopes is preserved.
func TestFix7_H8CompetingEvidenceExcludedOnCollisionReplacementAndStartError(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-h8-fix7.scope"
	launchTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	userKillLine := "2026-12-19T12:00:01.000000+00:00 host systemd[4523]: " + scopeName + ": Failed with result 'oom-kill'.\n"
	oomdKillLine := "2026-12-19T12:00:01.000000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 90% > 60%\n"

	type scenario struct {
		name      string
		launchErr error
		exitCode  int
		stderr    string
		wantErr   bool
	}
	scenarios := []scenario{
		{name: "raced_collision", exitCode: 1, stderr: "Unit " + scopeName + " already exists.", wantErr: false},
		{name: "post_exit_replacement", exitCode: 0, wantErr: false},
		{name: "runner_start_error", launchErr: errors.New("exec systemd-run: permission denied"), wantErr: true},
	}
	evidences := []string{"user_journal", "oomd_journal", "cgroup_counter"}

	for _, sc := range scenarios {
		for _, evKind := range evidences {
			t.Run(sc.name+"_"+evKind, func(t *testing.T) {
				t.Parallel()
				cgRoot := realTempDir(t)
				scopeDir := filepath.Join(cgRoot, "user.slice", "user-1001.slice", "user@1001.service",
					linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName, scopeName)
				if evKind == "cgroup_counter" {
					if err := os.MkdirAll(scopeDir, 0o750); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(scopeDir, "memory.events"), []byte("low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\noom_group_kill 0\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				sink := contracttest.NewFakeSink(16)
				logPath := filepath.Join(realTempDir(t), "h8.jsonl")
				resetCalled := false
				scopeReads := 0
				rt := NewJobRuntime(logPath, "", cgRoot, 1001, sink, contract.RunID("run-h8-"+sc.name+"-"+evKind))
				rt.Now = func() time.Time { return launchTime }
				rt.ResetFailedScope = func(context.Context, string) error {
					resetCalled = true
					return nil
				}
				rt.Launcher = linux.ScopeLauncher{
					SystemdRunBin: "/usr/bin/systemd-run",
					Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
						if strings.HasSuffix(spec.Argv[0], "systemctl") {
							scopeReads++
							if scopeReads == 1 {
								return platform.ExecResult{
									ExitCode: 0,
									Stdout:   "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nInvocationID=\nDescription=" + scopeName + "\n",
								}, nil
							}
							// Different competing failed invocation owns the scope now.
							return platform.ExecResult{
								ExitCode: 0,
								Stdout:   "LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=oom-kill\nInvocationID=inv-foreign\nDescription=wskit-job-foreign\n",
							}, nil
						}
						if strings.HasSuffix(spec.Argv[0], "journalctl") {
							joined := strings.Join(spec.Argv, " ")
							if strings.Contains(joined, "--show-cursor") {
								return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=h8\n"}, nil
							}
							isOOMD := strings.Contains(joined, "systemd-oomd.service")
							if evKind == "user_journal" && !isOOMD {
								return platform.ExecResult{ExitCode: 0, Stdout: userKillLine}, nil
							}
							if evKind == "oomd_journal" && isOOMD {
								return platform.ExecResult{ExitCode: 0, Stdout: oomdKillLine}, nil
							}
							return platform.ExecResult{ExitCode: 0}, nil
						}
						// Simulate competing scope bumping cgroup oom_kill during the call.
						if evKind == "cgroup_counter" {
							_ = os.WriteFile(filepath.Join(scopeDir, "memory.events"), []byte("low 0\nhigh 1\nmax 1\noom 1\noom_kill 1\noom_group_kill 0\n"), 0o600)
						}
						if sc.launchErr != nil {
							return platform.ExecResult{}, sc.launchErr
						}
						return platform.ExecResult{ExitCode: sc.exitCode, Stderr: sc.stderr}, nil
					}),
				}
				out, err := rt.RunJob(t.Context(), JobRunRequest{
					ScopeName: scopeName, Target: "agent-01", SessionID: "s-h8",
					MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
				})
				if sc.wantErr && err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !sc.wantErr && err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if out.Killed || out.KillRecord != nil || out.Notice != "" || resetCalled {
					t.Fatalf("competing evidence falsely attributed: killed=%v rec=%+v notice=%q reset=%v", out.Killed, out.KillRecord, out.Notice, resetCalled)
				}
				if len(sink.Events()) != 0 {
					t.Fatalf("competing evidence emitted sink events: %+v", sink.Events())
				}
				if recs, rerr := rt.Reporter.logger.ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
					t.Fatalf("competing evidence persisted kill records: %+v (%v)", recs, rerr)
				}
			})
		}
	}

	// Positive control: fast owned OOM still reports and resets cleanly.
	t.Run("fast_owned_oom_control", func(t *testing.T) {
		t.Parallel()
		var launchedDesc string
		resetCalled := false
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "h8-ctrl.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h8-ctrl")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: scopeName}, nil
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
			ScopeName: "", Target: "agent-01", SessionID: "s-ctrl",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil || !out.Killed || out.KillRecord == nil || !resetCalled {
			t.Fatalf("fast owned OOM control failed: out=%+v err=%v reset=%v", out, err, resetCalled)
		}
	})
}

// TestFix7_H9CleanupRechecksInvocationAfterPersistenceAndBlocksReuse proves
// TSK-045 H9: cleanup rechecks Description, InvocationID, and failed state
// after durable persistence and skips reset on replacement during journal
// collection, replacement during persistence, or recheck uncertainty, while
// resetting unchanged owned scopes and preventing concurrent reuse during the
// reset window.
func TestFix7_H9CleanupRechecksInvocationAfterPersistenceAndBlocksReuse(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-h9.scope"

	// 1. Replacement during journal collection -> original kill persisted, 0 resets.
	t.Run("replacement_during_journal_collection", func(t *testing.T) {
		t.Parallel()
		var launchedDesc string
		replaced := false
		resetCalled := false
		scopeReads := 0
		logPath := filepath.Join(realTempDir(t), "h9-journal.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h9-j")
		rt.JournalLines = func(context.Context, string) ([]string, error) {
			replaced = true
			return nil, nil
		}
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			scopeReads++
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: scopeName}, nil
			}
			if replaced {
				return linux.ScopeUnitResult{
					LoadState:    "loaded",
					ActiveState:  "failed",
					SubState:     "failed",
					Result:       "oom-kill",
					InvocationID: "inv-replacement",
					Description:  "wskit-job-replacement",
				}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-original",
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
			ScopeName: "", Target: "agent-01", SessionID: "s-h9-j",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob: %v", err)
		}
		if !out.Killed || out.KillRecord == nil {
			t.Fatalf("original kill lost: %+v", out)
		}
		if scopeReads < 3 {
			t.Fatalf("expected post-persistence scope recheck (>=3 reads), got %d", scopeReads)
		}
		if resetCalled {
			t.Fatalf("ResetFailedScope ran against replacement invocation after journal collection")
		}
		if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 1 {
			t.Fatalf("original kill not persisted: %+v (%v)", recs, rerr)
		}
	})

	// 2. Replacement during persistence (same description, different InvocationID) -> 0 resets.
	t.Run("replacement_during_persistence", func(t *testing.T) {
		t.Parallel()
		var launchedDesc string
		resetCalled := false
		logPath := filepath.Join(realTempDir(t), "h9-persist.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h9-p")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(ctx context.Context, _ string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: scopeName}, nil
			}
			// Once the kill log has been durably persisted, simulate replacement
			// with the Description held constant and only InvocationID changed.
			if recs, rerr := NewKillLogger(logPath).ReadAll(ctx); rerr == nil && len(recs) > 0 {
				return linux.ScopeUnitResult{
					LoadState:    "loaded",
					ActiveState:  "failed",
					SubState:     "failed",
					Result:       "oom-kill",
					InvocationID: "inv-replacement-2",
					Description:  launchedDesc,
				}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-original-2",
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
			ScopeName: "", Target: "agent-01", SessionID: "s-h9-p",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob: %v", err)
		}
		if !out.Killed || resetCalled {
			t.Fatalf("expected original kill preserved and reset skipped: killed=%v reset=%v", out.Killed, resetCalled)
		}
	})

	// 3. Recheck uncertainty (post-persistence ScopeResult error) -> original kill
	//    persisted, reset skipped, warning delivered.
	t.Run("recheck_error_skips_cleanup", func(t *testing.T) {
		t.Parallel()
		var launchedDesc string
		resetCalled := false
		sink := contracttest.NewFakeSink(16)
		logPath := filepath.Join(realTempDir(t), "h9-uncertain.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-h9-unc")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(ctx context.Context, _ string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: scopeName}, nil
			}
			if recs, rerr := NewKillLogger(logPath).ReadAll(ctx); rerr == nil && len(recs) > 0 {
				return linux.ScopeUnitResult{}, errors.New("dbus unavailable on recheck")
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-uncertain",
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
			ScopeName: "", Target: "agent-01", SessionID: "s-h9-unc",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob: %v", err)
		}
		if !out.Killed || resetCalled {
			t.Fatalf("recheck uncertainty: killed=%v reset=%v, want true/false", out.Killed, resetCalled)
		}
		sawSkip := false
		for _, ev := range sink.Events() {
			if strings.Contains(ev.Text, "Scope cleanup skipped") {
				sawSkip = true
			}
		}
		if !sawSkip {
			t.Fatalf("recheck uncertainty emitted no skip warning: %+v", sink.Events())
		}
	})

	// 4. Unchanged owner positive control + concurrent reuse refusal during reset window.
	t.Run("unchanged_owner_resets_and_blocks_concurrent_reuse", func(t *testing.T) {
		t.Parallel()
		var (
			mu           sync.Mutex
			launchedDesc string
			inReset      bool
			scopeInReset int
		)
		resetEntered := make(chan string, 1)
		resetRelease := make(chan struct{})
		resetCount := 0
		logPath := filepath.Join(realTempDir(t), "h9-ctrl.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h9-ctrl")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(_ context.Context, name string) (linux.ScopeUnitResult, error) {
			mu.Lock()
			desc := launchedDesc
			if inReset {
				scopeInReset++
			}
			mu.Unlock()
			if desc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: name}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-unchanged",
				Description:  desc,
			}, nil
		}
		rt.ResetFailedScope = func(_ context.Context, name string) error {
			mu.Lock()
			inReset = true
			resetCount++
			mu.Unlock()
			resetEntered <- name
			<-resetRelease
			mu.Lock()
			inReset = false
			mu.Unlock()
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				mu.Lock()
				launchedDesc = extractDescriptionFlag(spec.Argv)
				mu.Unlock()
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		}
		done := make(chan error, 1)
		var out JobRunOutcome
		go func() {
			var err error
			out, err = rt.RunJob(t.Context(), JobRunRequest{
				ScopeName: "", Target: "agent-01", SessionID: "s-h9-ctrl",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
			})
			done <- err
		}()
		var activeScope string
		select {
		case activeScope = <-resetEntered:
		case err := <-done:
			t.Fatalf("unchanged owner RunJob exited before entering reset: %v", err)
		}
		// Concurrent RunJob attempting to reuse the same scope name during the
		// name-only reset window MUST be refused immediately by in-flight guard
		// with ErrScopeOccupied before even querying ScopeResult.
		_, reuseErr := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: activeScope, Target: "agent-01", SessionID: "s-h9-reuse",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
		})
		close(resetRelease)
		if !errors.Is(reuseErr, ErrScopeOccupied) {
			t.Fatalf("concurrent reuse during reset window err = %v, want ErrScopeOccupied", reuseErr)
		}
		if err := <-done; err != nil {
			t.Fatalf("unchanged owner RunJob: %v", err)
		}
		mu.Lock()
		gotScopeInReset := scopeInReset
		gotResetCount := resetCount
		mu.Unlock()
		if gotScopeInReset != 0 {
			t.Fatalf("concurrent reuse reached ScopeResult %d times during reset window, want 0", gotScopeInReset)
		}
		if !out.Killed || gotResetCount != 1 {
			t.Fatalf("unchanged owner: killed=%v resetCount=%d, want true/1", out.Killed, gotResetCount)
		}
	})
}

// TestFix7_M8UndatedAndMalformedJournalLinesRejectedWithAndWithoutCursor proves
// TSK-045 M8: undated and malformed-timestamp journal lines are rejected both
// with and without a cursor, while a delayed post-launch precise timestamp is
// accepted.
func TestFix7_M8UndatedAndMalformedJournalLinesRejectedWithAndWithoutCursor(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-m8-fix7.scope"
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	badLines := []struct {
		name string
		line string
	}{
		{"undated_user_line", "undated host systemd[4523]: " + scopeName + ": Failed with result 'oom-kill'.\n"},
		{"malformed_ts_user_line", "2026-99-99T99:99:99Z host systemd[4523]: " + scopeName + ": Failed with result 'oom-kill'.\n"},
		{"undated_oomd_line", "systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 90% > 60%\n"},
	}
	cursors := []struct {
		name   string
		stdout string
	}{
		{"with_cursor", "-- cursor: s=m8-cursor\n"},
		{"without_cursor", ""},
	}
	for _, cur := range cursors {
		for _, bl := range badLines {
			t.Run(cur.name+"_"+bl.name, func(t *testing.T) {
				t.Parallel()
				rt := NewJobRuntime(filepath.Join(realTempDir(t), "m8.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), contract.RunID("run-m8-"+cur.name+"-"+bl.name))
				rt.Now = func() time.Time { return base }
				rt.Launcher = linux.ScopeLauncher{
					SystemdRunBin: "/usr/bin/systemd-run",
					Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
						if strings.HasSuffix(spec.Argv[0], "systemctl") {
							return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n"}, nil
						}
						if strings.HasSuffix(spec.Argv[0], "journalctl") {
							if strings.Contains(strings.Join(spec.Argv, " "), "--show-cursor") {
								return platform.ExecResult{ExitCode: 0, Stdout: cur.stdout}, nil
							}
							return platform.ExecResult{ExitCode: 0, Stdout: bl.line}, nil
						}
						return platform.ExecResult{ExitCode: 137}, nil
					}),
				}
				out, err := rt.RunJob(t.Context(), JobRunRequest{
					ScopeName: scopeName, Target: "agent-01", SessionID: "s-m8",
					MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
				})
				if err != nil {
					t.Fatalf("RunJob: %v", err)
				}
				if out.Killed || out.KillRecord != nil {
					t.Fatalf("undated/malformed line was falsely accepted (%s, %s): %+v", cur.name, bl.name, out)
				}
				if recs, rerr := rt.Reporter.logger.ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
					t.Fatalf("undated/malformed line persisted record: %+v (%v)", recs, rerr)
				}
			})
		}
	}

	// Delayed positive control with valid cursor and precise timestamp after launch.
	t.Run("delayed_positive_control", func(t *testing.T) {
		t.Parallel()
		var clockMu sync.Mutex
		clock := base
		postLine := "2026-12-19T12:00:00.250000+00:00 host systemd[4523]: " + scopeName + ": Failed with result 'oom-kill'.\n"
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "m8-pos.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-m8-pos")
		rt.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return clock
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					if strings.Contains(strings.Join(spec.Argv, " "), "--show-cursor") {
						clockMu.Lock()
						clock = clock.Add(100 * time.Millisecond)
						clockMu.Unlock()
						return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=m8-pos\n"}, nil
					}
					return platform.ExecResult{ExitCode: 0, Stdout: postLine}, nil
				}
				clockMu.Lock()
				clock = base.Add(500 * time.Millisecond)
				clockMu.Unlock()
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m8-pos",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil || !out.Killed || out.KillRecord == nil {
			t.Fatalf("delayed positive control failed: out=%+v err=%v", out, err)
		}
	})
}

// TestFix7_M14JournalLineBufferBoundsRejectsIncompleteChunksAtAndAboveLimit
// proves TSK-045 M14: both user and systemd-oomd journal streams reject
// unterminated fragments below, at, and above the 64 KiB line bound on exit 1,
// while still matching complete newline-terminated lines at the limit or
// following an oversized line.
func TestFix7_M14JournalLineBufferBoundsRejectsIncompleteChunksAtAndAboveLimit(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-m14-fix7.scope"
	launchTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	realRunner := platform.OSCommandRunner{}

	sources := []struct {
		name   string
		isOOMD bool
		base   string
	}{
		{
			name:   "user_scope_journal",
			isOOMD: false,
			base:   "2026-12-19T12:00:01.000000+00:00 host systemd[4523]: " + scopeName + ": Failed with result 'oom-kill'.",
		},
		{
			name:   "systemd_oomd_journal",
			isOOMD: true,
			base:   "2026-12-19T12:00:01.000000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 90% > 60%",
		},
	}

	padTo := func(prefix string, total int) string {
		if len(prefix) >= total {
			return prefix[:total]
		}
		return prefix + strings.Repeat(" ", total-len(prefix))
	}

	for _, src := range sources {
		for _, tc := range []struct {
			name     string
			payload  string
			exitCode int
			wantKill bool
			wantErr  bool
		}{
			{
				name:     "below_limit_no_newline_exit_1",
				payload:  padTo(src.base, 65535),
				exitCode: 1,
				wantKill: false,
				wantErr:  true,
			},
			{
				name:     "at_limit_no_newline_exit_1",
				payload:  padTo(src.base, 65536),
				exitCode: 1,
				wantKill: false,
				wantErr:  true,
			},
			{
				name:     "above_limit_no_newline_exit_1",
				payload:  padTo(src.base, 70000),
				exitCode: 1,
				wantKill: false,
				wantErr:  true,
			},
			{
				name:     "at_limit_with_newline_exit_1",
				payload:  padTo(src.base, 65536) + "\n",
				exitCode: 1,
				wantKill: true,
				wantErr:  false,
			},
			{
				name:     "oversized_line_then_valid_following_line_exit_1",
				payload:  strings.Repeat("x", 70000) + "\n" + src.base + "\n",
				exitCode: 1,
				wantKill: true,
				wantErr:  false,
			},
		} {
			t.Run(src.name+"_"+tc.name, func(t *testing.T) {
				t.Parallel()
				payloadFile := filepath.Join(realTempDir(t), "payload.txt")
				if err := os.WriteFile(payloadFile, []byte(tc.payload), 0o600); err != nil {
					t.Fatal(err)
				}
				var clockMu sync.Mutex
				clock := launchTime
				rt := NewJobRuntime(filepath.Join(realTempDir(t), "m14.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(16), contract.RunID("run-m14-"+src.name+"-"+tc.name))
				rt.Now = func() time.Time {
					clockMu.Lock()
					defer clockMu.Unlock()
					return clock
				}
				rt.Launcher = linux.ScopeLauncher{
					SystemdRunBin: "/usr/bin/systemd-run",
					Runner: fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
						if strings.HasSuffix(spec.Argv[0], "systemctl") {
							return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n"}, nil
						}
						if strings.HasSuffix(spec.Argv[0], "journalctl") {
							joined := strings.Join(spec.Argv, " ")
							if strings.Contains(joined, "--show-cursor") {
								return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=m14-fix7\n"}, nil
							}
							if strings.Contains(joined, "systemd-oomd.service") != src.isOOMD {
								return platform.ExecResult{ExitCode: 0}, nil
							}
							return realRunner.Run(ctx, platform.ExecSpec{
								Argv:            []string{"/bin/sh", "-c", `cat "$1"; echo "stream failed" >&2; exit 1`, "_", payloadFile},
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
				if tc.wantErr && err == nil {
					t.Fatalf("expected journal inspection error, got nil (out=%+v)", out)
				}
				if !tc.wantErr && err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if out.Killed != tc.wantKill {
					t.Fatalf("out.Killed = %v, want %v (out=%+v)", out.Killed, tc.wantKill, out)
				}
				recs, rerr := rt.Reporter.logger.ReadAll(t.Context())
				if rerr != nil {
					t.Fatalf("ReadAll: %v", rerr)
				}
				wantRecs := 0
				if tc.wantKill {
					wantRecs = 1
				}
				if len(recs) != wantRecs {
					t.Fatalf("persisted records = %d, want %d", len(recs), wantRecs)
				}
			})
		}
	}
}

// TestFix7_M16ScopeInspectionFailuresSurfacedAndConfirmedEvidencePreserved
// proves TSK-045 M16:
//  1. Manager failure before launch refuses launch with an error.
//  2. Manager failure after launch (exit 137, empty journal, no counters)
//     surfaces a warning and returns an error with zero records.
//  3. Clean disappearance (LoadState=not-found, exit 0) is not an error.
//  4. Manager failure after launch alongside a confirmed journal event still
//     preserves and persists the confirmed kill while emitting a diagnostic.
func TestFix7_M16ScopeInspectionFailuresSurfacedAndConfirmedEvidencePreserved(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-m16.scope"
	launchTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	confirmedOOMDLine := "2026-12-19T12:00:01.000000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 90% > 60%\n"

	// 1. Manager failure BEFORE launch -> refuse launch with error.
	t.Run("manager_failure_before_launch", func(t *testing.T) {
		t.Parallel()
		launched := false
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "m16-pre.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-m16-pre")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					return platform.ExecResult{ExitCode: 1, Stderr: "Failed to connect to bus: No medium found"}, nil
				}
				launched = true
				return platform.ExecResult{ExitCode: 0}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m16-pre",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
		})
		if err == nil {
			t.Fatalf("preflight manager failure returned nil error")
		}
		if launched || out.Killed {
			t.Fatalf("preflight manager failure still launched or killed: launched=%v killed=%v", launched, out.Killed)
		}
	})

	// 2. Manager failure AFTER launch (runner-only fixture, clear preflight, exit 137,
	//    empty journal, no counters) -> returns error + emits warning + 0 records.
	t.Run("manager_failure_after_launch_no_other_evidence", func(t *testing.T) {
		t.Parallel()
		showCalls := 0
		sink := contracttest.NewFakeSink(16)
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "m16-post.jsonl"), "", realTempDir(t), 1001, sink, "run-m16-post")
		rt.Now = func() time.Time { return launchTime }
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					showCalls++
					if showCalls == 1 {
						return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n"}, nil
					}
					return platform.ExecResult{ExitCode: 1, Stderr: "Failed to connect to user manager"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					if strings.Contains(strings.Join(spec.Argv, " "), "--show-cursor") {
						return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=m16\n"}, nil
					}
					return platform.ExecResult{ExitCode: 0}, nil
				}
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m16-post",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err == nil {
			t.Fatalf("post-launch manager failure returned nil error, want scope inspection error")
		}
		if out.Killed || out.KillRecord != nil {
			t.Fatalf("post-launch manager failure fabricated kill: %+v", out)
		}
		sawWarn := false
		for _, ev := range sink.Events() {
			if strings.Contains(ev.Text, "Scope inspection failed") {
				sawWarn = true
			}
		}
		if !sawWarn {
			t.Fatalf("post-launch manager failure emitted no scope inspection warning: %+v", sink.Events())
		}
		if recs, rerr := rt.Reporter.logger.ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
			t.Fatalf("post-launch manager failure wrote records: %+v (%v)", recs, rerr)
		}
	})

	// 3. Clean disappearance (LoadState=not-found, exit 0) -> no error, no warning.
	t.Run("clean_disappearance_not_an_error", func(t *testing.T) {
		t.Parallel()
		sink := contracttest.NewFakeSink(8)
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "m16-clean.jsonl"), "", realTempDir(t), 1001, sink, "run-m16-clean")
		rt.Now = func() time.Time { return launchTime }
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					if strings.Contains(strings.Join(spec.Argv, " "), "--show-cursor") {
						return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=m16-clean\n"}, nil
					}
					return platform.ExecResult{ExitCode: 0}, nil
				}
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m16-clean",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"sleep", "5"},
		})
		if err != nil || out.Killed || len(sink.Events()) != 0 {
			t.Fatalf("clean disappearance: out=%+v err=%v events=%+v", out, err, sink.Events())
		}
	})

	// 4. Post-launch manager failure alongside a confirmed journal event ->
	//    confirmed kill is preserved and logged, warning is emitted, 0 resets.
	t.Run("manager_failure_after_launch_preserves_confirmed_journal_kill", func(t *testing.T) {
		t.Parallel()
		showCalls := 0
		resetCalled := false
		sink := contracttest.NewFakeSink(16)
		logPath := filepath.Join(realTempDir(t), "m16-journal.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-m16-j")
		rt.Now = func() time.Time { return launchTime }
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalled = true
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					showCalls++
					if showCalls == 1 {
						return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n"}, nil
					}
					return platform.ExecResult{ExitCode: 1, Stderr: "Failed to connect to user manager"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					joined := strings.Join(spec.Argv, " ")
					if strings.Contains(joined, "--show-cursor") {
						return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=m16-j\n"}, nil
					}
					if strings.Contains(joined, "systemd-oomd.service") {
						return platform.ExecResult{ExitCode: 0, Stdout: confirmedOOMDLine}, nil
					}
					return platform.ExecResult{ExitCode: 0}, nil
				}
				return platform.ExecResult{ExitCode: 137}, nil
			}),
		}
		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m16-j",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("confirmed journal kill with failed scope lookup returned err: %v", err)
		}
		if !out.Killed || out.KillRecord == nil || out.KillRecord.Source != KillSourceOOMD || resetCalled {
			t.Fatalf("expected confirmed oomd kill without reset: out=%+v reset=%v", out, resetCalled)
		}
		if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 1 {
			t.Fatalf("kill log = %+v (%v), want 1 record", recs, rerr)
		}
		sawScopeWarn := false
		for _, ev := range sink.Events() {
			if strings.Contains(ev.Text, "Scope inspection failed") {
				sawScopeWarn = true
			}
		}
		if !sawScopeWarn {
			t.Fatalf("expected scope inspection warning alongside confirmed kill, got %+v", sink.Events())
		}
	})
}
