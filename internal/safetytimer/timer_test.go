package safetytimer

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

func TestConfirmInTimeKeepsTheChange(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	m.pass(DefaultConfirmTime - time.Second)
	if r, err := m.check(t, s.Run); r != nil || err != nil {
		t.Fatalf("a check before the deadline did something: %+v, %v", r, err)
	}
	r, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(context.Background(), s.Code)
	if err != nil || r.Outcome != OutcomeConfirmed || r.Run != s.Run {
		t.Fatalf("Confirm = %+v, %v", r, err)
	}
	m.wantIdle(t, OutcomeConfirmed)
	m.pass(DefaultConfirmTime)
	for _, restart := range []bool{false, true} { // a late call of the job, and one after a restart
		if restart {
			m.restart()
		}
		if _, err := m.check(t, s.Run); err != nil {
			t.Fatal(err)
		}
		m.want(t, changed(), "after a late check")
	}
}

func TestNoAnswerTakesTheChangeBack(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	m.pass(DefaultConfirmTime)
	r, err := m.check(t, s.Run)
	m.wantBack(t, r, err, ReasonNoAnswer)
	if next := m.changeNow(t); next.Run == s.Run || next.Code == s.Code {
		t.Fatalf("the next change has the run or the code of the one before: %+v", next)
	}
}

// TestWrongConfirmations: every wrong confirmation is refused, changes nothing,
// and does not stop the take-back.
func TestWrongConfirmations(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		want error
		// confirm confirms in a wrong way. early is a connection from before the
		// change was finished.
		confirm func(t *testing.T, m *machine, s State, early Session) error
	}{
		{"a connection from before", ErrOldSession, func(t *testing.T, m *machine, s State, early Session) error {
			_, err := m.start(t, early).Confirm(ctx, s.Code)
			return err
		}},
		{"an unknown connection", ErrOldSession, func(t *testing.T, m *machine, s State, _ Session) error {
			_, err := m.start(t, Session{Way: WayPrivateSSH}).Confirm(ctx, s.Code)
			return err
		}},
		{"another way in", ErrWrongWay, func(t *testing.T, m *machine, s State, _ Session) error {
			_, err := m.start(t, m.connect(WayConsole)).Confirm(ctx, s.Code)
			return err
		}},
		{"a wrong code", ErrWrongCode, func(t *testing.T, m *machine, _ State, _ Session) error {
			_, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(ctx, "AAAAA")
			return err
		}},
		{"no code", ErrWrongCode, func(t *testing.T, m *machine, _ State, _ Session) error {
			_, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(ctx, "")
			return err
		}},
		{"at the deadline, before any check", ErrTooLate, func(t *testing.T, m *machine, s State, _ Session) error {
			m.pass(DefaultConfirmTime)
			_, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(ctx, s.Code)
			return err
		}},
		{"after a restart, before any check", ErrTooLate, func(t *testing.T, m *machine, s State, _ Session) error {
			m.restart()
			_, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(ctx, s.Code)
			return err
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := newMachine(t)
			early := m.connect(WayPrivateSSH)
			s := m.changeNow(t)
			if err := tc.confirm(t, m, s, early); !errors.Is(err, tc.want) {
				t.Fatalf("Confirm = %v, want %v", err, tc.want)
			}
			m.want(t, changed(), "after a refused confirmation")
			m.pass(DefaultConfirmTime)
			r, err := m.check(t, s.Run)
			if err != nil || r == nil || r.Outcome != OutcomeTakenBack {
				t.Fatalf("Check = %+v, %v", r, err)
			}
			m.want(t, before(), "after the deadline")
		})
	}
}

// TestConfirmOutsideTheWaitingTime: nothing but a waiting change can be
// confirmed, also with the right code in a new connection.
func TestConfirmOutsideTheWaitingTime(t *testing.T) {
	ctx := context.Background()
	m := newMachine(t)
	confirm := func(code string) error {
		_, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(ctx, code)
		return err
	}
	if err := confirm(""); !errors.Is(err, ErrNothingToConfirm) {
		t.Errorf("before any change: %v", err)
	}
	g := m.start(t, m.connect(WayPrivateSSH))
	var during error
	g.part.at = func(step string) {
		if step == partSecond {
			during = confirm("")
		}
	}
	s, err := g.change(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(during, ErrNotFinished) {
		t.Errorf("during the change: %v", during)
	}
	m.pass(DefaultConfirmTime)
	job := m.start(t, Session{}, func(o *Options) {
		o.at = func(step string) {
			if step == stepClaimed {
				during = confirm(s.Code)
			}
		}
	})
	if _, err := job.Check(ctx, s.Run); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(during, ErrTooLate) {
		t.Errorf("during the take-back: %v", during)
	}
	if err := confirm(s.Code); !errors.Is(err, ErrNothingToConfirm) {
		t.Errorf("after the take-back: %v", err)
	}
	m.want(t, before(), "at the end")
}

func TestRestartTakesTheChangeBackAtOnce(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	m.pass(time.Second)
	m.restart()
	r, err := m.check(t, s.Run)
	m.wantBack(t, r, err, ReasonRestart)
}

// TestRestartDuringATakeBack: after a restart the next check goes on, although
// the clock is back before the deadline.
func TestRestartDuringATakeBack(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	m.pass(DefaultConfirmTime)
	m.checkCutOff(t, s.Run)
	m.restart()
	r, err := m.check(t, s.Run)
	m.wantBack(t, r, err, ReasonNoAnswer)
}

// TestCheckWithNothingToDo: the job calls Check every few seconds, so a check
// that finds nothing to do must write nothing and end quickly.
func TestCheckWithNothingToDo(t *testing.T) {
	quiet := func(t *testing.T, m *machine, run contract.RunID) {
		t.Helper()
		g := m.start(t, Session{}, func(o *Options) {
			o.TakeBack = func(context.Context, contract.RunID) (engine.TakenBack, error) {
				t.Error("the check began a take-back")
				return engine.TakenBack{}, nil
			}
		})
		was, fastest := m.disk(t), time.Hour
		for range 10 {
			from := time.Now()
			if _, err := g.Check(context.Background(), run); err != nil {
				t.Errorf("Check: %v", err)
			}
			fastest = min(fastest, time.Since(from))
		}
		if now := m.disk(t); !maps.Equal(was, now) {
			t.Errorf("the check wrote something:\n%v\n%v", was, now)
		}
		// The fastest of ten, because the disk of a busy machine can be slow once.
		if fastest > 200*time.Millisecond {
			t.Errorf("a check with nothing to do took %s", fastest)
		}
	}
	t.Run("while the change is made", func(t *testing.T) {
		m := newMachine(t)
		g := m.start(t, m.connect(WayPrivateSSH))
		g.part.at = func(step string) {
			if step == partSecond {
				quiet(t, m, m.job.installed())
			}
		}
		if _, err := g.change(context.Background()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("while a person can answer", func(t *testing.T) {
		m := newMachine(t)
		quiet(t, m, m.changeNow(t).Run)
	})
	t.Run("after the answer", func(t *testing.T) {
		m := newMachine(t)
		s := m.changeNow(t)
		if _, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(context.Background(), s.Code); err != nil {
			t.Fatal(err)
		}
		quiet(t, m, s.Run)
	})
}

// cutOff runs work, which ends as a program does that is gone in the middle.
func cutOff(work func()) {
	defer func() { _ = recover() }()
	work()
}

// changeCutOff makes the change with a program that is cut off after its first
// file, and returns that program. The system still counts it as alive.
func (m *machine) changeCutOff(t *testing.T) *program {
	t.Helper()
	g := m.start(t, m.connect(WayPrivateSSH))
	g.part.at = func(step string) {
		if step == partFirst {
			panic(step)
		}
	}
	cutOff(func() { _, _ = g.change(context.Background()) })
	if s, err := g.Status(context.Background()); err != nil || s.Phase != PhaseChanging {
		t.Fatalf("state after the cut = %+v, %v", s, err)
	}
	return g
}

// checkCutOff is a check that is cut off before the undo.
func (m *machine) checkCutOff(t *testing.T, run contract.RunID) *program {
	t.Helper()
	g := m.start(t, Session{}, func(o *Options) {
		o.at = func(step string) {
			if step == stepClaimed {
				panic(step)
			}
		}
	})
	cutOff(func() { _, _ = g.Check(context.Background(), run) })
	if s, err := g.Status(context.Background()); err != nil || s.Phase != PhaseTakingBack {
		t.Fatalf("state after the cut = %+v, %v", s, err)
	}
	return g
}

// TestNumberOfADeadProgramUsedAgain: a process with the same number and another
// start time is another process. It does not keep the dead one alive, and the
// timer does not end it.
func TestNumberOfADeadProgramUsedAgain(t *testing.T) {
	for name, why := range map[string]Reason{"in time": ReasonProgramEnded, "too late": ReasonTooSlow} {
		t.Run("the change/"+name, func(t *testing.T) {
			m := newMachine(t)
			other := m.reuse(m.changeCutOff(t).p.id)
			if why == ReasonTooSlow {
				m.pass(DefaultChangeTime)
			}
			r, err := m.check(t, m.job.installed())
			m.wantBack(t, r, err, why)
			if !m.lives(other) {
				t.Fatal("the timer ended a process that has nothing to do with it")
			}
		})
	}
	t.Run("the take-back", func(t *testing.T) {
		m := newMachine(t)
		s := m.changeNow(t)
		m.pass(DefaultConfirmTime)
		other := m.reuse(m.checkCutOff(t, s.Run).p.id)
		r, err := m.check(t, s.Run)
		m.wantBack(t, r, err, ReasonNoAnswer)
		if !m.lives(other) {
			t.Fatal("the timer ended a process that has nothing to do with it")
		}
	})
}

// TestProcessThatCannotBeRead: a system that does not say whether a process
// lives has not said that it is dead. The check reports the error and changes
// nothing, and the next one decides.
func TestProcessThatCannotBeRead(t *testing.T) {
	hidden := errors.New("the system does not say")
	refused := func(t *testing.T, m *machine, run contract.RunID) {
		t.Helper()
		m.hideProcesses(hidden)
		defer m.hideProcesses(nil)
		was := m.disk(t)
		if r, err := m.check(t, run); r != nil || !errors.Is(err, hidden) {
			t.Fatalf("Check = %+v, %v", r, err)
		}
		if now := m.disk(t); !maps.Equal(was, now) {
			t.Fatalf("a check that could not decide wrote something:\n%v\n%v", was, now)
		}
	}
	quiet := func(t *testing.T, m *machine, run contract.RunID) {
		t.Helper()
		if r, err := m.check(t, run); r != nil || err != nil {
			t.Fatalf("a check beside a live process = %+v, %v", r, err)
		}
	}
	t.Run("the change", func(t *testing.T) {
		m := newMachine(t)
		g := m.changeCutOff(t)
		run := m.job.installed()
		refused(t, m, run)
		quiet(t, m, run)
		m.kill(g.p.id)
		r, err := m.check(t, run)
		m.wantBack(t, r, err, ReasonProgramEnded)
	})
	t.Run("a take-back that was cut off needs no answer", func(t *testing.T) {
		m := newMachine(t)
		s := m.changeNow(t)
		m.pass(DefaultConfirmTime)
		m.checkCutOff(t, s.Run)
		m.hideProcesses(hidden)
		r, err := m.check(t, s.Run)
		m.wantBack(t, r, err, ReasonNoAnswer)
	})
	t.Run("a program that must end first", func(t *testing.T) {
		m := newMachine(t)
		m.changeCutOff(t)
		run, files := m.job.installed(), m.files(t)
		m.pass(DefaultChangeTime)
		m.hideProcesses(hidden)
		if r, err := m.check(t, run); r != nil || !errors.Is(err, ErrStopFailed) || !errors.Is(err, hidden) {
			t.Fatalf("Check = %+v, %v", r, err)
		}
		m.want(t, files, "while the program can still write")
		m.hideProcesses(nil)
		r, err := m.check(t, run)
		m.wantBack(t, r, err, ReasonTooSlow)
	})
}

// TestClockMoved: the time of day decides nothing, in either direction.
func TestClockMoved(t *testing.T) {
	for name, by := range map[string]time.Duration{"forward": 24 * 365 * time.Hour, "back": -24 * 365 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			s := m.changeNow(t)
			m.mu.Lock()
			m.wall = m.wall.Add(by)
			m.mu.Unlock()
			if r, err := m.check(t, s.Run); r != nil || err != nil {
				t.Fatalf("a moved clock took the change back: %+v, %v", r, err)
			}
			m.pass(DefaultConfirmTime)
			r, err := m.check(t, s.Run)
			m.wantBack(t, r, err, ReasonNoAnswer)
		})
	}
	t.Run("the clock since the start goes far back", func(t *testing.T) {
		m := newMachine(t)
		m.pass(100 * time.Hour)
		s := m.changeNow(t)
		m.pass(-100 * time.Hour)
		r, err := m.check(t, s.Run)
		m.wantBack(t, r, err, ReasonNoAnswer)
	})
	t.Run("the clock cannot be read", func(t *testing.T) {
		m := newMachine(t)
		s := m.changeNow(t)
		m.pass(DefaultConfirmTime)
		m.clockErr = errors.New("no clock")
		if r, err := m.check(t, s.Run); r != nil || !errors.Is(err, m.clockErr) {
			t.Fatalf("Check = %+v, %v", r, err)
		}
		m.clockErr = nil
		r, err := m.check(t, s.Run)
		m.wantBack(t, r, err, ReasonNoAnswer)
	})
}

func TestRealClockGoesForward(t *testing.T) {
	a, err := SinceBoot()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	b, err := SinceBoot()
	if err != nil || a <= 0 || b-a < 2*time.Millisecond || b-a > time.Minute {
		t.Fatalf("SinceBoot = %s, then %s, %v", a, b, err)
	}
}

// TestSecondChangeIsRefused: while one change waits, no other one starts, and
// the first one keeps its timer.
func TestSecondChangeIsRefused(t *testing.T) {
	ctx := context.Background()
	m := newMachine(t)
	s := m.changeNow(t)
	second := m.start(t, m.connect(WayPrivateSSH))
	if _, err := second.change(ctx); !errors.Is(err, ErrActive) {
		t.Fatalf("second change = %v, want ErrActive", err)
	}
	// An engine that does not go through Timer.Apply is stopped too.
	if err := second.changes.Apply(ctx, second.part, gatePlan()); !errors.Is(err, ErrActive) {
		t.Fatalf("second apply = %v, want ErrActive", err)
	}
	next := engine.StartingRun{RunID: "r2", Unit: contract.UnitShell, Executor: second.p.id}
	if err := second.Start(context.WithValue(ctx, startedKey{}, &started{ways: gateWays()}), next); !errors.Is(err, ErrActive) {
		t.Fatalf("second start = %v, want ErrActive", err)
	}
	if err := second.Start(ctx, next); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("a start outside Apply = %v, want ErrNotStarted", err)
	}
	if now, err := second.Status(ctx); err != nil || now.Run != s.Run || now.Code != s.Code || now.Deadline != s.Deadline || m.job.installed() != s.Run {
		t.Fatalf("the first timer changed: %+v, %v", now, err)
	}
	m.pass(DefaultConfirmTime)
	r, err := m.check(t, s.Run)
	m.wantBack(t, r, err, ReasonNoAnswer)
}

// TestTwoChangesAtOnce: two programs begin at the same moment. Exactly one
// change is made, and it waits for a person.
func TestTwoChangesAtOnce(t *testing.T) {
	m := newMachine(t)
	var wg sync.WaitGroup
	var made, refused atomic.Int32
	for range 4 {
		g := m.start(t, m.connect(WayPrivateSSH))
		wg.Go(func() {
			switch s, err := g.change(context.Background()); {
			case err == nil && s.Phase == PhaseWaiting:
				made.Add(1)
			case errors.Is(err, ErrActive):
				refused.Add(1)
			default:
				t.Errorf("change = %+v, %v", s, err)
			}
		})
	}
	wg.Wait()
	if made.Load() != 1 || refused.Load() != 3 {
		t.Fatalf("%d changes made, %d refused", made.Load(), refused.Load())
	}
	m.want(t, changed(), "after it")
	m.pass(DefaultConfirmTime)
	r, err := m.check(t, m.job.installed())
	m.wantBack(t, r, err, ReasonNoAnswer)
}

func TestManyChecksAtOnceTakeBackOnce(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	m.pass(DefaultConfirmTime)
	var wg sync.WaitGroup
	var results atomic.Int32
	var inside, most atomic.Int32
	for range 6 {
		g := m.start(t, Session{}, func(o *Options) {
			undo := o.TakeBack
			o.TakeBack = func(ctx context.Context, run contract.RunID) (engine.TakenBack, error) {
				if n := inside.Add(1); n > most.Load() {
					most.Store(n)
				}
				defer inside.Add(-1)
				time.Sleep(20 * time.Millisecond)
				results.Add(1)
				return undo(ctx, run)
			}
		})
		wg.Go(func() {
			if _, err := g.Check(context.Background(), s.Run); err != nil {
				t.Errorf("Check: %v", err)
			}
		})
	}
	wg.Wait()
	if results.Load() != 1 || most.Load() != 1 {
		t.Fatalf("%d take-backs, %d at the same time", results.Load(), most.Load())
	}
	m.want(t, before(), "after all checks")
	m.wantIdle(t, OutcomeTakenBack)
}

// TestConfirmAndCheckAtOnce: whoever writes first decides, and the files always
// fit the result.
func TestConfirmAndCheckAtOnce(t *testing.T) {
	for i := range 6 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			m := newMachine(t)
			s := m.changeNow(t)
			person, job := m.start(t, m.connect(WayPrivateSSH)), m.start(t, Session{})
			var wg sync.WaitGroup
			var confirmErr error
			wg.Go(func() { _, confirmErr = person.Confirm(context.Background(), s.Code) })
			wg.Go(func() {
				m.pass(DefaultConfirmTime)
				_, _ = job.Check(context.Background(), s.Run)
			})
			wg.Wait()
			if confirmErr == nil {
				m.want(t, changed(), "after a confirmation that counted")
				m.wantIdle(t, OutcomeConfirmed)
			} else {
				m.want(t, before(), "after a confirmation that came too late")
				m.wantIdle(t, OutcomeTakenBack)
			}
		})
	}
}

func TestFileChangedByAnotherProgram(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	m.put(t, fileGate, "somebody else\n")
	m.pass(DefaultConfirmTime)
	r, err := m.check(t, s.Run)
	if err != nil || r == nil || r.Outcome != OutcomePartlyTakenBack || len(r.Left) != 1 {
		t.Fatalf("Check = %+v, %v", r, err)
	}
	if l := r.Left[0]; l.Target != fileGate || l.Reason == "" || l.Command != "" || !strings.Contains(l.ByHand, "Otherwise copy "+l.Saved+" to "+fileGate) {
		t.Fatalf("Left = %+v", l)
	}
	if saved, err := os.ReadFile(r.Left[0].Saved); err != nil || string(saved) != before()[fileGate] {
		t.Fatalf("the saved copy = %q, %v", saved, err)
	}
	want := before()
	want[fileGate] = "somebody else\n"
	m.want(t, want, "after the take-back")
	m.wantIdle(t, OutcomePartlyTakenBack)
}

// TestResultNamesEveryCopy: what the engine says about a file that stays reaches
// the person, with the place of each saved copy.
func TestResultNamesEveryCopy(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	m.pass(DefaultConfirmTime)
	g := m.start(t, Session{}, func(o *Options) {
		o.TakeBack = func(context.Context, contract.RunID) (engine.TakenBack, error) {
			return engine.TakenBack{Left: []engine.RecoveryTarget{{
				Target: fileGate, Reason: "edited", Saved: "/saved", ByHand: "copy it", Kept: []string{"/kept-1", "/kept-2"},
			}}, Copies: []engine.SavedCopy{{Target: fileAdded, Copy: "/kept-3"}}}, nil
		}
	})
	if _, err := g.Check(context.Background(), s.Run); err != nil {
		t.Fatal(err)
	}
	now, err := g.Status(context.Background())
	if err != nil || now.Last == nil || len(now.Last.Left) != 1 {
		t.Fatalf("state = %+v, %v", now, err)
	}
	l := now.Last.Left[0]
	if l.Target != fileGate || l.Reason != "edited" || l.Saved != "/saved" || l.ByHand != "copy it" || !slices.Equal(l.Kept, []string{"/kept-1", "/kept-2"}) {
		t.Fatalf("Left = %+v", l)
	}
	if !slices.Equal(now.Last.Copies, []Copy{{Target: fileAdded, Copy: "/kept-3"}}) {
		t.Fatalf("Copies = %+v", now.Last.Copies)
	}
}

// TestStateThatCannotBeRead: the check reports it, changes nothing, and works
// again once the file can be read.
func TestStateThatCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	m := newMachine(t)
	s := m.changeNow(t)
	m.pass(DefaultConfirmTime)
	if err := os.Chmod(m.state(), 0); err != nil {
		t.Fatal(err)
	}
	if r, err := m.check(t, s.Run); r != nil || !errors.Is(err, ErrStateUnusable) {
		t.Fatalf("Check = %+v, %v", r, err)
	}
	m.want(t, changed(), "after a failed read")
	if _, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(context.Background(), s.Code); !errors.Is(err, ErrStateUnusable) {
		t.Fatalf("Confirm = %v", err)
	}
	if _, err := m.start(t, m.connect(WayPrivateSSH)).change(context.Background()); !errors.Is(err, ErrStateUnusable) {
		t.Fatalf("a change with an unreadable state = %v", err)
	}
	if err := os.Chmod(m.state(), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := m.check(t, s.Run)
	m.wantBack(t, r, err, ReasonNoAnswer)
}

// TestLostStateIsNoConfirmation: a state file that is gone or makes no sense
// takes the run of the job back.
func TestLostStateIsNoConfirmation(t *testing.T) {
	write := func(text string) func(*testing.T, string, State) {
		return func(t *testing.T, path string, s State) {
			if err := os.WriteFile(path, []byte(strings.ReplaceAll(text, "RUN", string(s.Run))), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, damage := range map[string]func(t *testing.T, path string, s State){
		"removed": func(t *testing.T, path string, _ State) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		},
		"a link": func(t *testing.T, path string, _ State) {
			if err := os.Rename(path, path+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path+".moved", path); err != nil {
				t.Fatal(err)
			}
		},
		"empty":                          write(""),
		"cut off":                        write(`{"version": 1, "phase": "wai`),
		"set to idle":                    write(`{"version": 1, "phase": "idle"}`),
		"another version":                write(`{"version": 9, "phase": "idle"}`),
		"ended without a result":         write(`{"version": 1, "phase": "closing", "run": "RUN", "last": {"run": "RUN"}}`),
		"ended with an unknown result":   write(`{"version": 1, "phase": "closing", "run": "RUN", "last": {"run": "RUN", "outcome": "fine"}}`),
		"idle after an empty result":     write(`{"version": 1, "phase": "idle", "last": {"run": "RUN", "outcome": ""}}`),
		"idle after a result of nothing": write(`{"version": 1, "phase": "idle", "last": {"outcome": "confirmed"}}`),
		"without a deadline":             write(`{"version": 1, "phase": "waiting", "run": "r1", "boot_id": "boot-1", "code": "ABCDEF", "ways": ["console"]}`),
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			s := m.changeNow(t)
			damage(t, m.state(), s)
			r, err := m.check(t, s.Run)
			m.wantBack(t, r, err, ReasonStateLost)
		})
	}
}

// TestLostStateBeforeANewChange: the job of the old run is still there, so the
// new change does not start, and the old one goes back.
func TestLostStateBeforeANewChange(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	if err := os.Remove(m.state()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.start(t, m.connect(WayPrivateSSH)).change(context.Background()); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("new change = %v, want ErrNotStarted", err)
	}
	m.want(t, changed(), "after the refused change")
	r, err := m.check(t, s.Run)
	m.wantBack(t, r, err, ReasonStateLost)
}

// TestLateCheckOfAConfirmedRun: a check that comes after the end of its run
// never takes that run back, whatever the state says by then.
func TestLateCheckOfAConfirmedRun(t *testing.T) {
	confirmed := func(t *testing.T, m *machine) State {
		s := m.changeNow(t)
		if _, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(context.Background(), s.Code); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for name, next := range map[string]func(t *testing.T, m *machine){
		"after another change": func(t *testing.T, m *machine) { confirmed(t, m) },
		"after the state file was removed": func(t *testing.T, m *machine) {
			if err := os.Remove(m.state()); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			old := confirmed(t, m)
			next(t, m)
			if r, err := m.check(t, old.Run); r != nil || err != nil {
				t.Fatalf("Check = %+v, %v", r, err)
			}
			m.want(t, changed(), "after the late check")
		})
	}
}

func TestFailedTakeBackIsTriedAgain(t *testing.T) {
	ctx := context.Background()
	m := newMachine(t)
	s := m.changeNow(t)
	m.pass(DefaultConfirmTime)
	fail := errors.New("no space left")
	for i := range 3 {
		g := m.start(t, Session{}, func(o *Options) {
			o.TakeBack = func(context.Context, contract.RunID) (engine.TakenBack, error) { return engine.TakenBack{}, fail }
		})
		if r, err := g.Check(ctx, s.Run); r != nil || !errors.Is(err, fail) {
			t.Fatalf("Check %d = %+v, %v", i+1, r, err)
		}
		now, err := g.Status(ctx)
		if err != nil || now.Phase != PhaseTakingBack || now.Attempts != i+1 || now.LastError != fail.Error() {
			t.Fatalf("state after attempt %d = %+v, %v", i+1, now, err)
		}
		// The failed program is alive and does not keep the next one out.
	}
	if _, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(ctx, s.Code); !errors.Is(err, ErrTooLate) {
		t.Fatalf("Confirm after a failed take-back = %v", err)
	}
	if err := m.start(t, Session{}).RefuseWhileActive(ctx); !errors.Is(err, ErrActive) {
		t.Fatalf("another change after a failed take-back: %v", err)
	}
	if m.job.installed() != s.Run {
		t.Fatal("the job is gone although the change is not back")
	}
	r, err := m.check(t, s.Run)
	m.wantBack(t, r, err, ReasonNoAnswer)
}

func TestNoChangeWithoutTheJob(t *testing.T) {
	ctx := context.Background()
	m := newMachine(t)
	fail := errors.New("the system refuses the job")
	m.job.set("", fail, nil)
	g := m.start(t, m.connect(WayPrivateSSH))
	g.part.at = func(step string) { t.Errorf("the part ran: %s", step) }
	if _, err := g.change(ctx); !errors.Is(err, ErrNotStarted) || !errors.Is(err, fail) {
		t.Fatalf("change = %v", err)
	}
	m.want(t, before(), "after a start that failed")
	if s, err := g.Status(ctx); err != nil || s.Phase != PhaseIdle {
		t.Fatalf("state = %+v, %v", s, err)
	}
	m.job.set("", nil, nil)
	m.changeNow(t)
}

// TestPartSeesTheTimer: the change begins only after the timer is confirmed for
// exactly this run.
func TestPartSeesTheTimer(t *testing.T) {
	m := newMachine(t)
	g := m.start(t, m.connect(WayPrivateSSH))
	g.part.applied = func(run contract.RunID) error {
		s, err := g.Status(context.Background())
		if err != nil || s.Phase != PhaseChanging || s.Run != run || m.job.installed() != run {
			t.Errorf("during run %s: %+v, %v, job for %q", run, s, err, m.job.installed())
		}
		return nil
	}
	if _, err := g.change(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestJobThatStaysAfterTheEnd(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	m.job.set(s.Run, nil, errors.New("the system is busy"))
	if r, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(context.Background(), s.Code); err != nil || r.Outcome != OutcomeConfirmed {
		t.Fatalf("Confirm = %+v, %v", r, err)
	}
	m.pass(DefaultConfirmTime)
	if _, err := m.check(t, s.Run); err == nil {
		t.Fatal("a job that cannot be removed is not reported")
	}
	m.job.set(s.Run, nil, nil)
	if r, err := m.check(t, s.Run); err != nil || r == nil || r.Outcome != OutcomeConfirmed {
		t.Fatalf("Check = %+v, %v", r, err)
	}
	m.want(t, changed(), "after all")
	m.wantIdle(t, OutcomeConfirmed)
}

func TestChangeThatFails(t *testing.T) {
	m := newMachine(t)
	g := m.start(t, m.connect(WayPrivateSSH))
	g.part.fail = errors.New("the part failed")
	if _, err := g.change(context.Background()); !errors.Is(err, g.part.fail) {
		t.Fatalf("change = %v", err)
	}
	m.want(t, before(), "after a change that failed")
	m.wantIdle(t, OutcomeTakenBack)
}

// TestChangeThatNobodyCanConfirm goes back at once: without the list of open
// connections, no connection can be told to be new.
func TestChangeThatNobodyCanConfirm(t *testing.T) {
	m := newMachine(t)
	g := m.start(t, m.connect(WayPrivateSSH))
	g.p.openErr = errors.New("no list")
	if _, err := g.change(context.Background()); !errors.Is(err, g.p.openErr) {
		t.Fatalf("change = %v", err)
	}
	m.want(t, before(), "after it")
	m.wantIdle(t, OutcomeTakenBack)
}

func TestChangeThatTakesTooLong(t *testing.T) {
	m := newMachine(t)
	g := m.start(t, m.connect(WayPrivateSSH))
	g.part.at = func(step string) {
		if step == partThird {
			m.pass(DefaultChangeTime)
		}
	}
	if _, err := g.change(context.Background()); !errors.Is(err, ErrTooLate) {
		t.Fatalf("change = %v, want ErrTooLate", err)
	}
	m.want(t, before(), "after it")
	m.wantIdle(t, OutcomeTakenBack)
	if s, err := g.Status(context.Background()); err != nil || s.Last.Reason != ReasonTooSlow {
		t.Fatalf("last result = %+v, %v", s.Last, err)
	}
}

func TestCheckOfAnotherRun(t *testing.T) {
	m := newMachine(t)
	m.changeNow(t)
	if r, err := m.check(t, "r-other"); r != nil || !errors.Is(err, ErrActive) {
		t.Fatalf("Check = %+v, %v", r, err)
	}
	if _, err := m.check(t, "../x"); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("Check of a bad run number = %v", err)
	}
	m.want(t, changed(), "after it")
}

func TestOptions(t *testing.T) {
	m := newMachine(t)
	p := m.process(Session{})
	good := func() Options {
		return Options{
			Dir: filepath.Join(m.dir, "options"), Job: m.job, Sessions: p, Processes: p,
			TakeBack:  func(context.Context, contract.RunID) (engine.TakenBack, error) { return engine.TakenBack{}, nil },
			Confirm:   func(context.Context, contract.RunID) error { return nil },
			Confirmed: func(context.Context, contract.RunID) (bool, error) { return false, nil },
		}
	}
	if _, err := New(good()); err != nil {
		t.Fatal(err)
	}
	for name, spoil := range map[string]func(*Options){
		"no job":             func(o *Options) { o.Job = nil },
		"no take-back":       func(o *Options) { o.TakeBack = nil },
		"no confirmation":    func(o *Options) { o.Confirm = nil },
		"no proof of it":     func(o *Options) { o.Confirmed = nil },
		"no time to confirm": func(o *Options) { o.ConfirmTime = time.Second },
		"a day to confirm":   func(o *Options) { o.ConfirmTime = 24 * time.Hour },
		"negative time":      func(o *Options) { o.ChangeTime = -time.Hour },
	} {
		o := good()
		spoil(&o)
		if _, err := New(o); !errors.Is(err, ErrInvalidOptions) {
			t.Errorf("%s: %v", name, err)
		}
	}
	tm, err := New(good())
	if err != nil {
		t.Fatal(err)
	}
	for _, ways := range [][]Way{nil, {"window"}, {WayConsole, WayOther}} {
		if _, err := tm.Apply(context.Background(), ways, func(context.Context) error {
			t.Errorf("a change ran for the ways %q", ways)
			return nil
		}); !errors.Is(err, ErrInvalidOptions) {
			t.Errorf("ways %q: %v", ways, err)
		}
	}
	o := good()
	o.Dir = "relative"
	if _, err := New(o); err == nil {
		t.Error("a relative folder was accepted")
	}
}

func TestRemaining(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	g := m.start(t, Session{})
	m.pass(time.Minute)
	if left, err := g.Remaining(context.Background(), s); err != nil || left != DefaultConfirmTime-time.Minute {
		t.Errorf("Remaining = %s, %v", left, err)
	}
	m.restart()
	if left, err := m.start(t, Session{}).Remaining(context.Background(), s); err != nil || left != 0 {
		t.Errorf("Remaining after a restart = %s, %v", left, err)
	}
}
