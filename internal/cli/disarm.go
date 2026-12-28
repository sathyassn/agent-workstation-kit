package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
)

const (
	ruleNotConfirmed = "change-not-confirmed"
	// codeTries is how often a person may type the code in one command.
	codeTries = 3

	checkSafetyTimer contract.CheckName = "doctor.safety_timer"
)

// timerDocument is the state of the safety timer. The code is not in it, because
// it belongs to the person who made the change.
type timerDocument struct {
	SchemaVersion int               `json:"schema_version"`
	Phase         safetytimer.Phase `json:"phase"`
	Run           contract.RunID    `json:"run,omitempty"`
	Unit          contract.UnitID   `json:"unit,omitempty"`
	Ways          []guard.Way       `json:"confirm_over,omitempty"`
	SecondsLeft   int               `json:"seconds_left,omitempty"`
	LastError     string            `json:"last_error,omitempty"`
	// Trouble says why the job of the system may not take the change back by itself.
	Trouble string              `json:"trouble,omitempty"`
	Last    *safetytimer.Result `json:"last,omitempty"`
}

// newDisarmCommand returns the command with which a person confirms a change that
// can shut them out. Nothing but a code typed at a terminal confirms it.
func newDisarmCommand(opts Options, flags *sharedFlags) *cobra.Command {
	cmd := newStubCommand(contract.VerbDisarm.String(), "Disarm an armed dead-man timer")
	run := cmd.Flags().String(flagRun, "", "the run ID whose timer to disarm")
	if opts.OpenSafetyTimer == nil {
		return cmd
	}
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		d := disarm{cmd: cmd, opts: opts, json: flags.json, run: contract.RunID(*run)}
		if opts.effectiveUID() != 0 {
			return NewError(ClassPersonMustAct, fmt.Errorf("this needs an administrator. Run in a new connection: %s", disarmCommand(d.run)))
		}
		t, err := opts.OpenSafetyTimer(cmd.Context())
		if err != nil {
			return NewError(ClassFailed, fmt.Errorf("open the safety timer: %w", err))
		}
		d.timer = t
		return d.do(cmd.Context())
	})
	return cmd
}

type disarm struct {
	cmd   *cobra.Command
	opts  Options
	json  bool
	run   contract.RunID
	timer *safetytimer.Timer
	// trouble is Timer.Trouble for a change that waits.
	trouble string
}

func (d disarm) do(ctx context.Context) error {
	s, err := d.timer.Status(ctx)
	if err != nil {
		return NewError(ClassRecovery, err)
	}
	switch s.Phase {
	case safetytimer.PhaseIdle, safetytimer.PhaseClosing:
		return d.ended(s)
	}
	if d.run != "" && d.run != s.Run {
		return NewRefusal(ruleNotConfirmed, fmt.Errorf("the safety timer guards run %s of %s, not run %s", s.Run, s.Unit, d.run))
	}
	left, err := d.timer.Remaining(ctx, s)
	if err != nil {
		return NewError(ClassFailed, fmt.Errorf("read the time that is left: %w", err))
	}
	switch {
	case s.Phase == safetytimer.PhaseWaiting && left > 0:
		d.trouble = d.timer.Trouble(ctx, s.Run)
		return d.confirm(ctx, s, left)
	case s.Phase == safetytimer.PhaseTakingBack || left == 0:
		// The job of the system does the same. This helps when the job is gone.
		if _, err := d.timer.Check(ctx, s.Run); err != nil {
			return NewError(ClassRecovery, fmt.Errorf("it is too late to confirm, and the change is not back yet: %w. The next check tries again", err))
		}
		if s, err = d.timer.Status(ctx); err != nil {
			return NewError(ClassRecovery, err)
		}
		if s.Phase == safetytimer.PhaseIdle || s.Phase == safetytimer.PhaseClosing {
			return d.ended(s)
		}
	}
	text := s.Unit.String() + ": the change is still being made, so it cannot be confirmed yet."
	if s.Phase == safetytimer.PhaseTakingBack {
		text = s.Unit.String() + ": the change goes back now, so it cannot be confirmed any more."
	}
	return d.report(s, 0, text, ClassRecovery)
}

func (d disarm) report(s safetytimer.State, left time.Duration, text string, class Class) error {
	doc := timerDocument{
		SchemaVersion: rootReportSchemaVersion, Phase: s.Phase, Run: s.Run, Unit: s.Unit, Ways: s.Ways,
		SecondsLeft: int(left.Seconds()), LastError: s.LastError, Trouble: d.trouble, Last: s.Last,
	}
	if err := configRenderer(d.cmd, d.json).WriteResult(doc, text); err != nil {
		return fmt.Errorf("write the state of the safety timer: %w", err)
	}
	if class == "" {
		return nil
	}
	return NewError(class, errResultReported)
}

// ended says how the last change ended. A person who asked for a run must not
// take it for confirmed when it went back.
func (d disarm) ended(s safetytimer.State) error {
	if s.Last == nil {
		return d.report(s, 0, "No change waits for a confirmation.", "")
	}
	if d.run != "" && d.run != s.Last.Run {
		return d.report(s, 0, "No change waits for a confirmation. The timer does not know run "+string(d.run)+" any more.", ClassRefused)
	}
	class := Class("")
	if d.run != "" && s.Last.Outcome != safetytimer.OutcomeConfirmed {
		class = ClassRefused
	}
	return d.report(s, 0, "No change waits for a confirmation.\n"+TimerResult(*s.Last), class)
}

// TimerResult says how a guarded change ended.
func TimerResult(r safetytimer.Result) string {
	var b strings.Builder
	b.WriteString("The last change, run " + string(r.Run) + " of " + r.Unit.String() + ", ")
	switch r.Outcome {
	case safetytimer.OutcomeConfirmed:
		b.WriteString("was confirmed and stays.")
	case safetytimer.OutcomeUnchanged:
		b.WriteString("had changed nothing: " + string(r.Reason) + ".")
	case safetytimer.OutcomePartlyTakenBack:
		b.WriteString("went back in part: " + string(r.Reason) + ". This is not as before:")
	default:
		b.WriteString("went back: " + string(r.Reason) + ".")
	}
	for _, l := range r.Left {
		b.WriteString("\n  " + l.Target + ": " + l.Reason)
		if l.ByHand != "" {
			b.WriteString("\n    To put it back, " + l.ByHand)
		}
	}
	for _, c := range r.Copies {
		b.WriteString("\n  What " + c.Target + " held before it went back is in " + c.Copy)
	}
	if r.Trouble != "" {
		b.WriteString("\n  Attention: before that, " + r.Trouble + ". Report this, because a change must go back without a person")
	}
	return b.String()
}

// timerTrouble says what a person does while the job of the system may not work.
func timerTrouble(trouble string) string {
	return "Attention: " + trouble + ". So the change may not go back by itself. When the time is over, this command puts it back: " + disarmCommand("")
}

// safetyTimerCheck is the check of doctor for the safety timer. Only an administrator can
// read it.
func safetyTimerCheck(read func(context.Context) (*safetytimer.Timer, error)) doctor.Check {
	return doctor.Check{Name: checkSafetyTimer, Read: func(ctx context.Context) (doctor.CheckHealth, error) {
		t, err := read(ctx)
		if err != nil {
			return doctor.CheckHealth{}, fmt.Errorf("open the safety timer: %w", err)
		}
		if t == nil {
			return doctor.CheckHealth{State: doctor.CheckOK, Detail: "no change that can shut you out was made here"}, nil
		}
		s, err := t.Status(ctx)
		if err != nil {
			return doctor.CheckHealth{}, fmt.Errorf("read the safety timer: %w", err)
		}
		switch s.Phase {
		case safetytimer.PhaseIdle, safetytimer.PhaseClosing:
			if s.Last != nil && s.Last.Trouble != "" {
				return doctor.CheckHealth{
					State: doctor.CheckWarns, Detail: "run " + string(s.Last.Run) + " of " + s.Last.Unit.String() + " went back, and before that " + s.Last.Trouble,
					Next: "Report this, because a change must go back without a person. To see how it ended, run: " + disarmCommand(""),
				}, nil
			}
			return doctor.CheckHealth{State: doctor.CheckOK, Detail: "no change waits for a confirmation"}, nil
		}
		waits := "run " + string(s.Run) + " of " + s.Unit.String() + " is not confirmed yet"
		if trouble := t.Trouble(ctx, s.Run); trouble != "" {
			return doctor.CheckHealth{
				State: doctor.CheckFails, Detail: waits + ", and " + trouble,
				Next: "The change may not go back by itself. When its time is over, this command puts it back: " + disarmCommand(""),
			}, nil
		}
		return doctor.CheckHealth{
			State: doctor.CheckWarns, Detail: waits, Next: "A person confirms it, or it goes back by itself. To see the time that is left, run: " + disarmCommand(""),
		}, nil
	}}
}

func (d disarm) confirm(ctx context.Context, s safetytimer.State, left time.Duration) error {
	names := make([]string, len(s.Ways))
	for i, w := range s.Ways {
		names[i] = wayName(w)
	}
	text := "The change of " + s.Unit.String() + " waits for you. Time left: " + left.Round(time.Second).String() + "."
	if d.trouble != "" {
		text += "\n" + timerTrouble(d.trouble)
	}
	if d.json || !d.terminal() {
		return d.report(s, left, text+"\nTo keep it, open a new connection over "+strings.Join(names, " or ")+
			" and run there, at a terminal: "+disarmCommand(s.Run), ClassPersonMustAct)
	}
	// Without the code everything else is checked, so nobody types it in a
	// connection that proves nothing.
	switch _, err := d.timer.Confirm(ctx, ""); {
	case err == nil: // an answer that was cut off after it was written counts
		return d.confirmed(s)
	case !errors.Is(err, safetytimer.ErrWrongCode):
		return refusedAnswer(err)
	}
	// While a program for remote control runs, the Kit cannot tell what kind of
	// connection this is, so it does not say that the connection proves access (A04).
	if program := d.timer.RemoteControl(ctx); program != "" {
		d.say(text + "\n" + firewall.RemoteControlWarning(program) + "\n")
	} else {
		d.say(text + "\nThis connection shows that you get in.\n")
	}
	in := bufio.NewReader(d.opts.Stdin)
	for try := 1; ; try++ {
		d.say("Type the code from the terminal where you made the change: ")
		typed, err := in.ReadString('\n')
		if err != nil {
			return NewError(ClassPersonMustAct, errors.New("no code was typed, so the change is not confirmed"))
		}
		_, err = d.timer.Confirm(ctx, strings.ToUpper(strings.TrimSpace(typed)))
		if err == nil {
			return d.confirmed(s)
		}
		if !errors.Is(err, safetytimer.ErrWrongCode) || try == codeTries {
			return refusedAnswer(err)
		}
		d.say(err.Error() + "\n")
	}
}

func (d disarm) confirmed(s safetytimer.State) error {
	d.say(s.Unit.String() + ": the change is confirmed and stays.\n")
	return nil
}

func (d disarm) say(text string) { _, _ = io.WriteString(d.cmd.OutOrStdout(), text) }

func (d disarm) terminal() bool {
	if d.opts.typedAtTerminal != nil {
		return d.opts.typedAtTerminal()
	}
	in, ok := d.opts.Stdin.(*os.File)
	return ok && isTerminal(in) && isTerminal(d.opts.Stdout)
}

func refusedAnswer(err error) error {
	return NewRefusal(ruleNotConfirmed, fmt.Errorf("the change is not confirmed: %w", err))
}
