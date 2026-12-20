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

	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

// TestFix7_H7ErrorOutputOmitsSensitiveFieldsAcrossPaths proves TSK-045 H7:
// Error output on lookup failure, approval refusal, stale identity, and
// malformed numeric flags must never disclose raw job IDs, supplied approval
// digests, or invalid flag values, while retaining the field name or PID and
// an actionable reason.
func TestFix7_H7ErrorOutputOmitsSensitiveFieldsAcrossPaths(t *testing.T) {
	t.Parallel()
	synToken := "ghp_" + "ExampleSyntheticToken1234567890"
	altToken := "ghp_" + "WrongApprovalSyntheticToken9876"
	rawMarker := "RAW_OPAQUE_MARKER_9911"
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	specWithTokenID := synToken + "|4444|" + t0.Format(time.RFC3339) + "|sess-h7|agentctl attach agent-01 sess-h7|go test"

	// 1. Control: successful macOS preview hides the synthetic token in JobID.
	var ctrlOut, ctrlErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain",
		"--job", specWithTokenID,
	}, Options{
		Stdout:          &ctrlOut,
		Stderr:          &ctrlErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					return darwin.ProcessIdentity{PID: pid, StartedAt: t0, Command: "/usr/local/go/bin/go test"}, true, nil
				}),
			},
		},
	}); err != nil {
		t.Fatalf("control macOS preview failed: %v (stderr=%q)", err, ctrlErr.String())
	}
	if strings.Contains(ctrlOut.String()+ctrlErr.String(), synToken) {
		t.Fatalf("control preview leaked token:\nstdout=%s\nstderr=%s", ctrlOut.String(), ctrlErr.String())
	}

	// 2. macOS preview lookup failure with synthetic token as JobID:
	//    0 signals, token absent from both stdout and stderr, retains PID.
	var lookupSigs []int
	var lookupOut, lookupErr bytes.Buffer
	err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--plain",
		"--job", specWithTokenID,
	}, Options{
		Stdout:          &lookupOut,
		Stderr:          &lookupErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(context.Context, int) (darwin.ProcessIdentity, bool, error) {
					return darwin.ProcessIdentity{}, false, errors.New("ps unavailable")
				}),
				Signal: func(pid int, _ unix.Signal) error {
					lookupSigs = append(lookupSigs, pid)
					return nil
				},
			},
		},
	})
	if err == nil {
		t.Fatalf("preview lookup failure returned nil error")
	}
	if len(lookupSigs) != 0 {
		t.Fatalf("preview lookup failure sent signals %v, want none", lookupSigs)
	}
	if strings.Contains(lookupOut.String()+lookupErr.String(), synToken) {
		t.Fatalf("preview lookup failure leaked token:\nstdout=%s\nstderr=%s", lookupOut.String(), lookupErr.String())
	}
	if !strings.Contains(lookupErr.String(), "4444") {
		t.Fatalf("preview lookup failure stderr missing PID 4444: %q", lookupErr.String())
	}

	// 3. macOS apply with wrong approval digest containing synthetic token:
	//    0 signals, neither JobID token nor supplied approval token appears.
	var wrongSigs []int
	var wrongOut, wrongErr bytes.Buffer
	err = Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", altToken, "--plain",
		"--log-path", filepath.Join(realTempDir(t), "h7-wrong.jsonl"),
		"--job", specWithTokenID,
	}, Options{
		Stdout:          &wrongOut,
		Stderr:          &wrongErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(_ context.Context, pid int) (darwin.ProcessIdentity, bool, error) {
					return darwin.ProcessIdentity{PID: pid, StartedAt: t0, Command: "/usr/local/go/bin/go test"}, true, nil
				}),
				Signal: func(pid int, _ unix.Signal) error {
					wrongSigs = append(wrongSigs, pid)
					return nil
				},
			},
		},
	})
	if err == nil {
		t.Fatalf("apply with wrong approval returned nil error")
	}
	if len(wrongSigs) != 0 {
		t.Fatalf("apply with wrong approval sent signals %v, want none", wrongSigs)
	}
	wrongCombined := wrongOut.String() + "\n" + wrongErr.String()
	for _, forbidden := range []string{synToken, altToken} {
		if strings.Contains(wrongCombined, forbidden) {
			t.Fatalf("wrong approval refusal leaked %q:\nstdout=%s\nstderr=%s", forbidden, wrongOut.String(), wrongErr.String())
		}
	}
	if !strings.Contains(wrongErr.String(), "4444") {
		t.Fatalf("wrong approval stderr missing PID 4444: %q", wrongErr.String())
	}

	// 4. macOS apply with stale identity (no live match) and token as approval:
	//    0 signals, neither token appears.
	var staleOut, staleErr bytes.Buffer
	err = Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", altToken, "--plain",
		"--log-path", filepath.Join(realTempDir(t), "h7-stale.jsonl"),
		"--job", specWithTokenID,
	}, Options{
		Stdout:          &staleOut,
		Stderr:          &staleErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(context.Context, int) (darwin.ProcessIdentity, bool, error) {
					return darwin.ProcessIdentity{}, false, nil
				}),
			},
		},
	})
	if err == nil {
		t.Fatalf("apply with stale approval returned nil error")
	}
	staleCombined := staleOut.String() + "\n" + staleErr.String()
	for _, forbidden := range []string{synToken, altToken} {
		if strings.Contains(staleCombined, forbidden) {
			t.Fatalf("stale approval refusal leaked %q:\nstdout=%s\nstderr=%s", forbidden, staleOut.String(), staleErr.String())
		}
	}

	// 5. Linux run-job malformed numeric flags (both known token and opaque marker):
	//    neither value appears on stdout or stderr; flag name is retained.
	for _, tc := range []struct {
		name  string
		flag  string
		value string
	}{
		{"memory_max_token", "--memory-max-gib", synToken},
		{"memory_max_opaque", "--memory-max-gib", rawMarker},
		{"memory_high_token", "--memory-high-gib", synToken},
		{"oom_score_opaque", "--oom-score-adjust", rawMarker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var outBuf, errBuf bytes.Buffer
			flagErr := Execute(t.Context(), []string{
				"resource-limits", "run-job", "--plain",
				"--target", "agent-01", "--session", "s1",
				tc.flag, tc.value,
				"--", "echo", "ok",
			}, Options{
				Stdout:          &outBuf,
				Stderr:          &errBuf,
				Version:         testVersion,
				checkExecutable: func() error { return nil },
				ResourceLimits:  &ResourceLimitsOptions{OS: "linux"},
			})
			if flagErr == nil || !errors.Is(flagErr, ErrUsage) {
				t.Fatalf("%s err = %v, want ErrUsage", tc.name, flagErr)
			}
			combined := outBuf.String() + "\n" + errBuf.String()
			if strings.Contains(combined, tc.value) {
				t.Fatalf("%s leaked raw flag value %q:\nstdout=%q\nstderr=%q", tc.name, tc.value, outBuf.String(), errBuf.String())
			}
			if !strings.Contains(errBuf.String(), tc.flag) {
				t.Fatalf("%s stderr missing flag name %q: %q", tc.name, tc.flag, errBuf.String())
			}
		})
	}
}

// TestFix7_M12CriticalStatusIndependentOfEnforcementOutcome proves TSK-045 M12:
// The pressure/admission status line never announces "stopping newest heavy job"
// before enforcement occurs. Preview, no-live-match, approval refusal, recovery,
// and successful enforcement each accurately report only what happened.
func TestFix7_M12CriticalStatusIndependentOfEnforcementOutcome(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	spec := "job-m12-fix7|7171|" + t0.Format(time.RFC3339) + "|sess-m12|agentctl attach agent-01 sess-m12|go test"
	liveIdent := darwin.ProcessIdentity{PID: 7171, StartedAt: t0, Command: "/usr/local/go/bin/go test"}

	const forbiddenPhrase = "stopping newest heavy job"

	// 1. Preview at critical: must not use present-tense "stopping newest heavy job".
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
					return liveIdent, true, nil
				}),
			},
		},
	}); err != nil {
		t.Fatalf("preview failed: %v", err)
	}
	if strings.Contains(strings.ToLower(prevOut.String()+prevErr.String()), forbiddenPhrase) {
		t.Fatalf("preview falsely announced %q:\nstdout=%s\nstderr=%s", forbiddenPhrase, prevOut.String(), prevErr.String())
	}
	m := previewApprovalDigestPattern.FindStringSubmatch(prevOut.String())
	if m == nil {
		t.Fatalf("preview missing approval digest:\n%s", prevOut.String())
	}
	digest := m[1]

	// 2. Apply at critical with NO live match -> 0 signals, must not announce a stop.
	var noMatchSigs []int
	var noMatchOut, noMatchErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--plain",
		"--log-path", filepath.Join(realTempDir(t), "m12-nomatch.jsonl"),
		"--job", spec,
	}, Options{
		Stdout:          &noMatchOut,
		Stderr:          &noMatchErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(context.Context, int) (darwin.ProcessIdentity, bool, error) {
					return darwin.ProcessIdentity{}, false, nil
				}),
				Signal: func(pid int, _ unix.Signal) error {
					noMatchSigs = append(noMatchSigs, pid)
					return nil
				},
			},
		},
	}); err != nil {
		t.Fatalf("apply(no live match) failed: %v", err)
	}
	if len(noMatchSigs) != 0 {
		t.Fatalf("apply(no live match) sent signals %v, want none", noMatchSigs)
	}
	if strings.Contains(strings.ToLower(noMatchOut.String()+noMatchErr.String()), forbiddenPhrase) {
		t.Fatalf("apply(no live match) falsely announced %q:\nstdout=%s\nstderr=%s", forbiddenPhrase, noMatchOut.String(), noMatchErr.String())
	}
	if !strings.Contains(noMatchOut.String(), "no job stopped") {
		t.Fatalf("apply(no live match) missing 'no job stopped':\n%s", noMatchOut.String())
	}

	// 3. Refusal (missing approval and wrong approval) -> 0 signals, must not announce a stop.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing_approval", []string{"resource-limits", "pressure-check", "--apply", "--plain", "--job", spec}},
		{"wrong_approval", []string{"resource-limits", "pressure-check", "--apply", "--approve-plan", "000000000000", "--plain", "--job", spec}},
	} {
		var sigs []int
		var outBuf, errBuf bytes.Buffer
		err := Execute(t.Context(), tc.args, Options{
			Stdout:          &outBuf,
			Stderr:          &errBuf,
			Version:         testVersion,
			checkExecutable: func() error { return nil },
			ResourceLimits: &ResourceLimitsOptions{
				OS:                   "darwin",
				DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
				DarwinJobStopper: darwin.SignalJobStopper{
					Lookup: cliFakeLookup(func(context.Context, int) (darwin.ProcessIdentity, bool, error) {
						return liveIdent, true, nil
					}),
					Signal: func(pid int, _ unix.Signal) error {
						sigs = append(sigs, pid)
						return nil
					},
				},
			},
		})
		if err == nil {
			t.Fatalf("%s succeeded, want refusal", tc.name)
		}
		if len(sigs) != 0 {
			t.Fatalf("%s sent signals %v, want none", tc.name, sigs)
		}
		if strings.Contains(strings.ToLower(outBuf.String()+errBuf.String()), forbiddenPhrase) {
			t.Fatalf("%s falsely announced %q:\nstdout=%s\nstderr=%s", tc.name, forbiddenPhrase, outBuf.String(), errBuf.String())
		}
	}

	// 4. Recovery (normal pressure on apply) -> reports normal and no job stopped.
	var recOut, recErr bytes.Buffer
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", digest, "--plain",
		"--log-path", filepath.Join(realTempDir(t), "m12-rec.jsonl"),
		"--job", spec,
	}, Options{
		Stdout:          &recOut,
		Stderr:          &recErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureNormal},
			DarwinJobStopper: darwin.SignalJobStopper{
				Lookup: cliFakeLookup(func(context.Context, int) (darwin.ProcessIdentity, bool, error) {
					return liveIdent, true, nil
				}),
			},
		},
	}); err != nil {
		t.Fatalf("apply(recovery) failed: %v", err)
	}
	if !strings.Contains(recOut.String(), "macOS memory pressure: normal") || !strings.Contains(recOut.String(), "no heavy job stopped") {
		t.Fatalf("apply(recovery) unexpected output:\n%s", recOut.String())
	}

	// 5. Successful enforcement -> stops target, reports stop from outcome.
	alive := true
	var enfSigs []unix.Signal
	var enfOut, enfErr bytes.Buffer
	enfLog := filepath.Join(realTempDir(t), "m12-enforced.jsonl")
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", digest, "--plain",
		"--log-path", enfLog,
		"--job", spec,
	}, Options{
		Stdout:          &enfOut,
		Stderr:          &enfErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				GracePeriod: 15 * time.Millisecond,
				Lookup: cliFakeLookup(func(context.Context, int) (darwin.ProcessIdentity, bool, error) {
					if alive {
						return liveIdent, true, nil
					}
					return darwin.ProcessIdentity{}, false, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					enfSigs = append(enfSigs, sig)
					if sig == unix.SIGTERM {
						alive = false
					}
					return nil
				},
			},
		},
	}); err != nil {
		t.Fatalf("apply(successful enforcement) failed: %v (stderr=%q)", err, enfErr.String())
	}
	if len(enfSigs) != 1 || enfSigs[0] != unix.SIGTERM {
		t.Fatalf("apply(successful enforcement) sigs = %v, want [SIGTERM]", enfSigs)
	}
	if strings.Contains(strings.ToLower(enfOut.String()), forbiddenPhrase) {
		t.Fatalf("apply(successful enforcement) still used present-tense admission phrase:\n%s", enfOut.String())
	}
	if !strings.Contains(enfOut.String(), "Stopped verified heavy job") || !strings.Contains(enfErr.String(), "Memory limit event") {
		t.Fatalf("apply(successful enforcement) missing stop outcome:\nstdout=%s\nstderr=%s", enfOut.String(), enfErr.String())
	}
}

// TestFix7_M15CommandDriftAfterSIGTERMUnconfirmedAtCLI proves TSK-045 M15 on
// the CLI surface: when a live process changes its command after SIGTERM and
// stays alive, SIGKILL is withheld, CLI surfaces the unconfirmed stop as an
// error, no kill record is written, and no confirmed stop notice is emitted.
// When the process disappears after SIGTERM, CLI exits 0 and logs the stop.
func TestFix7_M15CommandDriftAfterSIGTERMUnconfirmedAtCLI(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	spec := "job-m15-cli|7272|" + t0.Format(time.RFC3339) + "|sess-m15|agentctl attach agent-01 sess-m15|go test"
	initialLive := darwin.ProcessIdentity{PID: 7272, StartedAt: t0, Command: "/usr/local/go/bin/go test"}
	driftedLive := darwin.ProcessIdentity{PID: 7272, StartedAt: t0, Command: "/usr/local/go/bin/go test ./extra"}

	// Obtain approval digest from preview.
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

	// 1. Continuing process after command drift: 1 SIGTERM, 0 SIGKILL, error returned,
	//    no kill log written, no confirmed "stopped newest heavy job" notice.
	sentTerm := false
	var driftSigs []unix.Signal
	var driftOut, driftErr bytes.Buffer
	driftLog := filepath.Join(realTempDir(t), "m15-drift.jsonl")
	err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", digest, "--plain",
		"--log-path", driftLog,
		"--job", spec,
	}, Options{
		Stdout:          &driftOut,
		Stderr:          &driftErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				GracePeriod: 20 * time.Millisecond,
				Lookup: cliFakeLookup(func(context.Context, int) (darwin.ProcessIdentity, bool, error) {
					if !sentTerm {
						return initialLive, true, nil
					}
					return driftedLive, true, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					driftSigs = append(driftSigs, sig)
					if sig == unix.SIGTERM {
						sentTerm = true
					}
					return nil
				},
			},
		},
	})
	if err == nil || !errors.Is(err, darwin.ErrStopUnconfirmed) {
		t.Fatalf("apply(command drift) err = %v, want ErrStopUnconfirmed", err)
	}
	if len(driftSigs) != 1 || driftSigs[0] != unix.SIGTERM {
		t.Fatalf("apply(command drift) sigs = %v, want [SIGTERM] only", driftSigs)
	}
	if _, statErr := os.Stat(driftLog); !os.IsNotExist(statErr) {
		t.Fatalf("apply(command drift) must not write confirmed kill log at %s", driftLog)
	}
	combinedDrift := strings.ToLower(driftOut.String() + "\n" + driftErr.String())
	if strings.Contains(combinedDrift, "stopped newest heavy job") || strings.Contains(combinedDrift, "memory limit event") {
		t.Fatalf("apply(command drift) falsely reported confirmed stop:\nstdout=%s\nstderr=%s", driftOut.String(), driftErr.String())
	}

	// 2. Disappeared process after SIGTERM: 1 SIGTERM, exits 0, writes 1 confirmed kill log record.
	alive := true
	var goneSigs []unix.Signal
	var goneOut, goneErr bytes.Buffer
	goneLog := filepath.Join(realTempDir(t), "m15-gone.jsonl")
	if err := Execute(t.Context(), []string{
		"resource-limits", "pressure-check", "--apply", "--approve-plan", digest, "--plain",
		"--log-path", goneLog,
		"--job", spec,
	}, Options{
		Stdout:          &goneOut,
		Stderr:          &goneErr,
		Version:         testVersion,
		checkExecutable: func() error { return nil },
		ResourceLimits: &ResourceLimitsOptions{
			OS:                   "darwin",
			DarwinPressureSource: cliFakePressureSource{level: darwin.PressureCritical},
			DarwinJobStopper: darwin.SignalJobStopper{
				GracePeriod: 20 * time.Millisecond,
				Lookup: cliFakeLookup(func(context.Context, int) (darwin.ProcessIdentity, bool, error) {
					if alive {
						return initialLive, true, nil
					}
					return darwin.ProcessIdentity{}, false, nil
				}),
				Signal: func(_ int, sig unix.Signal) error {
					goneSigs = append(goneSigs, sig)
					if sig == unix.SIGTERM {
						alive = false
					}
					return nil
				},
			},
		},
	}); err != nil {
		t.Fatalf("apply(disappeared) failed: %v (stderr=%q)", err, goneErr.String())
	}
	if len(goneSigs) != 1 || goneSigs[0] != unix.SIGTERM {
		t.Fatalf("apply(disappeared) sigs = %v, want [SIGTERM]", goneSigs)
	}
	recs, rerr := resourcelimits.NewKillLogger(goneLog).ReadAll(t.Context())
	if rerr != nil || len(recs) != 1 || recs[0].PID != 7272 {
		t.Fatalf("apply(disappeared) kill log = %+v (%v), want 1 record for pid 7272", recs, rerr)
	}
}
