package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

type cliSequencePressureSource struct {
	levels []darwin.MemoryPressureLevel
	reads  atomic.Int32
}

func (s *cliSequencePressureSource) Level(context.Context) (darwin.MemoryPressureLevel, error) {
	idx := int(s.reads.Add(1) - 1)
	if idx < len(s.levels) {
		return s.levels[idx], nil
	}
	return s.levels[len(s.levels)-1], nil
}

// TestFix6_H7PreviewAndMalformedErrorOutputOmitSyntheticMarkers proves TSK-045 H7:
// Both run-job and pressure-check redact structured attach tokens, allow only
// known safe subcommands (never echoing positional args after python3), and
// omit raw input specifications from parse error output on stdout and stderr.
func TestFix6_H7PreviewAndMalformedErrorOutputOmitSyntheticMarkers(t *testing.T) {
	t.Parallel()
	synToken := "ghp_" + "ExampleSyntheticToken1234567890"

	// 1. Linux run-job preview: structured attach session matching a token
	//    pattern and `python3 DEMO_MARKER --token OTHER_MARKER`.
	var jobOut, jobErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "run-job", "--plain",
		"--unit-name", "agent-job-h7-fix6.scope",
		"--target", "agent-01",
		"--session", synToken,
		"--memory-high-gib", "2",
		"--memory-max-gib", "3",
		"--", "python3", "DEMO_MARKER", "--token", "OTHER_MARKER",
	}, Options{
		Stdout:          &jobOut,
		Stderr:          &jobErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits:  &ResourceLimitsOptions{OS: "linux"},
	}); err != nil {
		t.Fatalf("run-job preview failed: %v (stderr=%q)", err, jobErr.String())
	}
	combinedJob := jobOut.String() + "\n" + jobErr.String()
	for _, forbidden := range []string{synToken, "DEMO_MARKER", "OTHER_MARKER"} {
		if strings.Contains(combinedJob, forbidden) {
			t.Errorf("run-job preview leaked %q:\nstdout=%s\nstderr=%s", forbidden, jobOut.String(), jobErr.String())
		}
	}
	if !strings.Contains(jobOut.String(), `"python3"`) {
		t.Errorf("run-job preview missing safe command summary \"python3\":\n%s", jobOut.String())
	}

	// 2. Malformed Linux run-job inputs must not echo synthetic markers on stderr.
	for _, tc := range []struct {
		name   string
		args   []string
		marker string
	}{
		{
			name:   "invalid_target",
			args:   []string{"resource-limits", "run-job", "--plain", "--target", "bad TARGET_MARKER", "--session", "s1", "--", "echo", "ok"},
			marker: "TARGET_MARKER",
		},
		{
			name:   "invalid_unit_name",
			args:   []string{"resource-limits", "run-job", "--plain", "--unit-name", "bad UNIT_MARKER", "--target", "agent-01", "--session", "s1", "--memory-max-gib", "2", "--", "echo", "ok"},
			marker: "UNIT_MARKER",
		},
	} {
		var outBuf, errBuf bytes.Buffer
		err := Execute(t.Context(), tc.args, Options{
			Stdout:          &outBuf,
			Stderr:          &errBuf,
			Version:         testVersion,
			checkExecutable: func() error { return nil },
			ResourceLimits:  &ResourceLimitsOptions{OS: "linux"},
		})
		if err == nil {
			t.Errorf("%s succeeded, want error", tc.name)
		}
		if strings.Contains(outBuf.String()+errBuf.String(), tc.marker) {
			t.Errorf("%s leaked %q in stdout/stderr:\nstdout=%q\nstderr=%q", tc.name, tc.marker, outBuf.String(), errBuf.String())
		}
	}

	// 3. Valid macOS pressure-check preview with synthetic token in attach resume
	//    and python3 positional marker.
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	var macOut, macErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain",
		"--job", "job-h7|4444|" + t0.Format(time.RFC3339) + "|sess-h7|agentctl attach agent-01 " + synToken + "|python3 DEMO_MARKER --token OTHER_MARKER",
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
						Command:   "/usr/bin/python3 DEMO_MARKER --token OTHER_MARKER",
					}, true, nil
				}),
			},
		},
	}); err != nil {
		t.Fatalf("pressure-check preview failed: %v (stderr=%q)", err, macErr.String())
	}
	combinedMac := macOut.String() + "\n" + macErr.String()
	for _, forbidden := range []string{synToken, "DEMO_MARKER", "OTHER_MARKER"} {
		if strings.Contains(combinedMac, forbidden) {
			t.Errorf("pressure-check preview leaked %q:\nstdout=%s\nstderr=%s", forbidden, macOut.String(), macErr.String())
		}
	}

	// 4. Malformed macOS --job specifications must fail without printing raw markers.
	malformedSpecs := []struct {
		name   string
		spec   string
		marker string
	}{
		{
			name:   "five_fields_with_resume_marker",
			spec:   "job-bad|4444|" + t0.Format(time.RFC3339) + "|sess-bad|custom-resume --token RESUME_MARKER",
			marker: "RESUME_MARKER",
		},
		{
			name:   "bad_pid_with_marker",
			spec:   "job-bad|PID_MARKER|" + t0.Format(time.RFC3339) + "|sess-bad|agentctl attach a b|echo ok",
			marker: "PID_MARKER",
		},
		{
			name:   "bad_timestamp_with_marker",
			spec:   "job-bad|4444|TS_MARKER|sess-bad|agentctl attach a b|echo ok",
			marker: "TS_MARKER",
		},
		{
			name:   "missing_command_with_marker_in_id",
			spec:   "ID_MARKER|4444|" + t0.Format(time.RFC3339) + "|sess-bad|agentctl attach a b|",
			marker: "ID_MARKER",
		},
	}
	for _, tc := range malformedSpecs {
		var outBuf, errBuf bytes.Buffer
		err := Execute(t.Context(), []string{
			"resource-limits", "pressure-check", "--plain",
			"--job", tc.spec,
		}, Options{
			Stdout:          &outBuf,
			Stderr:          &errBuf,
			Version:         testVersion,
			checkExecutable: func() error { return nil },
			ResourceLimits: &ResourceLimitsOptions{
				OS:                   "darwin",
				DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			},
		})
		if err == nil || !errors.Is(err, ErrUsage) {
			t.Errorf("malformed --job (%s) err = %v, want ErrUsage", tc.name, err)
		}
		if strings.Contains(outBuf.String()+errBuf.String(), tc.marker) {
			t.Errorf("malformed --job (%s) leaked %q:\nstdout=%q\nstderr=%q", tc.name, tc.marker, outBuf.String(), errBuf.String())
		}
	}
}

// TestFix6_B5DarwinPressureCheckCLIDriftRefused proves TSK-045 B5 through the
// CLI surface: previewing `go test` at time T and then applying when the live
// process shifted by +1s or added `./other` refuses with zero signals and no log.
func TestFix6_B5DarwinPressureCheckCLIDriftRefused(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	spec := "job-b5|5151|" + t0.Format(time.RFC3339) + "|sess-b5|agentctl attach agent-01 sess-b5|go test"

	live := darwin.ProcessIdentity{PID: 5151, StartedAt: t0, Command: "/usr/local/go/bin/go test"}
	var sigs []int
	logPath := filepath.Join(realTempDir(t), "b5-cli.jsonl")
	opts := Options{
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				GracePeriod: 10 * time.Millisecond,
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					if pid == 5151 {
						return live, true, nil
					}
					return darwin.ProcessIdentity{}, false, nil
				}),
				Signal: func(pid int, _ unix.Signal) error {
					sigs = append(sigs, pid)
					return nil
				},
			},
		},
	}

	var prevOut, prevErr bytes.Buffer
	opts.Stdout, opts.Stderr = &prevOut, &prevErr
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain",
		"--log-path", logPath,
		"--job", spec,
	}, opts); err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	m := previewApprovalDigestPattern.FindStringSubmatch(prevOut.String())
	if m == nil {
		t.Fatalf("preview missing approval digest:\n%s", prevOut.String())
	}
	digest := m[1]

	for _, tc := range []struct {
		name string
		next darwin.ProcessIdentity
	}{
		{"start_plus_1s", darwin.ProcessIdentity{PID: 5151, StartedAt: t0.Add(time.Second), Command: "/usr/local/go/bin/go test"}},
		{"extra_arg", darwin.ProcessIdentity{PID: 5151, StartedAt: t0, Command: "/usr/local/go/bin/go test ./other"}},
	} {
		live = tc.next
		var appOut, appErr bytes.Buffer
		opts.Stdout, opts.Stderr = &appOut, &appErr
		err := Execute(t.Context(), []string{
			"resource-limits", "pressure-check", "--apply", "--approve-plan", digest, "--plain",
			"--log-path", logPath,
			"--job", spec,
		}, opts)
		if err == nil {
			t.Fatalf("apply after %s succeeded, want refusal", tc.name)
		}
		if len(sigs) != 0 {
			t.Fatalf("apply after %s sent signals %v, want none", tc.name, sigs)
		}
		if _, statErr := os.Stat(logPath); !os.IsNotExist(statErr) {
			t.Fatalf("apply after %s created kill log", tc.name)
		}
	}
}

// TestFix6_M12DarwinPressureCheckTransitionMessagesAccurate proves TSK-045 M12:
// `pressure-check --apply` uses a single pressure decision consistently so a
// critical->normal sequence never claims tracking records are stale, and both
// transition directions report the actual decision that governed enforcement.
func TestFix6_M12DarwinPressureCheckTransitionMessagesAccurate(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	spec := "job-m12|6161|" + t0.Format(time.RFC3339) + "|sess-m12|agentctl attach agent-01 sess-m12|go test"

	// 1. Sequence [critical, normal] on a single --apply invocation: MUST perform
	//    only ONE pressure read and enforce that exact critical reading rather
	//    than reading critical for printing and normal for enforcement.
	seq1 := &cliSequencePressureSource{levels: []darwin.MemoryPressureLevel{darwin.PressureCritical, darwin.PressureNormal}}
	var lookups1 atomic.Int32
	var out1, err1 bytes.Buffer
	applyErr1 := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--plain",
		"--log-path", filepath.Join(realTempDir(t), "m12-1.jsonl"),
		"--job", spec,
	}, Options{
		Stdout:          &out1,
		Stderr:          &err1,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: seq1,
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					lookups1.Add(1)
					return darwin.ProcessIdentity{PID: pid, StartedAt: t0, Command: "/usr/local/go/bin/go test"}, true, nil
				}),
			},
		},
	})
	if applyErr1 == nil {
		t.Fatalf("apply on critical without approval succeeded, want approval-required refusal")
	}
	if got := seq1.reads.Load(); got != 1 {
		t.Fatalf("pressure reads during single apply = %d, want 1", got)
	}
	if got := lookups1.Load(); got != 1 {
		t.Fatalf("process lookups during critical apply = %d, want 1", got)
	}
	if strings.Contains(out1.String(), "No verified live heavy job matches tracked records") {
		t.Fatalf("output falsely reported stale tracking records:\n%s", out1.String())
	}

	// 2. Pressure recovers between preview (critical) and apply (normal): apply
	//    must report normal pressure, send zero signals, and never claim stale tracking.
	seq2 := &cliSequencePressureSource{levels: []darwin.MemoryPressureLevel{darwin.PressureCritical, darwin.PressureNormal}}
	var sigs2 []int
	var prevOut2, prevErr2 bytes.Buffer
	opts2 := Options{
		Stdout:          &prevOut2,
		Stderr:          &prevErr2,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: seq2,
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					return darwin.ProcessIdentity{PID: pid, StartedAt: t0, Command: "/usr/local/go/bin/go test"}, true, nil
				}),
				Signal: func(pid int, _ unix.Signal) error {
					sigs2 = append(sigs2, pid)
					return nil
				},
			},
		},
	}
	if err := Execute(t.Context(), []string{"resource-limits", "pressure-check", "--plain", "--job", spec}, opts2); err != nil {
		t.Fatalf("preview(critical) failed: %v", err)
	}
	m2 := previewApprovalDigestPattern.FindStringSubmatch(prevOut2.String())
	if m2 == nil {
		t.Fatalf("preview missing approval digest:\n%s", prevOut2.String())
	}
	var appOut2, appErr2 bytes.Buffer
	opts2.Stdout, opts2.Stderr = &appOut2, &appErr2
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", m2[1], "--plain",
		"--log-path", filepath.Join(realTempDir(t), "m12-2.jsonl"),
		"--job", spec,
	}, opts2); err != nil {
		t.Fatalf("apply after recovery to normal failed: %v (stderr=%q)", err, appErr2.String())
	}
	if len(sigs2) != 0 {
		t.Fatalf("apply after recovery signalled %v, want none", sigs2)
	}
	if !strings.Contains(appOut2.String(), "macOS memory pressure: normal") {
		t.Fatalf("apply after recovery output missing normal pressure:\n%s", appOut2.String())
	}
	if strings.Contains(appOut2.String(), "No verified live heavy job matches tracked records") {
		t.Fatalf("apply after recovery falsely reported stale tracking:\n%s", appOut2.String())
	}

	// 3. Opposite direction: sequence [normal, critical] on a single --apply
	//    invocation must perform one read (normal) and report normal without
	//    enforcing a second critical reading.
	seq3 := &cliSequencePressureSource{levels: []darwin.MemoryPressureLevel{darwin.PressureNormal, darwin.PressureCritical}}
	var out3, err3 bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--plain",
		"--log-path", filepath.Join(realTempDir(t), "m12-3.jsonl"),
		"--job", spec,
	}, Options{
		Stdout:          &out3,
		Stderr:          &err3,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: seq3,
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					return darwin.ProcessIdentity{PID: pid, StartedAt: t0, Command: "/usr/local/go/bin/go test"}, true, nil
				}),
			},
		},
	}); err != nil {
		t.Fatalf("apply(normal->critical) failed: %v (stderr=%q)", err, err3.String())
	}
	if got := seq3.reads.Load(); got != 1 {
		t.Fatalf("apply(normal->critical) pressure reads = %d, want 1", got)
	}
	if !strings.Contains(out3.String(), "macOS memory pressure: normal") {
		t.Fatalf("apply(normal->critical) output = %q, want normal", out3.String())
	}
}
