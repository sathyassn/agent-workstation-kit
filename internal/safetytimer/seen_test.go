package safetytimer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// checkByJob is one check that the job of the system makes, as a new process.
func (m *machine) checkByJob(t *testing.T, run contract.RunID) (*Result, error) {
	t.Helper()
	g := m.start(t, Session{})
	defer m.kill(g.p.id)
	return g.CheckByJob(context.Background(), run)
}

// jobThat makes a job that says that it checks twice at first, and that makes the
// given number of checks.
func (m *machine) jobThat(t *testing.T, checks int) {
	t.Helper()
	m.job.early = 2
	m.job.checks = func(run contract.RunID) {
		for range checks {
			_, _ = m.checkByJob(t, run)
		}
	}
}

func (m *machine) trouble(t *testing.T, run contract.RunID) string {
	t.Helper()
	return m.start(t, Session{}).Trouble(context.Background(), run)
}

// The system takes the job and runs it once, or not at all. On a Mac nobody noticed that,
// and the change stayed. Now nothing is changed at all.
func TestNoChangeWithoutAJobThatRepeats(t *testing.T) {
	for name, checks := range map[string]int{"no check": 0, "one check": 1} {
		t.Run(name, func(t *testing.T) {
			m := newMachine(t)
			m.jobThat(t, checks)
			g := m.start(t, m.connect(WayPrivateSSH), func(o *Options) { o.ProofTime = 2 * time.Second })
			_, err := g.change(context.Background())
			if !errors.Is(err, ErrNotStarted) || !errors.Is(err, ErrJobSilent) {
				t.Fatalf("the change = %v, want ErrNotStarted and ErrJobSilent", err)
			}
			m.want(t, before(), "without a job that repeats")
			if s, err := g.Status(context.Background()); err != nil || s.Phase != PhaseIdle || m.job.installed() != "" {
				t.Errorf("state = %+v, %v, job for %q", s, err, m.job.installed())
			}
		})
	}
}

// A job whose checks all fail is no job that takes a change back.
func TestNoChangeWithAJobWhoseChecksFail(t *testing.T) {
	m := newMachine(t)
	m.job.early = 2
	m.job.checks = func(run contract.RunID) {
		for range 3 {
			g := m.start(t, Session{})
			_ = g.note(context.Background(), run, nil, errors.New("the disk is full"))
		}
	}
	g := m.start(t, m.connect(WayPrivateSSH), func(o *Options) { o.ProofTime = 2 * time.Second })
	if _, err := g.change(context.Background()); !errors.Is(err, ErrJobSilent) || !strings.Contains(err.Error(), "the disk is full") {
		t.Fatalf("the change = %v, want ErrJobSilent with the reason", err)
	}
	m.want(t, before(), "with a job whose checks fail")
}

// On macOS 26.5.2 the job ran 26 times, ended with 0 each time and had decided nothing. So
// a check counts only with the deadline that it has read.
func TestNoChangeWithAJobThatDecidesNothing(t *testing.T) {
	m := newMachine(t)
	m.job.early = 2
	m.job.checks = func(run contract.RunID) {
		for range 3 { // as a job that checks another deadline
			g := m.start(t, Session{})
			_ = g.note(context.Background(), run, &State{Phase: PhaseStarting, Deadline: 1}, nil)
		}
	}
	g := m.start(t, m.connect(WayPrivateSSH), func(o *Options) { o.ProofTime = 2 * time.Second })
	if _, err := g.change(context.Background()); !errors.Is(err, ErrNotStarted) || !errors.Is(err, ErrJobSilent) {
		t.Fatalf("the change = %v, want ErrNotStarted and ErrJobSilent", err)
	}
	m.want(t, before(), "with a job that decides nothing")
}

// The job goes on and does not act. Whoever takes the change back later is told.
func TestAJobThatDoesNotActIsNamed(t *testing.T) {
	m := newMachine(t)
	m.jobThat(t, 2)
	s := m.changeNow(t)
	m.pass(DefaultConfirmTime + 3*time.Minute)
	g := m.start(t, Session{})
	if err := g.note(context.Background(), s.Run, &s, nil); err != nil {
		t.Fatal(err)
	}
	r, err := m.check(t, s.Run) // as wskit disarm does it
	m.wantBack(t, r, err, ReasonNoAnswer)
	if !strings.Contains(r.Trouble, "did not take the change back, although its time was over 3m0s ago") {
		t.Errorf("trouble = %q", r.Trouble)
	}
}

// The job stops after the change. A person sees it while the change waits, and also after
// somebody else took the change back.
func TestASilentJobIsNamed(t *testing.T) {
	m := newMachine(t)
	m.jobThat(t, 2)
	s := m.changeNow(t)
	const silent = "has not checked since "
	if text := m.trouble(t, s.Run); text != "" {
		t.Errorf("right after the change: %q", text)
	}
	m.pass(silentAfter)
	if text := m.trouble(t, s.Run); text != "" {
		t.Errorf("after %s: %q", silentAfter, text)
	}
	m.pass(time.Second)
	if text := m.trouble(t, s.Run); !strings.Contains(text, silent) {
		t.Errorf("a silent job: %q", text)
	}
	// One check, and it is well again.
	if r, err := m.checkByJob(t, s.Run); r != nil || err != nil {
		t.Fatalf("a check before the end of the time = %+v, %v", r, err)
	}
	if text := m.trouble(t, s.Run); text != "" {
		t.Errorf("after a new check: %q", text)
	}
	m.pass(DefaultConfirmTime)
	r, err := m.check(t, s.Run) // as wskit disarm does it
	m.wantBack(t, r, err, ReasonNoAnswer)
	last, err := m.start(t, Session{}).Status(context.Background())
	if err != nil || last.Last == nil || !strings.Contains(last.Last.Trouble, silent) {
		t.Errorf("the result does not name the silent job: %+v, %v", last.Last, err)
	}
}

// A check that ends with an error is noted, until one ends well.
func TestFailedChecksAreNamed(t *testing.T) {
	m := newMachine(t)
	m.jobThat(t, 2)
	s := m.changeNow(t)
	set := func(err error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.clockErr = err
	}
	set(errors.New("no clock"))
	for range 2 {
		if _, err := m.checkByJob(t, s.Run); err == nil {
			t.Fatal("a check without a clock ended well")
		}
	}
	if text := m.trouble(t, s.Run); !strings.Contains(text, "2 in a row") || !strings.Contains(text, "no clock") {
		t.Errorf("after two failed checks: %q", text)
	}
	set(nil)
	if text := m.trouble(t, s.Run); !strings.Contains(text, "no clock") {
		t.Errorf("before the next check: %q", text)
	}
	if _, err := m.checkByJob(t, s.Run); err != nil {
		t.Fatal(err)
	}
	if text := m.trouble(t, s.Run); text != "" {
		t.Errorf("after a check that ended well: %q", text)
	}
	m.pass(DefaultConfirmTime - time.Second)
	if _, err := m.checkByJob(t, s.Run); err != nil {
		t.Fatal(err)
	}
	m.pass(time.Second)
	r, err := m.checkByJob(t, s.Run)
	m.wantBack(t, r, err, ReasonNoAnswer)
	if r.Trouble != "" {
		t.Errorf("a job that works has the trouble %q", r.Trouble)
	}
}

// After a restart the first check is still to come. When it does not come, that is named.
func TestASilentJobAfterARestart(t *testing.T) {
	m := newMachine(t)
	m.jobThat(t, 2)
	s := m.changeNow(t)
	m.restart()
	if text := m.trouble(t, s.Run); text != "" {
		t.Errorf("right after the restart: %q", text)
	}
	m.pass(silentAfter)
	if text := m.trouble(t, s.Run); text == "" {
		t.Error("nobody checks after the restart, and nothing says so")
	}
	if text := m.trouble(t, "run-of-nobody"); !strings.Contains(text, "no check of this change") {
		t.Errorf("another run: %q", text)
	}
}
