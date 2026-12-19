package ui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
)

// maskRune is drawn for each character of a secret as it is typed.
const maskRune = '*'

// redacted is what a SecretPrompt prints when formatted with fmt.
const redacted = "[redacted]"

// SecretPrompt asks for one secret value. The view shows only a mask, and
// formatting the model with fmt never prints the value.
type SecretPrompt struct {
	theme     Theme
	label     string
	value     []rune
	submitted bool
	cancelled bool
}

// NewSecretPrompt returns a prompt for the secret named by label.
func NewSecretPrompt(t Theme, label string) SecretPrompt {
	return SecretPrompt{theme: t, label: label}
}

// Value returns the secret and whether the person submitted it.
func (m SecretPrompt) Value() (string, bool) {
	if !m.submitted {
		return "", false
	}
	return string(m.value), true
}

// Cancelled reports whether the person left without submitting.
func (m SecretPrompt) Cancelled() bool { return m.cancelled }

// String implements fmt.Stringer without the secret.
func (m SecretPrompt) String() string { return "SecretPrompt(" + m.label + ", " + redacted + ")" }

// GoString implements fmt.GoStringer without the secret.
func (m SecretPrompt) GoString() string { return m.String() }

// Init implements tea.Model.
func (m SecretPrompt) Init() tea.Cmd { return nil }

// Update implements tea.Model.
func (m SecretPrompt) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.submitted || m.cancelled {
		return m, nil
	}
	switch msg := msg.(type) {
	case tea.PasteMsg:
		m.value = append(m.value, []rune(strings.TrimRight(msg.Content, "\r\n"))...)
	case tea.KeyPressMsg:
		switch msg.String() {
		case keyNameEnter:
			m.submitted = true
			return m, tea.Quit
		case keyNameEsc, keyNameCtrlC:
			m.cancelled = true
			m.value = nil
			return m, tea.Quit
		case keyNameBackspace:
			if len(m.value) > 0 {
				m.value = m.value[:len(m.value)-1]
			}
		default:
			if msg.Text != "" {
				m.value = append(m.value, []rune(msg.Text)...)
			}
		}
	}
	return m, nil
}

// View implements tea.Model. It shows one mask character per typed character
// and never the value itself.
func (m SecretPrompt) View() tea.View {
	t := m.theme
	var b strings.Builder
	b.WriteString(t.Title.Render(m.label) + "\n")
	b.WriteString("> " + strings.Repeat(string(maskRune), len(m.value)) + "\n")
	b.WriteString(t.Dim.Render("Input is hidden. Press enter to submit, esc to cancel.") + "\n")
	return tea.NewView(b.String())
}
