package safetytimer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

// Check is one look at the timer. The job calls it again and again for the run
// that it was installed for. It returns the result once the change has ended,
// and nil while there is nothing to do.
//
// After an error, the next call tries again. A state file that is missing or
// damaged is no confirmation, so the run of the installed job is taken back then.
// So is a run that maxUndecided checks could not decide about. A state file that
// cannot be written does not stop a take-back. Only a confirmation that is there
// and cannot be read does: every check reports it and changes nothing.
func (t *Timer) Check(ctx context.Context, run contract.RunID) (*Result, error) {
	if err := platform.ValidateRunID(run); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidOptions, err)
	}
	return t.takeBack(ctx, run, "")
}

// takeBack takes the run back when it is due. force is the reason of a caller
// that knows that it is due; an empty one leaves the decision to the state.
func (t *Timer) takeBack(ctx context.Context, run contract.RunID, force Reason) (*Result, error) {
	return t.takeBackOr(ctx, run, force, nil)
}

// takeBackOr is takeBack for the job of the system, which gives notDue. It is called
// with the state of run when the check has read its deadline and the time is not over.
func (t *Timer) takeBackOr(ctx context.Context, run contract.RunID, force Reason, notDue func(State)) (*Result, error) {
	var s State
	var todo verdict
	// unwritten is why the state does not say that the take-back has begun. The
	// change goes back all the same. The lock of the engine keeps others out, and
	// its journal refuses a confirmation from then on.
	var unwritten error
	release := func() {}
	defer func() { release() }()
	if err := t.locked(ctx, func() (err error) {
		s, todo, err = t.judge(ctx, run, force)
		if err == nil && todo == verdictNothing && notDue != nil && s.Run == run && s.Phase != "" {
			notDue(s)
		}
		if err != nil || todo != verdictTakeBack {
			return err
		}
		// Only one take-back at a time, also inside one program. The system frees
		// this lock when the program that holds it dies.
		free, ok, lockErr := t.file.TryWork()
		switch {
		case lockErr != nil:
			unwritten = fmt.Errorf("lock the take-back: %w", lockErr)
		case !ok:
			todo = verdictNothing
			return nil
		default:
			release = free
		}
		s.Phase = PhaseTakingBack
		s.Attempts++
		unwritten = errors.Join(unwritten, t.write(s)) // from here on, a confirmation comes too late
		return nil
	}); err != nil {
		return nil, err
	}
	switch todo {
	case verdictNothing:
		return nil, nil
	case verdictClose:
		return resultFor(run, *s.Last), t.close(ctx, s.Run)
	}
	t.step(stepClaimed)
	trouble := t.Trouble(ctx, s.Run)
	if trouble == "" && notDue == nil {
		trouble = t.late(ctx, s)
	}
	back, err := t.goBack(ctx, s)
	if err != nil && !errors.Is(err, engine.ErrRunConfirmed) {
		return nil, errors.Join(err, unwritten, t.failed(ctx, s, err))
	}
	t.step(stepWentBack)
	r := t.resultOf(s, back)
	r.Trouble = trouble
	if err != nil {
		r = t.confirmed(s)
	}
	if err := t.locked(ctx, func() error {
		if unwritten != nil {
			return t.write(ended(s, r)) // there is no earlier note to compare with
		}
		now, _, err := t.read()
		if err != nil {
			return stateUnusable(err)
		}
		if !now.sameAttempt(s) {
			return fmt.Errorf("%w: run %s: another process works on it", ErrActive, s.Run)
		}
		return t.write(ended(now, r))
	}); err != nil {
		// The change is back. The job stays, so the next check writes the result.
		return resultFor(run, r), err
	}
	t.step(stepDecided)
	return resultFor(run, r), t.close(ctx, s.Run)
}

// resultFor is r when it belongs to run. A check can also end another run that
// stands in the way of its own.
func resultFor(run contract.RunID, r Result) *Result {
	if r.Run != run {
		return nil
	}
	return &r
}

// verdict is what a check has to do.
type verdict int

const (
	verdictNothing verdict = iota
	verdictTakeBack
	verdictClose
)

// judge reads the state and decides. The run to work on is the one in the state
// that it returns. Call it under the lock.
func (t *Timer) judge(ctx context.Context, run contract.RunID, force Reason) (State, verdict, error) {
	s, found, err := t.read()
	lost := State{Run: run, Reason: ReasonStateLost}
	switch {
	case errors.Is(err, errDamaged):
		lost.LastError = redact.String(err.Error())
	case err != nil:
		if !t.giveUp(run) {
			return s, verdictNothing, err // the next check tries again
		}
		lost.LastError = redact.String(err.Error())
	case !found:
	case s.Phase == PhaseIdle:
		if s.Last == nil || s.Last.Run != run {
			lost.Last = s.Last
			break
		}
		if ok, err := t.resultHolds(ctx, *s.Last); err == nil && ok {
			s.Run = run
			return s, verdictClose, nil // only the job was left
		}
		// The next step reads the journal once more and reports what is wrong.
		lost.LastError = errUnproven.Error()
	case s.Phase == PhaseClosing:
		return t.judgeClosing(ctx, s)
	case s.Run != run:
		return t.judgeOther(ctx, s, run)
	default:
		return t.judgeOwn(ctx, s, force)
	}
	return t.judgeLost(ctx, lost, force)
}

// resultHolds reports whether the journal agrees with a result. The state file
// alone does not prove a confirmation.
func (t *Timer) resultHolds(ctx context.Context, r Result) (bool, error) {
	if r.Outcome != OutcomeConfirmed {
		return true, nil
	}
	return t.confirmation(ctx, r.Run)
}

// judgeClosing decides about a run that has ended by the state. Without the
// confirmation in the journal, a confirmed one goes back.
func (t *Timer) judgeClosing(ctx context.Context, s State) (State, verdict, error) {
	switch ok, err := t.resultHolds(ctx, *s.Last); {
	case err != nil:
		return s, verdictNothing, err
	case ok:
		return s, verdictClose, nil
	}
	unproven := State{Run: s.Run, Unit: s.Unit, Reason: ReasonStateLost, LastError: errUnproven.Error()}
	if job, err := t.installed(ctx); err == nil && job.Run == s.Run && job.Executor.Valid() {
		unproven.Executor = &job.Executor
	}
	return unproven, verdictTakeBack, nil
}

// judgeOwn decides about the run that the state names.
func (t *Timer) judgeOwn(ctx context.Context, s State, force Reason) (State, verdict, error) {
	proven, err := t.proven(ctx, s)
	switch {
	case err != nil:
		return s, verdictNothing, err
	case proven:
		return t.keep(s)
	case s.Phase == PhaseTakingBack:
		return s, verdictTakeBack, nil
	}
	if force == "" {
		force, err = t.due(ctx, s)
		switch {
		case errors.Is(err, errNoClock):
			return t.undecided(s, err)
		case err != nil:
			return s, verdictNothing, err
		case force == "":
			t.decided(s.Run)
			return s, verdictNothing, nil
		}
	}
	s.Reason = force
	return s, verdictTakeBack, nil
}

// judgeLost decides about a run that the state does not name. While its job is
// installed, the run has not ended, so the state is lost. Without the job, the
// run ended before, and this check only comes late. A caller with a reason of its
// own knows that the run is due also without the job. The job still knows the
// program that makes the change.
func (t *Timer) judgeLost(ctx context.Context, lost State, force Reason) (State, verdict, error) {
	job, jobErr := t.installed(ctx)
	if jobErr == nil && job.Run != lost.Run {
		if force == "" {
			return lost, verdictNothing, nil
		}
		job = Guard{}
	}
	if job.Executor.Valid() {
		lost.Executor = &job.Executor
	}
	proven, err := t.confirmation(ctx, lost.Run)
	switch {
	case err != nil:
		return lost, verdictNothing, err
	case proven:
		return t.keep(lost)
	case jobErr != nil:
		return t.undecided(lost, jobErr)
	}
	return lost, verdictTakeBack, nil
}

// judgeOther decides when the timer guards another run than the one of this
// check. While the job belongs to that other run, this check only comes late.
// Otherwise nobody checks the other run, and it stands in the way: after
// maxUndecided checks it goes back first, and then the run of the job. When it
// does not go back either, the run of the job no longer waits for it.
func (t *Timer) judgeOther(ctx context.Context, s State, run contract.RunID) (State, verdict, error) {
	busy := fmt.Errorf("%w: it guards run %s, and this check is for run %s", ErrActive, s.Run, run)
	job, err := t.installed(ctx)
	if (err == nil && job.Run != run) || !t.giveUp(run) {
		return s, verdictNothing, errors.Join(busy, err)
	}
	if s.Attempts >= maxUndecided {
		return t.judgeLost(ctx, State{Run: run, Reason: ReasonStateLost, LastError: redact.String(busy.Error())}, "")
	}
	if s.Reason == "" {
		s.Reason = ReasonUndecided
	}
	return s, verdictTakeBack, nil
}

// undecided is the verdict of a check that cannot read what it needs. It does
// nothing at first, and takes the run back after maxUndecided such checks.
func (t *Timer) undecided(s State, cause error) (State, verdict, error) {
	if !t.giveUp(s.Run) {
		return s, verdictNothing, cause
	}
	if s.Reason == "" {
		s.Reason = ReasonUndecided
	}
	s.LastError = redact.String(cause.Error())
	return s, verdictTakeBack, nil
}

// proven reports whether the journal holds the confirmation of the run. It is
// written before the state, so the state can still say that the change waits.
func (t *Timer) proven(ctx context.Context, s State) (bool, error) {
	if s.Phase != PhaseWaiting && s.Phase != PhaseTakingBack {
		return false, nil // nobody can have confirmed it
	}
	return t.confirmation(ctx, s.Run)
}

// confirmation reports whether the journal holds the confirmation of run. An
// error means that one is there and says nothing. Nothing goes back then, however
// often it happens, because a person may have confirmed the change.
func (t *Timer) confirmation(ctx context.Context, run contract.RunID) (bool, error) {
	ok, err := t.o.Confirmed(ctx, run)
	if err != nil {
		return false, fmt.Errorf("read the confirmation: %w", err)
	}
	return ok, nil
}

// keep ends a run whose confirmation is proven.
func (t *Timer) keep(s State) (State, verdict, error) {
	s = ended(s, t.confirmed(s))
	return s, verdictClose, t.write(s)
}

func (t *Timer) confirmed(s State) Result {
	return Result{Run: s.Run, Unit: s.Unit, Outcome: OutcomeConfirmed, Time: t.o.Now().UTC()}
}

// maxUndecided is after how many checks in a row, none of which could read what
// it needs, the run goes back. With a check every 30 seconds that is 10 minutes.
const maxUndecided = 20

// undecidedChecks is the content of the second file of the timer.
type undecidedChecks struct {
	Run   contract.RunID `json:"run"`
	Count int            `json:"count"`
}

// giveUp counts one more check of run that could not decide, and reports whether
// it was the last one to wait for. In doubt the change goes back, so a count that
// cannot be read or written is the last one too.
func (t *Timer) giveUp(run contract.RunID) bool {
	var c undecidedChecks
	if _, err := t.checks.Read(&c); err != nil {
		return true
	}
	if c.Run != run {
		c = undecidedChecks{Run: run}
	}
	c.Count++
	return t.checks.Write(c, run) != nil || c.Count >= maxUndecided
}

// decided forgets the earlier checks of run that could not decide. It writes only
// when there were some. When that fails, the change only goes back earlier.
func (t *Timer) decided(run contract.RunID) {
	var c undecidedChecks
	if _, err := t.checks.Read(&c); err == nil && c.Run == run && c.Count > 0 {
		_ = t.checks.Write(undecidedChecks{Run: run}, run)
	}
}

// due says why a change goes back now. It is empty when it does not.
func (t *Timer) due(ctx context.Context, s State) (Reason, error) {
	boot, now, err := t.present(ctx)
	switch {
	case err != nil:
		return "", fmt.Errorf("%w: %w", errNoClock, err)
	case s.BootID != boot:
		return ReasonRestart, nil
	case t.over(s, boot, now) && s.Phase == PhaseWaiting:
		return ReasonNoAnswer, nil
	case t.over(s, boot, now):
		return ReasonTooSlow, nil
	case s.Phase == PhaseWaiting:
		return "", nil
	}
	alive, err := t.alive(ctx, *s.Executor)
	if err != nil {
		return "", fmt.Errorf("look at the program that makes the change: %w", err)
	}
	if !alive {
		return ReasonProgramEnded, nil
	}
	return "", nil
}

// goBack stops a program that still makes the change and lets the engine undo
// the run.
func (t *Timer) goBack(ctx context.Context, s State) (engine.TakenBack, error) {
	if s.Executor != nil && !t.isSelf(ctx, *s.Executor) {
		// After many attempts the undo no longer waits for this. It cannot work
		// beside a live program, because that one holds the lock of the engine.
		if err := t.stop(ctx, *s.Executor); err != nil && s.Attempts < maxUndecided {
			return engine.TakenBack{}, err
		}
	}
	t.step(stepStopped)
	back, err := within(ctx, t.o.TakeBackTime, "the take-back", func(ctx context.Context) (engine.TakenBack, error) {
		return t.o.TakeBack(ctx, s.Run)
	})
	if err != nil || back.Unchanged || t.o.Settle == nil {
		return back, err
	}
	t.step(stepFilesBack)
	unit := cmp.Or(back.Unit, s.Unit)
	if _, err := within(ctx, t.o.TakeBackTime, "the service", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, t.o.Settle(ctx, s.Run, unit)
	}); err != nil {
		err = fmt.Errorf("the files are back, and the service of %s did not read them again: %w", unit, err)
		if s.Attempts < maxUndecided {
			return back, err // the next check tries again
		}
		// Files and settings are back, so the timer does not try for ever.
		back.Left = append(back.Left, engine.RecoveryTarget{Target: "service of " + unit.String(), Reason: redact.String(err.Error())})
	}
	return back, nil
}

// isSelf reports whether id is this program. When the system does not say who
// this program is, its number decides.
func (t *Timer) isSelf(ctx context.Context, id platform.ProcessIdentity) bool {
	self, err := t.self(ctx)
	if err != nil {
		return id.PID == os.Getpid()
	}
	return id == self
}

// stop ends the program, first with a request and then by force. It never
// signals another process that has got the same number.
func (t *Timer) stop(ctx context.Context, id platform.ProcessIdentity) error {
	for _, sig := range stopSignals() {
		alive, err := t.alive(ctx, id)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrStopFailed, err)
		}
		if !alive {
			return nil
		}
		if err := t.signal(ctx, id, sig); err != nil && !errors.Is(err, platform.ErrIdentityChanged) {
			return fmt.Errorf("%w: %w", ErrStopFailed, err)
		}
		if gone, err := t.waitGone(ctx, id); err != nil || gone {
			return err
		}
	}
	return fmt.Errorf("%w: process %d", ErrStopFailed, id.PID)
}

func (t *Timer) waitGone(ctx context.Context, id platform.ProcessIdentity) (bool, error) {
	limit := time.NewTimer(t.o.StopWait)
	defer limit.Stop()
	poll := time.NewTicker(stopPoll)
	defer poll.Stop()
	for {
		alive, err := t.alive(ctx, id)
		if err != nil {
			return false, fmt.Errorf("%w: %w", ErrStopFailed, err)
		}
		if !alive {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("%w: %w", ErrStopFailed, ctx.Err())
		case <-limit.C:
			return false, nil
		case <-poll.C:
		}
	}
}

// failed notes why an attempt failed. The next check tries again.
func (t *Timer) failed(ctx context.Context, tried State, cause error) error {
	return t.locked(context.WithoutCancel(ctx), func() error {
		s, _, err := t.read()
		if err != nil {
			return stateUnusable(err)
		}
		if !s.sameAttempt(tried) {
			return nil
		}
		s.LastError = redact.String(cause.Error())
		return t.write(s)
	})
}

func (t *Timer) resultOf(s State, back engine.TakenBack) Result {
	r := Result{Run: s.Run, Unit: s.Unit, Outcome: OutcomeTakenBack, Reason: s.Reason, Time: t.o.Now().UTC()}
	if r.Unit == "" {
		r.Unit = back.Unit
	}
	for _, l := range back.Left {
		r.Left = append(r.Left, Left{Target: l.Target, Reason: l.Reason, Saved: l.Saved, Command: l.Command, Kept: l.Kept})
	}
	for _, c := range back.Copies {
		r.Copies = append(r.Copies, Copy{Target: c.Target, Copy: c.Copy})
	}
	switch {
	case back.Unchanged:
		r.Outcome = OutcomeUnchanged
	case len(r.Left) > 0:
		r.Outcome = OutcomePartlyTakenBack
	}
	return r
}
