package ui

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

var plain = NewTheme(false)

func ptr[T any](v T) *T { return &v }

func fixturePlan() PlanView {
	return PlanView{
		Machine: "lab-ws-01",
		Stages: []StagePlans{
			{Stage: contract.StageBaseline, Root: true, Plans: []contract.Plan{{
				ID: "plan-1", Unit: contract.UnitBaseline,
				Changes: []contract.Change{
					{Target: "/etc/sysctl.d/60-agent-workstation.conf", Action: contract.ActionCreate, Risk: contract.RiskLow},
					{Target: "/etc/hosts", Action: contract.ActionNone, Risk: contract.RiskLow},
				},
			}}},
			{Stage: contract.StageRemote, Root: true, Plans: []contract.Plan{
				{
					ID: "plan-2", Unit: contract.UnitSSH,
					Changes: []contract.Change{
						{Target: "/etc/ssh/sshd_config.d/50-kit.conf", Action: contract.ActionReplace, Risk: contract.RiskHigh},
					},
					NonDefaults: []contract.ConfigKey{"network.ssh.port"},
					CannotUndo:  []string{"host keys rotated"},
				},
				{
					ID: "plan-3", Unit: contract.UnitFirewall,
					Changes: []contract.Change{
						{Target: "ufw:allow 2222/tcp", Action: contract.ActionSet, Risk: contract.RiskMedium},
					},
					BlockedBy: []string{"ssh"},
				},
			}},
			{Stage: contract.StageAgent, Plans: nil},
		},
	}
}

func fixtureHandover() contract.Handover {
	return contract.Handover{
		SchemaVersion: 1,
		Machine:       "the target workstation",
		Account:       "the admin account",
		Step:          "Approve the device in the tailnet admin console",
		Command:       contract.HandoverCommand{Display: "Admin console > Machines > lab-ws-01 > Approve"},
		Why:           "Device approval is a sign-in step the kit never performs",
		Verify:        contract.HandoverVerify{Argv: []string{"wskit", "mesh-vpn", "verify"}},
		Undo:          ptr("Remove the device in the admin console"),
		Status:        contract.HandoverOpen,
	}
}

func fixtureReport() Report {
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	return Report{
		RunID: "run-20261201-0930",
		Code:  contract.ExitPersonMustAct,
		Receipts: []contract.Receipt{
			{Unit: contract.UnitBaseline, Time: at, Outcome: contract.OutcomeVerified, Changes: []contract.AppliedChange{
				{Change: contract.Change{Target: "/etc/sysctl.d/60-agent-workstation.conf", Action: contract.ActionCreate}, Backup: "b-1"},
			}},
			{Unit: contract.UnitFirewall, Time: at, Outcome: contract.OutcomeFailed},
		},
		Failures: []contract.Failure{{
			Unit: contract.UnitFirewall, Step: contract.StepApply, ErrorClass: "tool",
			Message: "ufw exited 1", Suggested: "wskit firewall plan", Log: "/var/log/wskit/run-20261201-0930.log",
			Backup: ptr(contract.BackupRef("b-2")),
		}},
		Handovers: []contract.Handover{fixtureHandover(), {Step: "done step", Status: contract.HandoverDone}},
		LogPath:   "/var/log/wskit/run-20261201-0930.log",
	}
}

func fixtureStatus() StatusView {
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	return StatusView{
		Machine: "lab-ws-01",
		Stages: []StageStatus{
			{Stage: contract.StageBaseline, Units: []contract.Status{
				{Unit: contract.UnitBaseline, Applied: true, LastReceipt: &contract.Receipt{Outcome: contract.OutcomeVerified, Time: at}},
			}},
			{Stage: contract.StageRemote, Units: []contract.Status{
				{Unit: contract.UnitSSH, Applied: true, Drift: []string{"/etc/ssh/sshd_config.d/50-kit.conf changed"},
					LastReceipt: &contract.Receipt{Outcome: contract.OutcomeVerified, Time: at}},
				{Unit: contract.UnitFirewall},
			}},
			{Stage: contract.StageAgent},
		},
		Next: "wskit ssh plan",
	}
}

func progressEvents() []contract.Event {
	return []contract.Event{
		{Seq: 1, Unit: contract.UnitBaseline, Step: contract.StepApply, Kind: contract.EventStepStart},
		{Seq: 2, Unit: contract.UnitBaseline, Step: contract.StepApply, Kind: contract.EventChange, Text: "create /etc/sysctl.d/60-agent-workstation.conf"},
		{Seq: 3, Unit: contract.UnitBaseline, Step: contract.StepReceipt, Kind: contract.EventStepEnd},
		{Seq: 4, Unit: contract.UnitSSH, Step: contract.StepApply, Kind: contract.EventStepStart},
		{Seq: 5, Unit: contract.UnitSSH, Step: contract.StepApply, Kind: contract.EventWarning, Text: "port 2222 is not the default\nsecond line dropped"},
		{Seq: 6, Unit: contract.UnitMeshVPN, Step: contract.StepApply, Kind: contract.EventHandover, Text: "Approve the device in the tailnet admin console"},
		{Seq: 7, Unit: contract.UnitFirewall, Step: contract.StepApply, Kind: contract.EventStepStart},
		{Seq: 8, Unit: contract.UnitFirewall, Step: contract.StepApply, Kind: contract.EventFailure, Text: "ufw exited 1"},
		{Seq: 9, Kind: contract.EventCoalesced, Text: "40 output lines kept in the log"},
	}
}

func eventMsgs(events []contract.Event) []tea.Msg {
	msgs := make([]tea.Msg, 0, len(events))
	for _, e := range events {
		msgs = append(msgs, EventMsg{Event: e})
	}
	return msgs
}

// countingCanceller counts the cancel requests that reach the engine.
type countingCanceller struct{ n atomic.Int32 }

func (c *countingCanceller) RequestCancel() { c.n.Add(1) }

// AC-1: each view has a golden-file test, run through a real program.
func TestViewGoldens(t *testing.T) {
	static := map[string]func(int) string{
		"plan":     func(w int) string { return RenderPlan(plain, fixturePlan(), w) },
		"handover": func(w int) string { return RenderHandover(plain, fixtureHandover(), w) },
		"report":   func(w int) string { return RenderReport(plain, fixtureReport(), w) },
		"status":   func(w int) string { return RenderStatus(plain, fixtureStatus(), w) },
		"plan-empty": func(w int) string {
			return RenderPlan(plain, PlanView{}, w)
		},
		"report-done": func(w int) string {
			return RenderReport(plain, Report{RunID: "run-1", Code: contract.ExitDone}, w)
		},
	}
	for name, render := range static {
		t.Run(name, func(t *testing.T) {
			h := start(t, NewStaticModel(render))
			h.send(keyEnter)
			got := viewOf(t, h.finish())
			noANSI(t, got)
			requireGolden(t, name, got)
		})
	}

	t.Run("progress", func(t *testing.T) {
		h := start(t, NewProgressModel(plain, "Setting up lab-ws-01", &countingCanceller{}))
		h.send(eventMsgs(progressEvents())...)
		got := viewOf(t, h.quit())
		noANSI(t, got)
		requireGolden(t, "progress", got)
	})

	t.Run("progress-done", func(t *testing.T) {
		h := start(t, NewProgressModel(plain, "Setting up lab-ws-01", &countingCanceller{}))
		h.send(eventMsgs(progressEvents()[:3])...)
		h.send(DoneMsg{Code: contract.ExitDone})
		got := viewOf(t, h.finish())
		requireGolden(t, "progress-done", got)
	})

	t.Run("confirm", func(t *testing.T) {
		h := start(t, NewConfirmModel(plain, fixtureConfirm()))
		h.typeText("lab-ws-0")
		h.send(keyEnter)
		got := viewOf(t, h.quit())
		noANSI(t, got)
		requireGolden(t, "confirm-mismatch", got)
	})

	t.Run("masked-prompt", func(t *testing.T) {
		h := start(t, NewSecretPrompt(plain, "Tailnet auth key"))
		h.typeText("typed-abc")
		got := viewOf(t, h.quit())
		noANSI(t, got)
		requireGolden(t, "masked-prompt", got)
	})
}

func fixtureConfirm() RootConfirm {
	return RootConfirm{
		Machine:    "lab-ws-01",
		Stage:      contract.StageRemote,
		PlanID:     "plan-2",
		Command:    []string{"sudo", "/opt/agent-workstation-kit/bin/wskit", "setup", "--stage", "remote", "--apply"},
		Changes:    2,
		CannotUndo: []string{"host keys rotated"},
		Phrase:     "lab-ws-01",
	}
}

// AC-2: a cancel from the UI sends one request to the engine and the UI
// stays up. ctrl+c arrives as raw terminal input, which only reaches the view
// because Bubble Tea's signal handler is off.
func TestProgressCancelSendsOneRequestAndStaysUp(t *testing.T) {
	c := &countingCanceller{}
	h := start(t, NewProgressModel(plain, "Setting up lab-ws-01", c))
	h.send(eventMsgs(progressEvents()[:4])...)

	h.writeInput([]byte{0x03}) // ctrl+c from the terminal
	waitFor(t, "the cancel request", func() bool { return c.n.Load() >= 1 })
	h.writeInput([]byte{0x03, 0x03})
	h.send(keyCtrlC, keyCtrlC)

	// Events still render after the cancel; the view has not quit.
	h.send(EventMsg{Event: contract.Event{Unit: contract.UnitSSH, Step: contract.StepReceipt, Kind: contract.EventStepEnd}})
	waitFor(t, "the cancelling notice", func() bool { return strings.Contains(h.out.String(), "Cancelling") })
	time.Sleep(50 * time.Millisecond)
	if !h.running() {
		t.Fatal("the view quit after a cancel; it must stay up until the run ends")
	}
	if n := c.n.Load(); n != 1 {
		t.Fatalf("cancel requests sent to the engine = %d, want 1", n)
	}

	h.send(DoneMsg{Code: contract.ExitCancelled})
	final, ok := h.finish().(ProgressModel)
	if !ok {
		t.Fatal("final model is not a ProgressModel")
	}
	if done, code := final.Done(); !done || code != contract.ExitCancelled || !final.Cancelling() {
		t.Fatalf("final state done=%v code=%d cancelling=%v", done, code, final.Cancelling())
	}
	if n := c.n.Load(); n != 1 {
		t.Fatalf("cancel requests after the run ended = %d, want 1", n)
	}
	requireGolden(t, "progress-cancelled", viewOf(t, final))
}

// A cancel after the run has ended sends nothing.
func TestProgressCancelAfterDoneSendsNothing(t *testing.T) {
	c := &countingCanceller{}
	m := NewProgressModel(plain, "run", c)
	next, _ := m.Update(DoneMsg{Code: contract.ExitDone})
	_, cmd := next.Update(keyCtrlC)
	if cmd != nil {
		cmd()
	}
	if n := c.n.Load(); n != 0 {
		t.Fatalf("cancel requests = %d, want 0", n)
	}
}

// SIGINT, SIGTERM and the UI share one CancelOnce, so the engine sees one
// request however many arrive, from however many goroutines.
func TestCancelOnceSendsOneRequest(t *testing.T) {
	var calls atomic.Int32
	once := NewCancelOnce(func() { calls.Add(1) })
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(once.RequestCancel)
	}
	wg.Wait()
	select {
	case <-once.Requested():
	default:
		t.Fatal("Requested is not closed after a request")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("engine cancel calls = %d, want 1", n)
	}
}

// NewProgram always turns Bubble Tea's signal handler off (SPC-001).
func TestNewProgramDisablesSignalHandler(t *testing.T) {
	p := NewProgram(NewStaticModel(func(int) string { return "" }), ProgramOptions{})
	field := reflect.ValueOf(p).Elem().FieldByName("disableSignalHandler")
	if !field.IsValid() {
		t.Fatal("tea.Program has no disableSignalHandler field; recheck the pinned bubbletea version")
	}
	if !field.Bool() {
		t.Fatal("NewProgram left Bubble Tea's signal handler on")
	}
}

// AC-3: secret inputs are masked in the view, in the terminal output and
// when the model is formatted, and the value is still returned to the caller.
func TestSecretPromptMasksInput(t *testing.T) {
	const value = "typed-value-0123456"
	h := start(t, NewSecretPrompt(plain, "Tailnet auth key"))
	h.typeText(value[:10])
	h.send(tea.PasteMsg{Content: value[10:] + "\n"})
	h.typeText("x")
	h.send(keyBackspace, keyEnter)
	final, ok := h.finish().(SecretPrompt)
	if !ok {
		t.Fatal("final model is not a SecretPrompt")
	}
	got, submitted := final.Value()
	if !submitted || got != value {
		t.Fatalf("Value() = %q, %v; want the typed secret", got, submitted)
	}
	view := viewOf(t, final)
	if strings.Contains(view, value) || strings.Contains(view, value[:8]) {
		t.Errorf("view shows the secret: %q", view)
	}
	if !strings.Contains(view, strings.Repeat("*", len(value))+"\n") {
		t.Errorf("view does not show one mask per character: %q", view)
	}
	if out := h.out.String(); strings.Contains(out, value[:8]) {
		t.Errorf("terminal output carries the secret: %q", out)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if s := fmt.Sprintf(verb, final); strings.Contains(s, value[:8]) {
			t.Errorf("fmt %s prints the secret: %q", verb, s)
		}
		if s := fmt.Sprintf(verb, &final); strings.Contains(s, value[:8]) {
			t.Errorf("fmt %s of a pointer prints the secret: %q", verb, s)
		}
	}
}

func TestSecretPromptCancelDropsValue(t *testing.T) {
	var m tea.Model = NewSecretPrompt(plain, "key")
	for _, r := range "abc" {
		m, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	m, _ = m.Update(keyEsc)
	sp := m.(SecretPrompt)
	if v, ok := sp.Value(); ok || v != "" || !sp.Cancelled() {
		t.Fatalf("after esc Value() = %q, %v, cancelled=%v", v, ok, sp.Cancelled())
	}
}

func TestConfirmApprovesOnlyTheExactPhrase(t *testing.T) {
	tests := []struct {
		name     string
		keys     func(h *harness)
		approved bool
		declined bool
	}{
		{"exact phrase", func(h *harness) { h.typeText("lab-ws-01"); h.send(keyEnter) }, true, false},
		{"fixed typo", func(h *harness) {
			h.typeText("lab-ws-0x")
			h.send(keyEnter, keyBackspace)
			h.typeText("1")
			h.send(keyEnter)
		}, true, false},
		{"esc declines", func(h *harness) { h.typeText("lab-ws-01"); h.send(keyEsc) }, false, true},
		{"ctrl+c declines", func(h *harness) { h.send(keyCtrlC) }, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := start(t, NewConfirmModel(plain, fixtureConfirm()))
			tt.keys(h)
			m, ok := h.finish().(ConfirmModel)
			if !ok {
				t.Fatal("final model is not a ConfirmModel")
			}
			if m.Approved() != tt.approved || m.Declined() != tt.declined {
				t.Fatalf("approved=%v declined=%v", m.Approved(), m.Declined())
			}
		})
	}
}

func TestConfirmWithoutPhraseNeverApproves(t *testing.T) {
	req := fixtureConfirm()
	req.Phrase = ""
	var m tea.Model = NewConfirmModel(plain, req)
	m, cmd := m.Update(keyEnter)
	if cmd != nil || m.(ConfirmModel).Approved() {
		t.Fatal("an empty phrase approved the confirmation")
	}
}

func TestConfirmIgnoresInputAfterDecision(t *testing.T) {
	type step struct {
		name     string
		first    tea.Msg
		after    []tea.Msg
		approved bool
		declined bool
	}
	tests := []step{
		{
			name:     "esc then enter stays declined",
			first:    keyEsc,
			after:    []tea.Msg{keyEnter, keyBackspace, tea.KeyPressMsg{Code: 'x', Text: "x"}},
			approved: false,
			declined: true,
		},
		{
			name:     "ctrl+c then enter stays declined",
			first:    keyCtrlC,
			after:    []tea.Msg{keyEnter},
			approved: false,
			declined: true,
		},
		{
			name:     "enter then esc and edits stays approved",
			first:    keyEnter,
			after:    []tea.Msg{keyEsc, keyCtrlC, keyBackspace, tea.KeyPressMsg{Code: 'x', Text: "x"}},
			approved: true,
			declined: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m tea.Model = NewConfirmModel(plain, fixtureConfirm())
			for _, r := range "lab-ws-01" {
				m, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
			}
			var cmd tea.Cmd
			m, cmd = m.Update(tt.first)
			if cmd == nil {
				t.Fatalf("expected quit cmd on %v", tt.first)
			}
			for _, msg := range tt.after {
				m, cmd = m.Update(msg)
				if cmd != nil {
					t.Fatalf("post-terminal msg %T returned non-nil cmd", msg)
				}
			}
			cm := m.(ConfirmModel)
			if cm.Approved() != tt.approved || cm.Declined() != tt.declined {
				t.Fatalf("approved=%v declined=%v, want approved=%v declined=%v",
					cm.Approved(), cm.Declined(), tt.approved, tt.declined)
			}
			if string(cm.typed) != "lab-ws-01" {
				t.Fatalf("typed mutated after decision: got %q, want %q", string(cm.typed), "lab-ws-01")
			}
		})
	}
}

func TestSecretPromptIgnoresInputAfterTerminalState(t *testing.T) {
	tests := []struct {
		name      string
		first     tea.Msg
		after     []tea.Msg
		wantVal   string
		submitted bool
		cancelled bool
	}{
		{
			name:  "enter then esc and edits keeps submitted value",
			first: keyEnter,
			after: []tea.Msg{
				tea.KeyPressMsg{Code: 'z', Text: "z"},
				tea.PasteMsg{Content: "pasted"},
				keyBackspace,
				keyEsc,
				keyCtrlC,
			},
			wantVal:   "abc",
			submitted: true,
			cancelled: false,
		},
		{
			name:  "esc then enter and edits stays cancelled",
			first: keyEsc,
			after: []tea.Msg{
				tea.KeyPressMsg{Code: 'z', Text: "z"},
				tea.PasteMsg{Content: "pasted"},
				keyEnter,
			},
			wantVal:   "",
			submitted: false,
			cancelled: true,
		},
		{
			name:      "ctrl+c then enter stays cancelled",
			first:     keyCtrlC,
			after:     []tea.Msg{keyEnter},
			wantVal:   "",
			submitted: false,
			cancelled: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m tea.Model = NewSecretPrompt(plain, "key")
			for _, r := range "abc" {
				m, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
			}
			var cmd tea.Cmd
			m, cmd = m.Update(tt.first)
			if cmd == nil {
				t.Fatalf("expected quit cmd on %v", tt.first)
			}
			for _, msg := range tt.after {
				m, cmd = m.Update(msg)
				if cmd != nil {
					t.Fatalf("post-terminal msg %T returned non-nil cmd", msg)
				}
			}
			sp := m.(SecretPrompt)
			gotVal, gotSubmitted := sp.Value()
			if gotVal != tt.wantVal || gotSubmitted != tt.submitted || sp.Cancelled() != tt.cancelled {
				t.Fatalf("Value()=(%q, %v) Cancelled()=%v, want (%q, %v) %v",
					gotVal, gotSubmitted, sp.Cancelled(), tt.wantVal, tt.submitted, tt.cancelled)
			}
		})
	}
}

func TestRenderStatusCountsAppliedIndependentlyOfDrift(t *testing.T) {
	tests := []struct {
		name        string
		units       []contract.Status
		wantSummary string
	}{
		{
			name: "unapplied unit with drift is not counted as applied",
			units: []contract.Status{
				{Unit: contract.UnitBaseline, Applied: true},
				{Unit: contract.UnitSSH, Applied: true, Drift: []string{"config changed"}},
				{Unit: contract.UnitFirewall, Applied: false, Drift: []string{"unexpected rule"}},
				{Unit: contract.UnitMeshVPN, Applied: false},
			},
			wantSummary: "2 of 4 units applied, 2 with drift.",
		},
		{
			name: "single unapplied drifted unit",
			units: []contract.Status{
				{Unit: contract.UnitFirewall, Applied: false, Drift: []string{"unexpected rule"}},
			},
			wantSummary: "0 of 1 unit applied, 1 with drift.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RenderStatus(plain, StatusView{
				Machine: "lab-ws-01",
				Stages:  []StageStatus{{Stage: contract.StageRemote, Units: tt.units}},
			}, DefaultWidth)
			if !strings.Contains(got, tt.wantSummary) {
				t.Fatalf("RenderStatus missing %q in:\n%s", tt.wantSummary, got)
			}
		})
	}
}

// The colour theme styles output; the plain theme never does.
func TestThemeColour(t *testing.T) {
	colour := RenderPlan(NewTheme(true), fixturePlan(), DefaultWidth)
	if !strings.Contains(colour, "\x1b[") {
		t.Error("colour theme rendered no styles")
	}
	noANSI(t, RenderPlan(plain, fixturePlan(), DefaultWidth))
}

func TestTruncate(t *testing.T) {
	if got := truncate("abcdefghijkl", 10); got != "abcdefg..." {
		t.Errorf("truncate = %q", got)
	}
	if got := truncate("short", 10); got != "short" {
		t.Errorf("truncate = %q", got)
	}
}
