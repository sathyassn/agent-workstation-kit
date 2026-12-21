package ui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
)

// Theme holds the styles every terminal view renders with. A plain theme
// carries no colour, no bold and ASCII borders, so output with colour switched off
// (or a dumb terminal) stays readable and stable.
type Theme struct {
	Colour  bool
	Title   lipgloss.Style
	Heading lipgloss.Style
	Label   lipgloss.Style
	Good    lipgloss.Style
	Warn    lipgloss.Style
	Bad     lipgloss.Style
	Dim     lipgloss.Style
	Card    lipgloss.Style
}

// NewTheme returns the colour theme when colour is true, else the plain one.
func NewTheme(colour bool) Theme {
	if !colour {
		plain := lipgloss.NewStyle()
		return Theme{
			Title:   plain,
			Heading: plain,
			Label:   plain,
			Good:    plain,
			Warn:    plain,
			Bad:     plain,
			Dim:     plain,
			Card:    lipgloss.NewStyle().Border(lipgloss.ASCIIBorder()).Padding(0, 1),
		}
	}
	return Theme{
		Colour:  true,
		Title:   lipgloss.NewStyle().Bold(true),
		Heading: lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Cyan),
		Label:   lipgloss.NewStyle().Foreground(lipgloss.BrightBlack),
		Good:    lipgloss.NewStyle().Foreground(lipgloss.Green),
		Warn:    lipgloss.NewStyle().Foreground(lipgloss.Yellow),
		Bad:     lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Red),
		Dim:     lipgloss.NewStyle().Faint(true),
		Card:    lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1),
	}
}

// card draws body inside the theme's card border, at most width columns wide.
func (t Theme) card(body string, width int) string {
	s := t.Card
	if width > 4 {
		s = s.Width(width)
	}
	return s.Render(body)
}

// sections joins non-empty sections with a blank line between them.
func sections(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			kept = append(kept, strings.TrimRight(p, "\n"))
		}
	}
	return strings.Join(kept, "\n\n") + "\n"
}

// orNone returns "none" for an empty list, else the items joined by ", ".
func orNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

// addf appends a formatted string to b. Views build text; they never print.
func addf(b *strings.Builder, format string, a ...any) {
	s := fmt.Sprintf(format, a...)
	b.WriteString(s)
}
