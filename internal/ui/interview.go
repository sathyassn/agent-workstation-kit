package ui

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"

	"github.com/sathyassn/agent-workstation-kit/internal/schema"
)

// Interview display strings.
const (
	// SecretMask is the character Huh's password echo shows for each typed
	// secret rune.
	SecretMask = '*'
	// RedactedSecret stands in for a secret answer in any displayed or logged
	// copy of the answers.
	RedactedSecret = "[REDACTED]"

	quickHeading  = "Quick setup"
	customHeading = "Custom setup"
	labelWhy      = "Why"
	labelRisk     = "Risk"
	labelUndo     = "Undo"
	labelDefault  = "Default"
	noteNone      = "none recorded"
	defaultWidth  = 80
)

// Errors returned by the interview shell. They must never be reassigned.
var (
	// ErrInterviewMode marks an unknown interview mode.
	ErrInterviewMode = errors.New("unknown interview mode")
	// ErrInterviewEmpty marks a question set with nothing to ask in the mode.
	ErrInterviewEmpty = errors.New("no questions to ask in this mode")
	// ErrInterviewOpen marks a read of the answers before the form completed.
	ErrInterviewOpen = errors.New("interview not completed")
	// ErrInterviewAborted marks a read of the answers after the person quit.
	ErrInterviewAborted = errors.New("interview aborted")
)

// InterviewOptions configures the interview shell.
type InterviewOptions struct {
	Mode schema.InterviewMode
	// Width is the form width in cells; zero uses 80.
	Width int
	// NoColour selects a monochrome Huh theme and strips ANSI colour sequences
	// for terminals without colour.
	NoColour bool
}

var ansiSGRRe = regexp.MustCompile(`\x1b\[([0-9;:]*)m`)

// Interview is the Bubble Tea model for the interview: a Huh form of grouped
// questions with inline validation, and a why, risk and undo panel for the
// focused question. It renders any question set it is given; the questions
// themselves come from the caller.
type Interview struct {
	mode      schema.InterviewMode
	form      *huh.Form
	questions map[string]schema.Question
	order     []string
	asked     map[string]bool
	text      map[string]*string
	flags     map[string]*bool
	width     int
	noColour  bool
}

// NewInterview builds the shell for set in the given mode. Quick mode asks
// only questions marked Quick and keeps every other default; custom mode asks
// every question. Groups with nothing to ask are left out. Quick mode refuses
// a set whose skipped questions have an invalid effective default.
func NewInterview(set schema.QuestionSet, opts InterviewOptions) (*Interview, error) {
	if !schema.ValidMode(opts.Mode) {
		return nil, fmt.Errorf("%w: %q", ErrInterviewMode, opts.Mode)
	}
	if err := set.Validate(); err != nil {
		return nil, fmt.Errorf("interview: %w", err)
	}
	m := &Interview{
		mode:      opts.Mode,
		questions: map[string]schema.Question{},
		asked:     map[string]bool{},
		text:      map[string]*string{},
		flags:     map[string]*bool{},
		width:     opts.Width,
		noColour:  opts.NoColour,
	}
	if m.width <= 0 {
		m.width = defaultWidth
	}
	var groups []*huh.Group
	for _, g := range set.Groups {
		var fields []huh.Field
		for _, q := range g.Questions {
			m.questions[q.ID] = q
			m.order = append(m.order, q.ID)
			if !q.Asked(opts.Mode) {
				if err := q.CheckAnswer(q.DefaultValue()); err != nil {
					return nil, fmt.Errorf("interview: %w: skipped question %q has invalid default: %w",
						schema.ErrQuestionSet, q.ID, err)
				}
				continue
			}
			m.asked[q.ID] = true
			fields = append(fields, m.field(q))
		}
		if len(fields) > 0 {
			groups = append(groups, huh.NewGroup(fields...).Title(g.Title))
		}
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrInterviewEmpty, opts.Mode)
	}
	theme := huh.ThemeFunc(huh.ThemeCharm)
	if opts.NoColour {
		theme = huh.ThemeFunc(noColourTheme)
	}
	m.form = huh.NewForm(groups...).
		WithTheme(theme).
		WithWidth(m.width).
		WithShowErrors(true).
		WithShowHelp(true)
	m.form.SubmitCmd = tea.Quit
	m.form.CancelCmd = tea.Quit
	return m, nil
}

func (m *Interview) field(q schema.Question) huh.Field {
	check := q.CheckAnswer
	switch q.Kind {
	case schema.KindSelect:
		v := q.DefaultValue()
		m.text[q.ID] = &v
		opts := make([]huh.Option[string], 0, len(q.Options))
		for _, o := range q.Options {
			label := o.Label
			if label == "" {
				label = o.Value
			}
			opts = append(opts, huh.NewOption(label, o.Value))
		}
		return huh.NewSelect[string]().Key(q.ID).Title(q.Title).
			Options(opts...).Value(&v).Validate(check)
	case schema.KindConfirm:
		b := q.DefaultValue() == schema.ConfirmYes
		m.flags[q.ID] = &b
		return huh.NewConfirm().Key(q.ID).Title(q.Title).Value(&b).
			Validate(func(v bool) error { return check(confirmValue(v)) })
	case schema.KindSecret:
		v := ""
		m.text[q.ID] = &v
		return huh.NewInput().Key(q.ID).Title(q.Title).Value(&v).
			EchoMode(huh.EchoModePassword).
			Validate(func(s string) error { return secretCheck(q, s) })
	case schema.KindText:
	}
	v := q.DefaultValue()
	m.text[q.ID] = &v
	return huh.NewInput().Key(q.ID).Title(q.Title).Value(&v).
		Placeholder(v).Validate(check)
}

// secretCheck validates a secret and returns a message that never quotes it.
func secretCheck(q schema.Question, s string) error {
	if err := q.CheckAnswer(s); err != nil {
		return fmt.Errorf("%s is required", q.Title)
	}
	return nil
}

func confirmValue(b bool) string {
	if b {
		return schema.ConfirmYes
	}
	return schema.ConfirmNo
}

// Init starts the form.
func (m *Interview) Init() tea.Cmd { return m.form.Init() }

// Update forwards messages to the form.
func (m *Interview) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.form.Update(msg)
	if f, ok := next.(*huh.Form); ok {
		m.form = f
	}
	return m, cmd
}

// View renders the heading, the form and the panel for the focused question.
func (m *Interview) View() tea.View {
	return tea.NewView(m.Render())
}

// Render returns the current frame as a string.
func (m *Interview) Render() string {
	if m.form.State != huh.StateNormal {
		return ""
	}
	parts := []string{m.heading(), m.form.View()}
	if f := m.form.GetFocusedField(); f != nil {
		if q, ok := m.questions[f.GetKey()]; ok {
			parts = append(parts, m.Panel(q))
		}
	}
	out := strings.Join(parts, "\n")
	if m.noColour {
		return stripANSIColour(out)
	}
	return out
}

func (m *Interview) heading() string {
	if m.mode == schema.InterviewQuick {
		kept := len(m.order) - len(m.asked)
		return fmt.Sprintf("%s: %d questions; %d more keep their defaults",
			quickHeading, len(m.asked), kept)
	}
	return fmt.Sprintf("%s: %d questions", customHeading, len(m.asked))
}

// Panel renders the why, risk and undo panel for q. A secret's default is
// never shown, because a secret has none.
func (m *Interview) Panel(q schema.Question) string {
	note := func(s string) string {
		if strings.TrimSpace(s) == "" {
			return noteNone
		}
		return s
	}
	lines := []string{
		labelWhy + ":  " + note(q.Why),
		labelRisk + ": " + note(q.Risk),
		labelUndo + ": " + note(q.Undo),
	}
	if def := q.DefaultValue(); q.Kind != schema.KindSecret && def != "" {
		lines = append(lines, labelDefault+": "+def)
	}
	style := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).Padding(0, 1).Width(m.width)
	return style.Render(strings.Join(lines, "\n"))
}

// Completed reports whether the person submitted every group.
func (m *Interview) Completed() bool { return m.form.State == huh.StateCompleted }

// Aborted reports whether the person quit the form.
func (m *Interview) Aborted() bool { return m.form.State == huh.StateAborted }

// Answers returns every question's value by ID once the form completed:
// what was entered for asked questions and the default for the rest. It
// contains secrets in clear; display it only through RedactedAnswers.
func (m *Interview) Answers() (map[string]string, error) {
	switch m.form.State {
	case huh.StateAborted:
		return nil, ErrInterviewAborted
	case huh.StateNormal:
		return nil, ErrInterviewOpen
	case huh.StateCompleted:
	}
	out := make(map[string]string, len(m.order))
	for _, id := range m.order {
		q := m.questions[id]
		switch {
		case !m.asked[id]:
			out[id] = q.DefaultValue()
		case q.Kind == schema.KindConfirm:
			out[id] = confirmValue(*m.flags[id])
		default:
			out[id] = *m.text[id]
		}
	}
	return out, nil
}

// RedactedAnswers is Answers with every non-empty secret replaced by
// RedactedSecret, for display and logs.
func (m *Interview) RedactedAnswers() (map[string]string, error) {
	out, err := m.Answers()
	if err != nil {
		return nil, err
	}
	for id, v := range out {
		if m.questions[id].Kind == schema.KindSecret && v != "" {
			out[id] = RedactedSecret
		}
	}
	return out, nil
}

// noColourTheme returns a monochrome Huh theme derived from huh.ThemeBase with
// all foreground, background, border and help colours removed.
func noColourTheme(isDark bool) *huh.Styles {
	t := huh.ThemeBase(isDark)
	t.Form.Base = stripStyleColour(t.Form.Base)
	t.Group.Base = stripStyleColour(t.Group.Base)
	t.Group.Title = stripStyleColour(t.Group.Title)
	t.Group.Description = stripStyleColour(t.Group.Description)
	t.FieldSeparator = stripStyleColour(t.FieldSeparator)
	stripFieldColours(&t.Focused)
	stripFieldColours(&t.Blurred)
	t.Focused.FocusedButton = t.Focused.FocusedButton.Reverse(true)
	t.Blurred.FocusedButton = t.Blurred.FocusedButton.Reverse(true)
	t.Help.Ellipsis = stripStyleColour(t.Help.Ellipsis)
	t.Help.ShortKey = stripStyleColour(t.Help.ShortKey)
	t.Help.ShortDesc = stripStyleColour(t.Help.ShortDesc)
	t.Help.ShortSeparator = stripStyleColour(t.Help.ShortSeparator)
	t.Help.FullKey = stripStyleColour(t.Help.FullKey)
	t.Help.FullDesc = stripStyleColour(t.Help.FullDesc)
	t.Help.FullSeparator = stripStyleColour(t.Help.FullSeparator)
	return t
}

func stripFieldColours(f *huh.FieldStyles) {
	f.Base = stripStyleColour(f.Base)
	f.Title = stripStyleColour(f.Title)
	f.Description = stripStyleColour(f.Description)
	f.ErrorIndicator = stripStyleColour(f.ErrorIndicator)
	f.ErrorMessage = stripStyleColour(f.ErrorMessage)
	f.SelectSelector = stripStyleColour(f.SelectSelector)
	f.Option = stripStyleColour(f.Option)
	f.NextIndicator = stripStyleColour(f.NextIndicator)
	f.PrevIndicator = stripStyleColour(f.PrevIndicator)
	f.Directory = stripStyleColour(f.Directory)
	f.File = stripStyleColour(f.File)
	f.MultiSelectSelector = stripStyleColour(f.MultiSelectSelector)
	f.SelectedOption = stripStyleColour(f.SelectedOption)
	f.SelectedPrefix = stripStyleColour(f.SelectedPrefix)
	f.UnselectedOption = stripStyleColour(f.UnselectedOption)
	f.UnselectedPrefix = stripStyleColour(f.UnselectedPrefix)
	f.TextInput.Cursor = stripStyleColour(f.TextInput.Cursor)
	f.TextInput.CursorText = stripStyleColour(f.TextInput.CursorText)
	f.TextInput.Placeholder = stripStyleColour(f.TextInput.Placeholder)
	f.TextInput.Prompt = stripStyleColour(f.TextInput.Prompt)
	f.TextInput.Text = stripStyleColour(f.TextInput.Text)
	f.FocusedButton = stripStyleColour(f.FocusedButton)
	f.BlurredButton = stripStyleColour(f.BlurredButton)
	f.Card = stripStyleColour(f.Card)
	f.NoteTitle = stripStyleColour(f.NoteTitle)
	f.Next = stripStyleColour(f.Next)
}

func stripStyleColour(s lipgloss.Style) lipgloss.Style {
	return s.
		UnsetForeground().
		UnsetBackground().
		UnsetBorderForeground().
		UnsetBorderForegroundBlend().
		UnsetBorderBackground().
		UnsetMarginBackground()
}

// stripANSIColour removes ANSI SGR foreground, background and underline colour
// parameters while keeping non-colour attributes such as reverse video and
// reset. This also strips default blurred textinput colours that Huh v2 does
// not override from its theme.
func stripANSIColour(s string) string {
	return ansiSGRRe.ReplaceAllStringFunc(s, func(seq string) string {
		params := seq[2 : len(seq)-1]
		if params == "" {
			return seq
		}
		parts := strings.Split(params, ";")
		kept := make([]string, 0, len(parts))
		dropped := false
		for i := 0; i < len(parts); i++ {
			part := parts[i]
			head, _, hasColon := strings.Cut(part, ":")
			code, err := strconv.Atoi(head)
			if err != nil {
				kept = append(kept, part)
				continue
			}
			switch {
			case code == 38 || code == 48 || code == 58:
				dropped = true
				if !hasColon && i+1 < len(parts) {
					switch parts[i+1] {
					case "5":
						i = min(i+2, len(parts)-1)
					case "2":
						i = min(i+4, len(parts)-1)
					}
				}
			case (code >= 30 && code <= 39) || (code >= 40 && code <= 49) ||
				code == 59 || (code >= 90 && code <= 97) || (code >= 100 && code <= 107):
				dropped = true
			default:
				kept = append(kept, part)
			}
		}
		if !dropped {
			return seq
		}
		if len(kept) == 0 {
			return ""
		}
		return "\x1b[" + strings.Join(kept, ";") + "m"
	})
}
