package platformtest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	pmsetBin          = "/usr/bin/pmset"
	pmsetReadCap      = "-g cap"
	pmsetReadCustom   = "-g custom"
	pmsetNameSleep    = "sleep"
	pmsetNameRestart  = "autorestart"
	pmsetNotPermitted = "pmset must be run as root\n"
)

// PowerState is the made-up state of a Mac for PowerRunner. An empty value
// means that the Mac does not have the setting.
type PowerState struct {
	Sleep   string
	Restart string
	Battery bool
	UPS     bool
	// Refuse makes every change fail as it does without administrator rights.
	Refuse bool
	// Ignore makes a change end without an error and without an effect.
	Ignore bool
	// Hang makes every call wait until its context ends.
	Hang bool
	// Garbled makes every read return text that is not from pmset.
	Garbled bool
	// DieAfter makes every call fail once this many changes were made, as
	// when the run ends between a change and its record. Zero is never.
	DieAfter int
}

// ErrPowerRunnerDead is the failure of every call after PowerState.DieAfter.
var ErrPowerRunnerDead = errors.New("the made-up Mac stopped answering")

// PowerRunner is an in-memory platform.CommandRunner that answers as pmset
// does. It never touches the power settings of the computer it runs on.
type PowerRunner struct {
	mu     sync.Mutex
	state  PowerState
	writes []string
}

var _ platform.CommandRunner = (*PowerRunner)(nil)

// NewPowerRunner returns a PowerRunner with the given state.
func NewPowerRunner(state PowerState) *PowerRunner { return &PowerRunner{state: state} }

// State returns the current state.
func (r *PowerRunner) State() PowerState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

// Change edits the state, as another person or program would.
func (r *PowerRunner) Change(edit func(*PowerState)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	edit(&r.state)
}

// Writes returns the changes that were asked for, in order, for example
// "-c sleep 0".
func (r *PowerRunner) Writes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.writes)
}

// Run answers one pmset call.
func (r *PowerRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	r.mu.Lock()
	hang := r.state.Hang
	r.mu.Unlock()
	if hang {
		<-ctx.Done()
		return platform.ExecResult{ExitCode: 143}, fmt.Errorf("pmset did not end: %w", ctx.Err())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state.DieAfter > 0 && len(r.writes) >= r.state.DieAfter {
		return platform.ExecResult{ExitCode: 1}, ErrPowerRunnerDead
	}
	if len(spec.Argv) < 2 || spec.Argv[0] != pmsetBin {
		return platform.ExecResult{ExitCode: 127, Stderr: "unexpected program\n"}, nil
	}
	args := strings.Join(spec.Argv[1:], " ")
	switch {
	case r.state.Garbled:
		return platform.ExecResult{Stdout: "something else\n"}, nil
	case args == pmsetReadCap:
		return platform.ExecResult{Stdout: r.capabilities()}, nil
	case args == pmsetReadCustom:
		return platform.ExecResult{Stdout: r.custom()}, nil
	case len(spec.Argv) == 4 && spec.Argv[1] == "-c":
		return r.set(args, spec.Argv[2], spec.Argv[3]), nil
	}
	return platform.ExecResult{ExitCode: 64, Stderr: "unexpected arguments\n"}, nil
}

func (r *PowerRunner) set(args, name, value string) platform.ExecResult {
	r.writes = append(r.writes, args)
	switch {
	case r.state.Refuse:
		return platform.ExecResult{ExitCode: 77, Stderr: pmsetNotPermitted}
	case r.state.Ignore:
		return platform.ExecResult{}
	case name == pmsetNameSleep && r.state.Sleep != "":
		r.state.Sleep = value
	case name == pmsetNameRestart && r.state.Restart != "":
		r.state.Restart = value
	default:
		return platform.ExecResult{ExitCode: 64, Stderr: "unexpected setting\n"}
	}
	return platform.ExecResult{}
}

func (r *PowerRunner) capabilities() string {
	var b strings.Builder
	b.WriteString("Capabilities for AC Power:\n displaysleep\n disksleep\n")
	if r.state.Sleep != "" {
		b.WriteString(" " + pmsetNameSleep + "\n")
	}
	if r.state.Restart != "" {
		b.WriteString(" " + pmsetNameRestart + "\n")
	}
	b.WriteString(" womp\n")
	return b.String()
}

func (r *PowerRunner) custom() string {
	var b strings.Builder
	if r.state.Battery {
		b.WriteString("Battery Power:\n sleep                1\n displaysleep         2\n")
	}
	if r.state.UPS {
		b.WriteString("UPS Power:\n sleep                5\n")
	}
	b.WriteString("AC Power:\n Sleep On Power Button 1\n")
	if r.state.Restart != "" {
		b.WriteString(" " + pmsetNameRestart + "          " + r.state.Restart + "\n")
	}
	if r.state.Sleep != "" {
		b.WriteString(" " + pmsetNameSleep + "                " + r.state.Sleep + "\n")
	}
	b.WriteString(" hibernatefile        /var/vm/sleepimage\n displaysleep         10\n womp                 1\n")
	return b.String()
}
