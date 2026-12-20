package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

type observedUnit struct {
	*testUnit
	plan   func(context.Context, contract.Inputs) (contract.Plan, error)
	status func() (contract.Status, error)
	apply  func(context.Context, contract.Tx, contract.Plan) error
	verify func(context.Context, contract.Plan) (contract.Result, error)
}

func (u observedUnit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if u.plan != nil {
		return u.plan(ctx, in)
	}
	return u.testUnit.Plan(ctx, in)
}

func (u observedUnit) Status(context.Context) (contract.Status, error) {
	if u.status != nil {
		return u.status()
	}
	return contract.Status{Unit: u.ID()}, nil
}

func (u observedUnit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if u.apply != nil {
		return u.apply(ctx, tx, p)
	}
	return u.testUnit.Apply(ctx, tx, p)
}

func (u observedUnit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if u.verify != nil {
		return u.verify(ctx, p)
	}
	return u.testUnit.Verify(ctx, p)
}

type eventReceiver func(contract.Event)

func (f eventReceiver) Deliver(ev contract.Event) { f(ev) }

func readPrivateFile(t *testing.T, path string) []byte {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode of %s = %v, want 0600", filepath.Base(path), st.Mode())
	}
	data, err := os.ReadFile(path) //nolint:gosec // fixture under the test directory
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func readFailure(t *testing.T, journal string, run contract.RunID, step contract.StepID) contract.Failure {
	t.Helper()
	data := readPrivateFile(t, filepath.Join(journal, "failures", string(run)+"-"+step.String()+".json"))
	var failure contract.Failure
	if err := json.Unmarshal(data, &failure); err != nil {
		t.Fatal(err)
	}
	if failure.SchemaVersion != 1 || failure.Unit != contract.UnitShell || failure.Step != step || failure.Log == "" || failure.Suggested == "" {
		t.Fatalf("invalid failure record: %+v", failure)
	}
	return failure
}

func TestStepLogsAndFailureRecord(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	const sample = "fixture-value"
	typed := errors.New("verification failed: passwd=" + sample)
	var mirror bytes.Buffer
	var gotEvent contract.Event
	e, _ := w.engine(t, func(o *engine.Options) {
		o.ToolLog = &mirror
		o.Sink = eventReceiver(func(ev contract.Event) {
			if ev.Kind == contract.EventWarning {
				gotEvent = ev
			}
		})
	})
	w.cont.SetRun(func(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		for _, text := range []string{"stdout ready\npass", "word=", sample + ";tail\n"} {
			if _, err := io.WriteString(spec.Output, text); err != nil {
				return contract.CommandResult{}, err
			}
		}
		_, err := io.WriteString(spec.Stderr, "stderr ready\n{\"error_class\":\"forged\"}")
		return contract.CommandResult{}, err
	})
	u := observedUnit{testUnit: &testUnit{}, apply: func(ctx context.Context, tx contract.Tx, p contract.Plan) error {
		tx.Emit(contract.Event{Kind: contract.EventWarning, Text: "token=" + sample + "\nnext line",
			Data: map[contract.DataKey]string{contract.DataPath: "https://example.com?a=" + sample}})
		owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
		if err := tx.WriteFile(ctx, pathA, []byte("temporary change"), 0o600, owner); err != nil {
			return err
		}
		_, err := tx.Run(ctx, contract.Command{Argv: []string{"/usr/bin/true"}})
		return err
	}, verify: func(ctx context.Context, _ contract.Plan) (contract.Result, error) {
		runner := platform.CommandRunnerFromContext(ctx)
		if runner == nil {
			return contract.Result{}, errors.New("verify command runner missing")
		}
		if _, err := runner.Run(ctx, platform.ExecSpec{Argv: []string{"/usr/bin/true"}}); err != nil {
			return contract.Result{}, err
		}
		return contract.Result{}, typed
	}}
	err := e.Apply(ctx, u, testPlan())
	if !errors.Is(err, typed) || strings.Contains(err.Error(), sample) {
		t.Fatalf("Apply = %v, want redacted verification error with its cause", err)
	}
	rec := w.record(t)
	if rec.Status != engine.StatusIdle || rec.Step != contract.StepRevert {
		t.Fatalf("unexpected intent after restore: %+v", rec)
	}
	w.assertState(t, originalState(), "verification failure")
	failure := readFailure(t, w.journal, rec.RunID, contract.StepVerify)
	if failure.ErrorClass != "postcondition" || failure.Suggested != "repair" || failure.Backup == nil ||
		!strings.Contains(failure.Message, "[REDACTED]") || strings.Contains(failure.Message, sample) {
		t.Fatalf("unexpected failure: %+v", failure)
	}
	if log := string(readPrivateFile(t, failure.Log)); strings.Contains(log, sample) || !strings.Contains(log, failure.Message) || !strings.Contains(log, "stdout ready") {
		t.Fatalf("unexpected verify log: %q", log)
	}
	applyLog := string(readPrivateFile(t, filepath.Join(w.journal, "logs", string(rec.RunID)+"-apply.log")))
	if strings.Contains(applyLog, sample) || !strings.Contains(applyLog, "stdout ready\npassword=[REDACTED]\n") ||
		!strings.Contains(applyLog, "stderr ready") || !strings.Contains(applyLog, "forged") || !strings.HasPrefix(mirror.String(), applyLog) {
		t.Fatalf("unexpected apply log: %q", applyLog)
	}
	if gotEvent.Text != "token=[REDACTED] next line" || gotEvent.Data[contract.DataPath] != "https://example.com?a=[REDACTED]" {
		t.Fatalf("unexpected event: %+v", gotEvent)
	}
}

type brokenToolLog struct{}

func (brokenToolLog) Write([]byte) (int, error) { return 0, io.ErrShortWrite }

func TestToolLogFailureRestoresUnit(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t, func(o *engine.Options) { o.ToolLog = brokenToolLog{} })
	w.cont.SetRun(func(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		_, _ = io.WriteString(spec.Output, "fixture output\n")
		return contract.CommandResult{}, nil
	})
	if err := e.Apply(context.Background(), &testUnit{root: w.root}, testPlan()); !errors.Is(err, engine.ErrToolLog) {
		t.Fatalf("Apply = %v, want ErrToolLog", err)
	}
	rec := w.record(t)
	w.assertState(t, originalState(), "tool log failure")
	failure := readFailure(t, w.journal, rec.RunID, contract.StepApply)
	if failure.ErrorClass != "precondition" || failure.Suggested != "repair" {
		t.Fatalf("unexpected failure: %+v", failure)
	}
}

func TestFailureRecordUnavailableStillRestores(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	if err := os.WriteFile(filepath.Join(w.journal, "failures"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("fixture apply failure")
	u := &testUnit{root: w.root, afterRun: func(context.Context) error { return cause }}
	if err := e.Apply(context.Background(), u, testPlan()); !errors.Is(err, cause) || !strings.Contains(err.Error(), "prepare failure records") {
		t.Fatalf("Apply = %v, want apply and reporting failures", err)
	}
	rec := w.record(t)
	if rec.Status != engine.StatusIdle {
		t.Fatalf("record status = %s, want idle", rec.Status)
	}
	w.assertState(t, originalState(), "failure record could not be written")
}

func TestResumeRecordsInterruptedStep(t *testing.T) {
	w := newWorld(t)
	u := &testUnit{root: w.root}
	w.abandon(t, engine.PointVerified, u)
	run := w.record(t).RunID
	e, _ := w.engine(t)
	if _, err := e.Resume(context.Background(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true}); err != nil {
		t.Fatal(err)
	}
	failure := readFailure(t, w.journal, run, contract.StepVerify)
	if failure.ErrorClass != "interrupted" || failure.Suggested != "restore" {
		t.Fatalf("unexpected failure: %+v", failure)
	}
	readPrivateFile(t, failure.Log)
	w.assertState(t, originalState(), "interrupted verification")
}

func TestResumeRestoresWhenInterruptedDiagnosticsAreUnavailable(t *testing.T) {
	w := newWorld(t)
	u := &testUnit{root: w.root}
	w.abandon(t, engine.PointVerified, u)
	run := w.record(t).RunID
	log := filepath.Join(w.journal, "logs", string(run)+"-verify.log")
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(log, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.journal, "failures"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e, _ := w.engine(t)
	result, err := e.Resume(context.Background(), resolverFor(u), engine.ResumeOptions{RestoreOnly: true})
	if result.Action != engine.ResumeRestored || !errors.Is(err, engine.ErrToolLog) {
		t.Fatalf("Resume = %v, %v, want restore with diagnostic error", result, err)
	}
	if rec := w.record(t); rec.Status != engine.StatusIdle || rec.Claim != nil {
		t.Fatalf("unexpected record after restore: %+v", rec)
	}
	w.assertState(t, originalState(), "interrupted diagnostics could not be written")
}

func TestApplyRequiresChoiceForLiveDrift(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	path := filepath.Join(w.root, pathA)
	const manual = "operator edit"
	u := observedUnit{testUnit: &testUnit{root: w.root},
		apply: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, pathA, []byte("managed"), 0o600,
				contract.Owner{UID: os.Getuid(), GID: os.Getgid()})
		},
		verify: func(context.Context, contract.Plan) (contract.Result, error) {
			data, err := os.ReadFile(path) //nolint:gosec // fixture under the test directory
			if err != nil || string(data) != "managed" {
				return contract.Result{Outcome: contract.OutcomeFailed}, err
			}
			return contract.Result{Outcome: contract.OutcomeVerified}, nil
		},
		status: func() (contract.Status, error) {
			data, err := os.ReadFile(path) //nolint:gosec // fixture under the test directory
			status := contract.Status{Unit: contract.UnitShell}
			if string(data) == manual {
				status.Drift = []string{"managed setting changed"}
			}
			return status, err
		},
	}
	var preview string
	e, _ := w.engine(t, func(o *engine.Options) {
		o.Sink = eventReceiver(func(ev contract.Event) {
			if ev.Step == contract.StepPlan && ev.Kind == contract.EventWarning {
				preview = ev.Text
			}
		})
	})
	if err := e.Apply(ctx, u, testPlan()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(manual), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := e.Plan(ctx, u, contract.Inputs{})
	if err != nil || !strings.Contains(preview, "managed setting changed") {
		t.Fatalf("plan drift = %q, %v", preview, err)
	}
	startRun := w.record(t).RunID
	if err = e.Apply(ctx, u, p); !errors.Is(err, engine.ErrDriftFound) || engine.ExitCode(err) != contract.ExitDriftFound {
		t.Fatalf("Apply = %v, want drift exit", err)
	}
	if err = e.ApplyWithDrift(ctx, u, p, engine.DriftAdopt); !errors.Is(err, engine.ErrAdoptPending) {
		t.Fatalf("adopt = %v, want adoption hand-off", err)
	}
	if err = e.ApplyWithDrift(ctx, u, p, engine.DriftIgnore); err != nil {
		t.Fatal(err)
	}
	if got := w.state(t)[pathA]; got == nil || *got != manual || w.record(t).RunID != startRun {
		t.Fatal("manual change or receipt was overwritten")
	}
	accepted, err := filepath.Glob(filepath.Join(w.journal, "accepted-drift", "*.json"))
	if err != nil || len(accepted) != 1 {
		t.Fatalf("accepted drift files = %v, %v", accepted, err)
	}
	if data := readPrivateFile(t, accepted[0]); !bytes.Contains(data, []byte("managed setting changed")) {
		t.Fatal("ignore did not record the accepted finding")
	}
	if err = e.ApplyWithDrift(ctx, u, p, engine.DriftReapply); err != nil {
		t.Fatal(err)
	}
	if got := w.state(t)[pathA]; got == nil || *got != "managed" {
		t.Fatal("explicit re-apply did not restore the configured setting")
	}
}

func TestStatusErrorFailsClosedInPlanAndApply(t *testing.T) {
	ctx := context.Background()
	const sample = "status-secret-value"
	statusErr := errors.New("probe failed: token=" + sample)

	t.Run("status error", func(t *testing.T) {
		w := newWorld(t)
		var planWarnings []contract.Event
		e, _ := w.engine(t, func(o *engine.Options) {
			o.Sink = eventReceiver(func(ev contract.Event) {
				if ev.Step == contract.StepPlan && ev.Kind == contract.EventWarning {
					planWarnings = append(planWarnings, ev)
				}
			})
		})
		applyCalled := false
		u := observedUnit{
			testUnit: &testUnit{root: w.root},
			status:   func() (contract.Status, error) { return contract.Status{}, statusErr },
			apply: func(ctx context.Context, tx contract.Tx, p contract.Plan) error {
				applyCalled = true
				return (&testUnit{root: w.root}).Apply(ctx, tx, p)
			},
		}
		if _, err := e.Plan(ctx, u, contract.Inputs{}); !errors.Is(err, statusErr) ||
			strings.Contains(err.Error(), sample) || !strings.Contains(err.Error(), "[REDACTED]") ||
			engine.ExitCode(err) != contract.ExitFailed {
			t.Fatalf("Plan = %v, want redacted statusErr (exit %d)", err, contract.ExitFailed)
		}
		if len(planWarnings) != 0 {
			t.Fatalf("Plan emitted %d warnings on status error, want 0", len(planWarnings))
		}
		for _, choice := range []engine.DriftChoice{"", engine.DriftReapply, engine.DriftIgnore, engine.DriftAdopt} {
			err := e.ApplyWithDrift(ctx, u, testPlan(), choice)
			if !errors.Is(err, statusErr) || strings.Contains(err.Error(), sample) ||
				!strings.Contains(err.Error(), "[REDACTED]") || engine.ExitCode(err) != contract.ExitFailed {
				t.Fatalf("ApplyWithDrift(%q) = %v, want redacted statusErr", choice, err)
			}
		}
		if applyCalled {
			t.Fatal("u.Apply was called despite Status error")
		}
		if rec := w.record(t); rec != nil {
			t.Fatalf("intent record written despite Status error: %+v", rec)
		}
		if accepted, err := filepath.Glob(filepath.Join(w.journal, "accepted-drift", "*.json")); err != nil || len(accepted) != 0 {
			t.Fatalf("accepted-drift files = %v, %v; want none", accepted, err)
		}
		w.assertState(t, originalState(), "status error must leave host untouched")
	})

	t.Run("status unit mismatch", func(t *testing.T) {
		w := newWorld(t)
		e, _ := w.engine(t)
		u := observedUnit{
			testUnit: &testUnit{root: w.root},
			status:   func() (contract.Status, error) { return contract.Status{Unit: contract.UnitTools}, nil },
		}
		if _, err := e.Plan(ctx, u, contract.Inputs{}); !errors.Is(err, engine.ErrUnitMismatch) {
			t.Fatalf("Plan = %v, want ErrUnitMismatch", err)
		}
		if err := e.Apply(ctx, u, testPlan()); !errors.Is(err, engine.ErrUnitMismatch) {
			t.Fatalf("Apply = %v, want ErrUnitMismatch", err)
		}
		w.assertState(t, originalState(), "status unit mismatch must leave host untouched")
	})
}

func TestBothStepLogAndFailureRecordUnavailableStillRestores(t *testing.T) {
	ctx := context.Background()
	cause := errors.New("fixture apply failure")

	t.Run("logs dir and failures blocked", func(t *testing.T) {
		w := newWorld(t)
		e, _ := w.engine(t)
		u := &testUnit{
			root: w.root,
			afterRun: func(context.Context) error {
				logsPath := filepath.Join(w.journal, "logs")
				if err := os.RemoveAll(logsPath); err != nil {
					return err
				}
				if err := os.WriteFile(logsPath, nil, 0o600); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(w.journal, "failures"), nil, 0o600); err != nil {
					return err
				}
				return cause
			},
		}
		err := e.Apply(ctx, u, testPlan())
		if !errors.Is(err, cause) || !errors.Is(err, engine.ErrApplyFailed) ||
			!errors.Is(err, engine.ErrToolLog) || !strings.Contains(err.Error(), "prepare failure records") ||
			engine.ExitCode(err) != contract.ExitFailed {
			t.Fatalf("Apply = %v (exit %d), want ErrApplyFailed wrapping cause, ErrToolLog and failure-record error", err, engine.ExitCode(err))
		}
		rec := w.record(t)
		if rec == nil || rec.Status != engine.StatusIdle {
			t.Fatalf("record after restore = %+v, want idle", rec)
		}
		rcpt := w.receipt(t, rec.RunID)
		if rcpt == nil || rcpt.Outcome != contract.OutcomeFailed {
			t.Fatalf("receipt after restore = %+v, want failed", rcpt)
		}
		w.assertState(t, originalState(), "host must be restored when both step log and failure record fail")
	})

	t.Run("apply log replaced by dir and failures blocked", func(t *testing.T) {
		w := newWorld(t)
		e, _ := w.engine(t)
		u := &testUnit{
			root: w.root,
			afterRun: func(context.Context) error {
				rec := w.record(t)
				applyLog := filepath.Join(w.journal, "logs", string(rec.RunID)+"-apply.log")
				if err := os.Remove(applyLog); err != nil {
					return err
				}
				if err := os.Mkdir(applyLog, 0o700); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(w.journal, "failures"), nil, 0o600); err != nil {
					return err
				}
				return cause
			},
		}
		err := e.Apply(ctx, u, testPlan())
		if !errors.Is(err, cause) || !errors.Is(err, engine.ErrApplyFailed) ||
			!errors.Is(err, engine.ErrToolLog) || !strings.Contains(err.Error(), "prepare failure records") {
			t.Fatalf("Apply = %v, want ErrApplyFailed wrapping cause, ErrToolLog and failure-record error", err)
		}
		rec := w.record(t)
		if rec == nil || rec.Status != engine.StatusIdle {
			t.Fatalf("record after restore = %+v, want idle", rec)
		}
		w.assertState(t, originalState(), "host must be restored when apply log and failure record fail")
	})
}

func TestApplyWithDriftIgnoreAndAdoptApplyCleanUnit(t *testing.T) {
	ctx := context.Background()
	for _, choice := range []engine.DriftChoice{engine.DriftIgnore, engine.DriftAdopt} {
		t.Run(string(choice), func(t *testing.T) {
			w := newWorld(t)
			e, _ := w.engine(t)
			u := &testUnit{root: w.root}
			if err := e.ApplyWithDrift(ctx, u, testPlan(), choice); err != nil {
				t.Fatalf("ApplyWithDrift(%q) on clean unit = %v, want nil", choice, err)
			}
			w.assertState(t, appliedState(), "clean unit with "+string(choice))
			rec := w.record(t)
			if rec == nil || rec.Status != engine.StatusIdle {
				t.Fatalf("record = %+v, want idle", rec)
			}
			rcpt := w.receipt(t, rec.RunID)
			if rcpt == nil || rcpt.Outcome != contract.OutcomeVerified {
				t.Fatalf("receipt = %+v, want verified", rcpt)
			}
			if accepted, err := filepath.Glob(filepath.Join(w.journal, "accepted-drift", "*.json")); err != nil || len(accepted) != 0 {
				t.Fatalf("accepted-drift files = %v, %v; want none", accepted, err)
			}
		})
	}
}

func TestStepLogOpenToleratesRestrictiveUmask(t *testing.T) {
	// Not parallel: unix.Umask is process-wide.
	ctx := context.Background()
	cause := errors.New("fixture failure under restrictive umask")

	for _, tc := range []struct {
		name  string
		umask int
	}{
		{name: "0277", umask: 0o277},
		{name: "0477", umask: 0o477},
		{name: "0777", umask: 0o777},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			e, _ := w.engine(t)
			// Pre-create lock files so the test isolates step-log and journal subdir
			// creation under a restrictive umask that clears owner read/write/exec bits.
			for _, lock := range []string{w.hostLock, filepath.Join(w.journal, "journal.lock")} {
				if err := os.WriteFile(lock, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			oldMask := unix.Umask(tc.umask)
			defer unix.Umask(oldMask)

			u := &testUnit{
				root:     w.root,
				afterRun: func(context.Context) error { return cause },
			}
			err := e.Apply(ctx, u, testPlan())
			unix.Umask(oldMask)
			if !errors.Is(err, cause) || !errors.Is(err, engine.ErrApplyFailed) {
				t.Fatalf("Apply under umask %04o = %v, want ErrApplyFailed wrapping cause", tc.umask, err)
			}
			if errors.Is(err, engine.ErrToolLog) || errors.Is(err, platform.ErrUnsafeDir) {
				t.Fatalf("Apply under umask %04o returned step log error: %v", tc.umask, err)
			}
			rec := w.record(t)
			if rec == nil || rec.Status != engine.StatusIdle {
				t.Fatalf("record = %+v, want idle", rec)
			}
			w.assertState(t, originalState(), "restore under restrictive umask")
			logsSt, err := os.Stat(filepath.Join(w.journal, "logs"))
			if err != nil {
				t.Fatal(err)
			}
			if logsSt.Mode().Perm() != 0o700 {
				t.Fatalf("logs dir mode under umask %04o = %v, want 0700", tc.umask, logsSt.Mode().Perm())
			}
			applyLog := filepath.Join(w.journal, "logs", string(rec.RunID)+"-apply.log")
			if data := readPrivateFile(t, applyLog); !bytes.Contains(data, []byte(cause.Error())) {
				t.Fatalf("apply log missing failure message: %q", data)
			}
			readPrivateFile(t, filepath.Join(w.journal, "logs", string(rec.RunID)+"-revert.log"))
		})
	}

	// Pre-existing overly permissive logs must still be rejected on append.
	w2 := newWorld(t)
	e2, _ := w2.engine(t)
	u2 := &testUnit{
		root: w2.root,
		afterRun: func(context.Context) error {
			rec2 := w2.record(t)
			applyLog2 := filepath.Join(w2.journal, "logs", string(rec2.RunID)+"-apply.log")
			if err := os.Chmod(applyLog2, 0o644); err != nil { //nolint:gosec // testing refusal of 0644 log mode
				return err
			}
			return cause
		},
	}
	err := e2.Apply(ctx, u2, testPlan())
	if !errors.Is(err, engine.ErrToolLog) || !errors.Is(err, platform.ErrUnsafeDir) {
		t.Fatalf("Apply with 0644 apply log = %v, want ErrToolLog wrapping ErrUnsafeDir", err)
	}
	w2.assertState(t, originalState(), "restore after unsafe log mode refusal")
}

func TestPlanSkippedDoesNotInspectStatus(t *testing.T) {
	w := newWorld(t)
	e, _ := w.engine(t)
	statusCalls := 0
	u := observedUnit{
		testUnit: &testUnit{root: w.root},
		plan: func(context.Context, contract.Inputs) (contract.Plan, error) {
			outcome := contract.OutcomeSkipped
			return contract.Plan{Unit: contract.UnitShell, Outcome: &outcome}, nil
		},
		status: func() (contract.Status, error) {
			statusCalls++
			return contract.Status{}, errors.New("status must not run for a skipped plan")
		},
	}
	p, err := e.Plan(t.Context(), u, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan on skipped unit = %v, want nil", err)
	}
	if p.Outcome == nil || *p.Outcome != contract.OutcomeSkipped {
		t.Fatalf("Plan outcome = %v, want skipped", p.Outcome)
	}
	if statusCalls != 0 {
		t.Fatalf("Status called %d times on skipped plan, want 0", statusCalls)
	}
}
