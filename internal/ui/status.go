package ui

import (
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// StageStatus is the status of every unit in one stage.
type StageStatus struct {
	Stage contract.Stage
	Units []contract.Status
}

// StatusView is what the status dashboard shows for one machine.
type StatusView struct {
	Machine string
	Stages  []StageStatus
	// Next is the next step the kit suggests, if any.
	Next string
}

// RenderStatus renders the status dashboard: each unit by stage, whether it
// is applied, its drift and its last outcome, then a one-line summary.
func RenderStatus(t Theme, v StatusView, width int) string {
	title := t.Title.Render("Status")
	if v.Machine != "" {
		title += " " + t.Label.Render("of "+v.Machine)
	}
	var applied, drifted, total int
	var b strings.Builder
	for _, st := range v.Stages {
		b.WriteString(t.Heading.Render(string(st.Stage)) + "\n")
		if len(st.Units) == 0 {
			b.WriteString("  " + t.Dim.Render("no units") + "\n")
		}
		for _, u := range st.Units {
			total++
			if u.Applied {
				applied++
			}
			var state string
			switch {
			case len(u.Drift) > 0:
				drifted++
				state = t.Bad.Render(fmt.Sprintf("%-11s", "drift"))
			case u.Applied:
				state = t.Good.Render(fmt.Sprintf("%-11s", "applied"))
			default:
				state = t.Dim.Render(fmt.Sprintf("%-11s", "not applied"))
			}
			last := "never run"
			if u.LastReceipt != nil {
				last = "last " + string(u.LastReceipt.Outcome) + " " + u.LastReceipt.Time.UTC().Format("2006-01-02 15:04Z")
			}
			addf(&b, "  %s %-20s %s\n", state, u.Unit, t.Label.Render(last))
			for _, d := range u.Drift {
				addf(&b, "      %s %s\n", t.Warn.Render("drift:"), truncate(d, width-14))
			}
		}
	}
	summary := fmt.Sprintf("%d of %d %s applied, %d with drift.", applied, total, plural(total, "unit", "units"), drifted)
	var next string
	if v.Next != "" {
		next = t.Label.Render("Next: ") + v.Next
	}
	return sections(title, b.String(), summary, next)
}
