package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sathyassn/agent-workstation-kit/internal/schema"
)

const (
	waitTimeout = 5 * time.Second
	testSecret  = "tskeyabcdef"
)

// interviewSet is a question set with every kind, quick and custom-only
// questions, and one group that has nothing to ask in quick mode.
func interviewSet() schema.QuestionSet {
	return schema.QuestionSet{Groups: []schema.QuestionGroup{
		{ID: "machine", Title: "Machine", Questions: []schema.Question{
			{
				ID: "name", Title: "Machine name", Kind: schema.KindText, Required: true, Quick: true,
				Pattern: `[a-z0-9-]+`, PatternHint: "use lower-case letters, digits and dashes",
				Why: "names the machine on the mesh", Risk: "a clash hides one machine", Undo: "rename and rerun setup",
			},
			{
				ID: "purpose", Title: "Purpose", Kind: schema.KindSelect, Default: "agent-host",
				Options: []schema.Option{{Value: "agent-host", Label: "Agent host"}, {Value: "developer", Label: "Developer"}},
				Why:     "sets the account defaults", Risk: "a developer machine has one account", Undo: "change purpose and replan",
			},
		}},
		{ID: "vpn", Title: "Mesh VPN", Questions: []schema.Question{
			{
				ID: "authkey", Title: "Auth key", Kind: schema.KindSecret, Required: true, Quick: true,
				Why: "joins the machine without a browser", Risk: "a leaked key admits any device", Undo: "revoke the key in the admin console",
			},
			{ID: "exit_node", Title: "Act as exit node", Kind: schema.KindConfirm, Default: schema.ConfirmNo},
		}},
		{ID: "extras", Title: "Extras", Questions: []schema.Question{
			{ID: "motd", Title: "Login banner", Kind: schema.KindText, Default: "welcome"},
		}},
	}}
}

// snapMsg asks the probe for a frame of the interview.
type snapMsg struct{}

// probe wraps the interview so a test can read frames while the real
// program runs. A cell-diffing renderer writes only changed cells, so frames
// are taken from the model rather than from terminal output.
type probe struct {
	inner *Interview
	snaps chan string
}

func (p probe) Init() tea.Cmd { return p.inner.Init() }

func (p probe) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if _, ok := msg.(snapMsg); ok {
		p.snaps <- p.inner.Render()
		return p, nil
	}
	_, cmd := p.inner.Update(msg)
	return p, cmd
}

func (p probe) View() tea.View { return p.inner.View() }

// harness runs an interview inside a real tea.Program with the signal handler
// off, input from a pipe and output discarded; it stands in for teatest
// without a new test-only dependency.
type harness struct {
	t     *testing.T
	m     *Interview
	prog  *tea.Program
	snaps chan string
	done  chan error
}

func startInterview(t *testing.T, set schema.QuestionSet, mode schema.InterviewMode) *harness {
	t.Helper()
	m, err := NewInterview(set, InterviewOptions{Mode: mode, Width: 70, NoColour: true})
	if err != nil {
		t.Fatalf("NewInterview: %v", err)
	}
	inR, inW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{t: t, m: m, snaps: make(chan string, 1), done: make(chan error, 1)}
	h.prog = tea.NewProgram(probe{inner: m, snaps: h.snaps},
		tea.WithContext(ctx), tea.WithInput(inR), tea.WithOutput(io.Discard),
		tea.WithWindowSize(100, 60), tea.WithoutSignalHandler())
	go func() {
		_, err := h.prog.Run()
		h.done <- err
	}()
	t.Cleanup(func() {
		cancel()
		_ = inW.Close()
	})
	return h
}

func (h *harness) frame() string {
	h.t.Helper()
	h.prog.Send(snapMsg{})
	select {
	case s := <-h.snaps:
		return s
	case <-time.After(waitTimeout):
		h.t.Fatal("no frame from the program")
		return ""
	}
}

// waitFrame polls frames until ok holds and returns the matching frame.
func (h *harness) waitFrame(what string, ok func(string) bool) string {
	h.t.Helper()
	deadline := time.Now().Add(waitTimeout)
	last := ""
	for time.Now().Before(deadline) {
		last = h.frame()
		if ok(last) {
			return last
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s; last frame:\n%s", what, last)
	return ""
}

func (h *harness) waitText(s string) string {
	h.t.Helper()
	return h.waitFrame(fmt.Sprintf("%q", s), func(f string) bool { return strings.Contains(f, s) })
}

func (h *harness) typeText(s string) {
	for _, r := range s {
		h.prog.Send(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

func (h *harness) key(code rune) { h.prog.Send(tea.KeyPressMsg{Code: code}) }

func (h *harness) wait() {
	h.t.Helper()
	select {
	case err := <-h.done:
		if err != nil {
			h.t.Fatalf("program: %v", err)
		}
	case <-time.After(waitTimeout):
		h.t.Fatal("program did not exit")
	}
}

func panelFor(why string) func(string) bool {
	return func(f string) bool { return strings.Contains(f, "Why:  "+why) }
}

func TestInterviewQuickModeAsksOnlyQuickQuestions(t *testing.T) {
	t.Parallel()
	h := startInterview(t, interviewSet(), schema.InterviewQuick)
	f := h.waitText("Machine name")
	for _, want := range []string{
		"Quick setup: 2 questions; 3 more keep their defaults",
		"Why:  names the machine on the mesh",
		"Risk: a clash hides one machine",
		"Undo: rename and rerun setup",
	} {
		if !strings.Contains(f, want) {
			t.Errorf("first frame lacks %q:\n%s", want, f)
		}
	}
	for _, absent := range []string{"Purpose", "Extras", "Login banner"} {
		if strings.Contains(f, absent) {
			t.Errorf("quick frame shows custom-only %q:\n%s", absent, f)
		}
	}
	h.typeText("lab-01")
	h.key(tea.KeyEnter)
	f = h.waitFrame("the auth key panel", panelFor("joins the machine without a browser"))
	if strings.Contains(f, "Act as exit node") {
		t.Errorf("quick mode asks a custom-only question:\n%s", f)
	}
	h.typeText(testSecret)
	h.key(tea.KeyEnter)
	h.wait()

	got, err := h.m.Answers()
	if err != nil {
		t.Fatalf("Answers: %v", err)
	}
	want := map[string]string{
		"name": "lab-01", "purpose": "agent-host", "authkey": testSecret,
		"exit_node": schema.ConfirmNo, "motd": "welcome",
	}
	assertAnswers(t, got, want)
}

func TestInterviewCustomModeAsksEveryQuestion(t *testing.T) {
	t.Parallel()
	h := startInterview(t, interviewSet(), schema.InterviewCustom)
	f := h.waitText("Custom setup: 5 questions")
	if !strings.Contains(f, "Purpose") {
		t.Errorf("custom frame lacks the purpose question:\n%s", f)
	}
	h.typeText("dev-02")
	h.key(tea.KeyEnter)
	f = h.waitFrame("the purpose panel", panelFor("sets the account defaults"))
	if !strings.Contains(f, "Default: agent-host") {
		t.Errorf("purpose panel lacks its default:\n%s", f)
	}
	h.key(tea.KeyDown)
	h.key(tea.KeyEnter)
	h.waitFrame("the auth key panel", panelFor("joins the machine without a browser"))
	h.typeText(testSecret)
	h.key(tea.KeyEnter)
	f = h.waitFrame("the exit node panel", panelFor(noteNone))
	if !strings.Contains(f, "Act as exit node") || !strings.Contains(f, "Undo: "+noteNone) {
		t.Errorf("a question without notes shows %q:\n%s", noteNone, f)
	}
	h.key(tea.KeyLeft)
	h.key(tea.KeyEnter)
	h.waitText("Login banner")
	h.key(tea.KeyEnter)
	h.wait()

	got, err := h.m.Answers()
	if err != nil {
		t.Fatalf("Answers: %v", err)
	}
	assertAnswers(t, got, map[string]string{
		"name": "dev-02", "purpose": "developer", "authkey": testSecret,
		"exit_node": schema.ConfirmYes, "motd": "welcome",
	})
}

func TestInterviewShowsValidationInline(t *testing.T) {
	t.Parallel()
	h := startInterview(t, interviewSet(), schema.InterviewQuick)
	h.waitText("Machine name")
	h.key(tea.KeyEnter)
	f := h.waitText("Machine name is required")
	if !strings.Contains(f, "Why:  names the machine on the mesh") {
		t.Errorf("a failed answer must keep the person on the question:\n%s", f)
	}
	h.typeText("Lab 01")
	h.key(tea.KeyEnter)
	f = h.waitText("use lower-case letters, digits and dashes")
	if strings.Contains(f, "Auth key") {
		t.Errorf("an invalid answer moved the form on:\n%s", f)
	}
	for range len("Lab 01") {
		h.key(tea.KeyBackspace)
	}
	h.typeText("lab-01")
	h.key(tea.KeyEnter)
	h.waitFrame("the auth key panel", panelFor("joins the machine without a browser"))
	h.key(tea.KeyEnter)
	h.waitText("Auth key is required")
	h.typeText(testSecret)
	h.key(tea.KeyEnter)
	h.wait()
	if !h.m.Completed() {
		t.Fatal("interview did not complete after valid answers")
	}
}

func TestInterviewMasksSecretInput(t *testing.T) {
	t.Parallel()
	h := startInterview(t, interviewSet(), schema.InterviewQuick)
	h.waitText("Machine name")
	h.typeText("lab-01")
	h.key(tea.KeyEnter)
	h.waitFrame("the auth key panel", panelFor("joins the machine without a browser"))
	h.typeText(testSecret)
	mask := strings.Repeat(string(SecretMask), len(testSecret))
	f := h.waitText(mask)
	if strings.Contains(f, testSecret) {
		t.Fatalf("frame shows the secret in clear:\n%s", f)
	}
	for _, part := range []string{testSecret[:4], testSecret[len(testSecret)-4:]} {
		if strings.Contains(f, part) {
			t.Fatalf("frame shows part %q of the secret:\n%s", part, f)
		}
	}
	if strings.Contains(f, "Default:") {
		t.Errorf("a secret panel shows a default line:\n%s", f)
	}
	h.key(tea.KeyEnter)
	h.wait()

	red, err := h.m.RedactedAnswers()
	if err != nil {
		t.Fatalf("RedactedAnswers: %v", err)
	}
	if red["authkey"] != RedactedSecret {
		t.Fatalf("redacted authkey = %q, want %q", red["authkey"], RedactedSecret)
	}
	if fmt.Sprint(red) != strings.ReplaceAll(fmt.Sprint(red), testSecret, "") {
		t.Fatal("redacted answers contain the secret")
	}
	raw, err := h.m.Answers()
	if err != nil || raw["authkey"] != testSecret {
		t.Fatalf("Answers keeps the secret for the caller: got %q, %v", raw["authkey"], err)
	}
}

func TestSecretValidationNeverQuotesTheValue(t *testing.T) {
	t.Parallel()
	q := schema.Question{ID: "k", Title: "Auth key", Kind: schema.KindSecret, Required: true}
	if err := secretCheck(q, ""); err == nil || err.Error() != "Auth key is required" {
		t.Fatalf("secretCheck(empty) = %v", err)
	}
	if err := secretCheck(q, testSecret); err != nil {
		t.Fatalf("secretCheck(value) = %v", err)
	}
}

func TestInterviewRendersAnyQuestionSet(t *testing.T) {
	t.Parallel()
	for _, n := range []int{1, 3, 6} {
		t.Run(fmt.Sprintf("%d groups", n), func(t *testing.T) {
			t.Parallel()
			set := schema.QuestionSet{}
			want := map[string]string{}
			for g := range n {
				id := fmt.Sprintf("q%d", g)
				set.Groups = append(set.Groups, schema.QuestionGroup{
					ID: fmt.Sprintf("g%d", g), Title: fmt.Sprintf("Group %d", g),
					Questions: []schema.Question{{
						ID: id, Title: fmt.Sprintf("Question %d", g), Kind: schema.KindText,
						Default: fmt.Sprintf("v%d", g), Quick: true,
						Why: fmt.Sprintf("why %d", g), Risk: fmt.Sprintf("risk %d", g), Undo: fmt.Sprintf("undo %d", g),
					}},
				})
				want[id] = fmt.Sprintf("v%d", g)
			}
			h := startInterview(t, set, schema.InterviewQuick)
			for g := range n {
				f := h.waitFrame(fmt.Sprintf("group %d", g), panelFor(fmt.Sprintf("why %d", g)))
				for _, s := range []string{
					fmt.Sprintf("Group %d", g), fmt.Sprintf("Question %d", g),
					fmt.Sprintf("Risk: risk %d", g), fmt.Sprintf("Undo: undo %d", g),
				} {
					if !strings.Contains(f, s) {
						t.Errorf("group %d frame lacks %q:\n%s", g, s, f)
					}
				}
				h.key(tea.KeyEnter)
			}
			h.wait()
			got, err := h.m.Answers()
			if err != nil {
				t.Fatalf("Answers: %v", err)
			}
			assertAnswers(t, got, want)
		})
	}
}

func TestInterviewAbort(t *testing.T) {
	t.Parallel()
	open, err := NewInterview(interviewSet(), InterviewOptions{Mode: schema.InterviewQuick})
	if err != nil {
		t.Fatalf("NewInterview: %v", err)
	}
	if _, err := open.Answers(); !errors.Is(err, ErrInterviewOpen) {
		t.Fatalf("Answers before completion = %v, want ErrInterviewOpen", err)
	}
	h := startInterview(t, interviewSet(), schema.InterviewQuick)
	h.waitText("Machine name")
	h.prog.Send(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	h.wait()
	if !h.m.Aborted() || h.m.Completed() {
		t.Fatal("ctrl+c must abort the interview")
	}
	if _, err := h.m.Answers(); !errors.Is(err, ErrInterviewAborted) {
		t.Fatalf("Answers after abort = %v, want ErrInterviewAborted", err)
	}
	if _, err := h.m.RedactedAnswers(); !errors.Is(err, ErrInterviewAborted) {
		t.Fatalf("RedactedAnswers after abort = %v, want ErrInterviewAborted", err)
	}
	if h.m.Render() != "" {
		t.Fatal("an aborted interview renders nothing")
	}
}

func TestNewInterviewRefusals(t *testing.T) {
	t.Parallel()
	customOnly := schema.QuestionSet{Groups: []schema.QuestionGroup{{
		ID: "g", Title: "G", Questions: []schema.Question{{ID: "q", Title: "Q", Kind: schema.KindText}},
	}}}
	tests := []struct {
		name string
		set  schema.QuestionSet
		mode schema.InterviewMode
		want error
	}{
		{name: "unknown mode", set: interviewSet(), mode: "guided", want: ErrInterviewMode},
		{name: "invalid set", set: schema.QuestionSet{}, mode: schema.InterviewQuick, want: schema.ErrQuestionSet},
		{name: "nothing quick", set: customOnly, mode: schema.InterviewQuick, want: ErrInterviewEmpty},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewInterview(tt.set, InterviewOptions{Mode: tt.mode}); !errors.Is(err, tt.want) {
				t.Fatalf("NewInterview = %v, want %v", err, tt.want)
			}
		})
	}
	if _, err := NewInterview(customOnly, InterviewOptions{Mode: schema.InterviewCustom}); err != nil {
		t.Fatalf("custom mode asks a non-quick question: %v", err)
	}
}

func assertAnswers(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("answers = %d entries, want %d", len(got), len(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("answer %s = %q, want %q", k, got[k], v)
		}
	}
}
