package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sathyassn/agent-workstation-kit/internal/schema"
)

const testSecret = "tskeyabcdef"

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

// interviewHarness runs an interview inside a real tea.Program with the signal
// handler off, input from a pipe and output discarded; it stands in for
// teatest without a new test-only dependency.
type interviewHarness struct {
	t     *testing.T
	m     *Interview
	prog  *tea.Program
	snaps chan string
	done  chan error
}

func startInterview(t *testing.T, set schema.QuestionSet, mode schema.InterviewMode) *interviewHarness {
	t.Helper()
	m, err := NewInterview(set, InterviewOptions{Mode: mode, Width: 70, NoColour: true})
	if err != nil {
		t.Fatalf("NewInterview: %v", err)
	}
	inR, inW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	h := &interviewHarness{t: t, m: m, snaps: make(chan string, 1), done: make(chan error, 1)}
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

func (h *interviewHarness) frame() string {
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
func (h *interviewHarness) waitFrame(what string, ok func(string) bool) string {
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

func (h *interviewHarness) waitText(s string) string {
	h.t.Helper()
	return h.waitFrame(fmt.Sprintf("%q", s), func(f string) bool { return strings.Contains(f, s) })
}

func (h *interviewHarness) typeText(s string) {
	for _, r := range s {
		h.prog.Send(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

func (h *interviewHarness) key(code rune) { h.prog.Send(tea.KeyPressMsg{Code: code}) }

func (h *interviewHarness) wait() {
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

func TestNewInterviewQuickRefusesInvalidSkippedDefaults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		skipped schema.Question
	}{
		{
			name:    "required non-quick secret",
			skipped: schema.Question{ID: "token", Title: "Auth key", Kind: schema.KindSecret, Required: true},
		},
		{
			name:    "required non-quick text without default",
			skipped: schema.Question{ID: "owner", Title: "Git identity", Kind: schema.KindText, Required: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			set := schema.QuestionSet{Groups: []schema.QuestionGroup{{
				ID: "g", Title: "G",
				Questions: []schema.Question{
					{ID: "name", Title: "Machine name", Kind: schema.KindText, Default: "lab-01", Quick: true},
					tt.skipped,
				},
			}}}
			_, err := NewInterview(set, InterviewOptions{Mode: schema.InterviewQuick})
			if !errors.Is(err, schema.ErrQuestionSet) || !errors.Is(err, schema.ErrAnswer) {
				t.Fatalf("NewInterview(quick) = %v, want ErrQuestionSet and ErrAnswer", err)
			}
			if _, err := NewInterview(set, InterviewOptions{Mode: schema.InterviewCustom}); err != nil {
				t.Fatalf("NewInterview(custom) = %v, want nil", err)
			}
		})
	}
}

func TestInterviewEmptySelectAndConfirmDefaultsMatchAcrossModes(t *testing.T) {
	t.Parallel()
	set := schema.QuestionSet{Groups: []schema.QuestionGroup{{
		ID: "g", Title: "Defaults",
		Questions: []schema.Question{
			{ID: "name", Title: "Machine name", Kind: schema.KindText, Default: "lab-01", Quick: true},
			{
				ID: "purpose", Title: "Purpose", Kind: schema.KindSelect,
				Options: []schema.Option{{Value: "agent-host", Label: "Agent host"}, {Value: "developer", Label: "Developer"}},
			},
			{ID: "exit_node", Title: "Act as exit node", Kind: schema.KindConfirm},
		},
	}}}

	quickH := startInterview(t, set, schema.InterviewQuick)
	quickH.waitText("Machine name")
	quickH.key(tea.KeyEnter)
	quickH.wait()
	quickAns, err := quickH.m.Answers()
	if err != nil {
		t.Fatalf("quick Answers: %v", err)
	}

	customH := startInterview(t, set, schema.InterviewCustom)
	customH.waitText("Machine name")
	customH.key(tea.KeyEnter)
	customH.waitText("Purpose")
	customH.key(tea.KeyEnter)
	customH.waitText("Act as exit node")
	customH.key(tea.KeyEnter)
	customH.wait()
	customAns, err := customH.m.Answers()
	if err != nil {
		t.Fatalf("custom Answers: %v", err)
	}

	want := map[string]string{
		"name":      "lab-01",
		"purpose":   "agent-host",
		"exit_node": schema.ConfirmNo,
	}
	assertAnswers(t, quickAns, want)
	assertAnswers(t, customAns, want)
	for _, q := range set.Groups[0].Questions {
		if err := q.CheckAnswer(quickAns[q.ID]); err != nil {
			t.Errorf("quick answer for %s (%q) failed CheckAnswer: %v", q.ID, quickAns[q.ID], err)
		}
	}
}

var ansiSGRPattern = regexp.MustCompile(`\x1b\[([0-9;:]*)m`)

// hasANSIColour reports whether s contains any ANSI SGR foreground, background,
// or underline colour escape code.
func hasANSIColour(s string) bool {
	for _, match := range ansiSGRPattern.FindAllStringSubmatch(s, -1) {
		if match[1] == "" {
			continue
		}
		parts := strings.Split(match[1], ";")
		for i := 0; i < len(parts); i++ {
			head, _, _ := strings.Cut(parts[i], ":")
			code, err := strconv.Atoi(head)
			if err != nil {
				continue
			}
			switch {
			case code == 38 || code == 48 || code == 58:
				return true
			case (code >= 30 && code <= 39) || (code >= 40 && code <= 49) ||
				code == 59 || (code >= 90 && code <= 97) || (code >= 100 && code <= 107):
				return true
			}
		}
	}
	return false
}

func TestStripANSIColour(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain text", in: "hello", want: "hello"},
		{name: "standard fg", in: "\x1b[37mhello\x1b[m", want: "hello\x1b[m"},
		{name: "fg and bg", in: "\x1b[30;47mNo\x1b[m", want: "No\x1b[m"},
		{name: "rgb fg", in: "\x1b[38;2;98;98;98menter\x1b[m", want: "enter\x1b[m"},
		{name: "256 fg", in: "\x1b[38;5;240mplaceholder\x1b[m", want: "placeholder\x1b[m"},
		{name: "keeps reverse and drops colour", in: "\x1b[1;31;7mhi\x1b[0m", want: "\x1b[1;7mhi\x1b[0m"},
		{name: "keeps trailing attr after 256 fg", in: "\x1b[38;5;7;7mhi\x1b[m", want: "\x1b[7mhi\x1b[m"},
		{name: "colon 256 fg with attr", in: "\x1b[38:5:240;7mhi\x1b[m", want: "\x1b[7mhi\x1b[m"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := stripANSIColour(tt.in); got != tt.want {
				t.Fatalf("stripANSIColour(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestInterviewNoColourEmitsNoANSIColour(t *testing.T) {
	t.Parallel()
	set := schema.QuestionSet{Groups: []schema.QuestionGroup{
		{ID: "g1", Title: "Text and select", Questions: []schema.Question{
			{ID: "name", Title: "Machine name", Kind: schema.KindText, Required: true, Quick: true, Why: "name"},
			{ID: "motd", Title: "Banner", Kind: schema.KindText, Default: "hi", Why: "motd"},
			{
				ID: "purpose", Title: "Purpose", Kind: schema.KindSelect, Default: "agent-host",
				Options: []schema.Option{{Value: "agent-host"}, {Value: "developer"}},
				Why:     "purpose",
			},
		}},
		{ID: "g2", Title: "Secret and confirm", Questions: []schema.Question{
			{ID: "authkey", Title: "Auth key", Kind: schema.KindSecret, Required: true, Why: "secret"},
			{ID: "exit_node", Title: "Act as exit node", Kind: schema.KindConfirm, Default: schema.ConfirmNo, Why: "confirm"},
		}},
	}}

	// Sanity check: default colour mode does emit ANSI colour codes.
	colourModel, err := NewInterview(set, InterviewOptions{Mode: schema.InterviewCustom, Width: 70})
	if err != nil {
		t.Fatalf("NewInterview(colour): %v", err)
	}
	if !hasANSIColour(colourModel.Render()) {
		t.Fatal("default colour mode did not emit ANSI colour codes; colour check may be broken")
	}

	h := startInterview(t, set, schema.InterviewCustom)
	checkFrame := func(label, frame string) {
		t.Helper()
		if hasANSIColour(frame) {
			t.Errorf("NoColour frame %q contains ANSI colour sequence:\n%q", label, frame)
		}
	}

	checkFrame("initial text", h.waitText("Machine name"))
	h.key(tea.KeyEnter)
	checkFrame("validation error", h.waitText("Machine name is required"))
	h.typeText("lab-01")
	h.key(tea.KeyEnter)
	h.waitFrame("motd", panelFor("motd"))
	// Clear optional text with default so placeholder renders both focused and blurred.
	h.key(tea.KeyBackspace)
	h.key(tea.KeyBackspace)
	checkFrame("focused placeholder", h.waitText("hi"))
	h.key(tea.KeyEnter)
	checkFrame("select with blurred placeholder", h.waitFrame("purpose", panelFor("purpose")))
	h.key(tea.KeyEnter)
	checkFrame("secret", h.waitFrame("secret", panelFor("secret")))
	h.typeText(testSecret)
	h.key(tea.KeyEnter)
	checkFrame("confirm", h.waitFrame("confirm", panelFor("confirm")))
	h.key(tea.KeyEnter)
	h.wait()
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
