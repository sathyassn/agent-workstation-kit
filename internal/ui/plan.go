package ui

import (
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// StagePlans is the plans of every unit in one stage, in run order.
type StagePlans struct {
	Stage contract.Stage
	// Root is true when the stage runs as root from the staged binary.
	Root  bool
	Plans []contract.Plan
}

// PlanView is what the plan view shows: units by stage, their changes, the
// risks to read before approving, and every non-default value.
type PlanView struct {
	Machine string
	Stages  []StagePlans
}

// RenderPlan renders the plan view.
func RenderPlan(t Theme, v PlanView, width int) string {
	var units, changes, high int
	var body strings.Builder
	var risks, nonDefaults []string
	for _, sp := range v.Stages {
		runs := "this account"
		if sp.Root {
			runs = "root"
		}
		addf(&body, "%s %s %s\n", t.Heading.Render("Stage"), t.Heading.Render(string(sp.Stage)), t.Label.Render("(runs as "+runs+")"))
		if len(sp.Plans) == 0 {
			addf(&body, "  %s\n", t.Dim.Render("no units"))
		}
		for _, p := range sp.Plans {
			units++
			real := realChanges(p.Changes)
			changes += len(real)
			addf(&body, "  %s  %s\n", t.Title.Render(string(p.Unit)), t.Label.Render(countChanges(len(real))))
			for _, c := range real {
				addf(&body, "    %-8s %s  %s\n", c.Action, truncate(c.Target, width-24), riskLabel(t, c.Risk))
				if c.Risk == contract.RiskHigh || c.Risk == contract.RiskMedium {
					risks = append(risks, fmt.Sprintf("  %s  %s: %s %s", riskLabel(t, c.Risk), p.Unit, c.Action, c.Target))
				}
				if c.Risk == contract.RiskHigh {
					high++
				}
			}
			if len(p.BlockedBy) > 0 {
				addf(&body, "    %s %s\n", t.Warn.Render("blocked by:"), strings.Join(p.BlockedBy, ", "))
			}
			for _, item := range p.CannotUndo {
				risks = append(risks, fmt.Sprintf("  %s  %s: %s", t.Bad.Render("cannot undo"), p.Unit, item))
			}
			for _, k := range p.NonDefaults {
				nonDefaults = append(nonDefaults, fmt.Sprintf("  %s  %s", p.Unit, k))
			}
		}
	}
	title := t.Title.Render("Plan")
	if v.Machine != "" {
		title += " " + t.Label.Render("for "+v.Machine)
	}
	riskBlock := t.Heading.Render("Risks") + "\n" + orNoneBlock(t, risks)
	ndBlock := t.Heading.Render("Non-default values") + "\n" + orNoneBlock(t, nonDefaults)
	summary := fmt.Sprintf("%d %s, %s, %d high risk. Nothing changes until you approve this plan.",
		units, plural(units, "unit", "units"), countChanges(changes), high)
	return sections(title, body.String(), riskBlock, ndBlock, summary)
}

func realChanges(all []contract.Change) []contract.Change {
	out := make([]contract.Change, 0, len(all))
	for _, c := range all {
		if c.Action != contract.ActionNone {
			out = append(out, c)
		}
	}
	return out
}

func countChanges(n int) string {
	if n == 0 {
		return "no changes"
	}
	return fmt.Sprintf("%d %s", n, plural(n, "change", "changes"))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func riskLabel(t Theme, r contract.Risk) string {
	label := "[" + string(r) + " risk]"
	switch r {
	case contract.RiskHigh:
		return t.Bad.Render(label)
	case contract.RiskMedium:
		return t.Warn.Render(label)
	default:
		return t.Label.Render(label)
	}
}

func orNoneBlock(t Theme, lines []string) string {
	if len(lines) == 0 {
		return "  " + t.Dim.Render("none")
	}
	return strings.Join(lines, "\n")
}

// truncate shortens s to at most n runes, marking the cut with "...".
func truncate(s string, n int) string {
	r := []rune(s)
	if n < 8 || len(r) <= n {
		return s
	}
	return string(r[:n-3]) + "..."
}
