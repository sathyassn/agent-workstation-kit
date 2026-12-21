package ui

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/events"
)

func TestSelectMode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		json, plain    bool
		env            map[string]string
		outTTY, errTTY bool
		want           Mode
	}{
		{name: "JSON over plain environment", json: true, env: map[string]string{EnvPlain: EnvPlainEnabled}, outTTY: true, errTTY: true, want: ModeJSON},
		{name: "JSON over plain flag", json: true, plain: true, want: ModeJSON},
		{name: "JSON with accessibility settings", json: true, env: map[string]string{EnvNoColour: "1", EnvTerm: TermDumb}, want: ModeJSON},
		{name: "plain flag", plain: true, outTTY: true, errTTY: true, want: ModePlain},
		{name: "plain environment", env: map[string]string{EnvPlain: EnvPlainEnabled}, outTTY: true, errTTY: true, want: ModePlain},
		{name: "terminal", outTTY: true, errTTY: true, want: ModeTUI},
		{name: "dumb terminal", env: map[string]string{EnvTerm: TermDumb}, outTTY: true, errTTY: true, want: ModePlain},
		{name: "no colour", env: map[string]string{EnvNoColour: "1"}, outTTY: true, errTTY: true, want: ModePlain},
		{name: "stdout redirected", errTTY: true, want: ModePlain},
		{name: "stderr redirected", outTTY: true, want: ModePlain},
		{name: "both redirected", want: ModePlain},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := SelectMode(tc.json, tc.plain, func(key string) string { return tc.env[key] }, tc.outTTY, tc.errTTY)
			if got != tc.want {
				t.Fatalf("mode = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestOutputSnapshots(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		json bool
		env  map[string]string
	}{
		{name: "json", json: true, env: map[string]string{EnvPlain: EnvPlainEnabled}},
		{name: "plain", env: map[string]string{EnvNoColour: "1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mode := SelectMode(tc.json, false, func(key string) string { return tc.env[key] }, true, true)
			var stdout, stderr bytes.Buffer
			renderer := NewRenderer(mode, &stdout, &stderr)
			renderEvents(t, renderer)

			stage, unit := contract.StageAgent, contract.UnitShell
			result := contract.Next{
				SchemaVersion: 1,
				RunID:         "run-sample",
				Stage:         &stage,
				Unit:          &unit,
				PreviewArgv:   []string{"wskit", "shell", "plan"},
				ApplyArgv:     []string{"wskit", "shell", "apply", "--apply"},
				BlockedBy:     []string{},
			}
			if err := renderer.WriteResult(result, "Next step: shell plan"); err != nil {
				t.Fatal(err)
			}
			checkSnapshot(t, tc.name+".stdout", stdout.Bytes())
			checkSnapshot(t, tc.name+".stderr", stderr.Bytes())
		})
	}
}

func renderEvents(t *testing.T, renderer Renderer) {
	t.Helper()
	var runLog bytes.Buffer
	queue := make(chan contract.Event, 3)
	sink, err := events.New(events.Options{
		Log:     &runLog,
		OpenLog: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(runLog.Bytes())), nil },
		UI:      queue,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, event := range []struct {
		kind contract.EventKind
		text string
	}{
		{kind: contract.EventStepStart, text: "Checking shell"},
		{kind: contract.EventOutput, text: "tool output sample"},
		{kind: contract.EventStepEnd, text: "Shell checked"},
	} {
		sink.Deliver(contract.Event{
			Seq:   uint64(i + 1),
			Time:  time.Date(2026, time.November, 24, 12, 0, 0, 0, time.UTC),
			RunID: "run-sample",
			Unit:  contract.UnitShell,
			Step:  contract.StepPlan,
			Kind:  event.kind,
			Text:  event.text,
		})
	}
	if err := sink.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(queue)
	if !bytes.Contains(runLog.Bytes(), []byte("tool output sample")) {
		t.Fatal("tool output missing from run log")
	}
	for event := range queue {
		if err := renderer.WriteEvent(event); err != nil {
			t.Fatal(err)
		}
	}
}

func checkSnapshot(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("..", "..", "testdata", "ui", name+".golden")
	want, err := os.ReadFile(path) //nolint:gosec // fixture path comes from the test table
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s = %q, want %q", name, got, want)
	}
}

func TestPlainOutputLineBreaks(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	renderer := NewRenderer(ModePlain, &stdout, &stderr)
	if err := renderer.WriteResult(nil, "first line\nsecond\x1b[31m line"); err != nil {
		t.Fatal(err)
	}
	if got, want := stdout.String(), "first line\nsecond [31m line\n"; got != want {
		t.Fatalf("plain result = %q, want %q", got, want)
	}
	if err := renderer.WriteError(contract.CLIError{}, "bad\r\noption\x1b[31m"); err != nil {
		t.Fatal(err)
	}
	if got, want := stderr.String(), "bad  option [31m\n"; got != want {
		t.Fatalf("plain diagnostic = %q, want %q", got, want)
	}
}

func TestRendererReportsWriteErrors(t *testing.T) {
	t.Parallel()
	for _, mode := range []Mode{ModeJSON, ModePlain} {
		renderer := NewRenderer(mode, errorWriter{}, errorWriter{})
		if err := renderer.WriteResult(contract.CLIError{}, "result"); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("%s result error = %v, want closed pipe", mode, err)
		}
		if err := renderer.WriteEvent(contract.Event{Kind: contract.EventWarning}); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("%s event error = %v, want closed pipe", mode, err)
		}
	}
}

type errorWriter struct{}

func (errorWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
