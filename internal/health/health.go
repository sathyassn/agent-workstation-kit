// Package health is what the health check, the check of the agent accounts and
// the one command for everything ask of each part.
package health

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
)

// Part is a part that can be asked. A managed.Unit is one. Both methods change
// nothing.
type Part interface {
	ID() contract.UnitID
	// Status says whether the kit applied the part and what differs since.
	Status(ctx context.Context) (contract.Status, error)
	// VerifyCurrent checks the part without a plan.
	VerifyCurrent(ctx context.Context) (contract.Result, error)
}

// PersonStepper is a Part whose last step only a person can do.
type PersonStepper interface {
	// PersonStep returns the exact words of the step that is still open, or empty
	// text. It changes nothing.
	PersonStep(ctx context.Context) (string, error)
}

// CheckWaiter is a Part that can wait for a new check, because another part that it
// depends on was undone.
type CheckWaiter interface {
	// WaitsForCheck returns why the part waits and which command checks it, or empty
	// text. It changes nothing.
	WaitsForCheck(ctx context.Context) (string, error)
}

// State is how a part stands. This is the only list of states: the parts, the
// health check and the one command use it. Every state asks for something else
// from a person, or says that nothing is to do.
type State string

// States of a part.
const (
	NotApplied State = "not-applied"
	InPlace    State = "in-place"
	// WaitsForPerson says that the kit did its work and a step of a person is open.
	WaitsForPerson State = "waits-for-person"
	// WaitsForCheck says that the part is as the kit left it, and that a part which it
	// depends on was undone since. Its verify command decides whether it is in order.
	WaitsForCheck State = "waits-for-check"
	// Changed says that somebody changed what the kit wrote.
	Changed State = "changed"
	// Failing says that a check fails although nobody changed anything.
	Failing State = "failing"
	// NeedsAdministrator says that only an administrator can check the part.
	NeedsAdministrator State = "needs-administrator"
	// NeedsOtherAccount says that only the account of the part can check it.
	NeedsOtherAccount State = "needs-other-account"
	// NotAvailable says that this system or this version has no such part.
	NotAvailable State = "not-available"
	// Unknown says that the part could not be read.
	Unknown State = "unknown"
)

// AllStates returns every State in the order above.
func AllStates() []State {
	return []State{
		NotApplied, InPlace, WaitsForPerson, WaitsForCheck, Changed, Failing,
		NeedsAdministrator, NeedsOtherAccount, NotAvailable, Unknown,
	}
}

// ErrNeedsOtherAccount marks a part that only its own account can check. For a
// part that only an administrator can check, use managed.ErrNeedsAdministrator.
var ErrNeedsOtherAccount = errors.New("only the account of this part can check it")

// Report is the answer of one part.
type Report struct {
	Unit  contract.UnitID `json:"unit"`
	State State           `json:"state"`
	// Findings say for a person what is not right, or which step is open.
	Findings []string `json:"findings"`
}

// Healthy says whether nothing is left to do for the part.
func (r Report) Healthy() bool { return r.State == InPlace }

// missing is a part that this system or this version does not have.
type missing struct {
	Part
	id     contract.UnitID
	reason string
}

func (m missing) ID() contract.UnitID { return m.id }

// Missing returns a Part whose answer is NotAvailable with the reason.
func Missing(id contract.UnitID, reason string) Part { return missing{id: id, reason: reason} }

// Ask asks one part. An error of the part is an answer, so one part never hides
// the others.
func Ask(ctx context.Context, p Part) Report {
	r := ask(ctx, p)
	waiter, ok := p.(CheckWaiter)
	if !ok || slices.Contains([]State{NotApplied, NotAvailable, NeedsAdministrator, NeedsOtherAccount, Unknown}, r.State) {
		return r
	}
	why, err := waiter.WaitsForCheck(ctx)
	switch {
	case err != nil:
		r.State, r.Findings = Unknown, append(r.Findings, err.Error())
	case why != "":
		// What else is not right is more urgent, so it keeps its state.
		if r.State == InPlace {
			r.State = WaitsForCheck
		}
		r.Findings = append(r.Findings, why)
	}
	return r
}

func ask(ctx context.Context, p Part) Report {
	r := Report{Unit: p.ID(), State: InPlace, Findings: []string{}}
	if m, ok := p.(missing); ok {
		r.State, r.Findings = NotAvailable, []string{m.reason}
		return r
	}
	fail := func(err error) Report {
		r.State, r.Findings = Unknown, []string{err.Error()}
		switch {
		case errors.Is(err, ErrNeedsOtherAccount):
			r.State = NeedsOtherAccount
		case errors.Is(err, managed.ErrNeedsAdministrator), errors.Is(err, fs.ErrPermission):
			r.State = NeedsAdministrator
		}
		return r
	}
	st, err := p.Status(ctx)
	if err != nil {
		return fail(err)
	}
	if !st.Applied {
		r.State = NotApplied
		return r
	}
	// An open step also looks like a difference, and nobody changed anything.
	if stepper, ok := p.(PersonStepper); ok {
		step, err := stepper.PersonStep(ctx)
		if err != nil {
			return fail(err)
		}
		if step != "" {
			r.State, r.Findings = WaitsForPerson, []string{step}
			return r
		}
	}
	if len(st.Drift) > 0 {
		r.State, r.Findings = Changed, slices.Clone(st.Drift)
		return r
	}
	res, err := p.VerifyCurrent(ctx)
	if err != nil {
		return fail(err)
	}
	for _, c := range res.Checks {
		if !c.OK {
			r.State = Failing
			r.Findings = append(r.Findings, string(c.Name)+": "+c.Detail)
		}
	}
	return r
}

// AskAll asks every part and returns the answers in the order of parts. No part
// takes longer than limit; zero is DefaultLimit.
func AskAll(ctx context.Context, parts []Part, limit time.Duration) []Report {
	reads := make([]func(context.Context) (Report, error), len(parts))
	for i, p := range parts {
		reads[i] = func(ctx context.Context) (Report, error) { return Ask(ctx, p), nil }
	}
	reports := make([]Report, len(parts))
	for i, a := range ReadAll(ctx, reads, limit) {
		reports[i] = a.Value
		if a.Err != nil {
			reports[i] = Report{Unit: parts[i].ID(), State: Unknown, Findings: []string{a.Err.Error()}}
		}
	}
	return reports
}
