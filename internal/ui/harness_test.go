package ui

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// envUpdateGolden rewrites the golden files when set to 1, as in internal/cli.
const envUpdateGolden = "WSKIT_UPDATE_GOLDEN"

const waitTimeout = 5 * time.Second

// syncBuffer captures program output safely under -race.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// harness runs a real tea.Program built by NewProgram, the way teatest does:
// input through a pipe, output into a buffer, a fixed window size, and the
// final model returned for a golden comparison. It keeps the test inside the
// module's pinned dependencies.
type harness struct {
	t     *testing.T
	prog  *tea.Program
	in    *io.PipeWriter
	out   *syncBuffer
	done  chan struct{}
	final tea.Model
	err   error
}

func start(t *testing.T, m tea.Model) *harness {
	t.Helper()
	inR, inW := io.Pipe()
	h := &harness{t: t, in: inW, out: &syncBuffer{}, done: make(chan struct{})}
	h.prog = NewProgram(m, ProgramOptions{Input: inR, Output: h.out, Width: DefaultWidth, Height: 24})
	go func() {
		defer close(h.done)
		h.final, h.err = h.prog.Run()
	}()
	t.Cleanup(func() {
		h.prog.Kill()
		_ = inW.Close()
		<-h.done
	})
	return h
}

func (h *harness) send(msgs ...tea.Msg) {
	for _, m := range msgs {
		h.prog.Send(m)
	}
}

// typeText sends each rune as a key press.
func (h *harness) typeText(s string) {
	for _, r := range s {
		h.prog.Send(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// writeInput sends raw terminal bytes through the input pipe.
func (h *harness) writeInput(b []byte) {
	h.t.Helper()
	if _, err := h.in.Write(b); err != nil {
		h.t.Fatalf("write input: %v", err)
	}
}

// running reports whether the program is still up.
func (h *harness) running() bool {
	select {
	case <-h.done:
		return false
	default:
		return true
	}
}

// finish waits for the program to end on its own and returns the final model.
func (h *harness) finish() tea.Model {
	h.t.Helper()
	select {
	case <-h.done:
	case <-time.After(waitTimeout):
		h.t.Fatal("program did not end")
	}
	if h.err != nil {
		h.t.Fatalf("program: %v", h.err)
	}
	return h.final
}

// quit asks the program to end after every message already sent.
func (h *harness) quit() tea.Model {
	h.prog.Quit()
	return h.finish()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

var (
	keyEnter     = tea.KeyPressMsg{Code: tea.KeyEnter}
	keyEsc       = tea.KeyPressMsg{Code: tea.KeyEscape}
	keyBackspace = tea.KeyPressMsg{Code: tea.KeyBackspace}
	keyCtrlC     = tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
)

// requireGolden compares got with testdata/NAME.golden.
func requireGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden")
	if os.Getenv(envUpdateGolden) == "1" {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) //nolint:gosec // golden path under testdata/, built from a test name
	if err != nil {
		t.Fatalf("read golden (set %s=1 to create it): %v", envUpdateGolden, err)
	}
	if got != string(want) {
		t.Errorf("%s differs from its golden file\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func viewOf(t *testing.T, m tea.Model) string {
	t.Helper()
	if m == nil {
		t.Fatal("no final model")
	}
	return m.View().Content
}

func noANSI(t *testing.T, s string) {
	t.Helper()
	if strings.Contains(s, "\x1b[") {
		t.Errorf("plain view carries escape sequences: %q", s)
	}
}
