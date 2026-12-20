package resourcelimits

import (
	"context"
	"errors"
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

func extractUnitFlag(argv []string) string {
	for _, arg := range argv {
		if after, ok := strings.CutPrefix(arg, "--unit="); ok {
			return after
		}
	}
	return ""
}

// TestFix8_H10ChildStderrCannotSuppressOrEraseOwnedOOM proves TSK-045 H10:
// Positive systemd manager ownership (matching Description, nonempty
// InvocationID, Result=oom-kill) takes precedence over mixed child stderr
// containing "Failed to start transient scope unit", recording the OOM before
// any cleanup, while a real launch rejection (without ownership) is still
// excluded cleanly.
func TestFix8_H10ChildStderrCannotSuppressOrEraseOwnedOOM(t *testing.T) {
	t.Parallel()
	const nestedStderr = "nested job: Failed to start transient scope unit: another.scope already exists.\n"

	// 1a. Owned OOM on explicit scope with nested child stderr diagnostic: MUST
	//     record 1 kill and emit 1 notice (never suppressed by child stderr) and
	//     never erase the scope without recording.
	t.Run("owned_oom_explicit_scope_with_nested_child_stderr", func(t *testing.T) {
		t.Parallel()
		const scopeName = "agent-job-h10-explicit.scope"
		var launchedDesc string
		resetCalls := 0
		sink := contracttest.NewFakeSink(16)
		logPath := filepath.Join(realTempDir(t), "h10-explicit.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-h10-explicit")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(_ context.Context, name string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: name}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-h10-explicit",
				Description:  launchedDesc,
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalls++
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				launchedDesc = extractDescriptionFlag(spec.Argv)
				return platform.ExecResult{ExitCode: 137, Stderr: nestedStderr}, nil
			}),
		}

		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-h10-explicit",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob(owned OOM explicit + child stderr): %v", err)
		}
		if !out.Killed || out.KillRecord == nil || out.Notice == "" {
			t.Fatalf("owned OOM suppressed by child stderr: out=%+v resetCalls=%d", out, resetCalls)
		}
		if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 1 {
			t.Fatalf("kill log = %+v (%v), want 1 record (resetCalls=%d)", recs, rerr, resetCalls)
		}
	})

	// 1b. Owned OOM on runtime-generated unique scope with nested child stderr
	//     diagnostic: MUST record 1 kill, emit 1 notice, return nil error, and
	//     only reset after durable recording.
	t.Run("owned_oom_with_nested_child_stderr", func(t *testing.T) {
		t.Parallel()
		var launchedDesc string
		resetCalls := 0
		resetSawLog := false
		sink := contracttest.NewFakeSink(16)
		logPath := filepath.Join(realTempDir(t), "h10-owned.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-h10-owned")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(_ context.Context, name string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: name}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-h10-owned",
				Description:  launchedDesc,
			}, nil
		}
		rt.ResetFailedScope = func(ctx context.Context, _ string) error {
			resetCalls++
			if recs, err := NewKillLogger(logPath).ReadAll(ctx); err == nil && len(recs) == 1 {
				resetSawLog = true
			}
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				launchedDesc = extractDescriptionFlag(spec.Argv)
				return platform.ExecResult{ExitCode: 137, Stderr: nestedStderr}, nil
			}),
		}

		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: "", Target: "agent-01", SessionID: "s-h10",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob(owned OOM + child stderr): %v", err)
		}
		if !out.Killed || out.KillRecord == nil || out.Notice == "" {
			t.Fatalf("owned OOM suppressed by child stderr: out=%+v", out)
		}
		if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 1 {
			t.Fatalf("kill log = %+v (%v), want 1 record", recs, rerr)
		}
		if resetCalls != 1 || !resetSawLog {
			t.Fatalf("resetCalls=%d resetSawLog=%v, want 1/true", resetCalls, resetSawLog)
		}
	})

	// 2. Real launch rejection (unit absent/unowned, exit 1, systemd-run
	//    rejection stderr): MUST produce 0 records, 0 notices, 0 resets.
	t.Run("real_rejection_fixture", func(t *testing.T) {
		t.Parallel()
		const scopeName = "agent-job-h10-rej.scope"
		resetCalls := 0
		sink := contracttest.NewFakeSink(16)
		logPath := filepath.Join(realTempDir(t), "h10-rej.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-h10-rej")
		rt.JournalLines = func(context.Context, string) ([]string, error) {
			return []string{"2026-12-19T12:00:00.000000+00:00 host systemd[4523]: " + scopeName + ": Failed with result 'oom-kill'."}, nil
		}
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: scopeName}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalls++
			return nil
		}
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
				return platform.ExecResult{
					ExitCode: 1,
					Stderr:   "Failed to start transient scope unit: Unit " + scopeName + " already exists.\n",
				}, nil
			}),
		}

		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-h10-rej",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
		})
		if err != nil {
			t.Fatalf("RunJob(real rejection): %v", err)
		}
		if out.Killed || out.KillRecord != nil || out.Notice != "" || resetCalls != 0 {
			t.Fatalf("real rejection attributed/reset: out=%+v resetCalls=%d", out, resetCalls)
		}
		if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
			t.Fatalf("real rejection persisted records: %+v (%v)", recs, rerr)
		}
	})
}

// TestFix8_H8LaterEventAfterDisappearanceRejectedWhileDelayedRetrievalAccepted
// proves TSK-045 H8 across both user-manager and systemd-oomd journal sources:
//  1. A same-name kill event created at T+1s AFTER observed disappearance at T
//     (with query running at T+2s) is rejected: 0 records, 0 notices.
//  2. Delayed retrieval at T+2s of an event created at T+400ms BEFORE observed
//     disappearance at T+500ms is accepted: 1 record, 1 notice.
//  3. Fast disappearance at T with event dated T is accepted: 1 record, 1 notice.
func TestFix8_H8LaterEventAfterDisappearanceRejectedWhileDelayedRetrievalAccepted(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-h8-fix8.scope"
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	sources := []struct {
		name   string
		isOOMD bool
		lineAt func(ts time.Time) string
	}{
		{
			name:   "user_journal",
			isOOMD: false,
			lineAt: func(ts time.Time) string {
				return ts.UTC().Format("2006-01-02T15:04:05.000000+00:00") + " host systemd[4523]: " + scopeName + ": Failed with result 'oom-kill'.\n"
			},
		},
		{
			name:   "oomd_journal",
			isOOMD: true,
			lineAt: func(ts time.Time) string {
				return ts.UTC().Format("2006-01-02T15:04:05.000000+00:00") + " host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 90% > 60%\n"
			},
		},
	}

	for _, src := range sources {
		t.Run(src.name+"_rejects_later_job_event_after_disappearance", func(t *testing.T) {
			t.Parallel()
			var clockMu sync.Mutex
			clock := base
			sink := contracttest.NewFakeSink(16)
			logPath := filepath.Join(realTempDir(t), "h8-later-"+src.name+".jsonl")
			rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, contract.RunID("run-h8-later-"+src.name))
			rt.Now = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return clock
			}
			rt.Launcher = linux.ScopeLauncher{
				SystemdRunBin: "/usr/bin/systemd-run",
				Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
					if strings.HasSuffix(spec.Argv[0], "systemctl") {
						return platform.ExecResult{
							ExitCode: 0,
							Stdout:   "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n",
						}, nil
					}
					if strings.HasSuffix(spec.Argv[0], "journalctl") {
						joined := strings.Join(spec.Argv, " ")
						if strings.Contains(joined, "--show-cursor") {
							return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=h8-later\n"}, nil
						}
						// Advance clock to T+2s during journal query and supply a
						// subsequent job's failure dated T+1s (after disappearance at T).
						clockMu.Lock()
						clock = base.Add(2 * time.Second)
						clockMu.Unlock()
						if strings.Contains(joined, "systemd-oomd.service") == src.isOOMD {
							return platform.ExecResult{ExitCode: 0, Stdout: src.lineAt(base.Add(1 * time.Second))}, nil
						}
						return platform.ExecResult{ExitCode: 0}, nil
					}
					// First job exits cleanly at T.
					return platform.ExecResult{ExitCode: 0}, nil
				}),
			}

			out, err := rt.RunJob(t.Context(), JobRunRequest{
				ScopeName: scopeName, Target: "agent-01", SessionID: "s-first",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
			})
			if err != nil {
				t.Fatalf("RunJob: %v", err)
			}
			if out.Killed || out.KillRecord != nil || out.Notice != "" || len(sink.Events()) != 0 {
				t.Fatalf("later event at T+1s after disappearance at T was falsely attributed: out=%+v events=%+v", out, sink.Events())
			}
			if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
				t.Fatalf("persisted records = %+v (%v), want 0", recs, rerr)
			}
		})

		t.Run(src.name+"_accepts_delayed_retrieval_of_pre_disappearance_event", func(t *testing.T) {
			t.Parallel()
			var clockMu sync.Mutex
			clock := base
			sink := contracttest.NewFakeSink(16)
			logPath := filepath.Join(realTempDir(t), "h8-delayed-"+src.name+".jsonl")
			rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, contract.RunID("run-h8-delayed-"+src.name))
			rt.Now = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return clock
			}
			rt.Launcher = linux.ScopeLauncher{
				SystemdRunBin: "/usr/bin/systemd-run",
				Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
					if strings.HasSuffix(spec.Argv[0], "systemctl") {
						return platform.ExecResult{
							ExitCode: 0,
							Stdout:   "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n",
						}, nil
					}
					if strings.HasSuffix(spec.Argv[0], "journalctl") {
						joined := strings.Join(spec.Argv, " ")
						if strings.Contains(joined, "--show-cursor") {
							return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=h8-delayed\n"}, nil
						}
						// Delayed retrieval at T+2s returning event created at T+400ms
						// (before observed disappearance at T+500ms).
						clockMu.Lock()
						clock = base.Add(2 * time.Second)
						clockMu.Unlock()
						if strings.Contains(joined, "systemd-oomd.service") == src.isOOMD {
							return platform.ExecResult{ExitCode: 0, Stdout: src.lineAt(base.Add(400 * time.Millisecond))}, nil
						}
						return platform.ExecResult{ExitCode: 0}, nil
					}
					// Job runs until T+500ms and is killed.
					clockMu.Lock()
					clock = base.Add(500 * time.Millisecond)
					clockMu.Unlock()
					return platform.ExecResult{ExitCode: 137}, nil
				}),
			}

			out, err := rt.RunJob(t.Context(), JobRunRequest{
				ScopeName: scopeName, Target: "agent-01", SessionID: "s-delayed",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
			})
			if err != nil {
				t.Fatalf("RunJob(delayed retrieval): %v", err)
			}
			if !out.Killed || out.KillRecord == nil || out.Notice == "" {
				t.Fatalf("delayed retrieval lost authentic kill: out=%+v", out)
			}
			if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 1 {
				t.Fatalf("delayed retrieval kill log = %+v (%v), want 1 record", recs, rerr)
			}
		})

		t.Run(src.name+"_fast_disappearance_control", func(t *testing.T) {
			t.Parallel()
			sink := contracttest.NewFakeSink(16)
			logPath := filepath.Join(realTempDir(t), "h8-fast-"+src.name+".jsonl")
			rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, contract.RunID("run-h8-fast-"+src.name))
			rt.Now = func() time.Time { return base }
			rt.Launcher = linux.ScopeLauncher{
				SystemdRunBin: "/usr/bin/systemd-run",
				Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
					if strings.HasSuffix(spec.Argv[0], "systemctl") {
						return platform.ExecResult{
							ExitCode: 0,
							Stdout:   "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n",
						}, nil
					}
					if strings.HasSuffix(spec.Argv[0], "journalctl") {
						joined := strings.Join(spec.Argv, " ")
						if strings.Contains(joined, "--show-cursor") {
							return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=h8-fast\n"}, nil
						}
						if strings.Contains(joined, "systemd-oomd.service") == src.isOOMD {
							return platform.ExecResult{ExitCode: 0, Stdout: src.lineAt(base)}, nil
						}
						return platform.ExecResult{ExitCode: 0}, nil
					}
					return platform.ExecResult{ExitCode: 137}, nil
				}),
			}

			out, err := rt.RunJob(t.Context(), JobRunRequest{
				ScopeName: scopeName, Target: "agent-01", SessionID: "s-fast",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
			})
			if err != nil {
				t.Fatalf("RunJob(fast disappearance): %v", err)
			}
			if !out.Killed || out.KillRecord == nil {
				t.Fatalf("fast disappearance control missed kill: out=%+v", out)
			}
		})
	}
}

// TestFix8_H9CrossRuntimeResetEmptyIDsAndNonFailedRecheck proves TSK-045 H9:
//  1. Two independent runtimes sharing one simulated manager with the same
//     explicit reusable scope name never clear another invocation via a
//     name-only reset-failed.
//  2. Two independent runtimes using runtime-generated unique scope names
//     (ScopeName=="") receive distinct physical unit names and A's paused reset
//     never affects B's failed scope.
//  3. Empty InvocationIDs (both initial and recheck empty) never trigger reset.
//  4. Non-failed recheck (ActiveState=active retaining prior Result=oom-kill)
//     never triggers reset.
//  5. Constant Description with changed InvocationID on recheck never triggers reset.
func TestFix8_H9CrossRuntimeResetEmptyIDsAndNonFailedRecheck(t *testing.T) {
	t.Parallel()

	// 1. Two independent runtimes sharing one simulated manager with the SAME
	//    explicit reusable scope name -> A must NOT clear B.
	t.Run("two_runtimes_same_explicit_scope_never_clears_other", func(t *testing.T) {
		t.Parallel()
		const sharedScope = "agent-job-h9-shared.scope"
		var (
			mu           sync.Mutex
			unitState    = linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: sharedScope}
			clearedOwner string
			resetCalls   int
		)
		makeRunner := func(invID string, onAfterRecheck func()) platform.CommandRunner {
			showCount := 0
			return fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					joined := strings.Join(spec.Argv, " ")
					if strings.Contains(joined, " show ") {
						mu.Lock()
						st := unitState
						mu.Unlock()
						showCount++
						out := "LoadState=" + st.LoadState + "\nActiveState=" + st.ActiveState + "\nSubState=" + st.SubState +
							"\nResult=" + st.Result + "\nInvocationID=" + st.InvocationID + "\nDescription=" + st.Description + "\n"
						if showCount == 3 && onAfterRecheck != nil {
							onAfterRecheck()
						}
						return platform.ExecResult{ExitCode: 0, Stdout: out}, nil
					}
					if strings.Contains(joined, " reset-failed ") {
						mu.Lock()
						resetCalls++
						if unitState.InvocationID != "" && unitState.InvocationID != invID {
							clearedOwner = unitState.InvocationID
						}
						unitState = linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: sharedScope}
						mu.Unlock()
						return platform.ExecResult{ExitCode: 0}, nil
					}
				}
				desc := extractDescriptionFlag(spec.Argv)
				mu.Lock()
				unitState = linux.ScopeUnitResult{
					LoadState:    "loaded",
					ActiveState:  "failed",
					SubState:     "failed",
					Result:       "oom-kill",
					InvocationID: invID,
					Description:  desc,
				}
				mu.Unlock()
				return platform.ExecResult{ExitCode: 137}, nil
			})
		}

		rtA := NewJobRuntime(filepath.Join(realTempDir(t), "a.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h9-a")
		rtB := NewJobRuntime(filepath.Join(realTempDir(t), "b.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h9-b")
		rtA.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rtB.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }

		bFailed := make(chan struct{})
		releaseB := make(chan struct{})
		rtB.JournalLines = func(context.Context, string) ([]string, error) {
			close(bFailed)
			<-releaseB
			return nil, nil
		}
		bDone := make(chan error, 1)
		rtA.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: makeRunner("inv-a", func() {
				// Simulate external clear + unload + runtime B launching same name into failed state
				// right after A's final recheck and before A's name-only reset executes.
				mu.Lock()
				unitState = linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: sharedScope}
				mu.Unlock()
				go func() {
					_, err := rtB.RunJob(t.Context(), JobRunRequest{
						ScopeName: sharedScope, Target: "agent-01", SessionID: "s-b",
						MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
					})
					bDone <- err
				}()
				<-bFailed
			}),
		}
		rtB.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner:        makeRunner("inv-b", nil),
		}

		outA, errA := rtA.RunJob(t.Context(), JobRunRequest{
			ScopeName: sharedScope, Target: "agent-01", SessionID: "s-a",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		// If A skipped automatic name-only reset (so bFailed wasn't triggered during A's recheck),
		// run B now and ensure both A and B record their kills without cross-clearing.
		select {
		case <-bFailed:
			close(releaseB)
			if errB := <-bDone; errB != nil {
				t.Fatalf("rtB.RunJob: %v", errB)
			}
		default:
			close(releaseB)
			mu.Lock()
			unitState = linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: sharedScope}
			mu.Unlock()
			outB, errB := rtB.RunJob(t.Context(), JobRunRequest{
				ScopeName: sharedScope, Target: "agent-01", SessionID: "s-b",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
			})
			if errB != nil || !outB.Killed {
				t.Fatalf("rtB.RunJob: out=%+v err=%v", outB, errB)
			}
		}
		if errA != nil || !outA.Killed {
			t.Fatalf("rtA.RunJob: out=%+v err=%v", outA, errA)
		}
		mu.Lock()
		gotCleared := clearedOwner
		gotResets := resetCalls
		mu.Unlock()
		if gotCleared != "" {
			t.Fatalf("runtime A's name-only reset cleared another runtime's failed scope %q!", gotCleared)
		}
		if gotResets != 0 {
			t.Fatalf("reusable explicit scope ran %d automatic name-only resets, want 0", gotResets)
		}
	})

	// 2. Empty InvocationIDs (both initial and recheck empty) on unique scope -> 0 resets.
	t.Run("empty_invocation_id_never_resets", func(t *testing.T) {
		t.Parallel()
		var launchedDesc string
		resetCalls := 0
		rt := NewJobRuntime(filepath.Join(realTempDir(t), "h9-empty-id.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h9-empty-id")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(_ context.Context, name string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: name}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "",
				Description:  launchedDesc,
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalls++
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
			ScopeName: "", Target: "agent-01", SessionID: "s-empty-id",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob(empty InvocationID): %v", err)
		}
		if !out.Killed || resetCalls != 0 {
			t.Fatalf("empty InvocationID: killed=%v resetCalls=%d, want true/0", out.Killed, resetCalls)
		}
	})

	// 3. Non-failed recheck (ActiveState=active retaining prior Result=oom-kill) -> 0 resets.
	t.Run("nonfailed_active_recheck_never_resets", func(t *testing.T) {
		t.Parallel()
		var launchedDesc string
		resetCalls := 0
		logPath := filepath.Join(realTempDir(t), "h9-nonfailed.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h9-nonfailed")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(ctx context.Context, name string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: name}, nil
			}
			// On post-persistence recheck, unit is active (non-failed) while retaining prior Result=oom-kill.
			if recs, rerr := NewKillLogger(logPath).ReadAll(ctx); rerr == nil && len(recs) > 0 {
				return linux.ScopeUnitResult{
					LoadState:    "loaded",
					ActiveState:  "active",
					SubState:     "running",
					Result:       "oom-kill",
					InvocationID: "inv-h9-active",
					Description:  launchedDesc,
				}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-h9-active",
				Description:  launchedDesc,
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalls++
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
			ScopeName: "", Target: "agent-01", SessionID: "s-nonfailed",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob(nonfailed recheck): %v", err)
		}
		if !out.Killed || resetCalls != 0 {
			t.Fatalf("nonfailed recheck: killed=%v resetCalls=%d, want true/0", out.Killed, resetCalls)
		}
	})

	// 4. Constant Description with changed InvocationID on recheck -> 0 resets.
	t.Run("constant_description_changed_invocation_id_never_resets", func(t *testing.T) {
		t.Parallel()
		var launchedDesc string
		resetCalls := 0
		logPath := filepath.Join(realTempDir(t), "h9-const-desc.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-h9-const-desc")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(ctx context.Context, name string) (linux.ScopeUnitResult, error) {
			if launchedDesc == "" {
				return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: name}, nil
			}
			if recs, rerr := NewKillLogger(logPath).ReadAll(ctx); rerr == nil && len(recs) > 0 {
				return linux.ScopeUnitResult{
					LoadState:    "loaded",
					ActiveState:  "failed",
					SubState:     "failed",
					Result:       "oom-kill",
					InvocationID: "inv-changed-only",
					Description:  launchedDesc, // Description held constant!
				}, nil
			}
			return linux.ScopeUnitResult{
				LoadState:    "loaded",
				ActiveState:  "failed",
				SubState:     "failed",
				Result:       "oom-kill",
				InvocationID: "inv-original-only",
				Description:  launchedDesc,
			}, nil
		}
		rt.ResetFailedScope = func(context.Context, string) error {
			resetCalls++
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
			ScopeName: "", Target: "agent-01", SessionID: "s-const-desc",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("RunJob(constant desc changed id): %v", err)
		}
		if !out.Killed || resetCalls != 0 {
			t.Fatalf("constant desc changed id: killed=%v resetCalls=%d, want true/0", out.Killed, resetCalls)
		}
	})

	// 5. Two independent runtimes using runtime-generated unique scope names
	//    (ScopeName=="") receive disjoint physical names; A's paused reset
	//    clears ONLY A's scope and never touches B's failed scope.
	t.Run("two_runtimes_unique_generated_scopes_isolated", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			units = make(map[string]linux.ScopeUnitResult)
		)
		aResetEntered := make(chan string, 1)
		aResetRelease := make(chan struct{})
		makeRunner := func(invID string, pauseReset bool) platform.CommandRunner {
			return fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					unit := spec.Argv[len(spec.Argv)-1]
					joined := strings.Join(spec.Argv, " ")
					if strings.Contains(joined, " show ") {
						mu.Lock()
						st, ok := units[unit]
						mu.Unlock()
						if !ok {
							st = linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: unit}
						}
						out := "LoadState=" + st.LoadState + "\nActiveState=" + st.ActiveState + "\nSubState=" + st.SubState +
							"\nResult=" + st.Result + "\nInvocationID=" + st.InvocationID + "\nDescription=" + st.Description + "\n"
						return platform.ExecResult{ExitCode: 0, Stdout: out}, nil
					}
					if strings.Contains(joined, " reset-failed ") {
						if pauseReset {
							aResetEntered <- unit
							<-aResetRelease
						}
						mu.Lock()
						delete(units, unit)
						mu.Unlock()
						return platform.ExecResult{ExitCode: 0}, nil
					}
				}
				unit := extractUnitFlag(spec.Argv)
				desc := extractDescriptionFlag(spec.Argv)
				mu.Lock()
				units[unit] = linux.ScopeUnitResult{
					LoadState:    "loaded",
					ActiveState:  "failed",
					SubState:     "failed",
					Result:       "oom-kill",
					InvocationID: invID,
					Description:  desc,
				}
				mu.Unlock()
				return platform.ExecResult{ExitCode: 137}, nil
			})
		}

		rtA := NewJobRuntime(filepath.Join(realTempDir(t), "uniq-a.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-uniq-a")
		rtB := NewJobRuntime(filepath.Join(realTempDir(t), "uniq-b.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), "run-uniq-b")
		rtA.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rtB.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rtA.Launcher = linux.ScopeLauncher{SystemdRunBin: "/usr/bin/systemd-run", Runner: makeRunner("inv-uniq-a", true)}
		rtB.Launcher = linux.ScopeLauncher{SystemdRunBin: "/usr/bin/systemd-run", Runner: makeRunner("inv-uniq-b", false)}

		bHold := make(chan struct{})
		bReady := make(chan string, 1)
		rtB.JournalLines = func(_ context.Context, name string) ([]string, error) {
			bReady <- name
			<-bHold
			return nil, nil
		}

		type resPair struct {
			out JobRunOutcome
			err error
		}
		aDone := make(chan resPair, 1)
		go func() {
			out, err := rtA.RunJob(t.Context(), JobRunRequest{
				ScopeName: "", Target: "agent-01", SessionID: "s-uniq-a",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
			})
			aDone <- resPair{out, err}
		}()

		var scopeA string
		select {
		case scopeA = <-aResetEntered:
		case resA := <-aDone:
			t.Fatalf("rtA exited before entering reset: %+v (%v)", resA.out, resA.err)
		}
		bDone := make(chan resPair, 1)
		go func() {
			out, err := rtB.RunJob(t.Context(), JobRunRequest{
				ScopeName: "", Target: "agent-01", SessionID: "s-uniq-b",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
			})
			bDone <- resPair{out, err}
		}()

		var scopeB string
		select {
		case scopeB = <-bReady:
		case resB := <-bDone:
			close(aResetRelease)
			t.Fatalf("rtB exited before reaching journal collection: %+v (%v)", resB.out, resB.err)
		}
		if scopeA == "" || scopeB == "" || scopeA == scopeB {
			t.Fatalf("expected distinct generated scope names, got A=%q B=%q", scopeA, scopeB)
		}
		// Release A's reset while B is still in journal collection in failed state.
		close(aResetRelease)
		resA := <-aDone
		if resA.err != nil || !resA.out.Killed {
			t.Fatalf("rtA failed: %+v (%v)", resA.out, resA.err)
		}
		// B's failed scope MUST still exist intact!
		mu.Lock()
		stB, bExists := units[scopeB]
		_, aStillExists := units[scopeA]
		mu.Unlock()
		if !bExists || stB.InvocationID != "inv-uniq-b" {
			t.Fatalf("rtA reset cleared or disturbed rtB's scope %q: exists=%v state=%+v", scopeB, bExists, stB)
		}
		if aStillExists {
			t.Fatalf("rtA's own scope %q was not reset", scopeA)
		}
		close(bHold)
		resB := <-bDone
		if resB.err != nil || !resB.out.Killed {
			t.Fatalf("rtB failed: %+v (%v)", resB.out, resB.err)
		}
	})
}

// TestFix8_M17StopRequestNeverTurnsFailedStartOrNormalExitIntoRunnerKill proves
// TSK-045 M17:
//  1. A stop trigger delivered during startup before a child starts preserves
//     the start error and emits zero kill records and zero notices.
//  2. Cancellation before start (context.Canceled without started child)
//     preserves the error and emits zero kill records.
//  3. A stop request racing normal exit (ExitCode 0) emits zero kill records.
func TestFix8_M17StopRequestNeverTurnsFailedStartOrNormalExitIntoRunnerKill(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-m17.scope"
	startErr := errors.New("start /usr/bin/systemd-run: permission denied")

	t.Run("stop_trigger_during_startup_preserves_start_error", func(t *testing.T) {
		t.Parallel()
		sink := contracttest.NewFakeSink(16)
		logPath := filepath.Join(realTempDir(t), "m17-start-err.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-m17-start")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: scopeName}, nil
		}
		stopCh := make(chan string, 1)
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(ctx context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
				// Deliver stop trigger during startup, wait for cancellation,
				// and return a start error without starting a child.
				stopCh <- "runner guard stop"
				<-ctx.Done()
				return platform.ExecResult{}, startErr
			}),
		}

		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m17-start",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB,
			RunnerStopTrigger: stopCh,
			Command:           []string{"cargo", "test"},
		})
		if !errors.Is(err, startErr) {
			t.Fatalf("start error with stop trigger = %v, want %v", err, startErr)
		}
		if out.Killed || out.KillRecord != nil || out.Notice != "" || len(sink.Events()) != 0 {
			t.Fatalf("failed start turned into runner kill: out=%+v events=%+v", out, sink.Events())
		}
		if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
			t.Fatalf("persisted records = %+v (%v), want 0", recs, rerr)
		}
	})

	t.Run("cancellation_before_child_start_no_kill", func(t *testing.T) {
		t.Parallel()
		sink := contracttest.NewFakeSink(16)
		logPath := filepath.Join(realTempDir(t), "m17-cancel-pre.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-m17-cancel")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: scopeName}, nil
		}
		stopCh := make(chan string, 1)
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(ctx context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
				stopCh <- "runner guard stop"
				<-ctx.Done()
				return platform.ExecResult{ExitCode: 0}, ctx.Err()
			}),
		}

		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m17-cancel",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB,
			RunnerStopTrigger: stopCh,
			Command:           []string{"cargo", "test"},
		})
		if err == nil {
			t.Fatalf("cancellation before start returned nil error")
		}
		if out.Killed || out.KillRecord != nil || out.Notice != "" {
			t.Fatalf("cancellation before start fabricated runner kill: out=%+v", out)
		}
		if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
			t.Fatalf("persisted records = %+v (%v), want 0", recs, rerr)
		}
	})

	t.Run("stop_request_racing_normal_exit_no_kill", func(t *testing.T) {
		t.Parallel()
		sink := contracttest.NewFakeSink(16)
		logPath := filepath.Join(realTempDir(t), "m17-normal.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-m17-normal")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(context.Context, string) (linux.ScopeUnitResult, error) {
			return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: scopeName}, nil
		}
		stopCh := make(chan string, 1)
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if spec.OnStart != nil {
					spec.OnStart(4242)
				}
				stopCh <- "runner guard stop"
				<-ctx.Done()
				// Child completed normally right as stop arrived.
				return platform.ExecResult{ExitCode: 0}, nil
			}),
		}

		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m17-normal",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB,
			RunnerStopTrigger: stopCh,
			Command:           []string{"true"},
		})
		if err != nil {
			t.Fatalf("normal exit racing stop request err = %v, want nil", err)
		}
		if out.Killed || out.KillRecord != nil || out.Notice != "" {
			t.Fatalf("normal exit racing stop request fabricated runner kill: out=%+v", out)
		}
		if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 0 {
			t.Fatalf("persisted records = %+v (%v), want 0", recs, rerr)
		}
	})

	t.Run("running_child_stopped_via_os_command_runner", func(t *testing.T) {
		t.Parallel()
		realRunner := platform.OSCommandRunner{}
		sink := contracttest.NewFakeSink(16)
		logPath := filepath.Join(realTempDir(t), "m17-running.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-m17-running")
		rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
		rt.ScopeResult = func(_ context.Context, name string) (linux.ScopeUnitResult, error) {
			return linux.ScopeUnitResult{LoadState: "not-found", ActiveState: "inactive", SubState: "dead", Result: "success", Description: name}, nil
		}
		stopCh := make(chan string, 1)
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				origOnStart := spec.OnStart
				return realRunner.Run(ctx, platform.ExecSpec{
					Argv: []string{"/bin/sh", "-c", "sleep 30"},
					OnStart: func(pid int) {
						if origOnStart != nil {
							origOnStart(pid)
						}
						stopCh <- "runner guard stop on live child"
					},
				})
			}),
		}

		out, err := rt.RunJob(t.Context(), JobRunRequest{
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m17-running",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB,
			RunnerStopTrigger: stopCh,
			Command:           []string{"sleep", "30"},
		})
		if err != nil {
			t.Fatalf("running child stopped by runner err = %v, want nil", err)
		}
		if !out.Killed || out.KillRecord == nil || out.KillRecord.Source != KillSourceRunner {
			t.Fatalf("running child stopped by runner = %+v, want KillSourceRunner", out)
		}
		if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 1 || recs[0].Source != KillSourceRunner {
			t.Fatalf("persisted records = %+v (%v), want 1 KillSourceRunner", recs, rerr)
		}
	})
}

// TestFix8_M16EmptyAndPartialScopeInspectionsRejectedBeforeAndAfterLaunch
// proves TSK-045 M16 follow-up: empty or partial exit-0 systemctl responses
// are rejected before launch and surfaced after launch, while explicit valid
// not-found absence and independently confirmed journal kills work cleanly.
func TestFix8_M16EmptyAndPartialScopeInspectionsRejectedBeforeAndAfterLaunch(t *testing.T) {
	t.Parallel()
	const scopeName = "agent-job-m16-fix8.scope"
	launchTime := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	confirmedOOMDLine := "2026-12-19T12:00:00.500000+00:00 host systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/" + scopeName + " due to memory pressure being 90% > 60%\n"

	incompletePayloads := []struct {
		name   string
		stdout string
	}{
		{"empty_stdout", ""},
		{"only_load_state", "LoadState=not-found\n"},
		{"only_active_state", "ActiveState=inactive\n"},
		{"missing_result", "LoadState=loaded\nActiveState=failed\nSubState=failed\n"},
	}

	for _, tc := range incompletePayloads {
		t.Run("preflight_"+tc.name, func(t *testing.T) {
			t.Parallel()
			launched := false
			rt := NewJobRuntime(filepath.Join(realTempDir(t), "m16-pre.jsonl"), "", realTempDir(t), 1001, contracttest.NewFakeSink(8), contract.RunID("run-m16-pre-"+tc.name))
			rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }
			rt.Launcher = linux.ScopeLauncher{
				SystemdRunBin: "/usr/bin/systemd-run",
				Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
					if strings.HasSuffix(spec.Argv[0], "systemctl") {
						return platform.ExecResult{ExitCode: 0, Stdout: tc.stdout}, nil
					}
					launched = true
					return platform.ExecResult{ExitCode: 0}, nil
				}),
			}
			_, err := rt.RunJob(t.Context(), JobRunRequest{
				ScopeName: scopeName, Target: "agent-01", SessionID: "s-m16-pre",
				MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"true"},
			})
			if err == nil {
				t.Fatalf("preflight %s returned nil error, want incomplete scope inspection error", tc.name)
			}
			if launched {
				t.Fatalf("preflight %s still launched job", tc.name)
			}
		})

		t.Run("post_exit_"+tc.name+"_no_independent_evidence", func(t *testing.T) {
			t.Parallel()
			showCalls := 0
			sink := contracttest.NewFakeSink(16)
			rt := NewJobRuntime(filepath.Join(realTempDir(t), "m16-post.jsonl"), "", realTempDir(t), 1001, sink, contract.RunID("run-m16-post-"+tc.name))
			rt.Now = func() time.Time { return launchTime }
			rt.Launcher = linux.ScopeLauncher{
				SystemdRunBin: "/usr/bin/systemd-run",
				Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
					if strings.HasSuffix(spec.Argv[0], "systemctl") {
						showCalls++
						if showCalls == 1 {
							return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n"}, nil
						}
						return platform.ExecResult{ExitCode: 0, Stdout: tc.stdout}, nil
					}
					if strings.HasSuffix(spec.Argv[0], "journalctl") {
						if strings.Contains(strings.Join(spec.Argv, " "), "--show-cursor") {
							return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=m16-fix8\n"}, nil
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
				t.Fatalf("post-exit %s returned nil error, want scope inspection error", tc.name)
			}
			if out.Killed || out.KillRecord != nil {
				t.Fatalf("post-exit %s fabricated kill: %+v", tc.name, out)
			}
			sawWarn := false
			for _, ev := range sink.Events() {
				if strings.Contains(ev.Text, "Scope inspection failed") {
					sawWarn = true
				}
			}
			if !sawWarn {
				t.Fatalf("post-exit %s emitted no scope inspection warning: %+v", tc.name, sink.Events())
			}
		})
	}

	// Positive control: empty post-exit lookup with independently confirmed journal
	// kill preserves and persists the confirmed kill while emitting a diagnostic.
	t.Run("post_exit_empty_preserves_confirmed_journal_kill", func(t *testing.T) {
		t.Parallel()
		showCalls := 0
		sink := contracttest.NewFakeSink(16)
		logPath := filepath.Join(realTempDir(t), "m16-fix8-j.jsonl")
		rt := NewJobRuntime(logPath, "", realTempDir(t), 1001, sink, "run-m16-fix8-j")
		rt.Now = func() time.Time { return launchTime }
		rt.Launcher = linux.ScopeLauncher{
			SystemdRunBin: "/usr/bin/systemd-run",
			Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					showCalls++
					if showCalls == 1 {
						return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nDescription=" + scopeName + "\n"}, nil
					}
					return platform.ExecResult{ExitCode: 0, Stdout: ""}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					joined := strings.Join(spec.Argv, " ")
					if strings.Contains(joined, "--show-cursor") {
						return platform.ExecResult{ExitCode: 0, Stdout: "-- cursor: s=m16-fix8-j\n"}, nil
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
			ScopeName: scopeName, Target: "agent-01", SessionID: "s-m16-fix8-j",
			MemoryHighBytes: 2 * giB, MemoryMaxBytes: 3 * giB, Command: []string{"cargo", "test"},
		})
		if err != nil {
			t.Fatalf("confirmed journal kill with empty post-exit lookup returned err: %v", err)
		}
		if !out.Killed || out.KillRecord == nil || out.KillRecord.Source != KillSourceOOMD {
			t.Fatalf("expected confirmed oomd kill: out=%+v", out)
		}
		if recs, rerr := NewKillLogger(logPath).ReadAll(t.Context()); rerr != nil || len(recs) != 1 {
			t.Fatalf("kill log = %+v (%v), want 1 record", recs, rerr)
		}
		sawWarn := false
		for _, ev := range sink.Events() {
			if strings.Contains(ev.Text, "Scope inspection failed") {
				sawWarn = true
			}
		}
		if !sawWarn {
			t.Fatalf("expected scope inspection warning alongside confirmed kill: %+v", sink.Events())
		}
	})
}
