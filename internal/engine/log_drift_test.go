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

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

type observedUnit struct {
	*testUnit
	status func() (contract.Status, error)
	apply  func(context.Context, contract.Tx, contract.Plan) error
	verify func(context.Context, contract.Plan) (contract.Result, error)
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
