package safetytimer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

const (
	// seenName holds what the checks of the job noted. It is a file of its own, so a
	// check that cannot write the state can still say so.
	seenName = "safety-timer-seen.json"

	// silentAfter is after how much time without a check the job counts as silent. It
	// is four times the time between two checks.
	silentAfter = 2 * time.Minute
	// defaultProofTime is how long a new job gets for its first checks.
	defaultProofTime = time.Minute
	proofPoll        = 50 * time.Millisecond
)

// seen is what the job of the system did for one run.
type seen struct {
	Run contract.RunID `json:"run"`
	// Checks counts the checks that decided or failed.
	Checks int `json:"checks"`
	// Phase and Deadline are what the last check that decided has read, and compared
	// with its clock.
	Phase    Phase         `json:"phase,omitempty"`
	Deadline time.Duration `json:"deadline,omitempty"`
	// BootID and At are when the last one ended, on the clock of the timer. Time is the
	// time of day, for people.
	BootID string        `json:"boot_id,omitempty"`
	At     time.Duration `json:"at,omitempty"`
	Time   time.Time     `json:"time"`
	// Failed counts the last checks in a row that ended with an error, and Error is the
	// newest one.
	Failed int    `json:"failed,omitempty"`
	Error  string `json:"error,omitempty"`
}

// CheckByJob is Check for the job of the system. It also notes what the check decided, or
// why it could not. Nothing else reads the errors of the job.
//
// A check that ends without a decision notes nothing. Another check may be taking the
// change back then. When that goes on, Trouble calls the job silent.
func (t *Timer) CheckByJob(ctx context.Context, run contract.RunID) (*Result, error) {
	if err := platform.ValidateRunID(run); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidOptions, err)
	}
	var notDue *State
	r, err := t.takeBackOr(ctx, run, "", func(s State) { notDue = &s })
	switch {
	case err != nil:
		return r, errors.Join(err, t.note(ctx, run, nil, err))
	case r != nil || notDue == nil:
		return r, nil // the change has ended, and the result says how
	}
	return nil, t.note(ctx, run, notDue, nil)
}

// note writes down one check: the state that it found not due, or why it failed.
func (t *Timer) note(ctx context.Context, run contract.RunID, notDue *State, cause error) error {
	if err := t.seen.WithLock(ctx, func() error {
		var s seen
		if found, err := t.seen.Read(&s); err != nil || !found || s.Run != run {
			s = seen{Run: run}
		}
		s.Checks++
		s.Time = t.o.Now().UTC()
		if cause == nil {
			s.Failed, s.Error, s.Phase, s.Deadline = 0, "", notDue.Phase, notDue.Deadline
		} else {
			s.Failed, s.Error = s.Failed+1, redact.String(cause.Error())
		}
		var err error
		if s.BootID, s.At, err = t.present(ctx); err != nil {
			s.BootID, s.At = "", 0
		}
		return t.seen.Write(s, run)
	}); err != nil {
		return fmt.Errorf("note the check of the safety timer: %w", err)
	}
	return nil
}

// proveJob waits until the first checks of the job of run have read the deadline of the
// change and decided. A system can accept a job and not run it, or run it so that it does
// nothing and ends with 0. The change must not begin then.
func (t *Timer) proveJob(ctx context.Context, run contract.RunID, deadline time.Duration) error {
	need := t.o.Job.EarlyChecks()
	if need <= 0 {
		return nil
	}
	limit := time.NewTimer(t.o.ProofTime)
	defer limit.Stop()
	poll := time.NewTicker(proofPoll)
	defer poll.Stop()
	for {
		var s seen
		found, err := t.seen.Read(&s)
		if !found || s.Run != run {
			s = seen{}
		}
		if err == nil && s.Checks >= need && s.Failed == 0 && s.Phase == PhaseStarting && s.Deadline == deadline {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the first checks of the job: %w", ctx.Err())
		case <-limit.C:
			if s.Error != "" {
				err = errors.Join(err, errors.New(s.Error))
			}
			return errors.Join(fmt.Errorf("%w: it made %d of the first %d checks in %s", ErrJobSilent, s.Checks, need, t.o.ProofTime), err)
		case <-poll.C:
		}
	}
}

// late says for a person that the job of the system checks, and did not take the change s
// back when its time was over. Somebody else does it now.
func (t *Timer) late(ctx context.Context, s State) string {
	boot, now, err := t.present(ctx)
	if err != nil || t.o.Job.EarlyChecks() <= 0 || s.Deadline <= 0 || boot != s.BootID || now-s.Deadline <= silentAfter {
		return ""
	}
	return "the job of the system did not take the change back, although its time was over " + (now - s.Deadline).Round(time.Second).String() + " ago"
}

// Trouble says for a person why the job of the system may not take run back by itself.
// It is empty while the job checks without an error. It changes nothing.
func (t *Timer) Trouble(ctx context.Context, run contract.RunID) string {
	if t.o.Job.EarlyChecks() <= 0 {
		return "" // this job notes nothing
	}
	const job = "the job of the system "
	var s seen
	found, err := t.seen.Read(&s)
	switch {
	case err != nil:
		return "wskit cannot read what " + job + "did: " + redact.String(err.Error())
	case !found || s.Run != run:
		return job + "has noted no check of this change"
	}
	last := s.Time.In(time.Now().Location()).Format(time.DateTime)
	if s.Failed > 0 {
		return fmt.Sprintf("%sfailed in its last checks (%d in a row, the newest at %s): %s", job, s.Failed, last, s.Error)
	}
	boot, now, err := t.present(ctx)
	if err != nil {
		return ""
	}
	quiet := now - s.At
	if boot != s.BootID {
		quiet = now // since the machine started again
	}
	if quiet <= silentAfter {
		return ""
	}
	return job + "has not checked since " + last
}
