package doctor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/health"
)

// Text returns the result for a person: first the sum, then everything that
// needs attention, then the rest in short lists.
func (h Health) Text() string {
	var b strings.Builder
	b.WriteString(h.headline() + "\n")

	for _, c := range h.Checks {
		if c.State == CheckOK || c.State == CheckSkipped {
			continue
		}
		b.WriteString("\n" + checkLabel(c.State) + "  " + string(c.Name) + "\n  " + c.Detail + "\n")
		writeNext(&b, c.Next)
	}
	for _, state := range []health.State{health.Changed, health.Failing, health.Unknown, health.WaitsForPerson, health.WaitsForCheck} {
		for _, p := range h.Parts {
			if p.State != state {
				continue
			}
			b.WriteString("\n" + partLabel(state) + "  " + p.Unit.String() + "\n")
			for _, f := range p.Findings {
				b.WriteString("  - " + f + "\n")
			}
			writeNext(&b, p.Next)
		}
	}
	h.writeNotReadable(&b, health.NeedsAdministrator, "Only the administrator account can check these parts: ")
	h.writeNotReadable(&b, health.NeedsOtherAccount, "Only the account of the part can check these parts: ")

	b.WriteString("\n")
	for _, c := range h.Checks {
		if c.State == CheckOK || c.State == CheckSkipped {
			b.WriteString(checkLabel(c.State) + "  " + string(c.Name) + ": " + c.Detail + "\n")
		}
	}
	for _, state := range []health.State{health.InPlace, health.NotApplied, health.NotAvailable} {
		if names := h.names(state); len(names) > 0 {
			b.WriteString(partLabel(state) + "  " + strings.Join(names, ", ") + "\n")
		}
	}
	return b.String()
}

// writeNotReadable names in one line all parts that this account cannot check,
// so nobody takes them for healthy. Each different next step comes once.
func (h Health) writeNotReadable(b *strings.Builder, state health.State, intro string) {
	names := h.names(state)
	if len(names) == 0 {
		return
	}
	b.WriteString("\n" + intro + strings.Join(names, ", ") + ".\n")
	var next []string
	for _, p := range h.Parts {
		if p.State == state && !slices.Contains(next, p.Next) {
			next = append(next, p.Next)
			writeNext(b, p.Next)
		}
	}
}

func writeNext(b *strings.Builder, next string) {
	if next != "" {
		b.WriteString("  Next: " + next + "\n")
	}
}

func (h Health) names(states ...health.State) []string {
	var names []string
	for _, p := range h.Parts {
		if slices.Contains(states, p.State) {
			names = append(names, p.Unit.String())
		}
	}
	return names
}

func (h Health) headline() string {
	var found []string
	count := func(n int, one, many string) {
		switch {
		case n == 1:
			found = append(found, "1 "+one)
		case n > 1:
			found = append(found, fmt.Sprintf("%d %s", n, many))
		}
	}
	count(len(h.names(health.Changed)), "part was changed", "parts were changed")
	count(len(h.names(health.Failing)), "part fails a check", "parts fail a check")
	count(len(h.names(health.Unknown)), "part could not be read", "parts could not be read")
	count(len(h.names(health.WaitsForPerson)), "part waits for a person", "parts wait for a person")
	count(len(h.names(health.WaitsForCheck)), "part waits for a check", "parts wait for a check")
	count(len(h.names(health.NeedsAdministrator, health.NeedsOtherAccount)),
		"part could not be checked from this account", "parts could not be checked from this account")
	checks := 0
	for _, c := range h.Checks {
		if c.State != CheckOK && c.State != CheckSkipped && c.State != CheckWarns {
			checks++
		}
	}
	count(checks, "check of the machine needs attention", "checks of the machine need attention")
	good := len(found) == 0
	count(len(h.Hints), "hint", "hints")
	sum := strings.Join(found, ", ") + "."
	switch {
	case !good:
		return "Health of this machine: " + sum
	case len(h.Hints) > 0:
		return "Health of this machine: good, " + sum
	case len(h.names(health.InPlace)) == 0:
		return "The kit has not set a part on this machine."
	default:
		return "This machine is as the kit left it. Nothing to do."
	}
}

// The labels that parts and checks share.
const (
	labelProblem  = "PROBLEM"
	labelNotKnown = "NOT KNOWN"
)

func partLabel(s health.State) string {
	switch s {
	case health.InPlace:
		return "IN PLACE"
	case health.Changed:
		return "CHANGED"
	case health.Failing:
		return labelProblem
	case health.WaitsForPerson:
		return "WAITS FOR A PERSON"
	case health.WaitsForCheck:
		return "WAITS FOR A CHECK"
	case health.NotApplied:
		return "NOT APPLIED"
	case health.NotAvailable:
		return "NOT AVAILABLE HERE"
	default:
		return labelNotKnown
	}
}

func checkLabel(s CheckState) string {
	switch s {
	case CheckOK:
		return "OK"
	case CheckWarns:
		return "HINT"
	case CheckFails:
		return labelProblem
	case CheckNotReadable:
		return "ANOTHER ACCOUNT"
	case CheckSkipped:
		return "NOT CHECKED"
	default:
		return labelNotKnown
	}
}
