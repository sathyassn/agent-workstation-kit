package ui

import (
	"io"
	"os"
	"strconv"
	"strings"
)

// Mode is the front end a run uses (SPC-001 "Output").
type Mode string

// Output modes.
const (
	ModeJSON  Mode = "json"
	ModePlain Mode = "plain"
	ModeTUI   Mode = "tui"
)

// Environment variables and constants governing output mode and accessibility.
const (
	EnvPlain        = "WSKIT_PLAIN"
	EnvTerm         = "TERM"
	EnvNoColour     = "NO_COLOR" //nolint:misspell // standard environment variable name (no-color.org)
	EnvColumns      = "COLUMNS"
	TermDumb        = "dumb"
	EnvPlainEnabled = "1"

	// DefaultProgramName prefixes plain error lines when Options.ProgramName is empty.
	DefaultProgramName = "wskit"
	// NarrowWidth is the column threshold below which a terminal is considered narrow.
	NarrowWidth = 80
)

// AllModes returns every Mode in a stable order.
func AllModes() []Mode {
	return []Mode{ModeJSON, ModePlain, ModeTUI}
}

// Valid reports whether m is a known Mode.
func (m Mode) Valid() bool {
	switch m {
	case ModeJSON, ModePlain, ModeTUI:
		return true
	default:
		return false
	}
}

// String returns the canonical name of m.
func (m Mode) String() string { return string(m) }

// ModeInput holds the flags, terminal checks and environment used to choose
// an output mode and accessibility profile.
type ModeInput struct {
	JSON      bool
	Plain     bool
	StdoutTTY bool
	StderrTTY bool
	Getenv    func(string) string
	// Width is the detected terminal width in columns, or 0 when unknown.
	Width int
}

// Accessibility records the rendering constraints derived from the output mode,
// terminal geometry and environment variables (EnvNoColour, TERM=dumb, COLUMNS).
type Accessibility struct {
	// NoColour is true when colour must not be emitted (EnvNoColour non-empty,
	// TERM=dumb, or any non-TUI mode).
	NoColour bool
	// Colour reports whether ANSI colour sequences are permitted.
	Colour bool
	// Animation reports whether spinners or in-place cursor redraws are permitted.
	Animation bool
	// Prompts reports whether interactive prompts on stdin are permitted.
	Prompts bool
	// Narrow is true when a terminal width is known and below NarrowWidth.
	Narrow bool
	// Width is the detected terminal width in columns, or 0 when unavailable.
	Width int
}

// Profile combines the resolved output Mode with its Accessibility constraints.
type Profile struct {
	Mode          Mode
	Accessibility Accessibility
}

// SelectMode applies the output precedence from SPC-001 and falls back to
// plain when the environment requests colour-free terminal output.
func SelectMode(jsonRequested, plainRequested bool, getenv func(string) string, stdoutTTY, stderrTTY bool) Mode {
	env := safeGetenv(getenv)
	switch {
	case jsonRequested:
		return ModeJSON
	case plainRequested || env(EnvPlain) == EnvPlainEnabled:
		return ModePlain
	case stdoutTTY && stderrTTY && env(EnvTerm) != TermDumb && env(EnvNoColour) == "":
		return ModeTUI
	default:
		return ModePlain
	}
}

// ResolveMode applies SPC-001's precedence:
//  1. --json (wins over --plain and WSKIT_PLAIN=1);
//  2. --plain or WSKIT_PLAIN=1;
//  3. ModeTUI only when stdout and stderr are both terminals and TERM != "dumb";
//  4. ModePlain otherwise.
func ResolveMode(in ModeInput) Mode {
	getenv := safeGetenv(in.Getenv)
	switch {
	case in.JSON:
		return ModeJSON
	case in.Plain || getenv(EnvPlain) == EnvPlainEnabled:
		return ModePlain
	case in.StdoutTTY && in.StderrTTY && getenv(EnvTerm) != TermDumb:
		return ModeTUI
	default:
		return ModePlain
	}
}

// ResolveProfile resolves the output Mode and its Accessibility constraints
// from in. EnvNoColour follows no-color.org for empty vs non-empty values:
// any non-empty value disables colour, animation and prompts; an empty string
// leaves them enabled when Mode is ModeTUI.
func ResolveProfile(in ModeInput) Profile {
	getenv := safeGetenv(in.Getenv)
	mode := ResolveMode(in)

	width := in.Width
	if width <= 0 && (in.StdoutTTY || in.StderrTTY) {
		width = parseColumns(getenv(EnvColumns))
	}

	noColourEnv := getenv(EnvNoColour) != ""
	isTUI := mode == ModeTUI
	noColour := !isTUI || noColourEnv

	return Profile{
		Mode: mode,
		Accessibility: Accessibility{
			NoColour:  noColour,
			Colour:    isTUI && !noColourEnv,
			Animation: isTUI && !noColourEnv,
			Prompts:   isTUI && !noColourEnv,
			Narrow:    width > 0 && width < NarrowWidth,
			Width:     width,
		},
	}
}

func plainProfile(p Profile) Profile {
	p.Mode = ModePlain
	p.Accessibility.NoColour = true
	p.Accessibility.Colour = false
	p.Accessibility.Animation = false
	p.Accessibility.Prompts = false
	return p
}

// DetectProfile inspects stdout, stderr and getenv to produce a Profile.
func DetectProfile(jsonFlag, plainFlag bool, stdout, stderr io.Writer, getenv func(string) string) Profile {
	outTTY := IsTerminal(stdout)
	errTTY := IsTerminal(stderr)
	width := 0
	if outTTY {
		width = TerminalWidth(stdout, getenv)
	} else if errTTY {
		width = TerminalWidth(stderr, getenv)
	}
	return ResolveProfile(ModeInput{
		JSON:      jsonFlag,
		Plain:     plainFlag,
		StdoutTTY: outTTY,
		StderrTTY: errTTY,
		Getenv:    getenv,
		Width:     width,
	})
}

// IsTerminal reports whether w is an *os.File attached to a terminal.
func IsTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return isTerminalFd(f.Fd())
}

// TerminalWidth returns the width of w in columns when w is a terminal,
// falling back to COLUMNS in getenv, or 0 when unavailable.
func TerminalWidth(w io.Writer, getenv func(string) string) int {
	if f, ok := w.(*os.File); ok && isTerminalFd(f.Fd()) {
		if cols := terminalWidthFd(f.Fd()); cols > 0 {
			return cols
		}
	}
	return parseColumns(safeGetenv(getenv)(EnvColumns))
}

func safeGetenv(fn func(string) string) func(string) string {
	if fn != nil {
		return fn
	}
	return func(string) string { return "" }
}

func parseColumns(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
