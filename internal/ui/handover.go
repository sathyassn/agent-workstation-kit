package ui

import (
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// RenderHandover renders one hand-over card: the step a person must do, where
// and as whom, the exact command, why, and how the kit confirms it afterwards.
func RenderHandover(t Theme, h contract.Handover, width int) string {
	var b strings.Builder
	addf(&b, "%s %s\n", t.Title.Render("HAND-OVER"), statusLabel(t, h.Status))
	row := func(label, value string) {
		if value == "" {
			return
		}
		addf(&b, "%s %s\n", t.Label.Render(fmt.Sprintf("%-9s", label+":")), value)
	}
	row("Machine", h.Machine)
	row("Account", h.Account)
	row("Step", h.Step)
	row("Why", h.Why)
	if h.Undo != nil {
		row("Undo", *h.Undo)
	}
	b.WriteString(t.Dim.Render("The kit does not continue past this step until the verify command passes."))

	// Commands stay outside the card, one per line, so they are never
	// wrapped at a hyphen and can be read or copied exactly.
	var c strings.Builder
	cmd := func(label, value string) {
		if value != "" {
			addf(&c, "%s\n  %s\n", t.Label.Render(label+":"), value)
		}
	}
	cmd("Command", commandText(h.Command))
	cmd("Verify", strings.Join(h.Verify.Argv, " "))
	if h.Probe != nil {
		cmd("Probe", strings.Join(h.Probe.Argv, " "))
	}
	return t.card(b.String(), width) + "\n" + c.String()
}

func commandText(c contract.HandoverCommand) string {
	if c.Display != "" {
		return c.Display
	}
	return strings.Join(c.Argv, " ")
}

func statusLabel(t Theme, s contract.HandoverStatus) string {
	label := "(" + string(s) + ")"
	switch s {
	case contract.HandoverDone:
		return t.Good.Render(label)
	case contract.HandoverBlocked:
		return t.Bad.Render(label)
	default:
		return t.Warn.Render(label)
	}
}
