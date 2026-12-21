package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	schemaVersionV1 = 1
	rawJSONNull     = "null"
)

// JSONFrontend writes one versioned JSON result document to standard output
// and JSON-line events (event.schema.json) to standard error (SPC-001 "Output").
// Tool output (contract.EventOutput) is never written to either stream.
type JSONFrontend struct {
	profile Profile
	stdout  io.Writer
	stderr  io.Writer
	quiet   bool

	mu            sync.Mutex
	resultWritten bool
}

// NewJSON constructs a JSONFrontend for opts.
func NewJSON(opts Options) (*JSONFrontend, error) {
	if opts.Profile.Mode == "" {
		opts.Profile = ResolveProfile(ModeInput{JSON: true})
	}
	opts, err := validateOptions(opts)
	if err != nil {
		return nil, err
	}
	return &JSONFrontend{
		profile: opts.Profile,
		stdout:  opts.Stdout,
		stderr:  opts.Stderr,
		quiet:   opts.Quiet,
	}, nil
}

// Mode returns ModeJSON.
func (*JSONFrontend) Mode() Mode { return ModeJSON }

// Profile returns the resolved Profile for this front end.
func (f *JSONFrontend) Profile() Profile { return f.profile }

type versionedDescribe struct {
	SchemaVersion int `json:"schema_version"`
	contract.Description
}

type versionedPlan struct {
	SchemaVersion int `json:"schema_version"`
	contract.Plan
}

type versionedStatus struct {
	SchemaVersion int `json:"schema_version"`
	contract.Status
}

type versionedEvent struct {
	SchemaVersion int `json:"schema_version"`
	contract.Event
}

// RenderDescribe writes d as a versioned describe.schema.json document on stdout.
func (f *JSONFrontend) RenderDescribe(d contract.Description) error {
	if d.DependsOn == nil {
		d.DependsOn = []contract.UnitID{}
	}
	if d.Capabilities == nil {
		d.Capabilities = []contract.Capability{}
	}
	if d.OwnedPaths == nil {
		d.OwnedPaths = []string{}
	}
	if d.OwnedStateKeys == nil {
		d.OwnedStateKeys = []contract.StateKey{}
	}
	if d.Irreversible == nil {
		d.Irreversible = []string{}
	}
	if d.DeclaredEnv == nil {
		d.DeclaredEnv = []string{}
	}
	return f.writeResult(versionedDescribe{SchemaVersion: schemaVersionV1, Description: d})
}

// RenderPlan writes p as a versioned plan.schema.json document on stdout.
func (f *JSONFrontend) RenderPlan(p contract.Plan) error {
	if p.Changes == nil {
		p.Changes = []contract.Change{}
	}
	if p.NonDefaults == nil {
		p.NonDefaults = []contract.ConfigKey{}
	}
	if p.BlockedBy == nil {
		p.BlockedBy = []string{}
	}
	if p.CannotUndo == nil {
		p.CannotUndo = []string{}
	}
	return f.writeResult(versionedPlan{SchemaVersion: schemaVersionV1, Plan: p})
}

// RenderNext writes n as a versioned next.schema.json document on stdout.
func (f *JSONFrontend) RenderNext(n contract.Next) error {
	if n.SchemaVersion == 0 {
		n.SchemaVersion = schemaVersionV1
	}
	if n.PreviewArgv == nil {
		n.PreviewArgv = []string{}
	}
	if n.ApplyArgv == nil {
		n.ApplyArgv = []string{}
	}
	if n.BlockedBy == nil {
		n.BlockedBy = []string{}
	}
	if n.Handover != nil {
		ho := normaliseHandover(*n.Handover)
		n.Handover = &ho
	}
	if n.Probe != nil && n.Probe.Argv == nil {
		p := *n.Probe
		p.Argv = []string{}
		n.Probe = &p
	}
	return f.writeResult(n)
}

// RenderStatus writes s as a versioned status.schema.json document on stdout.
func (f *JSONFrontend) RenderStatus(s contract.Status) error {
	if s.Drift == nil {
		s.Drift = []string{}
	}
	if s.LastReceipt != nil && s.LastReceipt.Changes == nil {
		r := *s.LastReceipt
		r.Changes = []contract.AppliedChange{}
		s.LastReceipt = &r
	}
	return f.writeResult(versionedStatus{SchemaVersion: schemaVersionV1, Status: s})
}

// RenderExplain writes e as a versioned explain.schema.json document on stdout.
func (f *JSONFrontend) RenderExplain(e contract.Explain) error {
	if e.SchemaVersion == 0 {
		e.SchemaVersion = schemaVersionV1
	}
	if e.Options == nil {
		e.Options = []string{}
	}
	if e.Sources == nil {
		e.Sources = []contract.ExplainSource{}
	}
	if len(e.Default) == 0 {
		e.Default = json.RawMessage(rawJSONNull)
	}
	return f.writeResult(e)
}

// RenderHandover writes h as a versioned handover.schema.json document on stdout.
func (f *JSONFrontend) RenderHandover(h contract.Handover) error {
	return f.writeResult(normaliseHandover(h))
}

// RenderFailure writes fl as a versioned failure.schema.json document on stdout.
func (f *JSONFrontend) RenderFailure(fl contract.Failure) error {
	if fl.SchemaVersion == 0 {
		fl.SchemaVersion = schemaVersionV1
	}
	return f.writeResult(fl)
}

// RenderError writes e as a versioned error.schema.json document on stdout.
func (f *JSONFrontend) RenderError(e contract.CLIError) error {
	if e.SchemaVersion == 0 {
		e.SchemaVersion = schemaVersionV1
	}
	return f.writeResult(e)
}

// RenderEvent writes e as one JSON line (event.schema.json) on stderr.
// Tool output (contract.EventOutput) is always suppressed so it stays in the
// run log only. Events are also suppressed when Quiet is enabled.
func (f *JSONFrontend) RenderEvent(e contract.Event) error {
	if e.Kind == contract.EventOutput || f.quiet {
		return nil
	}
	e.Text = sanitizePlain(e.Text)
	if e.Data == nil {
		e.Data = map[contract.DataKey]string{}
	}
	raw, err := encodeJSONLine(versionedEvent{SchemaVersion: schemaVersionV1, Event: e})
	if err != nil {
		return fmt.Errorf("encode json event: %w", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.stderr.Write(raw); err != nil {
		return fmt.Errorf("write json event: %w", err)
	}
	return nil
}

// Prompt always fails with ErrPromptsDisabled in JSON mode.
func (*JSONFrontend) Prompt(_ context.Context, _ PromptRequest) (string, error) {
	return "", ErrPromptsDisabled
}

// Confirm always fails with ErrPromptsDisabled in JSON mode.
func (*JSONFrontend) Confirm(_ context.Context, _ ConfirmRequest) (bool, error) {
	return false, ErrPromptsDisabled
}

func (f *JSONFrontend) writeResult(v any) error {
	raw, err := encodeJSONLine(v)
	if err != nil {
		return fmt.Errorf("encode json result: %w", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resultWritten {
		return ErrResultAlreadyWritten
	}
	if _, err := f.stdout.Write(raw); err != nil {
		return fmt.Errorf("write json result: %w", err)
	}
	f.resultWritten = true
	return nil
}

func normaliseHandover(h contract.Handover) contract.Handover {
	if h.SchemaVersion == 0 {
		h.SchemaVersion = schemaVersionV1
	}
	if h.Command.Argv == nil {
		h.Command.Argv = []string{}
	}
	if h.Verify.Argv == nil {
		h.Verify.Argv = []string{}
	}
	if h.Probe != nil && h.Probe.Argv == nil {
		p := *h.Probe
		p.Argv = []string{}
		h.Probe = &p
	}
	return h
}

func encodeJSONLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("marshal json: %w", err)
	}
	return buf.Bytes(), nil
}
