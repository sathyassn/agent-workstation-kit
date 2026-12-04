package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Renderer writes plain or JSON output for one command. The caller serialises
// writes and consumes engine events from the UI queue before writing its result.
type Renderer struct {
	mode   Mode
	stdout io.Writer
	stderr io.Writer
}

// NewRenderer binds the front end to the command's streams.
func NewRenderer(mode Mode, stdout, stderr io.Writer) Renderer {
	return Renderer{mode: mode, stdout: stdout, stderr: stderr}
}

// WriteResult writes the command's final result to standard output. The JSON
// value must use the command's versioned schema. Plain results can span lines.
func (r Renderer) WriteResult(result any, plain string) error {
	if r.mode == ModeJSON {
		return writeJSONLine(r.stdout, result)
	}
	return writePlainText(r.stdout, plain, true)
}

// WriteError writes a structured error as the JSON result or a plain diagnostic
// on standard error.
func (r Renderer) WriteError(result contract.CLIError, plain string) error {
	if r.mode == ModeJSON {
		return r.WriteResult(result, "")
	}
	return writePlainText(r.stderr, plain, false)
}

// WriteDiagnostic writes one filtered line to standard error in text modes.
// It emits nothing in JSON mode.
func (r Renderer) WriteDiagnostic(line string) error {
	if r.mode == ModeJSON {
		return nil
	}
	return writePlainText(r.stderr, line, false)
}

// WriteEvent writes one typed event to standard error. Tool output stays in
// the log, including output events received during replay.
func (r Renderer) WriteEvent(event contract.Event) error {
	if event.Kind == contract.EventOutput {
		return nil
	}
	if r.mode == ModeJSON {
		return writeJSONLine(r.stderr, contract.NewEventRecord(event))
	}
	line := fmt.Sprintf("%s %s %s", event.Kind, event.Unit, event.Step)
	if event.Text != "" {
		line += " " + event.Text
	}
	return writePlainText(r.stderr, line, false)
}

func writeJSONLine(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return fmt.Errorf("write JSON line: %w", err)
	}
	return nil
}

func writePlainText(w io.Writer, plain string, multiline bool) error {
	// Preserve line breaks for plain results and replace other terminal controls.
	plain = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && (!multiline || r != '\n') {
			return ' '
		}
		return r
	}, plain)
	if _, err := io.WriteString(w, plain+"\n"); err != nil {
		return fmt.Errorf("write plain text: %w", err)
	}
	return nil
}
