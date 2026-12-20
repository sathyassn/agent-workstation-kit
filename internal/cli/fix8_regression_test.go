package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

type cliFix8RunnerFunc func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error)

func (f cliFix8RunnerFunc) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}

// TestFix8_H7InvalidPSOutputAndOutOfDomainNumbersOmittedOnBothStreams proves
// TSK-045 H7 follow-up at the CLI boundary:
//  1. macOS pressure-check preview using the production darwin.PSProcessLookup
//     with malformed ps lstart output omits the raw marker on both stdout and
//     stderr while retaining PID and failure category.
//  2. Linux run-job preview with a parseable out-of-domain integer (such as
//     --oom-score-adjust 4294967303) exits 2 and omits the rejected number on
//     both stdout and stderr while retaining category and allowed range.
func TestFix8_H7InvalidPSOutputAndOutOfDomainNumbersOmittedOnBothStreams(t *testing.T) {
	t.Parallel()
	const opaqueMarker = "OPAQUE_REVIEW_MARKER"
	const rejectedScore = "4294967303"
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)

	t.Run("darwin_preview_malformed_ps_output", func(t *testing.T) {
		t.Parallel()
		spec := "job-h7-ps|7373|" + t0.Format(time.RFC3339) + "|sess-h7-ps|agentctl attach agent-01 sess-h7-ps|go test"
		var outBuf, errBuf bytes.Buffer
		err := Execute(t.Context(), []string{
			"resource-limits", "pressure-check", "--plain",
			"--job", spec,
		}, Options{
			Stdout:          &outBuf,
			Stderr:          &errBuf,
			Version:         testVersion,
			checkExecutable: func() error { return nil },
			ResourceLimits: &ResourceLimitsOptions{
				OS:                   "darwin",
				DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
				DarwinProcessLookup: darwin.PSProcessLookup{
					Runner: cliFix8RunnerFunc(func(context.Context, platform.ExecSpec) (platform.ExecResult, error) {
						return platform.ExecResult{
							ExitCode: 0,
							Stdout:   "bad date now go " + opaqueMarker + " test\n",
						}, nil
					}),
				},
			},
		})
		if err == nil {
			t.Fatalf("preview with malformed ps output returned nil error")
		}
		if strings.Contains(outBuf.String()+errBuf.String(), opaqueMarker) {
			t.Fatalf("malformed ps output leaked %q:\nstdout=%q\nstderr=%q", opaqueMarker, outBuf.String(), errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "7373") || !strings.Contains(errBuf.String(), "lstart") {
			t.Fatalf("malformed ps output stderr missing PID or category: %q", errBuf.String())
		}
	})

	t.Run("linux_preview_out_of_domain_oom_score_adjust", func(t *testing.T) {
		t.Parallel()
		var outBuf, errBuf bytes.Buffer
		err := Execute(t.Context(), []string{
			"resource-limits", "run-job", "--plain",
			"--target", "lab", "--session", "s1",
			"--memory-max-gib", "3",
			"--oom-score-adjust", rejectedScore,
			"--", "echo", "ok",
		}, Options{
			Stdout:          &outBuf,
			Stderr:          &errBuf,
			Version:         testVersion,
			checkExecutable: func() error { return nil },
			ResourceLimits:  &ResourceLimitsOptions{OS: "linux"},
		})
		if err == nil {
			t.Fatalf("run-job with out-of-domain oom-score-adjust returned nil error")
		}
		if code := ExitCodeFor(err); code != contract.ExitRefused {
			t.Fatalf("exit code = %d, want %d", code, contract.ExitRefused)
		}
		if strings.Contains(outBuf.String()+errBuf.String(), rejectedScore) {
			t.Fatalf("out-of-domain oom-score-adjust leaked rejected number %q:\nstdout=%q\nstderr=%q", rejectedScore, outBuf.String(), errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "OOMScoreAdjust") || !strings.Contains(errBuf.String(), "[0, 1000]") {
			t.Fatalf("out-of-domain oom-score-adjust stderr missing category or allowed range: %q", errBuf.String())
		}
	})
}

// TestFix8_M15TemporaryDriftThenMatchUnconfirmedAtCLI proves TSK-045 M15
// follow-up on the CLI surface: temporary drift after SIGTERM followed by a
// return to the original command withholds SIGKILL, surfaces ErrStopUnconfirmed,
// writes no kill log, and emits no confirmed stop notice.
func TestFix8_M15TemporaryDriftThenMatchUnconfirmedAtCLI(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	spec := "job-m15-fix8-cli|7474|" + t0.Format(time.RFC3339) + "|sess-m15-fix8|agentctl attach agent-01 sess-m15-fix8|go test"
	initialLive := darwin.ProcessIdentity{PID: 7474, StartedAt: t0, Command: "/usr/local/go/bin/go test"}
	driftedLive := darwin.ProcessIdentity{PID: 7474, StartedAt: t0, Command: "/usr/local/go/bin/go test ./extra"}

	var prevOut, prevErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain", "--job", spec,
	}, Options{
		Stdout:          &prevOut,
		Stderr:          &prevErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(context.Context, int) (darwin.ProcessIdentity, bool, error) {
					return initialLive, true, nil
				}),
			},
		},
	}); err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	m := previewApprovalDigestPattern.FindStringSubmatch(prevOut.String())
	if m == nil {
		t.Fatalf("preview missing approval digest:\n%s", prevOut.String())
	}
	digest := m[1]

	sentTerm := false
	postTermLookups := 0
	var sigs []unix.Signal
	var outBuf, errBuf bytes.Buffer
	logPath := filepath.Join(realTempDir(t), "m15-fix8-cli.jsonl")
	err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", digest, "--plain",
		"--log-path", logPath,
		"--job", spec,
	}, Options{
		Stdout:          &outBuf,
		Stderr:          &errBuf,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				GracePeriod: 60 * time.Millisecond,
				Lookup: cliFakeLookup(func(context.Context, int) (darwin.ProcessIdentity, bool, error) {
					if !sentTerm {
						return initialLive, true, nil
					}
					postTermLookups++
					if postTermLookups == 1 {
						return driftedLive, true, nil
					}
					return initialLive, true, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					sigs = append(sigs, sig)
					if sig == unix.SIGTERM {
						sentTerm = true
					}
					return nil
				},
			},
		},
	})
	if err == nil || !errors.Is(err, darwin.ErrStopUnconfirmed) {
		t.Fatalf("temporary drift at CLI err = %v, want ErrStopUnconfirmed (sigs=%v)", err, sigs)
	}
	if len(sigs) != 1 || sigs[0] != unix.SIGTERM {
		t.Fatalf("temporary drift at CLI sigs = %v, want [SIGTERM] only", sigs)
	}
	if _, statErr := os.Stat(logPath); !os.IsNotExist(statErr) {
		t.Fatalf("temporary drift at CLI must not write confirmed kill log at %s", logPath)
	}
	combined := strings.ToLower(outBuf.String() + "\n" + errBuf.String())
	if strings.Contains(combined, "stopped verified heavy job") || strings.Contains(combined, "memory limit event") {
		t.Fatalf("temporary drift at CLI reported confirmed stop:\nstdout=%s\nstderr=%s", outBuf.String(), errBuf.String())
	}
}
