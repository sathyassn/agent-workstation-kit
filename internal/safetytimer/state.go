package safetytimer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	stateVersion = 1
	stateName    = "safety-timer.json"
	// checksName counts the checks that could not decide. It is a file of its own,
	// because the state file can be the one that cannot be read.
	checksName = "safety-timer-checks.json"
)

// Phase is where the timer stands.
type Phase string

// Phases.
const (
	// PhaseIdle: the timer guards nothing.
	PhaseIdle Phase = "idle"
	// PhaseStarting: the job is being installed. Nothing is changed yet.
	PhaseStarting Phase = "starting"
	// PhaseChanging: the job runs, and the change may be under way.
	PhaseChanging Phase = "changing"
	// PhaseWaiting: the change is finished and waits for a person.
	PhaseWaiting Phase = "waiting"
	// PhaseTakingBack: the change goes back. A confirmation comes too late.
	PhaseTakingBack Phase = "taking-back"
	// PhaseClosing: it is decided how the change ended. Only the job may still be
	// there.
	PhaseClosing Phase = "closing"
)

// Outcome is how a guarded change ended.
type Outcome string

// Outcomes.
const (
	// OutcomeConfirmed: a person confirmed the change, and it stays.
	OutcomeConfirmed Outcome = "confirmed"
	// OutcomeTakenBack: everything is as before the change.
	OutcomeTakenBack Outcome = "taken-back"
	// OutcomePartlyTakenBack: some files or settings are not as before.
	OutcomePartlyTakenBack Outcome = "partly-taken-back"
	// OutcomeUnchanged: the change had never begun.
	OutcomeUnchanged Outcome = "unchanged"
)

func (o Outcome) valid() bool {
	return o == OutcomeConfirmed || o == OutcomeTakenBack || o == OutcomePartlyTakenBack || o == OutcomeUnchanged
}

// Reason is why a change is taken back.
type Reason string

// Reasons.
const (
	ReasonNoAnswer     Reason = "nobody confirmed the change in time"
	ReasonRestart      Reason = "the machine was started again before the change was confirmed"
	ReasonProgramEnded Reason = "the program ended before the change was finished"
	ReasonTooSlow      Reason = "the change took too long"
	ReasonFailed       Reason = "the change failed"
	ReasonStateLost    Reason = "the state of the safety timer was lost or damaged"
	ReasonUndecided    Reason = "the safety timer could not read what it needs to decide"
)

// Way is a way into the machine.
type Way = guard.Way

// Ways in.
const (
	// WayPrivateSSH is a remote login over the private network.
	WayPrivateSSH = guard.PrivateNetworkSSH
	// WayRemoteDesktop is a remote desktop connection.
	WayRemoteDesktop = guard.RemoteDesktop
	// WayConsole is a login at the machine itself.
	WayConsole = guard.Console
	// WayOther is a connection that proves nothing for any change, such as a
	// remote login over another network.
	WayOther Way = "other"
)

func validWay(w Way) bool { return w == WayPrivateSSH || w == WayRemoteDesktop || w == WayConsole }

// Left is a file or setting that is not as before the change.
type Left struct {
	Target string `json:"target"`
	Reason string `json:"reason"`
	// Saved is the copy from before the change. Command is from an earlier version and
	// is no longer shown or written; ByHand says in words how a person puts it back.
	Saved   string `json:"saved,omitempty"`
	Command string `json:"command,omitempty"`
	ByHand  string `json:"by_hand,omitempty"`
	// Kept are copies of what somebody wrote to the target meanwhile.
	Kept []string `json:"kept,omitempty"`
}

// Copy names a saved copy of what a file or setting held before it went back. It
// was exactly what the change wanted to write, but a person may have written it.
type Copy struct {
	Target string `json:"target"`
	Copy   string `json:"copy"`
}

// Result is how the last guarded change ended.
type Result struct {
	Run     contract.RunID  `json:"run"`
	Unit    contract.UnitID `json:"unit,omitempty"`
	Outcome Outcome         `json:"outcome"`
	// Reason is empty for a confirmed change.
	Reason Reason `json:"reason,omitempty"`
	Left   []Left `json:"left,omitempty"`
	Copies []Copy `json:"copies,omitempty"`
	// Trouble is what was wrong with the job of the system before the change went back.
	// The job then came late, or somebody else took the change back.
	Trouble string `json:"trouble,omitempty"`
	// Time is the time of day, for people. Nothing is decided by it.
	Time time.Time `json:"time"`
}

// State is the content of the state file. Check and Confirm decide by it, and by
// the confirmation of the run in the journal.
type State struct {
	Version int             `json:"version"`
	Phase   Phase           `json:"phase"`
	Run     contract.RunID  `json:"run,omitempty"`
	Unit    contract.UnitID `json:"unit,omitempty"`
	// BootID names the start of the machine that Deadline counts from.
	BootID   string        `json:"boot_id,omitempty"`
	Deadline time.Duration `json:"deadline,omitempty"`
	// Executor makes the change. It is empty once the change is finished.
	Executor *platform.ProcessIdentity `json:"executor,omitempty"`
	// Ways are the ways in that a confirmation may come over.
	Ways []Way `json:"ways,omitempty"`
	// Known are the connections that were open when the change was finished.
	Known []platform.ProcessIdentity `json:"known,omitempty"`
	// Code is what a person types to confirm this change.
	Code string `json:"code,omitempty"`

	// The next ones belong to a take-back.

	Reason    Reason `json:"reason,omitempty"`
	Attempts  int    `json:"attempts,omitempty"`
	LastError string `json:"last_error,omitempty"`

	// Last is how the last change ended. In PhaseClosing it belongs to Run.
	Last *Result `json:"last,omitempty"`
}

// errDamaged reports a state file whose content makes no sense.
var errDamaged = errors.New("the state file is damaged")

func (s *State) check() error {
	bad := func(what string) error { return fmt.Errorf("%w: %s", errDamaged, what) }
	if s.Version != stateVersion {
		return bad(fmt.Sprintf("version %d", s.Version))
	}
	if s.Last != nil && (!s.Last.Outcome.valid() || platform.ValidateRunID(s.Last.Run) != nil) {
		return bad(fmt.Sprintf("a result of run %q with the outcome %q", s.Last.Run, s.Last.Outcome))
	}
	if s.Phase == PhaseIdle {
		return nil
	}
	if platform.ValidateRunID(s.Run) != nil {
		return bad(fmt.Sprintf("run %q", s.Run))
	}
	switch s.Phase {
	case PhaseStarting, PhaseChanging:
		if s.BootID == "" || s.Deadline <= 0 || s.Executor == nil || !s.Executor.Valid() {
			return bad("a change without its program or its deadline")
		}
	case PhaseWaiting:
		if s.BootID == "" || s.Deadline <= 0 || s.Code == "" || len(s.Ways) == 0 || s.Executor != nil {
			return bad("a waiting change without its code or its deadline")
		}
	case PhaseTakingBack:
		if s.Reason == "" {
			return bad("a take-back without a reason")
		}
	case PhaseClosing:
		if s.Last == nil || s.Last.Run != s.Run {
			return bad("an ended change without its result")
		}
	default:
		return bad(fmt.Sprintf("phase %q", s.Phase))
	}
	return nil
}

// guards reports whether another change has to wait.
func (s *State) guards() bool { return s.Phase != PhaseIdle && s.Phase != PhaseClosing }

// sameAttempt reports whether s still is the attempt to take back that o began.
func (s *State) sameAttempt(o State) bool {
	return s.Phase == PhaseTakingBack && s.Run == o.Run && s.Attempts == o.Attempts
}

// knows reports whether the connection was open when the change was finished.
func (s *State) knows(id platform.ProcessIdentity) bool { return slices.Contains(s.Known, id) }

// read returns the state. A missing file is an idle timer with found false.
// Content that makes no sense is errDamaged; every other error means that the
// file could not be read now.
func (t *Timer) read() (s State, found bool, err error) {
	found, err = t.file.Read(&s)
	switch {
	case errors.Is(err, engine.ErrCorruptRecord), errors.Is(err, engine.ErrPathLink), errors.Is(err, engine.ErrUnsupportedTarget),
		errors.Is(err, syscall.ELOOP): // the file is a link
		return State{}, true, fmt.Errorf("%w: %w", errDamaged, err)
	case errors.Is(err, fs.ErrNotExist), err == nil && !found:
		return State{Version: stateVersion, Phase: PhaseIdle}, false, nil
	case err != nil:
		return State{}, false, fmt.Errorf("%w: %w", ErrStateUnusable, err)
	}
	if err := s.check(); err != nil {
		return State{}, true, err
	}
	return s, true, nil
}

// locked runs fn while no other process decides about the timer.
func (t *Timer) locked(ctx context.Context, fn func() error) error {
	if err := t.file.WithLock(ctx, fn); err != nil {
		return fmt.Errorf("safety timer: %w", err)
	}
	return nil
}

// write replaces the state and clears away what a cut-off write for one of its
// runs left. runs are more runs that it belongs to.
func (t *Timer) write(s State, runs ...contract.RunID) error {
	s.Version = stateVersion
	if err := s.check(); err != nil {
		return err
	}
	if s.Last != nil {
		runs = append([]contract.RunID{s.Last.Run}, runs...)
	}
	if s.Run != "" {
		runs = append([]contract.RunID{s.Run}, runs...)
	}
	if err := t.file.Write(s, runs[0], runs[1:]...); err != nil {
		return fmt.Errorf("write the state of the safety timer: %w", err)
	}
	return nil
}
