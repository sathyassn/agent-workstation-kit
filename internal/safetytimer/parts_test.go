package safetytimer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
)

// service is the made-up service of the part. It reads the files when it is asked
// to settle.
type service struct {
	m *machine
	// fails is how often it does not read them. A negative number is for ever.
	fails int
	// asked counts the questions, and read is what it read last.
	asked int
	read  map[string]string
	unit  contract.UnitID
}

var errNoReload = errors.New("the service does not answer")

func (s *service) options(t *testing.T) func(*Options) {
	return func(o *Options) {
		o.Settle = func(_ context.Context, _ contract.RunID, unit contract.UnitID) error {
			s.asked++
			s.unit = unit
			if s.fails != 0 {
				s.fails--
				return errNoReload
			}
			s.read = s.m.files(t)
			return nil
		}
	}
}

func (s *service) check(t *testing.T, run contract.RunID) (*Result, error) {
	t.Helper()
	g := s.m.start(t, Session{}, s.options(t))
	defer s.m.kill(g.p.id)
	return g.Check(context.Background(), run)
}

// TestTheServiceReadsItsFilesAgain: files that are back do not help while the
// service still works with the ones that shut the person out.
func TestTheServiceReadsItsFilesAgain(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	svc := &service{m: m, fails: 2}
	if r, err := svc.check(t, s.Run); r != nil || err != nil || svc.asked != 0 {
		t.Fatalf("before the deadline: Check = %+v, %v, the service was asked %d times", r, err, svc.asked)
	}
	m.pass(DefaultConfirmTime)
	for range 2 {
		if r, err := svc.check(t, s.Run); r != nil || !errors.Is(err, errNoReload) {
			t.Fatalf("a service that does not answer: Check = %+v, %v", r, err)
		}
		m.want(t, before(), "beside a service that does not answer")
		if err := m.start(t, Session{}).RefuseWhileActive(context.Background()); !errors.Is(err, ErrActive) {
			t.Errorf("another change = %v, want ErrActive", err)
		}
	}
	r, err := svc.check(t, s.Run)
	m.wantBack(t, r, err, ReasonNoAnswer)
	if svc.asked != 3 || svc.unit != contract.UnitShell || svc.read[fileGate] != before()[fileGate] {
		t.Errorf("the service = %+v", svc)
	}
}

// TestAServiceThatNeverAnswers: the timer does not try for ever, and says what is
// left.
func TestAServiceThatNeverAnswers(t *testing.T) {
	m := newMachine(t)
	s := m.changeNow(t)
	m.pass(DefaultConfirmTime)
	svc := &service{m: m, fails: -1}
	for n := 1; n < maxUndecided; n++ {
		if r, err := svc.check(t, s.Run); r != nil || !errors.Is(err, errNoReload) {
			t.Fatalf("check %d = %+v, %v", n, r, err)
		}
	}
	r, err := svc.check(t, s.Run)
	if err != nil || r == nil || r.Outcome != OutcomePartlyTakenBack || len(r.Left) != 1 ||
		!strings.Contains(r.Left[0].Target, "service of shell") || !strings.Contains(r.Left[0].Reason, errNoReload.Error()) {
		t.Fatalf("the last check = %+v, %v", r, err)
	}
	m.want(t, before(), "at the end")
	m.wantIdle(t, OutcomePartlyTakenBack)
}

// TestTheServiceIsLeftAlone: nothing is read again after a confirmation, or after
// a change that never began.
func TestTheServiceIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	t.Run("confirmed", func(t *testing.T) {
		m := newMachine(t)
		s := m.changeNow(t)
		svc := &service{m: m}
		if _, err := m.start(t, m.connect(WayPrivateSSH), svc.options(t)).Confirm(ctx, s.Code); err != nil {
			t.Fatal(err)
		}
		m.pass(DefaultConfirmTime)
		if _, err := svc.check(t, s.Run); err != nil || svc.asked != 0 {
			t.Errorf("Check = %v, the service was asked %d times", err, svc.asked)
		}
	})
	t.Run("never begun", func(t *testing.T) {
		m := newMachine(t)
		svc := &service{m: m}
		g := m.start(t, m.connect(WayPrivateSSH), svc.options(t), func(o *Options) {
			o.at = func(step string) {
				if step == stepChanging {
					panic(step)
				}
			}
		})
		cutOff(func() { _, _ = g.change(ctx) })
		m.kill(g.p.id)
		r, err := svc.check(t, m.job.installed())
		if err != nil || r == nil || r.Outcome != OutcomeUnchanged || svc.asked != 0 {
			t.Errorf("Check = %+v, %v, the service was asked %d times", r, err, svc.asked)
		}
	})
}

// TestTheWaysOfTheRunThatMakesItsChange: a part asks for exactly these ways, so a
// run that is guarded for one way in cannot change another one.
func TestTheWaysOfTheRunThatMakesItsChange(t *testing.T) {
	ctx := context.Background()
	m := newMachine(t)
	g := m.start(t, m.connect(WayPrivateSSH))
	timer := g.ForParts()
	ways := []guard.Way{guard.Console, guard.PrivateNetworkSSH}
	var asked contract.RunID
	g.part.applied = func(run contract.RunID) error {
		asked = run
		for id, want := range map[contract.RunID][]guard.Way{run: ways, "r-other": nil} {
			if got, err := timer.Guards(ctx, id); err != nil || !slices.Equal(got, want) {
				t.Errorf("Guards(%s) = %q, %v, want %q", id, got, err, want)
			}
		}
		return nil
	}
	apply := func(ctx context.Context) error { return g.changes.Apply(ctx, g.part, gatePlan()) }
	w, err := timer.Apply(ctx, ways, apply)
	if err != nil || w.Run == "" || w.Run != asked || w.Unit != g.part.ID() || w.Code == "" ||
		!slices.Equal(w.Ways, ways) || w.Left != DefaultConfirmTime {
		t.Fatalf("Apply = %+v, %v", w, err)
	}
	if got, err := timer.Guards(ctx, w.Run); err != nil || got != nil {
		t.Errorf("the ways of a change that is finished = %q, %v", got, err)
	}
	if w, err := timer.Apply(ctx, ways, apply); !errors.Is(err, guard.ErrActive) || w.Run != "" {
		t.Errorf("a second change = %+v, %v", w, err)
	}
	if _, err := m.start(t, m.connect(WayConsole)).Confirm(ctx, w.Code); err != nil {
		t.Fatal(err)
	}
	if w, err := timer.Apply(ctx, ways, func(context.Context) error { return nil }); err != nil || w.Run != "" {
		t.Errorf("a change that had nothing to do = %+v, %v", w, err)
	}
}

// TestAChangeFromAProgramWithoutAConnection: a terminal that goes on after its
// connection ended can make the change. It cannot confirm it.
func TestAChangeFromAProgramWithoutAConnection(t *testing.T) {
	ctx := context.Background()
	m := newMachine(t)
	old := m.connect(WayPrivateSSH)
	alone := func(o *Options) { o.Sessions = noConnection{o.Sessions} }
	s, err := m.start(t, Session{}, alone).change(ctx)
	if err != nil || s.Phase != PhaseWaiting || len(s.Known) != 1 || !s.knows(old.Connection) {
		t.Fatalf("change = %+v, %v", s, err)
	}
	if _, err := m.start(t, Session{}, alone).Confirm(ctx, s.Code); !errors.Is(err, ErrNoConnection) {
		t.Errorf("Confirm = %v, want ErrNoConnection", err)
	}
	if _, err := m.start(t, m.connect(WayPrivateSSH)).Confirm(ctx, s.Code); err != nil {
		t.Error(err)
	}
}

type noConnection struct{ Sessions }

func (noConnection) Own(context.Context) (Session, error) { return Session{}, ErrNoConnection }

// TestAChangeThatNobodyKnowsAnyMore: the state file and the job are gone, and the
// journal still has the change. It goes back before the next one.
func TestAChangeThatNobodyKnowsAnyMore(t *testing.T) {
	ctx := context.Background()
	m := newMachine(t)
	g := m.changeCutOff(t)
	run := m.job.installed()
	m.loseState(t)
	m.job.set("", nil, nil)
	if r, err := m.start(t, Session{}).Recover(ctx); r != nil || err != nil {
		t.Fatalf("beside the program that still works: Recover = %+v, %v", r, err)
	}
	m.kill(g.p.id)
	svc := &service{m: m}
	r, err := m.start(t, Session{}, svc.options(t)).Recover(ctx)
	if r == nil || r.Run != run || svc.asked != 1 {
		t.Fatalf("Recover = %+v, %v, the service was asked %d times", r, err, svc.asked)
	}
	m.wantBack(t, r, err, ReasonStateLost)
	if r, err := m.start(t, Session{}).Recover(ctx); r != nil || err != nil {
		t.Errorf("Recover with nothing to do = %+v, %v", r, err)
	}
}

func TestRecoverRefusesWhileAChangeWaits(t *testing.T) {
	m := newMachine(t)
	m.changeNow(t)
	if r, err := m.start(t, Session{}).Recover(context.Background()); r != nil || !errors.Is(err, ErrActive) {
		t.Errorf("Recover = %+v, %v, want ErrActive", r, err)
	}
	m.want(t, changed(), "after it")
	unreadable := errors.New("the journal cannot be read")
	m2 := makeMachine(t)
	if _, err := m2.start(t, Session{}, func(o *Options) {
		o.OpenRun = func(context.Context) (contract.RunID, error) { return "", unreadable }
		o.TakeBack = func(context.Context, contract.RunID) (engine.TakenBack, error) {
			t.Error("a take-back began")
			return engine.TakenBack{}, nil
		}
	}).Recover(context.Background()); !errors.Is(err, unreadable) {
		t.Errorf("Recover = %v", err)
	}
}
