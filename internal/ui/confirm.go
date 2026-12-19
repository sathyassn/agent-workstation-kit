package ui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// RootConfirm is what a root confirmation asks a person to approve.
type RootConfirm struct {
	Machine string
	Stage   contract.Stage
	PlanID  contract.PlanID
	// Command is the staged command that will run as root.
	Command []string
	// Changes is the number of changes in the plan; CannotUndo lists what a
	// revert cannot restore.
	Changes    int
	CannotUndo []string
	// Phrase is the exact text the person must type to approve.
	Phrase string
}

// ConfirmModel is the root confirmation view. It approves only when the
// typed text equals the phrase exactly; esc or ctrl+c declines.
type ConfirmModel struct {
	theme    Theme
	req      RootConfirm
	typed    []rune
	mismatch bool
	approved bool
	declined bool
	width    int
}

// NewConfirmModel returns a root confirmation for req.
func NewConfirmModel(t Theme, req RootConfirm) ConfirmModel {
	return ConfirmModel{theme: t, req: req, width: DefaultWidth}
}

// Approved reports whether the person typed the phrase and pressed enter.
func (m ConfirmModel) Approved() bool { return m.approved }

// Declined reports whether the person left without approving.
func (m ConfirmModel) Declined() bool { return m.declined }

// Init implements tea.Model.
func (m ConfirmModel) Init() tea.Cmd { return nil }

// Update implements tea.Model.
func (m ConfirmModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.approved || m.declined {
		return m, nil
	}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
	case tea.KeyPressMsg:
		switch msg.String() {
		case keyNameEnter:
			if m.req.Phrase != "" && string(m.typed) == m.req.Phrase {
				m.approved = true
				return m, tea.Quit
			}
			m.mismatch = true
		case keyNameEsc, keyNameCtrlC:
			m.declined = true
			return m, tea.Quit
		case keyNameBackspace:
			if len(m.typed) > 0 {
				m.typed = m.typed[:len(m.typed)-1]
			}
			m.mismatch = false
		default:
			if msg.Text != "" {
				m.typed = append(m.typed, []rune(msg.Text)...)
				m.mismatch = false
			}
		}
	}
	return m, nil
}

// View implements tea.Model.
func (m ConfirmModel) View() tea.View {
	t := m.theme
	var b strings.Builder
	addf(&b, "%s\n", t.Bad.Render("ROOT CONFIRMATION"))
	row := func(label, value string) {
		addf(&b, "%s %s\n", t.Label.Render(fmt.Sprintf("%-12s", label+":")), value)
	}
	row("Machine", m.req.Machine)
	row("Stage", string(m.req.Stage))
	row("Plan", string(m.req.PlanID))
	row("Changes", countChanges(m.req.Changes))
	row("Cannot undo", orNone(m.req.CannotUndo))
	card := t.card(strings.TrimRight(b.String(), "\n"), m.width)

	var p strings.Builder
	// The command stays on one line outside the card so it is never wrapped
	// at a hyphen and can be read or copied exactly.
	addf(&p, "%s\n  %s\n\n", t.Label.Render("Runs as root:"), strings.Join(m.req.Command, " "))
	addf(&p, "Type %s to approve this exact plan, or press esc to stop.\n", t.Title.Render(m.req.Phrase))
	addf(&p, "> %s\n", string(m.typed))
	if m.mismatch {
		p.WriteString(t.Bad.Render("That does not match. Nothing has run.") + "\n")
	}
	return tea.NewView(card + "\n" + p.String())
}
