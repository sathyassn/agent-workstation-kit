package ui

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	labelNone    = "none"
	labelPending = "pending"
	listSep      = ", "
)

// PlainFrontend writes plain, deterministic lines with no colour, no animation
// and no prompts (SPC-001 "Output"). Tool output (contract.EventOutput) is
// never copied to standard output or standard error.
type PlainFrontend struct {
	profile     Profile
	stdout      io.Writer
	stderr      io.Writer
	verbose     bool
	quiet       bool
	programName string

	mu sync.Mutex
}

// NewPlain constructs a PlainFrontend for opts. Its recorded Profile is
// normalised to ModePlain with plain accessibility constraints while
// preserving terminal width geometry.
func NewPlain(opts Options) (*PlainFrontend, error) {
	if opts.Profile.Mode == "" {
		opts.Profile = ResolveProfile(ModeInput{Plain: true})
	}
	opts, err := validateOptions(opts)
	if err != nil {
		return nil, err
	}
	return &PlainFrontend{
		profile:     plainProfile(opts.Profile),
		stdout:      opts.Stdout,
		stderr:      opts.Stderr,
		verbose:     opts.Verbose,
		quiet:       opts.Quiet,
		programName: opts.ProgramName,
	}, nil
}

// Mode returns ModePlain.
func (*PlainFrontend) Mode() Mode { return ModePlain }

// Profile returns the resolved Profile for this front end.
func (f *PlainFrontend) Profile() Profile { return f.profile }

// RenderDescribe writes a plain unit description block to stdout.
func (f *PlainFrontend) RenderDescribe(d contract.Description) error {
	var b bytes.Buffer
	appendf(&b, "DESCRIBE %s\n", sanitizePlain(d.Unit.String()))
	appendf(&b, "  Scope:            %s\n", sanitizePlain(d.Scope.String()))
	appendf(&b, "  Depends on:       %s\n", joinUnits(d.DependsOn))
	appendf(&b, "  Capabilities:     %s\n", joinCapabilities(d.Capabilities))
	appendf(&b, "  Owned paths:      %s\n", joinPlainList(d.OwnedPaths))
	appendf(&b, "  Owned state keys: %s\n", joinStateKeys(d.OwnedStateKeys))
	appendf(&b, "  Irreversible:     %s\n", joinPlainList(d.Irreversible))
	appendf(&b, "  Declared env:     %s\n", joinPlainList(d.DeclaredEnv))
	return f.writeStdout(b.Bytes())
}

// RenderPlan writes a plain plan summary to stdout.
func (f *PlainFrontend) RenderPlan(p contract.Plan) error {
	var b bytes.Buffer
	appendf(&b, "PLAN %s (%s)\n", sanitizePlain(p.Unit.String()), sanitizePlain(string(p.ID)))
	appendf(&b, "  Digest:       %s\n", sanitizePlain(string(p.Digest)))
	outcome := labelPending
	if p.Outcome != nil {
		outcome = sanitizePlain(p.Outcome.String())
	}
	appendf(&b, "  Outcome:      %s\n", outcome)
	if len(p.NonDefaults) > 0 {
		appendf(&b, "  Non-defaults: %s\n", joinConfigKeys(p.NonDefaults))
	}
	if len(p.BlockedBy) > 0 {
		appendf(&b, "  Blocked by:   %s\n", joinPlainList(p.BlockedBy))
	}
	if len(p.CannotUndo) > 0 {
		appendf(&b, "  Cannot undo:  %s\n", joinPlainList(p.CannotUndo))
	}
	if len(p.Changes) == 0 {
		b.WriteString("  Changes:      " + labelNone + "\n")
	} else {
		b.WriteString("  Changes:\n")
		for _, ch := range p.Changes {
			appendf(&b, "    - %s %s (risk: %s)", sanitizePlain(string(ch.Action)), sanitizePlain(ch.Target), sanitizePlain(string(ch.Risk)))
			if f.verbose {
				if ch.Before != "" {
					appendf(&b, " before=%s", sanitizePlain(string(ch.Before)))
				}
				if ch.After != "" {
					appendf(&b, " after=%s", sanitizePlain(string(ch.After)))
				}
			}
			b.WriteByte('\n')
		}
	}
	return f.writeStdout(b.Bytes())
}

// RenderNext writes a plain conductor-next summary to stdout, including any
// embedded hand-over block.
func (f *PlainFrontend) RenderNext(n contract.Next) error {
	var b bytes.Buffer
	appendf(&b, "NEXT %s\n", sanitizePlain(string(n.RunID)))
	if n.Stage != nil {
		appendf(&b, "  Stage:      %s\n", sanitizePlain(n.Stage.String()))
	}
	if n.Unit != nil {
		appendf(&b, "  Unit:       %s\n", sanitizePlain(n.Unit.String()))
	}
	if n.Owner != nil {
		appendf(&b, "  Owner:      %s\n", sanitizePlain(*n.Owner))
	}
	appendf(&b, "  Root:       %t\n", n.Root)
	if n.Gate != nil {
		appendf(&b, "  Gate:       %s\n", sanitizePlain(*n.Gate))
	}
	outcome := labelPending
	if n.Outcome != nil {
		outcome = sanitizePlain(n.Outcome.String())
	}
	appendf(&b, "  Outcome:    %s\n", outcome)
	if len(n.PreviewArgv) > 0 {
		appendf(&b, "  Preview:    %s\n", joinArgv(n.PreviewArgv))
	}
	if len(n.ApplyArgv) > 0 {
		appendf(&b, "  Apply:      %s\n", joinArgv(n.ApplyArgv))
	}
	if n.Probe != nil && len(n.Probe.Argv) > 0 {
		appendf(&b, "  Probe:      %s\n", joinArgv(n.Probe.Argv))
	}
	if n.LogPath != nil {
		appendf(&b, "  Log:        %s\n", sanitizePlain(*n.LogPath))
	}
	if len(n.BlockedBy) > 0 {
		appendf(&b, "  Blocked by: %s\n", joinPlainList(n.BlockedBy))
	}
	if n.Handover != nil {
		b.WriteByte('\n')
		writeHandoverBlock(&b, *n.Handover)
	}
	return f.writeStdout(b.Bytes())
}

// RenderStatus writes a plain unit status block to stdout.
func (f *PlainFrontend) RenderStatus(s contract.Status) error {
	var b bytes.Buffer
	appendf(&b, "STATUS %s\n", sanitizePlain(s.Unit.String()))
	appendf(&b, "  Applied:  %t\n", s.Applied)
	if len(s.Drift) == 0 {
		b.WriteString("  Drift:    " + labelNone + "\n")
	} else {
		b.WriteString("  Drift:\n")
		for _, d := range s.Drift {
			appendf(&b, "    - %s\n", sanitizePlain(d))
		}
	}
	if s.LastReceipt == nil {
		b.WriteString("  Receipt:  " + labelNone + "\n")
	} else {
		r := s.LastReceipt
		changeWord := "changes"
		if len(r.Changes) == 1 {
			changeWord = "change"
		}
		appendf(&b, "  Receipt:  %s (%s, %s, %d %s)\n",
			sanitizePlain(string(r.RunID)),
			sanitizePlain(r.Outcome.String()),
			r.Time.UTC().Format(time.RFC3339),
			len(r.Changes),
			changeWord,
		)
		if f.verbose {
			appendf(&b, "  Digest:   %s\n", sanitizePlain(string(r.PlanDigest)))
			for _, ch := range r.Changes {
				appendf(&b, "    - %s %s", sanitizePlain(string(ch.Action)), sanitizePlain(ch.Target))
				if ch.Backup != "" {
					appendf(&b, " (backup: %s)", sanitizePlain(string(ch.Backup)))
				}
				b.WriteByte('\n')
			}
		}
	}
	return f.writeStdout(b.Bytes())
}

// RenderExplain writes a plain explanation block to stdout.
func (f *PlainFrontend) RenderExplain(e contract.Explain) error {
	var b bytes.Buffer
	appendf(&b, "EXPLAIN %s\n", sanitizePlain(e.Subject))
	appendf(&b, "  What:     %s\n", sanitizePlain(e.What))
	appendf(&b, "  Why:      %s\n", sanitizePlain(e.Why))
	appendf(&b, "  Options:  %s\n", joinPlainList(e.Options))
	def := rawJSONNull
	if len(e.Default) > 0 {
		def = sanitizePlain(string(e.Default))
	}
	appendf(&b, "  Default:  %s\n", def)
	appendf(&b, "  Risk:     %s\n", sanitizePlain(e.Risk))
	appendf(&b, "  Undo:     %s\n", sanitizePlain(e.Undo))
	appendf(&b, "  Manual:   %s\n", sanitizePlain(e.ManualEquivalent))
	if len(e.Sources) == 0 {
		b.WriteString("  Sources:  " + labelNone + "\n")
	} else {
		b.WriteString("  Sources:\n")
		for _, src := range e.Sources {
			appendf(&b, "    - %s (%s; verified %s)\n",
				sanitizePlain(src.URL),
				sanitizePlain(src.Purpose),
				sanitizePlain(src.LastVerified),
			)
		}
	}
	return f.writeStdout(b.Bytes())
}

// RenderHandover writes a plain HAND-OVER block (AGENTS.md section 6) to stdout.
func (f *PlainFrontend) RenderHandover(h contract.Handover) error {
	var b bytes.Buffer
	writeHandoverBlock(&b, h)
	return f.writeStdout(b.Bytes())
}

// RenderFailure writes a plain structured failure report to stderr.
func (f *PlainFrontend) RenderFailure(fl contract.Failure) error {
	var b bytes.Buffer
	appendf(&b, "FAILURE %s (%s)\n", sanitizePlain(fl.Unit.String()), sanitizePlain(fl.Step.String()))
	appendf(&b, "  Class:      %s\n", sanitizePlain(fl.ErrorClass))
	appendf(&b, "  Message:    %s\n", sanitizePlain(fl.Message))
	appendf(&b, "  Suggested:  %s\n", sanitizePlain(fl.Suggested))
	appendf(&b, "  Log:        %s\n", sanitizePlain(fl.Log))
	backup := labelNone
	if fl.Backup != nil && *fl.Backup != "" {
		backup = sanitizePlain(string(*fl.Backup))
	}
	appendf(&b, "  Backup:     %s\n", backup)
	return f.writeStderr(b.Bytes())
}

// RenderError writes a plain error to stderr. It keeps line breaks, because an
// error can list files, saved copies and commands.
func (f *PlainFrontend) RenderError(e contract.CLIError) error {
	msg := sanitizeLines(e.Message)
	if msg == "" {
		msg = sanitizePlain(e.Class)
	}
	line := f.programName + ": " + msg + "\n"
	return f.writeStderr([]byte(line))
}

// RenderEvent writes one plain event line to stderr. Tool output
// (contract.EventOutput) is always suppressed so it stays in the run log only.
// Events are also suppressed when Quiet is enabled.
func (f *PlainFrontend) RenderEvent(e contract.Event) error {
	if e.Kind == contract.EventOutput || f.quiet {
		return nil
	}
	var b bytes.Buffer
	appendf(&b, "[%s/%s] %s", sanitizePlain(e.Unit.String()), sanitizePlain(e.Step.String()), sanitizePlain(e.Kind.String()))
	text := sanitizePlain(e.Text)
	if text != "" {
		b.WriteString(": ")
		b.WriteString(text)
	}
	if f.verbose && len(e.Data) > 0 {
		for _, k := range contract.AllDataKeys() {
			if val, ok := e.Data[k]; ok {
				appendf(&b, " %s=%s", k.String(), sanitizePlain(val))
			}
		}
	}
	b.WriteByte('\n')
	return f.writeStderr(b.Bytes())
}

// Prompt always fails with ErrPromptsDisabled in plain mode.
func (*PlainFrontend) Prompt(_ context.Context, _ PromptRequest) (string, error) {
	return "", ErrPromptsDisabled
}

// Confirm always fails with ErrPromptsDisabled in plain mode.
func (*PlainFrontend) Confirm(_ context.Context, _ ConfirmRequest) (bool, error) {
	return false, ErrPromptsDisabled
}

func (f *PlainFrontend) writeStdout(data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.stdout.Write(data); err != nil {
		return fmt.Errorf("write plain stdout: %w", err)
	}
	return nil
}

func (f *PlainFrontend) writeStderr(data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.stderr.Write(data); err != nil {
		return fmt.Errorf("write plain stderr: %w", err)
	}
	return nil
}

func writeHandoverBlock(b *bytes.Buffer, h contract.Handover) {
	b.WriteString("HAND-OVER\n")
	appendf(b, "  Status:   %s\n", sanitizePlain(h.Status.String()))
	appendf(b, "  Machine:  %s\n", sanitizePlain(h.Machine))
	appendf(b, "  Account:  %s\n", sanitizePlain(h.Account))
	appendf(b, "  Step:     %s\n", sanitizePlain(h.Step))
	cmdDisplay := sanitizePlain(h.Command.Display)
	if cmdDisplay == "" {
		cmdDisplay = joinArgv(h.Command.Argv)
	}
	appendf(b, "  Command:  %s\n", cmdDisplay)
	appendf(b, "  Why:      %s\n", sanitizePlain(h.Why))
	appendf(b, "  Verify:   %s\n", joinArgv(h.Verify.Argv))
	if h.Undo != nil && *h.Undo != "" {
		appendf(b, "  Undo:     %s\n", sanitizePlain(*h.Undo))
	}
	if h.Probe != nil && len(h.Probe.Argv) > 0 {
		appendf(b, "  Probe:    %s\n", joinArgv(h.Probe.Argv))
	}
}

func appendf(b *bytes.Buffer, format string, args ...any) {
	b.Write(fmt.Appendf(nil, format, args...))
}

func joinArgv(argv []string) string {
	if len(argv) == 0 {
		return labelNone
	}
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = shellQuote(sanitizePlain(a))
	}
	return strings.Join(parts, " ")
}

// shellQuote formats s as one POSIX shell word, leaving safe bare words
// unquoted and single-quoting empty strings or arguments containing whitespace
// or shell metacharacters.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		if !isSafeShellByte(s[i]) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isSafeShellByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '.' || b == '/' || b == '-' ||
		b == ':' || b == '@' || b == '+' || b == ','
}

func joinPlainList(items []string) string {
	if len(items) == 0 {
		return labelNone
	}
	parts := make([]string, len(items))
	for i, item := range items {
		parts[i] = sanitizePlain(item)
	}
	return strings.Join(parts, listSep)
}

func joinUnits(items []contract.UnitID) string {
	if len(items) == 0 {
		return labelNone
	}
	parts := make([]string, len(items))
	for i, item := range items {
		parts[i] = sanitizePlain(item.String())
	}
	return strings.Join(parts, listSep)
}

func joinCapabilities(items []contract.Capability) string {
	if len(items) == 0 {
		return labelNone
	}
	parts := make([]string, len(items))
	for i, item := range items {
		parts[i] = sanitizePlain(string(item))
	}
	return strings.Join(parts, listSep)
}

func joinStateKeys(items []contract.StateKey) string {
	if len(items) == 0 {
		return labelNone
	}
	parts := make([]string, len(items))
	for i, item := range items {
		parts[i] = sanitizePlain(string(item))
	}
	return strings.Join(parts, listSep)
}

func joinConfigKeys(items []contract.ConfigKey) string {
	if len(items) == 0 {
		return labelNone
	}
	parts := make([]string, len(items))
	for i, item := range items {
		parts[i] = sanitizePlain(string(item))
	}
	return strings.Join(parts, listSep)
}
