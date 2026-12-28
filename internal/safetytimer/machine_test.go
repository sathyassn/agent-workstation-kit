package safetytimer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// The files of the made-up part. The part changes gate, creates added and
// removes gone.
const (
	fileGate  = "/etc/gate.conf"
	fileAdded = "/etc/added.conf"
	fileGone  = "/etc/gone.conf"
)

func before() map[string]string {
	return map[string]string{fileGate: "open\n", fileGone: "old\n"}
}

func changed() map[string]string {
	return map[string]string{fileGate: "closed\n", fileAdded: "new\n"}
}

// gate is the made-up part. at runs before each of its steps.
type gate struct {
	at      func(step string)
	applied func(contract.RunID) error // runs in Apply before the first change
	fail    error                      // ends Apply after the first change
}

// Steps of the made-up part.
const (
	partBegin  = "part-begin"
	partFirst  = "part-first-change-made"
	partSecond = "part-second-change-made"
	partThird  = "part-third-change-made"
	partVerify = "part-verify"
)

func (g *gate) step(s string) {
	if g.at != nil {
		g.at(s)
	}
}

func (g *gate) ID() contract.UnitID { return contract.UnitShell }

func (g *gate) Describe(context.Context) (contract.Description, error) {
	return contract.Description{Unit: g.ID(), Scope: contract.ScopeUser, OwnedPaths: []string{fileGate, fileAdded, fileGone}}, nil
}

func gatePlan() contract.Plan {
	return contract.Plan{ID: "plan-gate", Unit: contract.UnitShell, Digest: "digest-gate"}
}

func (g *gate) Plan(context.Context, contract.Inputs) (contract.Plan, error) { return gatePlan(), nil }

func (g *gate) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	if g.applied != nil {
		r, ok := tx.(interface{ RunID() contract.RunID })
		if !ok {
			return errors.New("the transaction does not name its run")
		}
		if err := g.applied(r.RunID()); err != nil {
			return err
		}
	}
	g.step(partBegin)
	if err := tx.WriteFile(ctx, fileGate, []byte("closed\n"), 0o600, owner); err != nil {
		return err
	}
	g.step(partFirst)
	if g.fail != nil {
		return g.fail
	}
	if err := tx.WriteFile(ctx, fileAdded, []byte("new\n"), 0o600, owner); err != nil {
		return err
	}
	g.step(partSecond)
	if err := tx.Remove(ctx, fileGone); err != nil {
		return err
	}
	g.step(partThird)
	return nil
}

func (g *gate) Verify(context.Context, contract.Plan) (contract.Result, error) {
	g.step(partVerify)
	return contract.Result{Unit: g.ID(), Outcome: contract.OutcomeVerified}, nil
}

func (g *gate) Revert(context.Context, contract.Tx, contract.Receipt) error {
	return errors.New("a take-back needs no undo of the part")
}

func (g *gate) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: g.ID()}, nil
}

// machine is a made-up machine. Its files are real files in a temporary folder.
type machine struct {
	dir string
	job *fakeJob
	con *platformtest.Containment

	mu       sync.Mutex
	boot     int
	now      time.Duration
	clockErr error
	wall     time.Time
	alive    map[platform.ProcessIdentity]bool
	aliveErr error // the system does not say which processes live
	selfErr  error // the system does not say who a program is
	deaf     bool  // questions about processes do not come back
	next     int
	open     []Session
}

// newMachine makes a machine and lets the test run beside others, because most of
// its time goes into waiting for the disk.
func newMachine(t *testing.T) *machine {
	t.Helper()
	t.Parallel()
	return makeMachine(t)
}

func makeMachine(t *testing.T) *machine {
	t.Helper()
	m := &machine{
		dir: t.TempDir(), boot: 1, now: time.Hour, wall: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
		alive: map[platform.ProcessIdentity]bool{}, next: 100,
		job: &fakeJob{}, con: platformtest.NewContainment(platformtest.NewProcessTable("unused")),
	}
	for p, text := range before() {
		m.put(t, p, text)
	}
	// The engine wants to know the account from before its first change.
	g := m.start(t, Session{})
	if err := g.changes.RecordAccountBaseline(context.Background(), g.part); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *machine) root() string  { return filepath.Join(m.dir, "root") }
func (m *machine) state() string { return filepath.Join(m.dir, "timer", stateName) }

func (m *machine) put(t *testing.T, path, text string) {
	t.Helper()
	full := filepath.Join(m.root(), path)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// files reads all files of the made-up part.
func (m *machine) files(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, p := range []string{fileGate, fileAdded, fileGone} {
		data, err := os.ReadFile(filepath.Join(m.root(), p)) //nolint:gosec // test root in a temp dir
		switch {
		case err == nil:
			out[p] = string(data)
		case !errors.Is(err, os.ErrNotExist):
			t.Fatal(err)
		}
	}
	return out
}

func (m *machine) want(t *testing.T, want map[string]string, when string) {
	t.Helper()
	if got := m.files(t); !maps.Equal(got, want) {
		t.Fatalf("%s: files = %q, want %q", when, got, want)
	}
}

func (m *machine) pass(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now += d
	m.wall = m.wall.Add(d)
}

// restart starts the machine again: every process and connection is gone, and
// the clock begins at zero.
func (m *machine) restart() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.boot++
	m.now = time.Second
	clear(m.alive)
	m.open = nil
}

func (m *machine) clock() (time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.now, m.clockErr
}

func (m *machine) timeOfDay() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wall
}

func (m *machine) spawn() platform.ProcessIdentity {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	id := platform.ProcessIdentity{BootID: m.bootID(), PID: m.next, StartTime: fmt.Sprintf("s%d", m.next)}
	m.alive[id] = true
	return id
}

func (m *machine) bootID() string { return fmt.Sprintf("boot-%d", m.boot) }

func (m *machine) kill(id platform.ProcessIdentity) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.alive, id)
}

// reuse ends a process and gives its number to another one.
func (m *machine) reuse(id platform.ProcessIdentity) (other platform.ProcessIdentity) {
	m.kill(id)
	other = id
	other.StartTime = "later"
	m.mu.Lock()
	defer m.mu.Unlock()
	m.alive[other] = true
	return other
}

func (m *machine) lives(id platform.ProcessIdentity) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.alive[id]
}

// hideProcesses makes the system fail to say which processes live, until err is
// nil.
func (m *machine) hideProcesses(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.aliveErr = err
}

// setDeaf makes questions about processes hang.
func (m *machine) setDeaf(deaf bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deaf = deaf
}

// disk describes every file and folder of the machine, so that any write shows.
func (m *machine) disk(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(m.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.New("the system does not number its files")
		}
		out[path] = fmt.Sprint(st.Ino, info.Mode(), info.Size(), info.ModTime().UnixNano())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// connect opens a connection of a person.
func (m *machine) connect(way Way) Session {
	s := Session{Connection: m.spawn(), Way: way}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.open = append(m.open, s)
	return s
}

// process is one running program on the machine, in one connection. It is what
// the timer and the engine ask for processes and connections.
type process struct {
	m       *machine
	id      platform.ProcessIdentity
	session Session
	openErr error
}

func (m *machine) process(in Session) *process {
	return &process{m: m, id: m.spawn(), session: in}
}

func (p *process) Self(context.Context) (platform.ProcessIdentity, error) {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	if p.m.selfErr != nil {
		return platform.ProcessIdentity{}, p.m.selfErr
	}
	return p.id, nil
}

func (p *process) Alive(_ context.Context, id platform.ProcessIdentity) (bool, error) {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	if p.m.deaf {
		p.m.mu.Unlock()
		time.Sleep(noReply) // it does not listen to its context
		p.m.mu.Lock()
	}
	if p.m.aliveErr != nil {
		return false, p.m.aliveErr
	}
	return p.m.alive[id], nil
}

func (p *process) Signal(_ context.Context, id platform.ProcessIdentity, _ syscall.Signal) error {
	p.m.kill(id)
	return nil
}

func (p *process) Own(context.Context) (Session, error) { return p.session, nil }

func (p *process) Open(context.Context) ([]Session, error) {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	return append([]Session(nil), p.m.open...), p.openErr
}

// noReply is much longer than any time limit in these tests.
const noReply = 30 * time.Second

// fakeJob is the job of the operating system. It holds at most one run.
type fakeJob struct {
	mu         sync.Mutex
	run        contract.RunID
	program    platform.ProcessIdentity
	installErr error
	readErr    error
	removeErr  error
	// early are the checks that it makes at first, and checks makes them. Zero is a job
	// that notes nothing.
	early  int
	checks func(contract.RunID)
}

func (j *fakeJob) EarlyChecks() int { return j.early }

func (j *fakeJob) Install(_ context.Context, g Guard) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.installErr != nil {
		return j.installErr
	}
	if j.run != "" && j.run != g.Run {
		return fmt.Errorf("the job of run %s is still there", j.run)
	}
	j.run, j.program = g.Run, g.Executor
	if j.checks != nil {
		go j.checks(g.Run)
	}
	return nil
}

func (j *fakeJob) Installed(context.Context) (Guard, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.readErr != nil || j.run == "" {
		return Guard{}, j.readErr
	}
	return Guard{Run: j.run, Executor: j.program}, nil
}

func (j *fakeJob) Remove(_ context.Context, run contract.RunID) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.removeErr != nil {
		return j.removeErr
	}
	if j.run == run {
		j.run = ""
	}
	return nil
}

func (j *fakeJob) set(run contract.RunID, installErr, removeErr error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.run, j.installErr, j.removeErr = run, installErr, removeErr
}

func (j *fakeJob) installed() contract.RunID {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.run
}

// program is the kit as one process: its timer, and the made-up part.
type program struct {
	*Timer
	p    *process
	part *gate
	// changes is the engine that makes the change.
	changes *engine.Engine
}

// start starts the kit in a connection. mod changes the options of the timer.
func (m *machine) start(t *testing.T, in Session, mod ...func(*Options)) *program {
	t.Helper()
	return startProgram(t, m.dir, m.process(in), m.con, append([]func(*Options){func(o *Options) {
		o.Job, o.Clock, o.Now = m.job, m.clock, m.timeOfDay
	}}, mod...)...)
}

// people is what the timer asks for processes and connections.
type people interface {
	Processes
	Sessions
}

func startProgram(t *testing.T, dir string, p people, con engine.Containment, mod ...func(*Options)) *program {
	t.Helper()
	part := &gate{}
	open := func(guarded func(*engine.Options)) *engine.Engine {
		o := engine.Options{
			JournalDir: filepath.Join(dir, "journal"), HostLock: filepath.Join(dir, "host.lock"), Root: filepath.Join(dir, "root"),
			Scope: contract.ScopeUser, Containment: con, Inspector: p, LockPoll: time.Millisecond,
			Grace: 50 * time.Millisecond, KillWait: 50 * time.Millisecond,
		}
		if guarded != nil {
			guarded(&o)
		}
		e, err := engine.New(o)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	undo := open(nil)
	o := Options{
		Dir: filepath.Join(dir, "timer"), Sessions: p, Processes: p, StopWait: 2 * time.Second, OpenRun: undo.OpenGuardedRun,
		TakeBack: undo.TakeBack, Confirm: undo.ConfirmRun,
		Confirmed: func(_ context.Context, run contract.RunID) (bool, error) { return undo.RunConfirmed(run) },
	}
	for _, f := range mod {
		f(&o)
	}
	tm, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	prog := &program{Timer: tm, part: part}
	if own, ok := p.(*process); ok {
		prog.p = own
	}
	prog.changes = open(func(o *engine.Options) { o.BeforeChange, o.UnderLock = tm.Start, tm.RefuseWhileActive })
	return prog
}

// change makes the made-up change under the timer.
func (g *program) change(ctx context.Context) (State, error) {
	return g.Apply(ctx, gateWays(), func(ctx context.Context) error { return g.changes.Apply(ctx, g.part, gatePlan()) })
}

// gateWays are the ways in that the made-up part can block.
func gateWays() []Way { return []Way{WayPrivateSSH} }

// changeNow makes the change, ends the program that made it, and returns the
// state that waits for a person.
func (m *machine) changeNow(t *testing.T) State {
	t.Helper()
	g := m.start(t, m.connect(WayPrivateSSH))
	s, err := g.change(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Phase != PhaseWaiting || m.job.installed() != s.Run {
		t.Fatalf("after the change: %+v, job for %q", s, m.job.installed())
	}
	m.want(t, changed(), "after the change")
	m.kill(g.p.id)
	return s
}

// check is one call of the job, as a new process of the system.
func (m *machine) check(t *testing.T, run contract.RunID) (*Result, error) {
	t.Helper()
	g := m.start(t, Session{})
	defer m.kill(g.p.id)
	return g.Check(context.Background(), run)
}

// wantIdle checks that the timer guards nothing and that its job is gone.
func (m *machine) wantIdle(t *testing.T, outcome Outcome) {
	t.Helper()
	s, err := m.start(t, Session{}).Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Phase != PhaseIdle || m.job.installed() != "" {
		t.Fatalf("not idle: %+v, job for %q", s, m.job.installed())
	}
	if s.Last == nil || s.Last.Outcome != outcome {
		t.Fatalf("last result = %+v, want %s", s.Last, outcome)
	}
}

// wantBack checks the result of a complete take-back.
func (m *machine) wantBack(t *testing.T, r *Result, err error, why Reason) {
	t.Helper()
	if err != nil || r == nil || r.Outcome != OutcomeTakenBack || r.Reason != why || len(r.Left) != 0 {
		t.Fatalf("result = %+v, %v; want taken back because %q", r, err, why)
	}
	m.want(t, before(), "after the take-back")
	m.wantIdle(t, OutcomeTakenBack)
	unfinished, err := filepath.Glob(filepath.Join(m.root(), "etc", ".*"))
	if err != nil || len(unfinished) != 0 {
		t.Fatalf("unfinished files: %s, %v", strings.Join(unfinished, " "), err)
	}
}
