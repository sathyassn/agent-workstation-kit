package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

var previewApprovalDigestPattern = regexp.MustCompile(`--approve-plan\s+([0-9a-f]{12})\b`)

// TestFix5_B5DarwinPressureCheckPreviewMatchesApplyAndBindsApproval proves TSK-045 B5:
//  1. With a stale newest record and a live older record, preview uses the same
//     read-only identity selection and names the live older job (zero signals,
//     zero kill logs); apply with that exact approval digest stops ONLY that job.
//  2. With all stale records, preview reports no verified live job and apply
//     sends zero signals and writes zero kill logs.
//  3. If the previewed job becomes stale between preview and apply while an older
//     job is still live, apply refuses and requires a fresh preview without
//     sending any signal to the older job or any other PID.
//  4. Apply without --approve-plan when a job would be stopped is refused with
//     zero signals.
func TestFix5_B5DarwinPressureCheckPreviewMatchesApplyAndBindsApproval(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	olderSpec := "job-old|1111|" + t0.Format(time.RFC3339) + "|sess-old|agentctl attach agent-01 sess-old|cargo build"
	newerSpec := "job-new|2222|" + t0.Add(time.Minute).Format(time.RFC3339) + "|sess-new|agentctl attach agent-01 sess-new|go test ./..."

	// 1. Stale newest + live older: preview must identify job-old (pid=1111), NOT job-new (pid=2222).
	var sigs1 []int
	olderAlive := true
	macLog1 := filepath.Join(realTempDir(t), "b5-mixed.jsonl")
	opts1 := Options{
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				GracePeriod: 10 * time.Millisecond,
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					if pid == 1111 && olderAlive {
						return darwin.ProcessIdentity{PID: 1111, StartedAt: t0, Command: "/opt/cargo/bin/cargo build"}, true, nil
					}
					return darwin.ProcessIdentity{}, false, nil
				}),
				Signal: func(pid int, sig unix.Signal) error {
					sigs1 = append(sigs1, pid)
					if pid == 1111 && sig == unix.SIGTERM {
						olderAlive = false
					}
					return nil
				},
			},
		},
	}
	var prevOut1, prevErr1 bytes.Buffer
	opts1.Stdout, opts1.Stderr = &prevOut1, &prevErr1
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain",
		"--log-path", macLog1,
		"--job", olderSpec,
		"--job", newerSpec,
	}, opts1); err != nil {
		t.Fatalf("preview(stale newest + live older) failed: %v (stderr=%q)", err, prevErr1.String())
	}
	if len(sigs1) != 0 {
		t.Fatalf("preview sent signals to PIDs %v, want none", sigs1)
	}
	if _, err := os.Stat(macLog1); !os.IsNotExist(err) {
		t.Fatalf("preview created kill log %q", macLog1)
	}
	if !strings.Contains(prevOut1.String(), "job-old") || !strings.Contains(prevOut1.String(), "pid=1111") {
		t.Fatalf("preview did not select live older job-old (pid=1111):\n%s", prevOut1.String())
	}
	if strings.Contains(prevOut1.String(), "job-new") {
		t.Fatalf("preview named stale job-new instead of verified live job-old:\n%s", prevOut1.String())
	}
	m1 := previewApprovalDigestPattern.FindStringSubmatch(prevOut1.String())
	if m1 == nil {
		t.Fatalf("preview output missing --approve-plan 12-char digest:\n%s", prevOut1.String())
	}
	digestOld := m1[1]

	// Apply WITHOUT --approve-plan must refuse with zero signals.
	var noAppOut, noAppErr bytes.Buffer
	opts1.Stdout, opts1.Stderr = &noAppOut, &noAppErr
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--plain",
		"--log-path", macLog1,
		"--job", olderSpec,
		"--job", newerSpec,
	}, opts1); err == nil {
		t.Fatalf("apply without --approve-plan succeeded, want refusal")
	}
	if len(sigs1) != 0 {
		t.Fatalf("unapproved apply sent signals to PIDs %v, want none", sigs1)
	}

	// Apply WITH exact approved digest stops ONLY job-old (pid=1111).
	var appOut1, appErr1 bytes.Buffer
	opts1.Stdout, opts1.Stderr = &appOut1, &appErr1
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", digestOld, "--plain",
		"--log-path", macLog1,
		"--job", olderSpec,
		"--job", newerSpec,
	}, opts1); err != nil {
		t.Fatalf("approved apply failed: %v (stderr=%q)", err, appErr1.String())
	}
	if len(sigs1) != 1 || sigs1[0] != 1111 {
		t.Fatalf("approved apply signalled PIDs %v, want [1111]", sigs1)
	}

	// 2. All stale records: preview names no job, apply sends zero signals and writes no kill log.
	var sigs2 []int
	macLog2 := filepath.Join(realTempDir(t), "b5-all-stale.jsonl")
	opts2 := Options{
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(_ context.Context, _ int) (darwin.ProcessIdentity, bool, error) {
					return darwin.ProcessIdentity{}, false, nil
				}),
				Signal: func(pid int, _ unix.Signal) error {
					sigs2 = append(sigs2, pid)
					return nil
				},
			},
		},
	}
	var prevOut2, prevErr2 bytes.Buffer
	opts2.Stdout, opts2.Stderr = &prevOut2, &prevErr2
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain",
		"--log-path", macLog2,
		"--job", olderSpec,
		"--job", newerSpec,
	}, opts2); err != nil {
		t.Fatalf("preview(all stale) failed: %v", err)
	}
	if !strings.Contains(prevOut2.String(), "no verified live heavy job") {
		t.Fatalf("preview(all stale) = %q, want no verified live heavy job notice", prevOut2.String())
	}
	var appOut2, appErr2 bytes.Buffer
	opts2.Stdout, opts2.Stderr = &appOut2, &appErr2
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--plain",
		"--log-path", macLog2,
		"--job", olderSpec,
		"--job", newerSpec,
	}, opts2); err != nil {
		t.Fatalf("apply(all stale) failed: %v", err)
	}
	if len(sigs2) != 0 {
		t.Fatalf("apply(all stale) sent signals %v, want none", sigs2)
	}
	if _, err := os.Stat(macLog2); !os.IsNotExist(err) {
		t.Fatalf("apply(all stale) created kill log %q", macLog2)
	}

	// 3. Change after preview: both job-new and job-old are live at preview ->
	//    preview selects job-new (pid=2222). Before apply, job-new exits while
	//    job-old remains live. Apply with job-new's digest MUST fail requiring a
	//    fresh preview and MUST NOT signal job-old (pid=1111) or any other PID!
	var sigs3 []int
	newerAlive3 := true
	olderAlive3 := true
	macLog3 := filepath.Join(realTempDir(t), "b5-drift.jsonl")
	opts3 := Options{
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				GracePeriod: 10 * time.Millisecond,
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					if pid == 2222 && newerAlive3 {
						return darwin.ProcessIdentity{PID: 2222, StartedAt: t0.Add(time.Minute), Command: "/usr/local/go/bin/go test ./..."}, true, nil
					}
					if pid == 1111 && olderAlive3 {
						return darwin.ProcessIdentity{PID: 1111, StartedAt: t0, Command: "/opt/cargo/bin/cargo build"}, true, nil
					}
					return darwin.ProcessIdentity{}, false, nil
				}),
				Signal: func(pid int, _ unix.Signal) error {
					sigs3 = append(sigs3, pid)
					return nil
				},
			},
		},
	}
	var prevOut3, prevErr3 bytes.Buffer
	opts3.Stdout, opts3.Stderr = &prevOut3, &prevErr3
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain",
		"--log-path", macLog3,
		"--job", olderSpec,
		"--job", newerSpec,
	}, opts3); err != nil {
		t.Fatalf("preview(both live) failed: %v", err)
	}
	m3 := previewApprovalDigestPattern.FindStringSubmatch(prevOut3.String())
	if m3 == nil || !strings.Contains(prevOut3.String(), "job-new") {
		t.Fatalf("preview(both live) did not select job-new with approval digest:\n%s", prevOut3.String())
	}
	digestNew := m3[1]

	// State changes after preview: job-new exits; job-old is still live.
	newerAlive3 = false
	var appOut3, appErr3 bytes.Buffer
	opts3.Stdout, opts3.Stderr = &appOut3, &appErr3
	err3 := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", digestNew, "--plain",
		"--log-path", macLog3,
		"--job", olderSpec,
		"--job", newerSpec,
	}, opts3)
	if err3 == nil {
		t.Fatalf("apply after preview target became stale succeeded, want refusal requiring fresh preview")
	}
	if len(sigs3) != 0 {
		t.Fatalf("apply after preview drift signalled PIDs %v, want 0 signals (must never fall back to job-old!)", sigs3)
	}
	if _, err := os.Stat(macLog3); !os.IsNotExist(err) {
		t.Fatalf("apply after preview drift wrote kill log %q", macLog3)
	}
}

// TestFix5_H7PreviewsOmitSensitiveArgsAndPreserveBoundaries proves TSK-045 H7:
// Both `wskit resource-limits run-job` and `wskit resource-limits pressure-check`
// previews render safe command summaries, omit sensitive arguments and raw
// resume text, strip control characters, and quote safe field boundaries.
func TestFix5_H7PreviewsOmitSensitiveArgsAndPreserveBoundaries(t *testing.T) {
	t.Parallel()
	// 1. Linux run-job preview with synthetic sensitive args, spaces, and control chars.
	var jobOut, jobErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "run-job", "--plain",
		"--unit-name", "agent-job-h7.scope",
		"--resume-command", "custom-resume --token RESUME_MARKER 'two words'\x1b[31m\r\n",
		"--memory-high-gib", "2",
		"--memory-max-gib", "3",
		"--", "echo", "--token", "DEMO_MARKER", "two words",
	}, Options{
		Stdout:          &jobOut,
		Stderr:          &jobErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits:  &ResourceLimitsOptions{OS: "linux"},
	}); err != nil {
		t.Fatalf("run-job preview failed: %v (stderr=%q)", err, jobErr.String())
	}
	gotJob := jobOut.String()
	for _, forbidden := range []string{"DEMO_MARKER", "RESUME_MARKER", "two words", "\x1b", "\r"} {
		if strings.Contains(gotJob, forbidden) {
			t.Errorf("run-job preview leaked %q:\n%s", forbidden, gotJob)
		}
	}
	if !strings.Contains(gotJob, `"echo"`) {
		t.Errorf("run-job preview missing quoted safe command summary:\n%s", gotJob)
	}

	// 2. macOS pressure-check preview with synthetic markers, spaces, and control chars.
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	var macOut, macErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain",
		"--job", "job-h7|4444|" + t0.Format(time.RFC3339) + "|sess-h7|custom-resume --token RESUME_MARKER 'two words'\x1b[31m|echo --token CMD_MARKER 'two words'\x07",
	}, Options{
		Stdout:          &macOut,
		Stderr:          &macErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					return darwin.ProcessIdentity{
						PID:       pid,
						StartedAt: t0,
						Command:   "/bin/echo --token CMD_MARKER 'two words'\x07",
					}, true, nil
				}),
			},
		},
	}); err != nil {
		t.Fatalf("pressure-check preview failed: %v (stderr=%q)", err, macErr.String())
	}
	gotMac := macOut.String()
	for _, forbidden := range []string{"CMD_MARKER", "RESUME_MARKER", "two words", "\x1b", "\x07"} {
		if strings.Contains(gotMac, forbidden) {
			t.Errorf("pressure-check preview leaked %q:\n%s", forbidden, gotMac)
		}
	}
	if !strings.Contains(gotMac, `"job-h7"`) || !strings.Contains(gotMac, `"echo"`) {
		t.Errorf("pressure-check preview missing quoted safe job/command summary:\n%s", gotMac)
	}

	// 3. CLI rejects zero RFC3339 timestamp on --job (H6 CLI surface).
	var zeroOut, zeroErr bytes.Buffer
	err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain",
		"--job", "job-zero|4444|0001-01-01T00:00:00Z|sess-z|agentctl attach agent-01 sess-z|echo ok",
	}, Options{
		Stdout:          &zeroOut,
		Stderr:          &zeroErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
		},
	})
	if err == nil || !errors.Is(err, ErrUsage) {
		t.Fatalf("pressure-check with zero RFC3339 timestamp = %v, want ErrUsage", err)
	}
}

// TestFix5_M10SharedStdoutStderrAndMonitorSinkRaceFree proves TSK-045 M10:
// An embedded caller passing the SAME unsynchronized *bytes.Buffer for both
// Stdout and Stderr while a real subprocess writes simultaneously to stdout and
// stderr and the background freeze monitor emits warnings to sink has ZERO
// data races under -race.
func TestFix5_M10SharedStdoutStderrAndMonitorSinkRaceFree(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux run-job shared-buffer concurrency test")
	}
	t.Parallel()

	tmp := realTempDir(t)
	uidStr := strconv.Itoa(os.Getuid())
	cgRoot := filepath.Join(tmp, "cgroup")
	jobsDir := filepath.Join(cgRoot, "user.slice", "user-"+uidStr+".slice", "user@"+uidStr+".service",
		linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName)
	if err := os.MkdirAll(jobsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	// Missing memory.pressure causes the freeze monitor to emit periodic warnings
	// to sink concurrently while the job writes stdout and stderr to the same buffer!
	policyPath := filepath.Join(tmp, "resource-limits.conf")
	policyBody := "job_memory_high_bytes=2147483648\njob_memory_max_bytes=3221225472\npressure_freeze_largest_job=true\n"
	if err := os.WriteFile(policyPath, []byte(policyBody), 0o600); err != nil {
		t.Fatal(err)
	}

	var combined bytes.Buffer
	realRunner := platform.OSCommandRunner{}
	runErr := Execute(t.Context(), []string{
		"resource-limits", "run-job", "--apply", "--plain",
		"--unit-name", "agent-job-m10.scope",
		"--target", "agent-01",
		"--session", "sess-m10",
		"--policy-path", policyPath,
		"--cgroup-root", cgRoot,
		"--log-path", filepath.Join(tmp, "kills.jsonl"),
		"--memory-high-gib", "2",
		"--memory-max-gib", "3",
		"--", "noisy-job",
	}, Options{
		Stdout:          &combined,
		Stderr:          &combined,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                 "linux",
			CgroupRoot:         cgRoot,
			FreezePollInterval: 5 * time.Millisecond,
			CommandRunner: cliFakeRunner(func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
				if strings.HasSuffix(spec.Argv[0], "systemctl") {
					return platform.ExecResult{ExitCode: 0, Stdout: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\n"}, nil
				}
				if strings.HasSuffix(spec.Argv[0], "journalctl") {
					return platform.ExecResult{ExitCode: 0}, nil
				}
				// Simultaneously write to stdout and stderr from parallel subshells.
				script := "(for i in $(seq 1 80); do printf 'OUT-%02d\\n' \"$i\"; done) & " +
					"(for i in $(seq 1 80); do printf 'ERR-%02d\\n' \"$i\" >&2; done) & wait"
				return realRunner.Run(ctx, platform.ExecSpec{
					Argv:            []string{"/bin/sh", "-c", script},
					Stdout:          spec.Stdout,
					Stderr:          spec.Stderr,
					MaxCaptureBytes: spec.MaxCaptureBytes,
				})
			}),
		},
	})
	// Note: monitor warning on missing memory.pressure is expected to surface an error or warning;
	// what matters is zero races on shared &combined and all 80 OUT + 80 ERR lines delivered!
	_ = runErr
	text := combined.String()
	if got := strings.Count(text, "OUT-"); got != 80 {
		t.Fatalf("combined buffer OUT- count = %d, want 80", got)
	}
	if got := strings.Count(text, "ERR-"); got != 80 {
		t.Fatalf("combined buffer ERR- count = %d, want 80", got)
	}
	_ = resourcelimits.KillSourceKernelOOM
}

// TestFix5_L1AgentsManualResumeCommandFlagWorksInPreview proves TSK-045 L1:
// AGENTS.md documents `--resume-command` (not `--resume-cmd`), and the flag
// succeeds in `wskit resource-limits run-job` preview.
func TestFix5_L1AgentsManualResumeCommandFlagWorksInPreview(t *testing.T) {
	t.Parallel()
	agentsBytes, err := os.ReadFile(filepath.Join("..", "..", "AGENTS.md"))
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	agentsText := string(agentsBytes)
	if strings.Contains(agentsText, "--resume-cmd") {
		t.Fatalf("AGENTS.md still contains invalid flag --resume-cmd")
	}
	if !strings.Contains(agentsText, "--resume-command") {
		t.Fatalf("AGENTS.md missing corrected flag --resume-command")
	}

	var out, errBuf bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "run-job", "--plain",
		"--unit-name", "agent-job-l1.scope",
		"--resume-command", "agentctl attach agent-01 sess-l1",
		"--memory-high-gib", "2",
		"--memory-max-gib", "3",
		"--", "echo", "ok",
	}, Options{
		Stdout:          &out,
		Stderr:          &errBuf,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits:  &ResourceLimitsOptions{OS: "linux"},
	}); err != nil {
		t.Fatalf("run-job preview with --resume-command failed: %v (stderr=%q)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "Preview only: pass --apply") {
		t.Fatalf("unexpected preview output:\n%s", out.String())
	}
}
