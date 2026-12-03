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
// value must use the command's versioned schema.
func (r Renderer) WriteResult(result any, plain string) error {
	if r.mode == ModeJSON {
		return writeJSONLine(r.stdout, result)
	}
	return writePlainLine(r.stdout, plain)
}

// WriteError writes a structured error as the JSON result or a plain diagnostic
// on standard error.
func (r Renderer) WriteError(result contract.CLIError, plain string) error {
	if r.mode == ModeJSON {
		return r.WriteResult(result, "")
	}
	return writePlainLine(r.stderr, plain)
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
	return writePlainLine(r.stderr, line)
}

func writeJSONLine(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return fmt.Errorf("write JSON line: %w", err)
	}
	return nil
}

func writePlainLine(w io.Writer, line string) error {
	// Keep text to one line and prevent input from supplying terminal controls.
	line = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, line)
	if _, err := io.WriteString(w, line+"\n"); err != nil {
		return fmt.Errorf("write plain line: %w", err)
	}
	return nil
}
