package safetytimer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// These tests are about doubt: something that the timer needs is lost, cannot be
// read or does not answer. The change then goes back in the end, except when its
// confirmation is proven.

// loseState removes the state file.
func (m *machine) loseState(t *testing.T) {
	t.Helper()
	if err := os.Remove(m.state()); err != nil {
		t.Fatal(err)
	}
}

// TestLostStateDuringTheChange: the job knows the program that makes the change,
// so it ends that program before the change goes back.
func TestLostStateDuringTheChange(t *testing.T) {
	m := newMachine(t)
	writer := m.changeCutOff(t)
	m.loseState(t)
	g := m.start(t, Session{}, func(o *Options) {
		undo := o.TakeBack
		o.TakeBack = func(ctx context.Context, run contract.RunID) (engine.TakenBack, error) {
			if m.lives(writer.p.id) {
				t.Error("the change goes back while its program lives")
			}
			return undo(ctx, run)
		}
	})
	r, err := g.Check(context.Background(), m.job.installed())
	m.wantBack(t, r, err, ReasonStateLost)
}

// TestDoubtDoesNotLastForEver: checks that cannot decide change nothing at first.
// After a fixed number of them the change goes back.
func TestDoubtDoesNotLastForEver(t *testing.T) {
	broken := errors.New("cannot be read")
	unreadable := func(t *testing.T, m *machine) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every file")
		}
		if err := os.Chmod(m.state(), 0); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		spoil  func(t *testing.T, m *machine)
		reason Reason
	}{
		"the state file": {spoil: unreadable, reason: ReasonStateLost},
		"the clock":      {spoil: func(_ *testing.T, m *machine) { m.clockErr = broken }, reason: ReasonUndecided},
		"the start of the machine": {
			spoil: func(_ *testing.T, m *machine) { m.selfErr = broken }, reason: ReasonUndecided,
		},
		"the job, without a state": {
			spoil:  func(t *testing.T, m *machine) { m.loseState(t); m.job.readErr = broken },
			reason: ReasonStateLost,
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			s := m.changeNow(t)
			tc.spoil(t, m)
			for n := 1; n < maxUndecided; n++ {
				if r, err := m.check(t, s.Run); r != nil || err == nil {
					t.Fatalf("check %d = %+v, %v", n, r, err)
				}
			}
			m.want(t, changed(), "before the last check")
			r, err := m.check(t, s.Run)
			m.wantBack(t, r, err, tc.reason)
		})
	}
	t.Run("a check that decides starts the count again", func(t *testing.T) {
		m := newMachine(t)
		s := m.changeNow(t)
		for range 2 {
			m.clockErr = broken
			for n := 1; n < maxUndecided; n++ {
				if r, err := m.check(t, s.Run); r != nil || !errors.Is(err, broken) {
					t.Fatalf("check %d = %+v, %v", n, r, err)
				}
			}
			m.clockErr = nil
			if r, err := m.check(t, s.Run); r != nil || err != nil {
				t.Fatalf("a check that can decide = %+v, %v", r, err)
			}
		}
		m.want(t, changed(), "after it")
	})
	t.Run("the count cannot be read either", func(t *testing.T) {
		m := newMachine(t)
		s := m.changeNow(t)
		m.clockErr = broken
		if err := os.WriteFile(m.dir+"/timer/"+checksName, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := m.check(t, s.Run)
		m.wantBack(t, r, err, ReasonUndecided)
	})
	t.Run("a confirmed change stays", func(t *testing.T) {
		m := newMachine(t)
		s := m.changeNow(t)
		if err := m.start(t, Session{}).o.Confirm(context.Background(), s.Run); err != nil {
			t.Fatal(err)
		}
		unreadable(t, m)
		m.clockErr = broken
		for range maxUndecided {
			_, _ = m.check(t, s.Run)
		}
		m.want(t, changed(), "after it")
		m.wantIdle(t, OutcomeConfirmed)
	})
}

// proof is where the journal holds the confirmation of run.
func (m *machine) proof(run contract.RunID) string {
	return filepath.Join(m.dir, "journal", "backups", string(run), "confirmed.json")
}

// TestConfirmationThatCannotBeRead: a person may have confirmed the change. So
// nothing goes back while the confirmation is there and says nothing, and every
// check reports it. Once it is gone, the change goes back.
func TestConfirmationThatCannotBeRead(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, m *machine, s State){
		"after the deadline":     func(_ *testing.T, m *machine, _ State) { m.pass(DefaultConfirmTime) },
		"without the state file": func(t *testing.T, m *machine, _ State) { m.loseState(t) },
		"without a clock":        func(_ *testing.T, m *machine, _ State) { m.clockErr = errors.New("no clock") },
		"after it was confirmed": func(t *testing.T, m *machine, s State) {
			m.job.set(s.Run, nil, errors.New("the job stays"))
			if _, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(context.Background(), s.Code); err != nil {
				t.Fatal(err)
			}
			m.job.set(s.Run, nil, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			s := m.changeNow(t)
			spoil(t, m, s)
			if err := os.WriteFile(m.proof(s.Run), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			for n := range 2 * maxUndecided {
				if r, err := m.check(t, s.Run); r != nil || !errors.Is(err, engine.ErrConfirmationUnreadable) {
					t.Fatalf("check %d = %+v, %v", n+1, r, err)
				}
			}
			m.want(t, changed(), "beside a confirmation that cannot be read")
			if err := m.start(t, Session{}).RefuseWhileActive(context.Background()); name != "without the state file" && !errors.Is(err, ErrActive) {
				t.Errorf("another change = %v", err)
			}
			m.clockErr = nil
			m.pass(DefaultConfirmTime)
			if err := os.Remove(m.proof(s.Run)); err != nil {
				t.Fatal(err)
			}
			if r, err := m.check(t, s.Run); err != nil || r == nil || r.Outcome != OutcomeTakenBack {
				t.Fatalf("without the confirmation: Check = %+v, %v", r, err)
			}
			m.want(t, before(), "without the confirmation")
		})
	}
}

// TestOnlyTheStateSaysConfirmed: the state file alone is no confirmation.
func TestOnlyTheStateSaysConfirmed(t *testing.T) {
	for name, text := range map[string]string{
		"closing": `{"version": 1, "phase": "closing", "run": "RUN", "last": {"run": "RUN", "outcome": "confirmed", "time": "2026-12-24T12:00:00Z"}}`,
		"idle":    `{"version": 1, "phase": "idle", "last": {"run": "RUN", "outcome": "confirmed", "time": "2026-12-24T12:00:00Z"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			s := m.changeNow(t)
			if err := os.WriteFile(m.state(), []byte(strings.ReplaceAll(text, "RUN", string(s.Run))), 0o600); err != nil {
				t.Fatal(err)
			}
			if name == "closing" {
				g := m.start(t, Session{})
				if now, err := g.Status(context.Background()); err != nil || now.Phase != PhaseTakingBack || now.LastError == "" {
					t.Errorf("Status = %+v, %v", now, err)
				}
				if err := g.RefuseWhileActive(context.Background()); !errors.Is(err, ErrActive) {
					t.Errorf("another change = %v", err)
				}
			}
			r, err := m.check(t, s.Run)
			m.wantBack(t, r, err, ReasonStateLost)
		})
	}
}

// TestStateThatCannotBeWritten: the change goes back all the same. The checks
// report the fault until the state can be written again.
func TestStateThatCannotBeWritten(t *testing.T) {
	folder := func(m *machine) string { return filepath.Dir(m.state()) }
	for name, tc := range map[string]struct {
		spoil, mend func(t *testing.T, m *machine)
	}{
		"a folder is in its place": {
			spoil: func(t *testing.T, m *machine) {
				m.loseState(t)
				if err := os.MkdirAll(filepath.Join(m.state(), "inside"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			mend: func(t *testing.T, m *machine) {
				if err := os.RemoveAll(m.state()); err != nil {
					t.Fatal(err)
				}
			},
		},
		"its folder takes no new file": {
			spoil: func(t *testing.T, m *machine) {
				if os.Geteuid() == 0 {
					t.Skip("root writes in every folder")
				}
				if err := os.Chmod(folder(m), 0o500); err != nil { //nolint:gosec // a folder needs the x bit
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(folder(m), 0o700) }) //nolint:gosec // as above
			},
			mend: func(t *testing.T, m *machine) {
				if err := os.Chmod(folder(m), 0o700); err != nil { //nolint:gosec // as above
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			s := m.changeNow(t)
			tc.spoil(t, m)
			m.pass(DefaultConfirmTime)
			for range 2 {
				r, err := m.check(t, s.Run)
				if r == nil || r.Outcome != OutcomeTakenBack || err == nil {
					t.Fatalf("Check = %+v, %v", r, err)
				}
				m.want(t, before(), "after the check")
			}
			tc.mend(t, m)
			if r, err := m.check(t, s.Run); err != nil || r == nil {
				t.Fatalf("Check with a good folder = %+v, %v", r, err)
			}
			m.want(t, before(), "at the end")
			m.wantIdle(t, OutcomeTakenBack)
		})
	}
}

// TestTimerFolderMovedAway is the way out of a timer folder that cannot be
// opened: a person moves it away, and the next check begins with a new one.
func TestTimerFolderMovedAway(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		t.Run(fmt.Sprintf("confirmed=%t", confirmed), func(t *testing.T) {
			m := newMachine(t)
			s := m.changeNow(t)
			if confirmed {
				m.job.set(s.Run, nil, errors.New("the job stays"))
				if _, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(context.Background(), s.Code); err != nil {
					t.Fatal(err)
				}
				m.job.set(s.Run, nil, nil)
			}
			folder := filepath.Dir(m.state())
			if err := os.Rename(folder, folder+".broken"); err != nil {
				t.Fatal(err)
			}
			r, err := m.check(t, s.Run)
			if !confirmed {
				m.wantBack(t, r, err, ReasonStateLost)
				return
			}
			if err != nil || r == nil || r.Outcome != OutcomeConfirmed {
				t.Fatalf("Check = %+v, %v", r, err)
			}
			m.want(t, changed(), "after a confirmation")
		})
	}
}

// TestStateOfAnotherRun: the job is there for one run and the state names another
// one, which nobody checks. Both go back in the end, also when the other one
// cannot.
func TestStateOfAnotherRun(t *testing.T) {
	const other = contract.RunID("r-other")
	broken := errors.New("cannot go back")
	for name, stuck := range map[string]bool{"it goes back": false, "it cannot go back": true} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			s := m.changeNow(t)
			// What a start leaves that was cut off before its job, after the state of
			// the first run was lost.
			dead := m.spawn()
			m.kill(dead)
			g := m.start(t, Session{}, func(o *Options) {
				undo := o.TakeBack
				o.TakeBack = func(ctx context.Context, run contract.RunID) (engine.TakenBack, error) {
					if stuck && run == other {
						return engine.TakenBack{}, broken
					}
					return undo(ctx, run)
				}
			})
			if err := g.write(State{
				Phase: PhaseStarting, Run: other, Unit: contract.UnitShell, BootID: dead.BootID,
				Deadline: m.now + time.Hour, Executor: &dead, Ways: []Way{WayPrivateSSH},
			}); err != nil {
				t.Fatal(err)
			}
			var r *Result
			var err error
			checks := 0
			for r == nil && checks < 3*maxUndecided {
				checks++
				r, err = g.Check(context.Background(), s.Run)
				if checks < maxUndecided && !errors.Is(err, ErrActive) {
					t.Fatalf("check %d = %+v, %v", checks, r, err)
				}
			}
			t.Logf("%d checks", checks)
			m.wantBack(t, r, err, ReasonStateLost)
		})
	}
}

// TestTwoChecksInOneProgram: the second check of one timer finds the first one in
// the middle of the take-back. It does nothing and does not wait.
func TestTwoChecksInOneProgram(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	m.pass(DefaultConfirmTime)
	inside, goOn := make(chan struct{}, 2), make(chan struct{})
	var entered atomic.Int32
	g := m.start(t, Session{}, func(o *Options) {
		undo := o.TakeBack
		o.TakeBack = func(ctx context.Context, run contract.RunID) (engine.TakenBack, error) {
			entered.Add(1)
			inside <- struct{}{}
			<-goOn
			return undo(ctx, run)
		}
	})
	var first *Result
	var firstErr error
	var wg sync.WaitGroup
	wg.Go(func() { first, firstErr = g.Check(context.Background(), s.Run) })
	<-inside
	second := make(chan struct{})
	go func() {
		defer close(second)
		if r, err := g.Check(context.Background(), s.Run); r != nil || err != nil {
			t.Errorf("the second check = %+v, %v", r, err)
		}
	}()
	select {
	case <-second:
	case <-inside:
		t.Error("both checks are in the take-back")
	}
	close(goOn)
	wg.Wait()
	<-second
	if entered.Load() != 1 {
		t.Errorf("%d take-backs", entered.Load())
	}
	m.wantBack(t, first, firstErr, ReasonNoAnswer)
}

// TestTwoChangesOnOneTimer: a change that fails before its start does not take
// back the change that another call on the same timer has made meanwhile.
func TestTwoChangesOnOneTimer(t *testing.T) {
	ctx := context.Background()
	m := newMachine(t)
	g := m.start(t, m.connect(WayPrivateSSH))
	refused := errors.New("the second change is refused")
	inside, goOn := make(chan struct{}), make(chan struct{})
	var secondErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		_, secondErr = g.Apply(ctx, gateWays(), func(context.Context) error {
			close(inside)
			<-goOn
			return refused
		})
	})
	<-inside
	s, err := g.change(ctx)
	close(goOn)
	wg.Wait()
	if err != nil || s.Phase != PhaseWaiting {
		t.Fatalf("the first change = %+v, %v", s, err)
	}
	if !errors.Is(secondErr, refused) {
		t.Fatalf("the second change = %v", secondErr)
	}
	m.want(t, changed(), "after the refused change")
	if now, err := g.Status(ctx); err != nil || now.Phase != PhaseWaiting || now.Run != s.Run || m.job.installed() != s.Run {
		t.Fatalf("the timer of the first change = %+v, %v", now, err)
	}
}

// TestCallsThatDoNotListen: a call that does not come back, and does not listen
// to its context, does not hold the timer. The next check goes on.
func TestCallsThatDoNotListen(t *testing.T) {
	inTime := func(t *testing.T, g *program, run contract.RunID, want ...error) {
		t.Helper()
		from := time.Now()
		r, err := g.Check(context.Background(), run)
		if took := time.Since(from); took > noReply/2 {
			t.Fatalf("the check took %s", took)
		}
		if r != nil {
			t.Fatalf("Check = %+v, %v", r, err)
		}
		for _, w := range want {
			if !errors.Is(err, w) {
				t.Fatalf("Check = %v, want %v", err, w)
			}
		}
	}
	t.Run("the take-back", func(t *testing.T) {
		m := newMachine(t)
		s := m.changeNow(t)
		m.pass(DefaultConfirmTime)
		var calls atomic.Int32
		g := m.start(t, Session{}, func(o *Options) {
			undo := o.TakeBack
			o.TakeBackTime = 50 * time.Millisecond
			o.TakeBack = func(ctx context.Context, run contract.RunID) (engine.TakenBack, error) {
				if calls.Add(1) == 1 {
					time.Sleep(noReply)
					return engine.TakenBack{}, errors.New("much too late")
				}
				return undo(context.WithoutCancel(ctx), run)
			}
		})
		inTime(t, g, s.Run, ErrNoReply)
		if now, err := g.Status(context.Background()); err != nil || now.Phase != PhaseTakingBack || now.LastError == "" {
			t.Fatalf("state = %+v, %v", now, err)
		}
		g.o.TakeBackTime = time.Minute
		r, err := g.Check(context.Background(), s.Run)
		m.wantBack(t, r, err, ReasonNoAnswer)
	})
	t.Run("the look at a process", func(t *testing.T) {
		m := newMachine(t)
		m.changeCutOff(t)
		run := m.job.installed()
		g := m.start(t, Session{}, func(o *Options) { o.ReplyTime = 50 * time.Millisecond })
		m.setDeaf(true)
		inTime(t, g, run, ErrNoReply)
		m.pass(DefaultChangeTime)
		inTime(t, g, run, ErrNoReply, ErrStopFailed)
		m.setDeaf(false)
		r, err := g.Check(context.Background(), run)
		m.wantBack(t, r, err, ReasonTooSlow)
	})
}

// TestProgramThatNeverAnswers: the system never says whether the program of the
// change ended. After many attempts the change goes back all the same. The lock
// of the engine still keeps the undo from working beside a live program.
func TestProgramThatNeverAnswers(t *testing.T) {
	m := newMachine(t)
	m.changeCutOff(t)
	run := m.job.installed()
	m.pass(DefaultChangeTime)
	m.hideProcesses(errors.New("the system does not say"))
	for n := 1; n < maxUndecided; n++ {
		if r, err := m.check(t, run); r != nil || !errors.Is(err, ErrStopFailed) {
			t.Fatalf("check %d = %+v, %v", n, r, err)
		}
	}
	r, err := m.check(t, run)
	m.wantBack(t, r, err, ReasonTooSlow)
}

// TestSameNumberIsThisProgram: a program that cannot learn its own identity does
// not end itself.
func TestSameNumberIsThisProgram(t *testing.T) {
	m := newMachine(t)
	g := m.start(t, Session{})
	m.selfErr = errors.New("the system does not say")
	if !g.isSelf(context.Background(), platform.ProcessIdentity{BootID: "b", PID: os.Getpid(), StartTime: "s"}) {
		t.Error("the own number is another program")
	}
	if g.isSelf(context.Background(), platform.ProcessIdentity{BootID: "b", PID: os.Getpid() + 1, StartTime: "s"}) {
		t.Error("another number is this program")
	}
}
