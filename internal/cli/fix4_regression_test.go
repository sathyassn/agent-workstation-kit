package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// TestFix4_B4PreviewIsReadOnlyAndSideEffectFree proves TSK-045 B4:
// without --apply, `wskit doctor`, `wskit resource-limits run-job`, and
// `wskit resource-limits pressure-check` are 100% read-only previews that
// never launch commands, never write baseline stores or kill logs, never touch
// cgroup.freeze, and never signal processes.
func TestFix4_B4PreviewIsReadOnlyAndSideEffectFree(t *testing.T) {
	t.Parallel()
	stateHome := realTempDir(t)
	getenv := func(k string) string {
		if k == "XDG_STATE_HOME" {
			return stateHome
		}
		return ""
	}

	// 1. `wskit doctor` without --apply measures read-only and writes NOTHING.
	cgroupRoot := realTempDir(t)
	for rel, body := range map[string]string{
		"system.slice": "anon 2147483648\nfile 0\nkernel 536870912\n",
		"user.slice":   "anon 4294967296\nfile 0\nkernel 536870912\n",
	} {
		dir := filepath.Join(cgroupRoot, rel)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "memory.stat"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var docOut, docErr bytes.Buffer
	if err := Execute(t.Context(), []string{"doctor", "--plain"}, Options{
		Stdout:          &docOut,
		Stderr:          &docErr,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		Doctor: &DoctorOptions{
			OS:         "linux",
			CgroupRoot: cgroupRoot,
			AgentUID:   1001,
		},
	}); err != nil {
		t.Fatalf("doctor preview failed: %v (stderr=%q)", err, docErr.String())
	}
	if !strings.Contains(docOut.String(), "preview") || !strings.Contains(docOut.String(), "--apply") {
		t.Fatalf("doctor preview output = %q, want preview notice", docOut.String())
	}
	if entries, err := os.ReadDir(stateHome); err != nil || len(entries) != 0 {
		t.Fatalf("doctor preview mutated stateHome: entries=%v err=%v", entries, err)
	}

	// 2. `wskit resource-limits run-job` without --apply NEVER invokes runner,
	//    NEVER creates a kill log, and NEVER touches cgroup.freeze.
	runCalls := 0
	runLog := filepath.Join(realTempDir(t), "should-not-exist.jsonl")
	var jobOut, jobErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "run-job", "--plain",
		"--unit-name", "agent-job-preview.scope",
		"--target", "agent-01",
		"--session", "sess-prev",
		"--log-path", runLog,
		"--memory-high-gib", "2",
		"--memory-max-gib", "3",
		"--", "go", "test", "./...",
	}, Options{
		Stdout:          &jobOut,
		Stderr:          &jobErr,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:         "linux",
			CgroupRoot: cgroupRoot,
			CommandRunner: cliFakeRunner(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
				runCalls++
				return platform.ExecResult{ExitCode: 0}, nil
			}),
		},
	}); err != nil {
		t.Fatalf("run-job preview failed: %v (stderr=%q)", err, jobErr.String())
	}
	if runCalls != 0 {
		t.Fatalf("run-job preview invoked CommandRunner %d times, want 0", runCalls)
	}
	if _, err := os.Stat(runLog); !os.IsNotExist(err) {
		t.Fatalf("run-job preview created kill log %q", runLog)
	}
	if !strings.Contains(jobOut.String(), "Preview only: pass --apply") || !strings.Contains(jobOut.String(), "agentctl attach agent-01 sess-prev") {
		t.Fatalf("run-job preview output missing expected preview details:\n%s", jobOut.String())
	}

	// 3. `wskit resource-limits pressure-check` without --apply at CRITICAL
	//    pressure performs only read-only identity verification, NEVER signals
	//    any job, and NEVER writes a kill log.
	signalCalls := 0
	lookupCalls := 0
	macLog := filepath.Join(realTempDir(t), "mac-should-not-exist.jsonl")
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	var macOut, macErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain",
		"--log-path", macLog,
		"--job", "job-prev|4444|" + t0.Format(time.RFC3339) + "|sess-mac|orca resume sess-mac|cargo build",
	}, Options{
		Stdout:          &macOut,
		Stderr:          &macErr,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					lookupCalls++
					return darwin.ProcessIdentity{PID: pid, StartedAt: t0, Command: "/opt/cargo/bin/cargo build"}, true, nil
				}),
				Signal: func(_ int, _ unix.Signal) error {
					signalCalls++
					return nil
				},
			},
		},
	}); err != nil {
		t.Fatalf("pressure-check preview failed: %v (stderr=%q)", err, macErr.String())
	}
	if lookupCalls == 0 {
		t.Fatalf("pressure-check preview skipped read-only identity lookup")
	}
	if signalCalls != 0 {
		t.Fatalf("pressure-check preview sent %d signals, want 0", signalCalls)
	}
	if _, err := os.Stat(macLog); !os.IsNotExist(err) {
		t.Fatalf("pressure-check preview created kill log %q", macLog)
	}
	if !strings.Contains(macOut.String(), "Preview only:") || !strings.Contains(macOut.String(), "--apply --approve-plan") {
		t.Fatalf("pressure-check preview output = %q, want preview notice with approval digest", macOut.String())
	}
}

// TestFix4_M1SIGTERMHelper runs as a child subprocess for
// TestFix4_M1SubprocessSIGTERMThawsFrozenScopeAndSurfacesCloseError, wiring
// signal.NotifyContext(os.Interrupt, syscall.SIGTERM) identically to cmd/wskit/main.go.
func TestFix4_M1SIGTERMHelper(t *testing.T) {
	cgroupRoot := os.Getenv("WSKIT_M1_CGROUP_ROOT")
	policyPath := os.Getenv("WSKIT_M1_POLICY_PATH")
	readyFile := os.Getenv("WSKIT_M1_READY_FILE")
	if cgroupRoot == "" || policyPath == "" || readyFile == "" {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logPath := filepath.Join(filepath.Dir(readyFile), "kills.jsonl")
	err := Execute(ctx, []string{
		"resource-limits", "run-job", "--apply", "--plain",
		"--unit-name", "agent-job-sigterm.scope",
		"--target", "agent-01",
		"--session", "sess-m1",
		"--policy-path", policyPath,
		"--cgroup-root", cgroupRoot,
		"--log-path", logPath,
		"--memory-high-gib", "2",
		"--memory-max-gib", "3",
		"--", "cargo", "build",
	}, Options{
		Stdout:          os.Stdout,
		Stderr:          os.Stderr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                 "linux",
			CgroupRoot:         cgroupRoot,
			FreezePollInterval: 10 * time.Millisecond,
			CommandRunner: cliFakeRunner(func(rctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					return platform.ExecResult{ExitCode: 0}, nil
				}
				_ = os.WriteFile(readyFile, []byte("started\n"), 0o600) //nolint:gosec // test helper temp path
				<-rctx.Done()
				return platform.ExecResult{ExitCode: 143}, rctx.Err()
			}),
		},
	})
	os.Exit(int(ExitCodeFor(err))) //nolint:forbidigo // test subprocess mirrors cmd/wskit/main.go exit handling
}

// TestFix4_M1SubprocessSIGTERMThawsFrozenScopeAndSurfacesCloseError proves TSK-045 M1:
//  1. A real subprocess running `wskit resource-limits run-job --apply` with
//     SIGTERM handling stops the freeze monitor and thaws `cgroup.freeze` back
//     to `0` when SIGTERM arrives while the job is frozen.
//  2. When thawing fails during shutdown, the CLI surfaces the cleanup error
//     instead of discarding `rt.Close` error.
func TestFix4_M1SubprocessSIGTERMThawsFrozenScopeAndSurfacesCloseError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux cgroup freezer subprocess test")
	}
	t.Parallel()

	tmp := realTempDir(t)
	uidStr := strconv.Itoa(os.Getuid())
	cgRoot := filepath.Join(tmp, "cgroup")
	jobsDir := filepath.Join(cgRoot, "user.slice", "user-"+uidStr+".slice", "user@"+uidStr+".service",
		linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName)
	scopeDir := filepath.Join(jobsDir, "agent-job-sigterm.scope")
	if err := os.MkdirAll(scopeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobsDir, "memory.pressure"),
		[]byte("some avg10=80.00 avg60=50.00 avg300=20.00 total=2000\nfull avg10=30.00 avg60=10.00 avg300=5.00 total=700\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scopeDir, "memory.current"), []byte("4294967296\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	freezeFile := filepath.Join(scopeDir, "cgroup.freeze")
	if err := os.WriteFile(freezeFile, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(tmp, "resource-limits.conf")
	policyBody := "job_memory_high_bytes=2147483648\njob_memory_max_bytes=3221225472\npressure_freeze_largest_job=true\npressure_freeze_avg10_threshold=60\npressure_thaw_avg10_threshold=30\n"
	if err := os.WriteFile(policyPath, []byte(policyBody), 0o600); err != nil {
		t.Fatal(err)
	}

	readyFile := filepath.Join(tmp, "ready")
	exePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- invokes current Go test binary for controlled SIGTERM thaw test.
	cmd := exec.CommandContext(t.Context(), exePath, "-test.run=^TestFix4_M1SIGTERMHelper$")
	cmd.Env = append(os.Environ(),
		"WSKIT_M1_CGROUP_ROOT="+cgRoot,
		"WSKIT_M1_POLICY_PATH="+policyPath,
		"WSKIT_M1_READY_FILE="+readyFile,
	)
	var subOut bytes.Buffer
	cmd.Stdout = &subOut
	cmd.Stderr = &subOut
	if err := cmd.Start(); err != nil {
		t.Fatalf("start subprocess: %v", err)
	}

	// Wait for the subprocess to start the job and freeze the scope to "1".
	deadline := time.Now().Add(5 * time.Second)
	frozen := false
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(freezeFile); err == nil && strings.TrimSpace(string(raw)) == "1" { //nolint:gosec // temp fixture
			frozen = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !frozen {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("subprocess did not freeze scope before SIGTERM; output:\n%s", subOut.String())
	}

	// Send real SIGTERM while pressure is still high and scope is frozen!
	if err := cmd.Process.Signal(unix.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	_ = cmd.Wait()

	// Scope MUST be thawed back to "0" and stay "0".
	raw, err := os.ReadFile(freezeFile) //nolint:gosec // temp fixture
	if err != nil {
		t.Fatalf("read cgroup.freeze after SIGTERM: %v", err)
	}
	if strings.TrimSpace(string(raw)) != "0" {
		t.Fatalf("cgroup.freeze after SIGTERM = %q, want \"0\" (thawed); output:\n%s", strings.TrimSpace(string(raw)), subOut.String())
	}

	// 2. Verify thaw failure during shutdown is surfaced (NOT discarded by CLI!).
	if os.Geteuid() != 0 {
		roTmp := realTempDir(t)
		roCg := filepath.Join(roTmp, "cgroup")
		roJobs := filepath.Join(roCg, "user.slice", "user-"+uidStr+".slice", "user@"+uidStr+".service",
			linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName)
		roScope := filepath.Join(roJobs, "agent-job-ro.scope")
		if err := os.MkdirAll(roScope, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(roJobs, "memory.pressure"),
			[]byte("some avg10=75.00 avg60=60.00 avg300=40.00 total=100\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(roScope, "memory.current"), []byte("1048576\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		roFreeze := filepath.Join(roScope, "cgroup.freeze")
		if err := os.WriteFile(roFreeze, []byte("0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roFreeze, 0o600) })

		var outRO, errRO bytes.Buffer
		runErr := Execute(t.Context(), []string{
			"resource-limits", "run-job", "--apply", "--plain",
			"--unit-name", "agent-job-ro.scope",
			"--target", "agent-01",
			"--session", "sess-ro",
			"--policy-path", policyPath,
			"--cgroup-root", roCg,
			"--log-path", filepath.Join(roTmp, "kills.jsonl"),
			"--memory-high-gib", "2",
			"--memory-max-gib", "3",
			"--", "true",
		}, Options{
			Stdout:          &outRO,
			Stderr:          &errRO,
			Version:         testVersion,
			checkExecutable: func() error { return nil },
			ResourceLimits: &ResourceLimitsOptions{
				OS:         "linux",
				CgroupRoot: roCg,
				CommandRunner: cliFakeRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
					if strings.HasSuffix(spec.Argv[0], "systemctl") {
						return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
					}
					if strings.HasSuffix(spec.Argv[0], "journalctl") {
						return platform.ExecResult{ExitCode: 0}, nil
					}
					// Wait for the live freeze monitor to freeze agent-job-ro.scope,
					// then make cgroup.freeze read-only so shutdown ThawAll fails.
					deadline := time.Now().Add(3 * time.Second)
					for time.Now().Before(deadline) {
						raw, err := os.ReadFile(roFreeze) //nolint:gosec // test fixture cgroup.freeze path
						if err == nil && strings.TrimSpace(string(raw)) == "1" {
							break
						}
						time.Sleep(20 * time.Millisecond)
					}
					if err := os.Chmod(roFreeze, 0o400); err != nil {
						t.Errorf("chmod roFreeze: %v", err)
					}
					return platform.ExecResult{ExitCode: 0}, nil
				}),
			},
		})
		if runErr == nil || !strings.Contains(runErr.Error(), "thaw") {
			t.Fatalf("run-job with unwritable cgroup.freeze = %v, want thaw cleanup error", runErr)
		}
	}
}

// TestFix4_M2DarwinSharedAccountKeepsDesktopAndUsesRealSysctlRAM proves TSK-045 M2:
//  1. On a shared macOS account (single topology or no config), `wskit doctor --apply`
//     keeps same-UID desktop applications and excludes only agent CLI subtrees.
//  2. On a dedicated separate macOS account (`topology = "separate"`), `wskit doctor --apply`
//     excludes the dedicated agent UID too.
//  3. `wskit resource-limits plan` on a 64 GiB Mac reads RAM from `sysctl -n hw.memsize`
//     (NOT hardcoded 16 GiB) and sizes the reserve to 15.0 GiB (10 GiB p95 * 1.5).
func TestFix4_M2DarwinSharedAccountKeepsDesktopAndUsesRealSysctlRAM(t *testing.T) {
	t.Parallel()
	clis := platform.RegisteredAgentCLIs()
	if len(clis) == 0 {
		t.Fatal("RegisteredAgentCLIs returned empty list")
	}
	cliA := clis[0]
	// Shared UID 501 runs desktop apps totaling 10 GiB (10485760 KiB) plus
	// agent CLI + child compiler totaling 8 GiB, plus separate agent UID 502 (2 GiB).
	psSnapshot := strings.Join([]string{
		"100 1 501 2097152 WindowServer /System/Library/PrivateFrameworks/SkyLight.framework/Resources/WindowServer",
		"200 1 501 4194304 Safari /Applications/Safari.app/Contents/MacOS/Safari",
		"300 1 501 4194304 Code /Applications/Visual Studio Code.app/Contents/MacOS/Electron",
		"500 300 501 1048576 " + cliA + " /opt/homebrew/bin/" + cliA,
		"501 500 501 7340032 compile /usr/local/go/pkg/tool/darwin_arm64/compile",
	}, "\n")

	// 1. Shared macOS account (no config) -> MUST record 10.00 GiB (NOT 0.00 GiB!).
	stateHome := realTempDir(t)
	sharedUID := 501
	getenv := func(k string) string {
		if k == "XDG_STATE_HOME" {
			return stateHome
		}
		return ""
	}
	var docOut, docErr bytes.Buffer
	if err := Execute(t.Context(), []string{"doctor", "--apply", "--plain"}, Options{
		Stdout:          &docOut,
		Stderr:          &docErr,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		Doctor: &DoctorOptions{
			OS:           "darwin",
			InvokerUID:   &sharedUID,
			EffectiveUID: &sharedUID,
			Runner: cliFakeRunner(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
				return platform.ExecResult{ExitCode: 0, Stdout: psSnapshot}, nil
			}),
		},
	}); err != nil {
		t.Fatalf("macOS shared-account doctor --apply failed: %v (stderr=%q)", err, docErr.String())
	}
	if !strings.Contains(docOut.String(), "10.00 GiB") {
		t.Fatalf("macOS shared-account doctor stdout = %q, want 10.00 GiB (desktop apps kept, agent tree excluded)", docOut.String())
	}

	// 2. `wskit resource-limits plan` on a 64 GiB Mac (NO MetricsReader override!
	//    Uses liveHostMetrics -> darwin.ReadTotalRAMBytes via sysctl -n hw.memsize)
	//    must read 64 GiB RAM and size fixed reserve to 15.0 GiB (10 GiB * 1.5)!
	var planOut, planErr bytes.Buffer
	if err := Execute(t.Context(), []string{"resource-limits", "plan", "--plain"}, Options{
		Stdout:          &planOut,
		Stderr:          &planErr,
		Getenv:          getenv,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:           "darwin",
			EffectiveUID: &sharedUID,
			CommandRunner: cliFakeRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if len(spec.Argv) == 3 && spec.Argv[1] == "-n" && spec.Argv[2] == "hw.memsize" {
					return platform.ExecResult{ExitCode: 0, Stdout: strconv.FormatUint(64*1024*1024*1024, 10) + "\n"}, nil
				}
				return platform.ExecResult{ExitCode: 1, Stderr: "unexpected command"}, nil
			}),
		},
	}); err != nil {
		t.Fatalf("macOS 64 GiB plan failed: %v (stderr=%q)", err, planErr.String())
	}
	if !strings.Contains(planOut.String(), "15.0 GiB fixed") || !strings.Contains(planOut.String(), "measured non-reclaimable p95 = 10.0 GiB") {
		t.Fatalf("macOS 64 GiB plan did not use real sysctl RAM + 10 GiB baseline:\n%s", planOut.String())
	}

	// 3. Dedicated separate macOS account (`topology = "separate"`, setup=human uid 501,
	//    agent=agent-01 uid 502) excludes UID 502 while keeping UID 501 desktop apps.
	sepCfg := filepath.Join(realTempDir(t), "mac-sep.toml")
	if err := os.WriteFile(sepCfg, []byte("topology = \"separate\"\n[accounts]\nsetup = \"human\"\nagent = \"agent-01\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	psSep := psSnapshot + "\n600 1 502 2097152 node /srv/work/worker.js\n"
	var sepOut, sepErr bytes.Buffer
	if err := Execute(t.Context(), []string{"doctor", "--apply", "--plain", "--config", sepCfg}, Options{
		Stdout:          &sepOut,
		Stderr:          &sepErr,
		Getenv:          func(k string) string { return realTempDir(t) },
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		Doctor: &DoctorOptions{
			OS:           "darwin",
			InvokerUID:   &sharedUID,
			EffectiveUID: &sharedUID,
			LookupUID: func(name string) (int, error) {
				if name == "agent-01" {
					return 502, nil
				}
				return 501, nil
			},
			Runner: cliFakeRunner(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
				return platform.ExecResult{ExitCode: 0, Stdout: psSep}, nil
			}),
		},
	}); err != nil {
		t.Fatalf("macOS separate-account doctor --apply failed: %v (stderr=%q)", err, sepErr.String())
	}
	if !strings.Contains(sepOut.String(), "10.00 GiB") {
		t.Fatalf("macOS separate-account doctor stdout = %q, want 10.00 GiB (dedicated agent UID 502 excluded)", sepOut.String())
	}
}

// TestFix4_M5CLIRejectsMissingOrPartialResumeMetadata proves TSK-045 M5 at the CLI.
func TestFix4_M5CLIRejectsMissingOrPartialResumeMetadata(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)

	// Linux run-job: missing or partial resume metadata fails in BOTH preview and --apply.
	for _, extra := range [][]string{
		{},
		{"--target", "agent-01"},
		{"--session", "sess-1"},
		{"--apply"},
		{"--apply", "--target", "agent-01"},
	} {
		args := append([]string{"resource-limits", "run-job", "--plain", "--unit-name", "agent-job-m5.scope"}, extra...)
		args = append(args, "--", "true")
		called := false
		var out, errBuf bytes.Buffer
		err := Execute(t.Context(), args, Options{
			Stdout:          &out,
			Stderr:          &errBuf,
			Version:         testVersion,
			checkExecutable: func() error { return nil },
			ResourceLimits: &ResourceLimitsOptions{
				OS: "linux",
				CommandRunner: cliFakeRunner(func(_ context.Context, _ platform.ExecSpec) (platform.ExecResult, error) {
					called = true
					return platform.ExecResult{ExitCode: 0}, nil
				}),
			},
		})
		if err == nil || !errors.Is(err, ErrUsage) {
			t.Fatalf("run-job(%v) err = %v, want ErrUsage", args, err)
		}
		if called {
			t.Fatalf("run-job(%v) invoked runner despite invalid resume metadata", args)
		}
	}

	// macOS pressure-check: empty resume command or empty job ID/command rejected in preview and --apply.
	badSpecs := []string{
		"job-1|1234|" + t0.Format(time.RFC3339) + "|sess-1||go test",
		"|1234|" + t0.Format(time.RFC3339) + "|sess-1|orca resume s1|go test",
		"job-1|1234|" + t0.Format(time.RFC3339) + "|sess-1|orca resume s1|",
	}
	for _, spec := range badSpecs {
		for _, applyFlag := range [][]string{{}, {"--apply"}} {
			args := append([]string{"resource-limits", "pressure-check", "--plain", "--job", spec}, applyFlag...)
			var out, errBuf bytes.Buffer
			err := Execute(t.Context(), args, Options{
				Stdout:          &out,
				Stderr:          &errBuf,
				Version:         testVersion,
				checkExecutable: func() error { return nil },
				ResourceLimits: &ResourceLimitsOptions{
					OS:                   "darwin",
					DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
				},
			})
			if err == nil || !errors.Is(err, ErrUsage) {
				t.Fatalf("pressure-check(%q, %v) err = %v, want ErrUsage", spec, applyFlag, err)
			}
		}
	}
}

// TestFix4_M6CLIRunJobStreamsStdoutAndStderrWithBoundedCapture proves TSK-045 M6:
// `wskit resource-limits run-job --apply` streams both stdout and stderr live
// without truncation or duplication when a job produces large output and fails.
func TestFix4_M6CLIRunJobStreamsStdoutAndStderrWithBoundedCapture(t *testing.T) {
	t.Parallel()
	const (
		outSize = 128 * 1024
		errSize = 96 * 1024
	)
	var cliOut, cliErr bytes.Buffer
	realRunner := platform.OSCommandRunner{}
	runErr := Execute(t.Context(), []string{
		"resource-limits", "run-job", "--apply", "--plain",
		"--unit-name", "agent-job-stream.scope",
		"--target", "agent-01",
		"--session", "sess-stream",
		"--log-path", filepath.Join(realTempDir(t), "kills.jsonl"),
		"--memory-high-gib", "2",
		"--memory-max-gib", "3",
		"--", "heavy-build",
	}, Options{
		Stdout:          &cliOut,
		Stderr:          &cliErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS: "linux",
			CommandRunner: cliFakeRunner(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					return platform.ExecResult{ExitCode: 0}, nil
				}
				// Execute a real noisy subprocess through OSCommandRunner using the
				// exact Stdout, Stderr, and MaxCaptureBytes passed by run-job!
				script := "head -c " + strconv.Itoa(outSize) + " /dev/zero | tr '\\0' 'O'; " +
					"head -c " + strconv.Itoa(errSize) + " /dev/zero | tr '\\0' 'E' >&2; exit 2"
				res, err := realRunner.Run(ctx, platform.ExecSpec{
					Argv:            []string{"/bin/sh", "-c", script},
					Stdout:          spec.Stdout,
					Stderr:          spec.Stderr,
					MaxCaptureBytes: spec.MaxCaptureBytes,
				})
				if len(res.Stdout) > linux.DefaultJobCaptureBytes || len(res.Stderr) > linux.DefaultJobCaptureBytes {
					t.Errorf("in-memory capture exceeded bound: stdout=%d stderr=%d limit=%d",
						len(res.Stdout), len(res.Stderr), linux.DefaultJobCaptureBytes)
				}
				return res, err
			}),
		},
	})
	if runErr == nil || !strings.Contains(runErr.Error(), "exited with status 2") {
		t.Fatalf("run-job error = %v, want status 2", runErr)
	}
	if cliOut.Len() != outSize || strings.Count(cliOut.String(), "O") != outSize {
		t.Fatalf("CLI stdout len = %d (count 'O'=%d), want %d (exact live stream without duplication)",
			cliOut.Len(), strings.Count(cliOut.String(), "O"), outSize)
	}
	// Stderr receives the exact job stderr stream plus the CLI's error summary line for exit status 2.
	if gotE := strings.Count(cliErr.String(), "E"); gotE != errSize {
		t.Fatalf("CLI stderr count('E') = %d, want %d (exact live stream without truncation or duplication)", gotE, errSize)
	}
}
