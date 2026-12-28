package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// cutDuringCommand applies the part with a safety timer, and its program ends
// while the command of its first setting runs, as when `ufw enable` still works.
// It returns the name of the containment that the command is left in.
func (l *partLab) cutDuringCommand(t *testing.T) (name string) {
	t.Helper()
	l.settings.byCommand = true
	l.tool = func(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if len(spec.Argv) > 1 && spec.Argv[1] == "set" {
			name = spec.Name
			panic(errPartCut)
		}
		return contract.CommandResult{}, nil
	}
	if cut, err := l.apply(t, true, "22"); !cut {
		t.Fatalf("the apply was not cut off during its command: %v", err)
	}
	l.settings.byCommand, l.tool = false, nil
	if name == "" {
		t.Fatal("the command did not run")
	}
	return name
}

// The safety timer meets a command of the run that still works. Every order in
// which they meet ends with the machine as before the run, or with nothing
// changed and a reason.
func TestTakeBackPlansAfterDrain(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		// during runs while the take-back ends the command. busy reports whether
		// the command still ran then.
		during     func(l *partLab, busy bool)
		unkillable bool
		confirm    bool
		held       bool // no setting can be read until the command ends
		wantErr    error
	}{
		// The command turns the setting on before it ends, after the take-back
		// began. It is the run's change, so it goes back too.
		"the command changes the setting as it ends": {during: func(l *partLab, busy bool) {
			if busy {
				l.settings.values[partSwap] = "122"
			}
		}},
		"the command ends without a change": {during: func(*partLab, bool) {}},
		// While the command runs, the setting cannot be read. The command ends
		// first, so the reading works and the take-back goes on.
		"no reading while the command runs": {held: true, during: func(l *partLab, busy bool) {
			if busy {
				l.settings.values[partSwap] = "122"
				l.settings.held = false
			}
		}},
		// Nothing proves that the command ended, so nothing is changed.
		"the command cannot be ended": {during: func(*partLab, bool) {}, unkillable: true, wantErr: engine.ErrEmptinessUnknown},
		// A person confirms the run while the take-back waits for its command.
		"a person confirms meanwhile": {during: func(*partLab, bool) {}, confirm: true, wantErr: engine.ErrRunConfirmed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newPartLab(t)
			before := l.state(t)
			cmd := l.cutDuringCommand(t)
			cut := l.state(t)
			l.settings.held = c.held
			var e *engine.Engine
			l.leftBehind = func(cont *platformtest.Containment) {
				cont.SetBusy(cmd, true)
				if c.unkillable {
					cont.SetUnkillable(cmd)
				}
				cont.OnEmpty(func(name string, _ platform.EmptyOptions) {
					if name != cmd {
						return
					}
					c.during(l, cont.Busy(name))
					if c.confirm && cont.Busy(name) {
						if err := e.ConfirmRun(t.Context(), l.run.RunID); err != nil {
							t.Errorf("confirm during the take-back: %v", err)
						}
					}
				})
			}
			var res engine.TakenBack
			var err error
			l.program(t, false, func(_ *managed.Unit, eng *engine.Engine) {
				e = eng
				res, err = e.TakeBack(t.Context(), l.run.RunID)
			})
			l.leftBehind = nil
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("TakeBack = %v, want %v", err, c.wantErr)
				}
				l.assertState(t, "after a take-back that changed nothing", cut)
				if c.confirm {
					return
				}
				// Once the command has ended, the timer takes the run back.
				if res, _, err = l.takeBack(t); err != nil || len(res.Left) != 0 {
					t.Fatalf("the next TakeBack = %+v, %v", res, err)
				}
				l.assertState(t, "after the next take-back", before)
				return
			}
			if err != nil || len(res.Left) != 0 {
				t.Fatalf("TakeBack = %+v, %v", res, err)
			}
			l.assertState(t, "after the take-back", before)
		})
	}
}

// fileThenCommand writes its file and then runs a command.
type fileThenCommand struct{ oneFileUnit }

func (u *fileThenCommand) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := u.oneFileUnit.Apply(ctx, tx, p); err != nil {
		return err
	}
	_, err := tx.Run(ctx, contract.Command{Argv: []string{"/usr/bin/true"}, Dir: "/", Timeout: time.Second})
	return err
}

// A person puts back a run whose command still works. The command changes a file
// while the put-back waits for it, so the approved preview is not what would
// happen any more, and nothing is changed.
func TestPutBackPlansAfterTheCommandEnds(t *testing.T) {
	requireFaultInjection(t)
	w := newWorld(t)
	u := &fileThenCommand{oneFileUnit{text: "new-a\n"}}
	crash, self := w.engine(t, func(o *engine.Options) { o.Fault = crashAt(engine.PointCommandDone) })
	if !runCrashing(func() { _ = crash.Apply(t.Context(), u, testPlan()) }) {
		t.Fatal("the apply did not end during its command")
	}
	w.table.Kill(self)
	rec := w.record(t)
	if rec == nil || rec.Command == nil || rec.Command.Finished {
		t.Fatalf("record = %+v, want a command that did not finish", rec)
	}
	name := rec.Command.Name
	e, _ := w.engine(t)
	p, err := e.PlanPutBack(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w.cont.SetBusy(name, true)
	w.cont.OnEmpty(func(n string, _ platform.EmptyOptions) {
		if n == name && w.cont.Busy(n) {
			w.editTarget(t, pathA, "from the command\n")
			w.cont.SetBusy(n, false)
		}
	})
	if _, err := e.PutBack(t.Context(), engine.ApprovalPhrase(p.Digest)); !errors.Is(err, engine.ErrApprovalChanged) {
		t.Fatalf("PutBack = %v, want ErrApprovalChanged", err)
	}
	want := originalState()
	want[pathA] = ptr("from the command\n")
	w.assertState(t, want, "after the refused put-back")
}
