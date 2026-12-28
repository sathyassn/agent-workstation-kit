package safetytimer

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

// Times of a guarded change, with their bounds.
const (
	// DefaultChangeTime is how long the change itself may take.
	DefaultChangeTime = 30 * time.Minute
	// DefaultConfirmTime is how long the timer waits for a person afterwards.
	DefaultConfirmTime = 10 * time.Minute

	minChangeTime  = time.Minute
	maxChangeTime  = 2 * time.Hour
	minConfirmTime = 2 * time.Minute
	maxConfirmTime = time.Hour

	defaultStopWait     = 10 * time.Second
	defaultTakeBackTime = 5 * time.Minute
	defaultReplyTime    = 5 * time.Second
	stopPoll            = 20 * time.Millisecond
	lastWords           = time.Second
)

// Guard is what a job knows about the change that it is there for. It says enough
// to take the change back without the state file.
type Guard struct {
	Run contract.RunID
	// Executor is the program that makes the change.
	Executor platform.ProcessIdentity
}

// Job is the job of the operating system that calls Check. There is at most one
// on a machine.
type Job interface {
	// Install starts the job for the run of g and makes it start with the machine
	// too. It returns nil only after the system has confirmed the job. It fails
	// while a job for another run is there, and changes nothing then.
	Install(ctx context.Context, g Guard) error
	// Installed is what the job was installed with, or empty without a job.
	Installed(ctx context.Context) (Guard, error)
	// Remove removes the job for run and leaves the job of any other run. A job
	// that is not there is no error. The caller can be the job itself, so Remove
	// may end this process.
	Remove(ctx context.Context, run contract.RunID) error
	// EarlyChecks is how many checks with CheckByJob the job makes in its first
	// seconds. A change begins only after them. Only a job of a test makes none.
	EarlyChecks() int
}

// Session is one connection of a person to the machine.
type Session struct {
	// Connection is the process that holds the connection. It is not the shell:
	// several shells can share one connection that was opened long ago.
	Connection platform.ProcessIdentity
	Way        Way
	// RemoteControl names a program for remote control that runs while the login is
	// at the screen, without a connection that the system shows. wskit cannot tell
	// whether the person came through it, so it names it and lets them decide.
	RemoteControl string
}

// Sessions reads the connections to the machine from the system. Nothing here
// comes from the person who confirms.
type Sessions interface {
	// Own is the connection that this process belongs to. It is ErrNoConnection
	// for a process that belongs to none, such as one in a terminal that goes on
	// after its connection ended.
	Own(ctx context.Context) (Session, error)
	// Open lists every connection that is open now.
	Open(ctx context.Context) ([]Session, error)
}

// Processes tells live processes from dead ones and signals them.
type Processes interface {
	engine.ProcessInspector
	platform.ProcessControl
}

// Options configure a Timer. All fields up to Confirmed are required.
type Options struct {
	// Dir is the private folder of the state file.
	Dir       string
	Job       Job
	Sessions  Sessions
	Processes Processes
	// TakeBack returns the machine to how it was before the run. It is
	// Engine.TakeBack of an engine without the BeforeChange and UnderLock hooks
	// of this timer.
	TakeBack func(ctx context.Context, run contract.RunID) (engine.TakenBack, error)
	// Confirm notes in the journal that a person confirmed the run, and Confirmed
	// reads that. They are ConfirmRun and RunConfirmed of the same engine. This
	// one write decides, so a confirmation holds also when the state file is lost.
	Confirm   func(ctx context.Context, run contract.RunID) error
	Confirmed func(ctx context.Context, run contract.RunID) (bool, error)
	// Settle runs after each take-back of a run that had begun. It checks the files
	// that came back and makes the service of the part read them again. It can run
	// twice. nil is for a part without a service.
	Settle func(ctx context.Context, run contract.RunID, unit contract.UnitID) error
	// OpenRun is the run of a guarded change that the journal still calls open
	// although its program ended. It is OpenGuardedRun of the same engine. nil
	// leaves such a run to a person.
	OpenRun func(ctx context.Context) (contract.RunID, error)
	// ChangeTime and ConfirmTime are DefaultChangeTime and DefaultConfirmTime
	// when they are zero.
	ChangeTime, ConfirmTime time.Duration
	// Clock is SinceBoot when it is nil.
	Clock func() (time.Duration, error)
	// Now is the time of day for messages. Nothing is decided by it.
	Now func() time.Time
	// StopWait is how long the program that makes the change gets to end after
	// each signal, and TakeBackTime bounds one attempt to take the change back.
	StopWait, TakeBackTime time.Duration
	// ReplyTime is how long one question about a process or the job may take.
	// After it, and after TakeBackTime, the timer goes on without the answer.
	ReplyTime time.Duration
	// ProofTime is how long a new job gets for its EarlyChecks.
	ProofTime time.Duration

	// at, set only by tests in this package, runs at each step.
	at func(step string)
}

// Timer is the safety timer of one machine.
type Timer struct {
	o                  Options
	file, checks, seen *engine.StateFile
}

// New checks o and opens the state file.
func New(o Options) (*Timer, error) {
	setDefault(&o.ChangeTime, DefaultChangeTime)
	setDefault(&o.ConfirmTime, DefaultConfirmTime)
	setDefault(&o.StopWait, defaultStopWait)
	setDefault(&o.TakeBackTime, defaultTakeBackTime)
	setDefault(&o.ReplyTime, defaultReplyTime)
	setDefault(&o.ProofTime, defaultProofTime)
	if o.Clock == nil {
		o.Clock = SinceBoot
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	switch {
	case o.Job == nil || o.Sessions == nil || o.Processes == nil || o.TakeBack == nil || o.Confirm == nil || o.Confirmed == nil:
		return nil, fmt.Errorf("%w: Job, Sessions, Processes, TakeBack, Confirm and Confirmed are required", ErrInvalidOptions)
	case o.ChangeTime < minChangeTime || o.ChangeTime > maxChangeTime:
		return nil, fmt.Errorf("%w: the time for the change must be from %s to %s", ErrInvalidOptions, minChangeTime, maxChangeTime)
	case o.ConfirmTime < minConfirmTime || o.ConfirmTime > maxConfirmTime:
		return nil, fmt.Errorf("%w: the time to confirm must be from %s to %s", ErrInvalidOptions, minConfirmTime, maxConfirmTime)
	}
	file, err := engine.OpenStateFile(o.Dir, stateName)
	if err != nil {
		return nil, fmt.Errorf("safety timer: %w", err)
	}
	checks, err := engine.OpenStateFile(o.Dir, checksName)
	if err != nil {
		return nil, fmt.Errorf("safety timer: %w", err)
	}
	noted, err := engine.OpenStateFile(o.Dir, seenName)
	if err != nil {
		return nil, fmt.Errorf("safety timer: %w", err)
	}
	return &Timer{o: o, file: file, checks: checks, seen: noted}, nil
}

func setDefault(d *time.Duration, v time.Duration) {
	if *d == 0 {
		*d = v
	}
}

func (t *Timer) step(name string) {
	if t.o.at != nil {
		t.o.at(name)
	}
}

// Steps that a test can stop at, in the order of one guarded change.
const (
	stepStarting     = "starting-written"
	stepInstalled    = "job-installed"
	stepChanging     = "changing-written"
	stepWaiting      = "waiting-written"
	stepProven       = "answer-proven"
	stepConfirmed    = "answer-written"
	stepClaimed      = "claim-written"
	stepStopped      = "program-stopped"
	stepFilesBack    = "files-back"
	stepWentBack     = "went-back"
	stepDecided      = "result-written"
	stepJobRemoved   = "job-removed"
	stepIdle         = "idle-written"
	stepStartCleared = "start-cleared"
)

// started is what Start tells the Apply that it runs in. Every Apply has its own,
// in the context, so one call never takes the run of another call for its own.
type started struct {
	run  contract.RunID
	ways []Way
}

type startedKey struct{}

// Apply makes one guarded change. change applies the part with an engine whose
// BeforeChange is t.Start and whose UnderLock is t.RefuseWhileActive. It must
// pass its context on. ways are the ways in that the change can block. A
// confirmation must come over one of them.
//
// When it returns a state in PhaseWaiting, the change is made and waits for a
// person. A state in PhaseIdle means that change had nothing to do. When the
// change fails, Apply takes it back at once and returns the error of the change.
func (t *Timer) Apply(ctx context.Context, ways []Way, change func(context.Context) error) (State, error) {
	if len(ways) == 0 || slices.ContainsFunc(ways, func(w Way) bool { return !validWay(w) }) {
		return State{}, fmt.Errorf("%w: ways in %q", ErrInvalidOptions, ways)
	}
	if err := t.finishEarlier(ctx); err != nil {
		return State{}, err
	}
	mine := &started{ways: slices.Clone(ways)}
	err := change(context.WithValue(ctx, startedKey{}, mine))
	run := mine.run
	if run == "" {
		if err != nil {
			return State{}, err
		}
		return State{Version: stateVersion, Phase: PhaseIdle}, nil
	}
	// A hand-over that is still open leaves the change in place.
	if err != nil && !errors.Is(err, engine.ErrHandoverPending) {
		_, back := t.takeBack(context.WithoutCancel(ctx), run, ReasonFailed)
		return State{}, errors.Join(err, back)
	}
	s, waitErr := t.finished(ctx, run)
	if waitErr != nil {
		// The change is made and nobody can confirm it.
		why := ReasonFailed
		if errors.Is(waitErr, ErrTooLate) {
			why = ReasonTooSlow
		}
		_, back := t.takeBack(context.WithoutCancel(ctx), run, why)
		return State{}, errors.Join(err, waitErr, back)
	}
	return s, err
}

// Recover takes back a guarded change that was cut off and that neither the state
// file nor a job knows any more. It returns nil when there is none. Call it before
// a change of the machine: the engine finishes no such change.
func (t *Timer) Recover(ctx context.Context) (*Result, error) {
	if err := t.finishEarlier(ctx); err != nil {
		return nil, err
	}
	if t.o.OpenRun == nil {
		return nil, nil
	}
	run, err := t.o.OpenRun(ctx)
	if err != nil {
		return nil, fmt.Errorf("look for a guarded change that was cut off: %w", err)
	}
	if run == "" {
		return nil, nil
	}
	return t.takeBack(ctx, run, ReasonStateLost)
}

// finishEarlier finishes what an earlier change left behind, also when its job is
// gone.
func (t *Timer) finishEarlier(ctx context.Context) error {
	s, _, err := t.read()
	if err != nil {
		return stateUnusable(err)
	}
	if s.Phase == PhaseIdle {
		return nil
	}
	if _, err := t.Check(ctx, s.Run); err != nil {
		return fmt.Errorf("%w: run %s: %w", ErrActive, s.Run, err)
	}
	return t.RefuseWhileActive(ctx)
}

func stateUnusable(err error) error {
	if errors.Is(err, ErrStateUnusable) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrStateUnusable, err)
}

// RefuseWhileActive returns ErrActive while the timer guards a change. It is the
// UnderLock of every engine that works on this machine.
func (t *Timer) RefuseWhileActive(ctx context.Context) error {
	s, err := t.Status(ctx)
	if err != nil {
		return err
	}
	if s.guards() {
		return fmt.Errorf("%w: run %s of %s is %s", ErrActive, s.Run, s.Unit, s.Phase)
	}
	return nil
}

// Start starts the timer for a run that has its backup and has not changed
// anything. It is the BeforeChange of the engine: when it returns an error, the
// engine changes nothing.
func (t *Timer) Start(ctx context.Context, run engine.StartingRun) error {
	mine, ok := ctx.Value(startedKey{}).(*started)
	if !ok {
		return fmt.Errorf("%w: nobody would wait for its confirmation, because it does not run in Apply", ErrNotStarted)
	}
	boot, now, err := t.present(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotStarted, err)
	}
	var before State
	next := State{
		Phase: PhaseStarting, Run: run.RunID, Unit: run.Unit, BootID: boot, Deadline: now + t.o.ChangeTime,
		Executor: &run.Executor, Ways: mine.ways,
	}
	if err := t.locked(ctx, func() error {
		if before, _, err = t.read(); err != nil {
			return stateUnusable(err)
		}
		if before.Phase != PhaseIdle {
			return fmt.Errorf("%w: run %s of %s is %s", ErrActive, before.Run, before.Unit, before.Phase)
		}
		next.Last = before.Last
		return t.write(next)
	}); err != nil {
		return fmt.Errorf("%w: %w", ErrNotStarted, err)
	}
	t.step(stepStarting)
	// Without the lock, because the job begins with a check of its own.
	if err := t.o.Job.Install(ctx, Guard{Run: run.RunID, Executor: run.Executor}); err != nil {
		return errors.Join(fmt.Errorf("%w: %w", ErrNotStarted, err), t.cancelStart(ctx, run.RunID))
	}
	t.step(stepInstalled)
	if err := t.proveJob(ctx, run.RunID, next.Deadline); err != nil {
		return errors.Join(fmt.Errorf("%w: %w", ErrNotStarted, err), t.cancelStart(ctx, run.RunID))
	}
	if err := t.change(ctx, run.RunID, PhaseStarting, func(s *State) error {
		s.Phase = PhaseChanging
		return nil
	}); err != nil {
		return errors.Join(fmt.Errorf("%w: %w", ErrNotStarted, err), t.cancelStart(ctx, run.RunID))
	}
	mine.run = run.RunID
	t.step(stepChanging)
	return nil
}

// cancelStart returns the timer to idle after a start that failed. Nothing was
// changed on the machine. What cannot be cleaned up now is left to Check.
func (t *Timer) cancelStart(ctx context.Context, run contract.RunID) error {
	ctx = context.WithoutCancel(ctx)
	if err := t.removeJob(ctx, run); err != nil {
		return err
	}
	return t.locked(ctx, func() error {
		s, _, err := t.read()
		if err != nil {
			return err
		}
		if s.Run != run || (s.Phase != PhaseStarting && s.Phase != PhaseChanging) {
			return nil
		}
		if err := t.write(State{Phase: PhaseIdle, Last: s.Last}, run); err != nil {
			return err
		}
		t.step(stepStartCleared)
		return nil
	})
}

// change changes the state of run, which must be in phase from.
func (t *Timer) change(ctx context.Context, run contract.RunID, from Phase, edit func(*State) error) error {
	return t.locked(ctx, func() error {
		s, _, err := t.read()
		if err != nil {
			return stateUnusable(err)
		}
		if s.Run != run || s.Phase != from {
			return fmt.Errorf("%w: run %s is not %s any more", ErrTooLate, run, from)
		}
		if err := edit(&s); err != nil {
			return err
		}
		return t.write(s)
	})
}

// finished ends the time for the change and starts the time to confirm.
func (t *Timer) finished(ctx context.Context, run contract.RunID) (State, error) {
	// Whoever is connected now may only still be connected. The list is read after
	// the change, so a connection that is not on it was opened after the change.
	open, err := t.o.Sessions.Open(ctx)
	if err != nil {
		return State{}, fmt.Errorf("read the open connections: %w", err)
	}
	// Without a connection of its own, this program adds none to the list.
	own, err := t.o.Sessions.Own(ctx)
	if err != nil && !errors.Is(err, ErrNoConnection) {
		return State{}, fmt.Errorf("read the own connection: %w", err)
	}
	code, err := newCode()
	if err != nil {
		return State{}, err
	}
	var out State
	err = t.change(ctx, run, PhaseChanging, func(s *State) error {
		boot, now, err := t.present(ctx)
		if err != nil {
			return err
		}
		if t.over(*s, boot, now) {
			return ErrTooLate
		}
		s.Phase, s.Executor, s.Code, s.Deadline = PhaseWaiting, nil, code, now+t.o.ConfirmTime
		s.Known = nil
		for _, c := range append(slices.Clone(open), own) {
			if c.Connection.Valid() && !s.knows(c.Connection) {
				s.Known = append(s.Known, c.Connection)
			}
		}
		out = *s
		return nil
	})
	if err != nil {
		return State{}, err
	}
	t.step(stepWaiting)
	return out, nil
}

// present is the present start of the machine and the time since then.
func (t *Timer) present(ctx context.Context) (boot string, now time.Duration, err error) {
	self, err := t.self(ctx)
	if err != nil {
		return "", 0, fmt.Errorf("own identity: %w", err)
	}
	now, err = t.o.Clock()
	return self.BootID, now, err
}

// over reports whether the time of a change is over. A deadline that is further
// away than any allowed time does not come from this clock, so it is over too.
func (t *Timer) over(s State, boot string, now time.Duration) bool {
	return s.BootID != boot || now >= s.Deadline || s.Deadline-now > maxChangeTime
}

// Status reads the state. It changes nothing. A change whose confirmation is
// proven has ended, also when the state file does not say so yet. One that only
// the state file calls confirmed has not ended.
func (t *Timer) Status(ctx context.Context) (State, error) {
	s, _, err := t.read()
	if err != nil {
		return State{}, stateUnusable(err)
	}
	if proven, err := t.proven(ctx, s); err == nil && proven {
		return ended(s, t.confirmed(s)), nil
	}
	if s.Phase == PhaseClosing {
		if ok, err := t.resultHolds(ctx, *s.Last); err != nil || !ok {
			return State{
				Version: stateVersion, Phase: PhaseTakingBack, Run: s.Run, Unit: s.Unit, Reason: ReasonStateLost,
				LastError: redact.String(cmp.Or(err, errUnproven).Error()),
			}, nil
		}
	}
	return s, nil
}

// Remaining is the time until the change of s is taken back, for a person who
// waits. It is zero when the time is over.
func (t *Timer) Remaining(ctx context.Context, s State) (time.Duration, error) {
	boot, now, err := t.present(ctx)
	if err != nil {
		return 0, err
	}
	if t.over(s, boot, now) {
		return 0, nil
	}
	return s.Deadline - now, nil
}

// RemoteControl names a program for remote control that runs while this program's
// login is at the screen, or is "". wskit cannot tell whether the person came through
// it, so the question to confirm names it.
func (t *Timer) RemoteControl(ctx context.Context) string {
	own, err := t.o.Sessions.Own(ctx)
	if err != nil || own.Way != WayConsole {
		return ""
	}
	return own.RemoteControl
}

// Confirm keeps the change that waits. It must run in a connection that was
// opened after the change was finished, over a way in that the change can block,
// and with the code of this change. It refuses in every other case.
//
// The caller asks a person for the code on a terminal. An agent never confirms.
func (t *Timer) Confirm(ctx context.Context, code string) (Result, error) {
	own, err := t.o.Sessions.Own(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("read the own connection: %w", err)
	}
	var s State
	if err := t.locked(ctx, func() error {
		if s, _, err = t.read(); err != nil {
			return stateUnusable(err)
		}
		// An earlier answer that was cut off after its write counts already.
		if proven, err := t.proven(ctx, s); err != nil || !proven {
			if err := t.mayConfirm(ctx, s, own, code); err != nil {
				return err
			}
			t.step(stepProven)
			if err := t.o.Confirm(ctx, s.Run); err != nil { // this one write decides
				return fmt.Errorf("write the confirmation: %w", err)
			}
		}
		t.step(stepConfirmed)
		s = ended(s, t.confirmed(s))
		// When this fails, the next check finds the confirmation and does it.
		_ = t.write(s)
		return nil
	}); err != nil {
		return Result{}, err
	}
	t.step(stepDecided)
	// The change stays, whatever happens to the job. The next check removes it.
	_ = t.close(context.WithoutCancel(ctx), s.Run)
	return *s.Last, nil
}

func (t *Timer) mayConfirm(ctx context.Context, s State, own Session, code string) error {
	switch s.Phase {
	case PhaseWaiting:
	case PhaseStarting, PhaseChanging:
		return ErrNotFinished
	case PhaseTakingBack:
		return ErrTooLate
	default:
		return ErrNothingToConfirm
	}
	boot, now, err := t.present(ctx)
	switch {
	case err != nil:
		return err
	case t.over(s, boot, now):
		return ErrTooLate
	case !own.Connection.Valid() || s.knows(own.Connection):
		return ErrOldSession
	case !slices.Contains(s.Ways, own.Way):
		return fmt.Errorf("%w: it is %q, and the change needs %q", ErrWrongWay, own.Way, s.Ways)
	case code != s.Code:
		return ErrWrongCode
	}
	return nil
}

// ended is s after it is decided how the change ended.
func ended(s State, r Result) State {
	return State{Phase: PhaseClosing, Run: s.Run, Unit: s.Unit, Last: &r}
}

// close removes the job of an ended change and returns the timer to idle.
func (t *Timer) close(ctx context.Context, run contract.RunID) error {
	if err := t.removeJob(ctx, run); err != nil {
		return err
	}
	t.step(stepJobRemoved)
	return t.locked(ctx, func() error {
		s, _, err := t.read()
		if err != nil {
			return stateUnusable(err)
		}
		if s.Phase != PhaseClosing || s.Run != run {
			return nil
		}
		if err := t.write(State{Phase: PhaseIdle, Last: s.Last}); err != nil {
			return err
		}
		t.step(stepIdle)
		return nil
	})
}

// codeLetters are easy to tell apart. Their number divides 256, so every letter
// is equally likely.
const (
	codeLetters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	codeLength  = 6
)

func newCode() (string, error) {
	var b [codeLength]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("random code: %w", err)
	}
	for i := range b {
		b[i] = codeLetters[int(b[i])%len(codeLetters)]
	}
	return string(b[:]), nil
}

// stopSignals are sent one after the other to a program that is still changing
// the machine when its time is over.
func stopSignals() []syscall.Signal { return []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} }
