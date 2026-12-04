package ui

// Mode is the front end selected for a run.
type Mode string

// Output modes.
const (
	ModeJSON  Mode = "json"
	ModePlain Mode = "plain"
	ModeTUI   Mode = "tui"
)

const (
	envPlain    = "WSKIT_PLAIN"
	envPlainOn  = "1"
	envTerm     = "TERM"
	termDumb    = "dumb"
	envNoColour = "NO_COLOR" //nolint:misspell // Standard environment variable.
)

// SelectMode applies the output precedence from SPC-001 and falls back to
// plain when the environment requests colour-free terminal output.
func SelectMode(jsonRequested, plainRequested bool, getenv func(string) string, stdoutTTY, stderrTTY bool) Mode {
	switch {
	case jsonRequested:
		return ModeJSON
	case plainRequested || getenv(envPlain) == envPlainOn:
		return ModePlain
	case stdoutTTY && stderrTTY && getenv(envTerm) != termDumb && getenv(envNoColour) == "":
		return ModeTUI
	default:
		return ModePlain
	}
}
