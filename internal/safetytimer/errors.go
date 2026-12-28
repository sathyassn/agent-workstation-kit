package safetytimer

import (
	"errors"

	"github.com/sathyassn/agent-workstation-kit/internal/guard"
)

// Sentinel errors. They are for errors.Is and are never reassigned.
var (
	// ErrInvalidOptions reports options that cannot work.
	ErrInvalidOptions = errors.New("invalid safety timer options")
	// ErrActive reports a change while the safety timer guards another one.
	ErrActive = guard.ErrActive
	// ErrStateUnusable reports a state file that is damaged or cannot be read.
	// No change starts then.
	ErrStateUnusable = errors.New("the state of the safety timer cannot be used")
	// ErrNotStarted reports that the job of the operating system did not start,
	// so nothing was changed.
	ErrNotStarted = errors.New("the safety timer did not start")
	// ErrJobSilent reports a job that the system took and that did not check again and
	// again. It comes with ErrNotStarted.
	ErrJobSilent = errors.New("the system does not run the job of the safety timer again and again")
	// ErrStopFailed reports that the program that makes the change could not be
	// stopped.
	ErrStopFailed = errors.New("the program that makes the change did not stop")
	// ErrNoReply reports a call that did not come back in its time.
	ErrNoReply = errors.New("no reply in time")
	// ErrNoConnection reports a program that does not belong to a connection of a
	// person.
	ErrNoConnection = errors.New("this program does not belong to a connection of a person; open a new connection and confirm directly there")

	// errUnproven reports a confirmation that only the state file knows.
	errUnproven = errors.New("the state file says that the change is confirmed, and the journal holds no confirmation")
	// errNoClock reports that the clock or the start of the machine cannot be read.
	errNoClock = errors.New("the clock of the safety timer cannot be read")

	// The next ones refuse a confirmation.

	// ErrNothingToConfirm reports that no change waits for a confirmation.
	ErrNothingToConfirm = errors.New("no change waits for a confirmation")
	// ErrNotFinished reports a change that is still being made.
	ErrNotFinished = errors.New("the change is not finished yet, so it cannot be confirmed")
	// ErrTooLate reports a confirmation after the deadline, after a restart, or
	// after the take-back has begun.
	ErrTooLate = errors.New("too late to confirm; the change is taken back")
	// ErrOldSession reports a confirmation from a connection that was open before
	// the change was finished. It can live on although no new one gets in.
	ErrOldSession = errors.New("this connection was open before the change was finished, so it does not show that a new one gets in; open a new connection and confirm there")
	// ErrWrongWay reports a confirmation over a way in that the change cannot
	// block.
	ErrWrongWay = errors.New("this way in does not show that the change is safe")
	// ErrWrongCode reports a code that does not belong to the change.
	ErrWrongCode = errors.New("this code does not belong to the change that waits")
)
