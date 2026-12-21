package ui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// EventMsg carries one engine event into the progress view.
type EventMsg struct{ Event contract.Event }

// DoneMsg tells the progress view that the run has ended with code.
type DoneMsg struct{ Code contract.ExitCode }

// recentLines is how many recent event lines the progress view keeps.
const recentLines = 6

type unitState int

const (
	unitRunning unitState = iota
	unitDone
	unitFailed
	unitWaiting
)

type unitProgress struct {
	unit  contract.UnitID
	step  contract.StepID
	state unitState
}

// ProgressModel is the live progress view. It shows each unit's current step,
// the most recent event lines and any hand-overs. ctrl+c sends one cancel
// request to the engine and keeps the view up until the run ends.
type ProgressModel struct {
	theme      Theme
	cancel     Canceller
	title      string
	width      int
	units      []unitProgress
	recent     []string
	handovers  []string
	warnings   int
	cancelling bool
	done       bool
	code       contract.ExitCode
}

// NewProgressModel returns a progress view that sends cancel requests to c.
func NewProgressModel(t Theme, title string, c Canceller) ProgressModel {
	return ProgressModel{theme: t, cancel: c, title: title, width: DefaultWidth}
}

// Cancelling reports whether a cancel has been requested from this view.
func (m ProgressModel) Cancelling() bool { return m.cancelling }

// Done reports whether the run has ended, and with which code.
func (m ProgressModel) Done() (bool, contract.ExitCode) { return m.done, m.code }

// Init implements tea.Model.
func (m ProgressModel) Init() tea.Cmd { return nil }

// Update implements tea.Model.
func (m ProgressModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
	case tea.KeyPressMsg:
		if msg.String() == keyNameCtrlC && !m.cancelling && !m.done {
			m.cancelling = true
			c := m.cancel
			return m, func() tea.Msg {
				if c != nil {
					c.RequestCancel()
				}
				return nil
			}
		}
	case EventMsg:
		m.apply(msg.Event)
	case DoneMsg:
		m.done = true
		m.code = msg.Code
		return m, tea.Quit
	}
	return m, nil
}

func (m *ProgressModel) unit(id contract.UnitID) *unitProgress {
	for i := range m.units {
		if m.units[i].unit == id {
			return &m.units[i]
		}
	}
	m.units = append(m.units, unitProgress{unit: id})
	return &m.units[len(m.units)-1]
}

func (m *ProgressModel) apply(e contract.Event) {
	if e.Unit != "" {
		u := m.unit(e.Unit)
		switch e.Kind {
		case contract.EventStepStart:
			u.step = e.Step
			if u.state != unitFailed {
				u.state = unitRunning
			}
		case contract.EventStepEnd:
			if u.state != unitFailed && (e.Step == contract.StepReceipt || e.Step == contract.StepVerify) {
				u.state = unitDone
			}
		case contract.EventFailure:
			u.state = unitFailed
		case contract.EventHandover:
			if u.state != unitFailed {
				u.state = unitWaiting
			}
		}
	}
	switch e.Kind {
	case contract.EventWarning:
		m.warnings++
	case contract.EventHandover:
		m.handovers = append(m.handovers, oneLine(e.Text))
	}
	if line := m.eventLine(e); line != "" {
		m.recent = append(m.recent, line)
		if len(m.recent) > recentLines {
			m.recent = m.recent[len(m.recent)-recentLines:]
		}
	}
}

func (m ProgressModel) eventLine(e contract.Event) string {
	text := oneLine(e.Text)
	switch e.Kind {
	case contract.EventStepStart, contract.EventStepEnd, contract.EventProgress:
		return ""
	case contract.EventWarning:
		return "warning " + text
	case contract.EventFailure:
		return "failed  " + text
	}
	if text == "" {
		return ""
	}
	if e.Unit != "" {
		return string(e.Unit) + ": " + text
	}
	return text
}

// oneLine keeps the first line of s; engine text is already one redacted line.
func oneLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// View implements tea.Model.
func (m ProgressModel) View() tea.View {
	t := m.theme
	var b strings.Builder
	title := t.Title.Render(m.title)
	b.WriteString(title + "\n\n")
	if len(m.units) == 0 {
		b.WriteString("  " + t.Dim.Render("waiting for the first unit") + "\n")
	}
	for _, u := range m.units {
		var mark string
		switch u.state {
		case unitDone:
			mark = t.Good.Render("done   ")
		case unitFailed:
			mark = t.Bad.Render("failed ")
		case unitWaiting:
			mark = t.Warn.Render("waiting")
		default:
			mark = t.Warn.Render("running")
		}
		line := fmt.Sprintf("  %s %s", mark, u.unit)
		if u.step != "" && u.state != unitDone {
			line += " " + t.Label.Render(string(u.step))
		}
		b.WriteString(line + "\n")
	}
	if len(m.recent) > 0 {
		b.WriteString("\n" + t.Heading.Render("Recent") + "\n")
		for _, l := range m.recent {
			b.WriteString("  " + truncate(l, m.width-2) + "\n")
		}
	}
	if len(m.handovers) > 0 {
		b.WriteString("\n" + t.Heading.Render("Waiting for a person") + "\n")
		for _, h := range m.handovers {
			b.WriteString("  " + truncate(h, m.width-2) + "\n")
		}
	}
	b.WriteString("\n")
	if m.warnings > 0 {
		addf(&b, "%s\n", t.Warn.Render(fmt.Sprintf("%d %s", m.warnings, plural(m.warnings, "warning", "warnings"))))
	}
	switch {
	case m.done:
		b.WriteString(t.Label.Render(fmt.Sprintf("Run ended: %s (exit %d).", exitMeaning(m.code), m.code)) + "\n")
	case m.cancelling:
		b.WriteString(t.Warn.Render("Cancelling: the current step finishes first, then the run stops.") + "\n")
	default:
		b.WriteString(t.Dim.Render("Press ctrl+c to cancel after the current step.") + "\n")
	}
	return tea.NewView(b.String())
}
