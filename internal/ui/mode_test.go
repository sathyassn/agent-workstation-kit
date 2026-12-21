package ui_test

import (
	"bytes"
	"os"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/ui"
)

func envFunc(vals map[string]string) func(string) string {
	return func(k string) string { return vals[k] }
}

func TestResolveModePrecedence(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   ui.ModeInput
		want ui.Mode
	}{
		{
			name: "json wins over WSKIT_PLAIN=1 on tty",
			in: ui.ModeInput{
				JSON:      true,
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvPlain: ui.EnvPlainEnabled}),
			},
			want: ui.ModeJSON,
		},
		{
			name: "json wins over plain flag and WSKIT_PLAIN=1",
			in: ui.ModeInput{
				JSON:      true,
				Plain:     true,
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvPlain: ui.EnvPlainEnabled, ui.EnvTerm: ui.TermDumb}),
			},
			want: ui.ModeJSON,
		},
		{
			name: "plain flag wins over tty",
			in: ui.ModeInput{
				Plain:     true,
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}),
			},
			want: ui.ModePlain,
		},
		{
			name: "WSKIT_PLAIN=1 wins over tty",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvPlain: ui.EnvPlainEnabled, ui.EnvTerm: "xterm-256color"}),
			},
			want: ui.ModePlain,
		},
		{
			name: "WSKIT_PLAIN=0 does not disable tty",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvPlain: "0", ui.EnvTerm: "xterm-256color"}),
			},
			want: ui.ModeTUI,
		},
		{
			name: "both tty with non-dumb term gets tui",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}),
			},
			want: ui.ModeTUI,
		},
		{
			name: "both tty with empty term gets tui",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(nil),
			},
			want: ui.ModeTUI,
		},
		{
			name: "TERM=dumb forces plain even on tty",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: ui.TermDumb}),
			},
			want: ui.ModePlain,
		},
		{
			name: "stdout not tty forces plain",
			in: ui.ModeInput{
				StdoutTTY: false,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}),
			},
			want: ui.ModePlain,
		},
		{
			name: "stderr not tty forces plain",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: false,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}),
			},
			want: ui.ModePlain,
		},
		{
			name: "neither tty forces plain",
			in: ui.ModeInput{
				StdoutTTY: false,
				StderrTTY: false,
				Getenv:    envFunc(nil),
			},
			want: ui.ModePlain,
		},
		{
			name: "nil Getenv defaults safely without panicking",
			in: ui.ModeInput{
				JSON: true,
			},
			want: ui.ModeJSON,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ui.ResolveMode(tc.in); got != tc.want {
				t.Fatalf("ResolveMode() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveProfileAccessibility(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		in         ui.ModeInput
		wantMode   ui.Mode
		wantNoCol  bool
		wantColor  bool
		wantAnim   bool
		wantPrompt bool
		wantNarrow bool
		wantWidth  int
	}{
		{
			name: "interactive tty with colour",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Width:     120,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}),
			},
			wantMode:   ui.ModeTUI,
			wantNoCol:  false,
			wantColor:  true,
			wantAnim:   true,
			wantPrompt: true,
			wantNarrow: false,
			wantWidth:  120,
		},
		{
			name: "EnvNoColour=1 disables colour, animation and prompts on tty",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Width:     100,
				Getenv:    envFunc(map[string]string{ui.EnvNoColour: "1", ui.EnvTerm: "xterm-256color"}),
			},
			wantMode:   ui.ModeTUI,
			wantNoCol:  true,
			wantColor:  false,
			wantAnim:   false,
			wantPrompt: false,
			wantNarrow: false,
			wantWidth:  100,
		},
		{
			name: "EnvNoColour empty string does not disable colour per no-color.org",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Width:     100,
				Getenv:    envFunc(map[string]string{ui.EnvNoColour: "", ui.EnvTerm: "xterm-256color"}),
			},
			wantMode:   ui.ModeTUI,
			wantNoCol:  false,
			wantColor:  true,
			wantAnim:   true,
			wantPrompt: true,
			wantNarrow: false,
			wantWidth:  100,
		},
		{
			name: "TERM=dumb disables colour, animation and prompts",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Width:     100,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: ui.TermDumb}),
			},
			wantMode:   ui.ModePlain,
			wantNoCol:  true,
			wantColor:  false,
			wantAnim:   false,
			wantPrompt: false,
			wantNarrow: false,
			wantWidth:  100,
		},
		{
			name: "non-terminal disables colour, animation and prompts",
			in: ui.ModeInput{
				StdoutTTY: false,
				StderrTTY: false,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}),
			},
			wantMode:   ui.ModePlain,
			wantNoCol:  true,
			wantColor:  false,
			wantAnim:   false,
			wantPrompt: false,
			wantNarrow: false,
			wantWidth:  0,
		},
		{
			name: "WSKIT_PLAIN=1 disables colour, animation and prompts",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Width:     100,
				Getenv:    envFunc(map[string]string{ui.EnvPlain: ui.EnvPlainEnabled}),
			},
			wantMode:   ui.ModePlain,
			wantNoCol:  true,
			wantColor:  false,
			wantAnim:   false,
			wantPrompt: false,
			wantNarrow: false,
			wantWidth:  100,
		},
		{
			name: "json mode disables colour, animation and prompts",
			in: ui.ModeInput{
				JSON:      true,
				StdoutTTY: true,
				StderrTTY: true,
				Width:     100,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}),
			},
			wantMode:   ui.ModeJSON,
			wantNoCol:  true,
			wantColor:  false,
			wantAnim:   false,
			wantPrompt: false,
			wantNarrow: false,
			wantWidth:  100,
		},
		{
			name: "narrow terminal width from COLUMNS",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvColumns: "60", ui.EnvTerm: "xterm-256color"}),
			},
			wantMode:   ui.ModeTUI,
			wantNoCol:  false,
			wantColor:  true,
			wantAnim:   true,
			wantPrompt: true,
			wantNarrow: true,
			wantWidth:  60,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ui.ResolveProfile(tc.in)
			if got.Mode != tc.wantMode {
				t.Errorf("Mode = %q, want %q", got.Mode, tc.wantMode)
			}
			a := got.Accessibility
			if a.NoColour != tc.wantNoCol {
				t.Errorf("NoColour = %v, want %v", a.NoColour, tc.wantNoCol)
			}
			if a.Colour != tc.wantColor {
				t.Errorf("Colour = %v, want %v", a.Colour, tc.wantColor)
			}
			if a.Animation != tc.wantAnim {
				t.Errorf("Animation = %v, want %v", a.Animation, tc.wantAnim)
			}
			if a.Prompts != tc.wantPrompt {
				t.Errorf("Prompts = %v, want %v", a.Prompts, tc.wantPrompt)
			}
			if a.Narrow != tc.wantNarrow {
				t.Errorf("Narrow = %v, want %v", a.Narrow, tc.wantNarrow)
			}
			if a.Width != tc.wantWidth {
				t.Errorf("Width = %d, want %d", a.Width, tc.wantWidth)
			}
		})
	}
}

func TestModeEnum(t *testing.T) {
	t.Parallel()
	modes := ui.AllModes()
	if len(modes) != 3 {
		t.Fatalf("AllModes() len = %d, want 3", len(modes))
	}
	for _, m := range modes {
		if !m.Valid() {
			t.Errorf("mode %q reported invalid", m)
		}
		if m.String() == "" {
			t.Errorf("mode %q has empty string", m)
		}
	}
	if ui.Mode("bogus").Valid() {
		t.Error("unknown mode reported valid")
	}
}

func TestIsTerminalAndDetectProfileWithoutTerminal(t *testing.T) {
	t.Parallel()

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	t.Cleanup(func() { _ = devNull.Close() })

	if ui.IsTerminal(devNull) {
		t.Errorf("%s reported as a terminal", os.DevNull)
	}
	if ui.IsTerminal(&bytes.Buffer{}) {
		t.Error("bytes.Buffer reported as a terminal")
	}

	var out, errOut bytes.Buffer
	prof := ui.DetectProfile(false, false, &out, &errOut, envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}))
	if prof.Mode != ui.ModePlain {
		t.Fatalf("DetectProfile on buffers = %q, want %q", prof.Mode, ui.ModePlain)
	}
	if prof.Accessibility.Colour || prof.Accessibility.Animation || prof.Accessibility.Prompts {
		t.Fatalf("DetectProfile on buffers enabled interactive features: %+v", prof.Accessibility)
	}
}
