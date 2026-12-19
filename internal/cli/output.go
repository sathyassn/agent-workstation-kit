package cli

import (
	"io"

	"github.com/sathyassn/agent-workstation-kit/internal/ui"
)

// OutputMode is the front end a run uses (SPC-001 "Output").
type OutputMode = ui.Mode

// Output modes.
const (
	ModeJSON  = ui.ModeJSON
	ModePlain = ui.ModePlain
	ModeTUI   = ui.ModeTUI
)

const (
	envPlain   = ui.EnvPlain
	envTerm    = ui.EnvTerm
	termDumb   = ui.TermDumb
	envPlainOn = ui.EnvPlainEnabled
)

// outputFlags are the two flags that choose the output mode.
type outputFlags struct {
	json  bool
	plain bool
}

// resolveOutputMode applies SPC-001's precedence via internal/ui.
func resolveOutputMode(f outputFlags, getenv func(string) string, outTTY, errTTY bool) OutputMode {
	return ui.ResolveMode(ui.ModeInput{
		JSON:      f.json,
		Plain:     f.plain,
		StdoutTTY: outTTY,
		StderrTTY: errTTY,
		Getenv:    getenv,
	})
}

// resolveOutputProfile resolves both the output mode and accessibility rules
// via internal/ui.
func resolveOutputProfile(f outputFlags, getenv func(string) string, outTTY, errTTY bool) ui.Profile {
	return ui.ResolveProfile(ui.ModeInput{
		JSON:      f.json,
		Plain:     f.plain,
		StdoutTTY: outTTY,
		StderrTTY: errTTY,
		Getenv:    getenv,
	})
}

// isTerminal reports whether w is an *os.File attached to a terminal.
func isTerminal(w io.Writer) bool {
	return ui.IsTerminal(w)
}
