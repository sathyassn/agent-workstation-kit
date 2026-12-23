package ui

import (
	"context"
	"io"
	"sync"

	tea "charm.land/bubbletea/v2"
)

// Canceller is how a view asks the engine to stop a run. The engine lets the
// current step finish and then cancels it at the end of its grace period
// (SPC-001 "Cancellation").
type Canceller interface {
	RequestCancel()
}

// CancelOnce turns any number of cancel requests, from SIGINT, SIGTERM or the
// UI, into exactly one call of its function.
type CancelOnce struct {
	once sync.Once
	fn   func()
	sent chan struct{}
}

// NewCancelOnce returns a CancelOnce that calls fn on the first request only.
func NewCancelOnce(fn func()) *CancelOnce {
	return &CancelOnce{fn: fn, sent: make(chan struct{})}
}

// RequestCancel calls the function on the first request and ignores the rest.
func (c *CancelOnce) RequestCancel() {
	c.once.Do(func() {
		if c.fn != nil {
			c.fn()
		}
		close(c.sent)
	})
}

// Requested is closed once the cancel request has been sent.
func (c *CancelOnce) Requested() <-chan struct{} { return c.sent }

// ProgramOptions configure a terminal UI program.
type ProgramOptions struct {
	// Context stops the program when it is done.
	Context context.Context
	// Input and Output default to the process's terminal when nil.
	Input  io.Reader
	Output io.Writer
	// Width and Height set the initial window size when both are positive.
	Width, Height int
}

// NewProgram builds a Bubble Tea program for one view. Bubble Tea's own
// signal handler is always off: the command layer owns SIGINT and SIGTERM and
// turns them into the same single cancel request a view sends.
func NewProgram(m tea.Model, opts ProgramOptions) *tea.Program {
	options := []tea.ProgramOption{tea.WithoutSignalHandler()}
	if opts.Context != nil {
		options = append(options, tea.WithContext(opts.Context))
	}
	if opts.Input != nil {
		options = append(options, tea.WithInput(opts.Input))
	}
	if opts.Output != nil {
		options = append(options, tea.WithOutput(opts.Output))
	}
	if opts.Width > 0 && opts.Height > 0 {
		options = append(options, tea.WithWindowSize(opts.Width, opts.Height))
	}
	return tea.NewProgram(m, options...)
}

// DefaultWidth is the width a view renders at before the first window size.
const DefaultWidth = 80

// StaticModel shows one rendered view, re-rendered at each window width,
// until the person presses q, enter, esc or ctrl+c.
type StaticModel struct {
	render func(width int) string
	width  int
}

// NewStaticModel returns a model that shows render's output.
func NewStaticModel(render func(width int) string) StaticModel {
	return StaticModel{render: render, width: DefaultWidth}
}

// Init implements tea.Model.
func (m StaticModel) Init() tea.Cmd { return nil }

// Update implements tea.Model.
func (m StaticModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if msg.Width > 0 {
			m.width = msg.Width
		}
	case tea.KeyPressMsg:
		switch msg.String() {
		case keyNameQuit, keyNameEnter, keyNameEsc, keyNameCtrlC:
			return m, tea.Quit
		}
	}
	return m, nil
}

// View implements tea.Model.
func (m StaticModel) View() tea.View { return tea.NewView(m.render(m.width)) }

// Key names as Bubble Tea reports them.
const (
	keyNameEnter     = "enter"
	keyNameEsc       = "esc"
	keyNameCtrlC     = "ctrl+c"
	keyNameBackspace = "backspace"
	keyNameQuit      = "q"
)
