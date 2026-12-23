package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Sentinel errors. They are never reassigned.
var (
	// ErrInvalidOptions reports a Frontend constructed with invalid or missing options.
	ErrInvalidOptions = errors.New("invalid ui options")
	// ErrPromptsDisabled reports a prompt or confirmation attempted in a non-interactive mode.
	ErrPromptsDisabled = errors.New("interactive prompts are disabled in this output mode")
	// ErrResultAlreadyWritten reports a second JSON result written to standard output in one run.
	ErrResultAlreadyWritten = errors.New("json result already written to standard output")
)

// PromptRequest describes one text or secret input prompt for interactive modes.
type PromptRequest struct {
	Label   string
	Default string
	Secret  bool
	Why     string
	Risk    string
	Undo    string
}

// ConfirmRequest describes one yes/no confirmation for interactive modes.
type ConfirmRequest struct {
	Label   string
	Default bool
	Why     string
	Risk    string
}

// Frontend renders typed engine events and contract results for one output mode.
// Plain and JSON front ends never prompt, never emit colour or animation, and
// never copy tool output (contract.EventOutput) to standard output or standard error.
type Frontend interface {
	Mode() Mode
	Profile() Profile
	RenderDescribe(d contract.Description) error
	RenderPlan(p contract.Plan) error
	RenderNext(n contract.Next) error
	RenderStatus(s contract.Status) error
	RenderExplain(e contract.Explain) error
	RenderHandover(h contract.Handover) error
	RenderFailure(f contract.Failure) error
	RenderError(e contract.CLIError) error
	RenderEvent(e contract.Event) error
	Prompt(ctx context.Context, req PromptRequest) (string, error)
	Confirm(ctx context.Context, req ConfirmRequest) (bool, error)
}

// Options configures a Frontend.
type Options struct {
	Profile Profile
	Stdout  io.Writer
	Stderr  io.Writer
	Verbose bool
	Quiet   bool
	// ProgramName prefixes plain error lines; empty uses DefaultProgramName.
	ProgramName string
	// TUIFactory optionally constructs the interactive terminal UI when
	// Profile.Mode is ModeTUI. When nil, ModeTUI falls back to the plain front end.
	TUIFactory func(Options) (Frontend, error)
}

func validateOptions(opts Options) (Options, error) {
	if !opts.Profile.Mode.Valid() {
		return Options{}, fmt.Errorf("%w: invalid output mode %q", ErrInvalidOptions, opts.Profile.Mode)
	}
	if opts.Stdout == nil {
		return Options{}, fmt.Errorf("%w: Stdout is nil", ErrInvalidOptions)
	}
	if opts.Stderr == nil {
		return Options{}, fmt.Errorf("%w: Stderr is nil", ErrInvalidOptions)
	}
	if opts.Verbose && opts.Quiet {
		return Options{}, fmt.Errorf("%w: Verbose and Quiet are mutually exclusive", ErrInvalidOptions)
	}
	if opts.ProgramName == "" {
		opts.ProgramName = DefaultProgramName
	}
	return opts, nil
}

// New constructs the Frontend matching opts.Profile.Mode.
func New(opts Options) (Frontend, error) {
	opts, err := validateOptions(opts)
	if err != nil {
		return nil, err
	}
	switch opts.Profile.Mode {
	case ModeJSON:
		return NewJSON(opts)
	case ModePlain:
		return NewPlain(opts)
	case ModeTUI:
		if opts.TUIFactory != nil {
			return opts.TUIFactory(opts)
		}
		return NewPlain(opts)
	default:
		return nil, fmt.Errorf("%w: unsupported mode %q", ErrInvalidOptions, opts.Profile.Mode)
	}
}

// EventSink adapts a Frontend to contract.Sink. Deliver is safe for concurrent
// use and retains the first rendering error for Err.
type EventSink struct {
	fe  Frontend
	mu  sync.Mutex
	err error
}

// NewEventSink returns an EventSink that forwards delivered events to fe.
func NewEventSink(fe Frontend) *EventSink {
	return &EventSink{fe: fe}
}

// Deliver renders e through the wrapped Frontend, recording the first error.
func (s *EventSink) Deliver(e contract.Event) {
	if s == nil || s.fe == nil {
		return
	}
	if err := s.fe.RenderEvent(e); err != nil {
		s.mu.Lock()
		if s.err == nil {
			s.err = err
		}
		s.mu.Unlock()
	}
}

// Err returns the first rendering error observed by Deliver, or nil.
func (s *EventSink) Err() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// ConsumeEvents drains ch into fe.RenderEvent until ch is closed or ctx ends.
// It returns the first rendering error or ctx.Err() if cancelled before ch closes.
func ConsumeEvents(ctx context.Context, fe Frontend, ch <-chan contract.Event) error {
	if fe == nil {
		return fmt.Errorf("%w: Frontend is nil", ErrInvalidOptions)
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("consume ui events: %w", ctx.Err())
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			if err := fe.RenderEvent(ev); err != nil {
				return fmt.Errorf("render ui event: %w", err)
			}
		}
	}
}
