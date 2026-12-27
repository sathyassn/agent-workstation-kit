package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

// This file is the health check: it asks every part and changes nothing. One
// part that cannot be read is a finding about that part and never ends the
// check.

// PartHealth is the answer of one part with the way to go on.
type PartHealth struct {
	health.Report
	// Next says what to do. It is empty when there is nothing to do.
	Next     string   `json:"next"`
	Commands []string `json:"commands"`
}

// CheckState is the result of a check of the machine.
type CheckState string

// The states of a check.
const (
	CheckOK          CheckState = "ok"
	CheckWarns       CheckState = "warning"
	CheckFails       CheckState = "failed"
	CheckNotReadable CheckState = "not_readable"
	CheckNotKnown    CheckState = "not_known"
	CheckSkipped     CheckState = "skipped"
)

// CheckHealth is the answer of one check of the machine.
type CheckHealth struct {
	Name   contract.CheckName `json:"name"`
	State  CheckState         `json:"state"`
	Detail string             `json:"detail"`
	Next   string             `json:"next"`
}

// Check is one check of the machine that belongs to no part. An error of Read
// becomes the state of the check.
type Check struct {
	Name contract.CheckName
	Read func(ctx context.Context) (CheckHealth, error)
}

// HealthOutcome is the result of the whole check.
type HealthOutcome string

// The outcomes, from the best to the most urgent.
const (
	HealthOK HealthOutcome = "ok"
	// HealthPersonNeeded means that a step of a person is open, or that another
	// account must look at the rest.
	HealthPersonNeeded HealthOutcome = "person_needed"
	// HealthProblem means that a check failed or something could not be read.
	HealthProblem HealthOutcome = "problem"
	// HealthDrifted means that at least one part is not as the kit left it.
	HealthDrifted HealthOutcome = "drifted"
)

// ExitCode returns the exit code of the outcome.
func (o HealthOutcome) ExitCode() contract.ExitCode {
	switch o {
	case HealthOK:
		return contract.ExitDone
	case HealthPersonNeeded:
		return contract.ExitPersonMustAct
	case HealthDrifted:
		return contract.ExitDriftFound
	default:
		return contract.ExitFailed
	}
}

const healthSchemaVersion = 3 // 3: every part is asked; 2 had one check only

// Health is the result of the health check.
type Health struct {
	SchemaVersion int           `json:"schema_version"`
	Outcome       HealthOutcome `json:"outcome"`
	// Hints name what will need a person later. They do not change Outcome.
	Hints  []string      `json:"hints"`
	Checks []CheckHealth `json:"checks"`
	Parts  []PartHealth  `json:"parts"`
}

// HealthOptions configure ReadHealth.
type HealthOptions struct {
	// Timeout limits the reading of one part or check; zero is
	// health.DefaultLimit.
	Timeout time.Duration
	// Command returns the command that a person types for a verb of a part.
	Command func(contract.UnitID, contract.Verb) string
	// Administrator is this check as an administrator types it, and OtherAccount
	// as the account of a part types it.
	Administrator, OtherAccount string
}

// ReadHealth reads every check and every part and returns them in their order.
// It ends with an error only when ctx ends.
func ReadHealth(ctx context.Context, checks []Check, parts []health.Part, opts HealthOptions) (Health, error) {
	h := Health{SchemaVersion: healthSchemaVersion, Checks: make([]CheckHealth, len(checks)), Parts: make([]PartHealth, len(parts))}
	reads := make([]func(context.Context) (CheckHealth, error), len(checks))
	for i, c := range checks {
		reads[i] = c.Read
	}
	for i, a := range health.ReadAll(ctx, reads, opts.Timeout) {
		h.Checks[i] = checkHealth(checks[i].Name, a)
	}
	for i, r := range health.AskAll(ctx, parts, opts.Timeout) {
		h.Parts[i] = partHealth(r, opts)
	}
	if err := ctx.Err(); err != nil {
		return Health{}, fmt.Errorf("read the health of this machine: %w", err)
	}
	h.cleanTexts()
	h.Outcome, h.Hints = h.outcome(), h.hints()
	return h, nil
}

// hints are the warnings that ask for nothing now.
func (h Health) hints() []string {
	hints := []string{}
	for _, c := range h.Checks {
		if c.State == CheckWarns {
			hints = append(hints, string(c.Name)+": "+c.Detail+". "+c.Next)
		}
	}
	return hints
}

func (h Health) outcome() HealthOutcome {
	rank := []HealthOutcome{HealthOK, HealthPersonNeeded, HealthProblem, HealthDrifted}
	worst := HealthOK
	note := func(o HealthOutcome) {
		if slices.Index(rank, o) > slices.Index(rank, worst) {
			worst = o
		}
	}
	for _, c := range h.Checks {
		switch c.State {
		case CheckFails, CheckNotKnown:
			note(HealthProblem)
		case CheckNotReadable:
			note(HealthPersonNeeded)
		}
	}
	for _, p := range h.Parts {
		switch p.State {
		case health.Changed:
			note(HealthDrifted)
		case health.Failing, health.Unknown:
			note(HealthProblem)
		case health.WaitsForPerson, health.WaitsForCheck, health.NeedsAdministrator, health.NeedsOtherAccount:
			note(HealthPersonNeeded)
		}
	}
	return worst
}

func checkHealth(name contract.CheckName, a health.Answer[CheckHealth]) CheckHealth {
	h := a.Value
	switch {
	case errors.Is(a.Err, fs.ErrPermission), errors.Is(a.Err, managed.ErrNeedsAdministrator):
		h = CheckHealth{State: CheckNotReadable, Detail: "this account may not read it", Next: "An administrator runs the health check."}
	case a.Err != nil:
		h = CheckHealth{State: CheckNotKnown, Detail: "could not be read: " + a.Err.Error()}
	}
	h.Name = name
	return h
}

// partHealth adds the way to go on to the answer of a part.
func partHealth(r health.Report, opts HealthOptions) PartHealth {
	h := PartHealth{Report: r, Commands: []string{}}
	command := func(v contract.Verb) string {
		if opts.Command == nil {
			return ""
		}
		return opts.Command(r.Unit, v)
	}
	again := step{"set it again", command(contract.VerbApply)}
	switch r.State {
	case health.NotApplied:
		h.goOn(step{"See what it would do", command(contract.VerbPlan)})
	case health.WaitsForPerson:
		// The step can look open because an undo is under way.
		h.goOn(step{"Finish an undo that you began", command(contract.VerbRevert)}, step{"do this step, and then check it", command(contract.VerbVerify)})
	case health.WaitsForCheck:
		h.goOn(step{"Check it", command(contract.VerbVerify)})
	case health.Changed:
		h.goOn(step{"See the difference", command(contract.VerbStatus)}, again, step{"take the part back", command(contract.VerbRevert)})
		h.Next = strings.TrimSpace(h.Next + " To keep the change, do nothing.")
	case health.Failing:
		h.goOn(step{"See the check", command(contract.VerbVerify)}, again)
	case health.NeedsAdministrator:
		h.goOn(step{"Check as administrator", opts.Administrator})
	case health.NeedsOtherAccount:
		h.goOn(step{"Check as that account", opts.OtherAccount})
	case health.Unknown:
		h.goOn(step{"See more", command(contract.VerbStatus)})
	}
	return h
}

// step is one way to go on.
type step struct{ text, command string }

// goOn writes the steps that have a command into Next and Commands.
func (h *PartHealth) goOn(steps ...step) {
	var texts []string
	for _, s := range steps {
		if s.command == "" {
			continue
		}
		texts = append(texts, s.text+": `"+s.command+"`")
		h.Commands = append(h.Commands, s.command)
	}
	if next := strings.Join(texts, "; or "); next != "" {
		h.Next = strings.ToUpper(next[:1]) + next[1:] + "."
	}
}

// cleanTexts cleans every text that can come from outside the program: a
// difference can quote a line of a file, and an error the output of a tool.
func (h *Health) cleanTexts() {
	for i := range h.Checks {
		h.Checks[i].Detail, h.Checks[i].Next = clean(h.Checks[i].Detail), clean(h.Checks[i].Next)
	}
	for i := range h.Parts {
		findings := make([]string, 0, len(h.Parts[i].Findings))
		for _, f := range h.Parts[i].Findings {
			findings = append(findings, clean(f))
		}
		h.Parts[i].Findings = findings
	}
}

// clean masks secrets and puts a text on one line without control characters.
// Every other sign can belong to the name of a folder. So two blanks stay two, and
// a sign that nobody sees is shown as its number.
func clean(text string) string {
	// The line breaks go last, because a key can have many lines.
	text = RedactString(redact.String(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' {
			return ' '
		}
		return r
	}, text)))
	var b strings.Builder
	for _, r := range text {
		switch {
		case r == '\n':
			b.WriteByte(' ')
		case unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp):
			b.WriteString(strings.Trim(strconv.QuoteRuneToASCII(r), "'"))
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}
