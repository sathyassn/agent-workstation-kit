package power_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/power"
)

const (
	cmdFVStatus  = "/usr/bin/fdesetup status"
	cmdFVList    = "/usr/bin/fdesetup list"
	cmdSSHPrint  = "/bin/launchctl print system/com.openssh.sshd"
	cmdOverrides = "/bin/launchctl print-disabled system"

	samplePerson = "lab_person"
	sampleAgent  = "lab_agent"
	sampleUUID   = "00000000-0000-4000-8000-000000000001"
)

type reply struct {
	out  string
	code int
	err  error
}

func healthyReplies() map[string]reply {
	return map[string]reply{
		cmdFVStatus:  {out: "FileVault is On.\n"},
		cmdFVList:    {out: samplePerson + "," + sampleUUID + "\n"},
		cmdSSHPrint:  {out: "system/com.openssh.sshd = {\n\tport = made-up network text\n}\n"},
		cmdOverrides: {out: "\tdisabled services = {\n\t\t\"com.openssh.sshd\" => enabled\n\t}\n"},
	}
}

func comebackUnit(replies map[string]reply, state platformtest.PowerState) (*power.Unit, *platformtest.PowerRunner, *platformtest.Runner) {
	pm := platformtest.NewPowerRunner(state)
	runner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		r, ok := replies[strings.Join(argv, " ")]
		if !ok {
			return platform.ExecResult{}, errors.New("unexpected command")
		}
		return platform.ExecResult{Stdout: r.out, ExitCode: r.code}, r.err
	})
	return power.New(power.Options{Provider: &darwin.PowerProvider{Runner: pm, Timeout: time.Minute}, Runner: runner}), pm, runner
}

func comebackInput() power.ComebackInput {
	return power.ComebackInput{
		People:             []string{samplePerson},
		ColdStartConfirmed: "2026-12-01",
		Now:                time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
	}
}

func factOf(t *testing.T, r power.ComebackReport, name power.FactName) power.Fact {
	t.Helper()
	for _, f := range r.Facts {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("the report has no fact %s", name)
	return power.Fact{}
}

func TestComebackAllYesAndChangesNothing(t *testing.T) {
	t.Parallel()
	u, pm, runner := comebackUnit(healthyReplies(), platformtest.PowerState{Sleep: "0", Restart: "1"})
	r, err := u.Comeback(t.Context(), comebackInput())
	if err != nil {
		t.Fatalf("Comeback: %v", err)
	}
	if !r.All(power.AnswerYes) || len(r.Facts) != 5 {
		t.Fatalf("report = %+v, want five times yes", r)
	}
	if !strings.Contains(r.PersonMust, "unlock the disk") || !strings.Contains(r.PersonMust, "sign in") {
		t.Fatalf("the report does not say what a person must do: %q", r.PersonMust)
	}
	if len(pm.Writes()) != 0 {
		t.Fatalf("the check changed power settings: %v", pm.Writes())
	}
	if len(runner.Calls()) != 4 {
		t.Fatalf("calls = %v, want the four reads", runner.Calls())
	}
}

// Every answer other than a clear one must be "no" or "not known".
func TestComebackAnswers(t *testing.T) {
	t.Parallel()
	const overridesHead = "disabled services = {\n"
	refused := reply{err: errors.New("operation not permitted")}
	timeout := reply{err: context.DeadlineExceeded}
	good := platformtest.PowerState{Sleep: "0", Restart: "1"}
	garbled := good
	garbled.Garbled = true
	for name, tc := range map[string]struct {
		change map[string]reply
		state  platformtest.PowerState
		input  func(*power.ComebackInput)
		fact   power.FactName
		want   power.Answer
	}{
		"restart off":              {state: platformtest.PowerState{Sleep: "0", Restart: "0"}, fact: power.FactStartsAgain, want: power.AnswerNo},
		"restart not offered":      {state: platformtest.PowerState{Sleep: "0"}, fact: power.FactStartsAgain, want: power.AnswerNotKnown},
		"restart unreadable":       {state: garbled, fact: power.FactStartsAgain, want: power.AnswerNotKnown},
		"encryption off":           {change: map[string]reply{cmdFVStatus: {out: "FileVault is Off.\n"}}, state: good, fact: power.FactDiskEncryption, want: power.AnswerNo},
		"encryption off, unlock":   {change: map[string]reply{cmdFVStatus: {out: "FileVault is Off.\n"}}, state: good, fact: power.FactPersonUnlocks, want: power.AnswerNo},
		"encryption in progress":   {change: map[string]reply{cmdFVStatus: {out: "FileVault is On.\nEncryption in progress: Percent completed = 12\n"}}, state: good, fact: power.FactDiskEncryption, want: power.AnswerNotKnown},
		"encryption refused":       {change: map[string]reply{cmdFVStatus: refused}, state: good, fact: power.FactDiskEncryption, want: power.AnswerNotKnown},
		"encryption timeout":       {change: map[string]reply{cmdFVStatus: timeout}, state: good, fact: power.FactDiskEncryption, want: power.AnswerNotKnown},
		"list needs administrator": {change: map[string]reply{cmdFVList: {code: 1}}, state: good, fact: power.FactPersonUnlocks, want: power.AnswerNotKnown},
		"list empty":               {change: map[string]reply{cmdFVList: {}}, state: good, fact: power.FactPersonUnlocks, want: power.AnswerNo},
		"list has unknown form":    {change: map[string]reply{cmdFVList: {out: "some other text\n"}}, state: good, fact: power.FactPersonUnlocks, want: power.AnswerNotKnown},
		"only the agent unlocks":   {change: map[string]reply{cmdFVList: {out: sampleAgent + "," + sampleUUID + "\n"}}, state: good, fact: power.FactPersonUnlocks, want: power.AnswerNo},
		"no people configured":     {state: good, input: func(in *power.ComebackInput) { in.People = nil }, fact: power.FactPersonUnlocks, want: power.AnswerNotKnown},
		"login off":                {change: map[string]reply{cmdSSHPrint: {code: 113}, cmdOverrides: {out: overridesHead + "\"com.openssh.sshd\" => disabled\n}\n"}}, state: good, fact: power.FactRemoteLogin, want: power.AnswerNo},
		"login never changed":      {change: map[string]reply{cmdSSHPrint: {code: 113}, cmdOverrides: {out: overridesHead + "}\n"}}, state: good, fact: power.FactRemoteLogin, want: power.AnswerNo},
		"login on until restart":   {change: map[string]reply{cmdOverrides: {out: overridesHead + "\"com.openssh.sshd\" => disabled\n}\n"}}, state: good, fact: power.FactRemoteLogin, want: power.AnswerNotKnown},
		"login has unknown word":   {change: map[string]reply{cmdOverrides: {out: overridesHead + "\"com.openssh.sshd\" => perhaps\n}\n"}}, state: good, fact: power.FactRemoteLogin, want: power.AnswerNotKnown},
		"login other exit code":    {change: map[string]reply{cmdSSHPrint: {code: 5}}, state: good, fact: power.FactRemoteLogin, want: power.AnswerNotKnown},
		"login unexpected text":    {change: map[string]reply{cmdOverrides: {out: "something else\n"}}, state: good, fact: power.FactRemoteLogin, want: power.AnswerNotKnown},
		"no cold start date":       {state: good, input: func(in *power.ComebackInput) { in.ColdStartConfirmed = "" }, fact: power.FactColdStart, want: power.AnswerNotKnown},
		"cold start in the future": {state: good, input: func(in *power.ComebackInput) { in.ColdStartConfirmed = "2027-01-01" }, fact: power.FactColdStart, want: power.AnswerNo},
		"cold start not a date":    {state: good, input: func(in *power.ComebackInput) { in.ColdStartConfirmed = "soon" }, fact: power.FactColdStart, want: power.AnswerNotKnown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			replies := healthyReplies()
			for cmd, r := range tc.change {
				replies[cmd] = r
			}
			u, _, _ := comebackUnit(replies, tc.state)
			in := comebackInput()
			if tc.input != nil {
				tc.input(&in)
			}
			r, err := u.Comeback(t.Context(), in)
			if err != nil {
				t.Fatalf("Comeback: %v", err)
			}
			if f := factOf(t, r, tc.fact); f.Answer != tc.want || f.Detail == "" {
				t.Fatalf("%s = %+v, want %q with a reason", tc.fact, f, tc.want)
			}
			if r.PersonMust != power.PersonMustText {
				t.Fatal("the report does not say what a person must do")
			}
		})
	}
}

func TestComebackShowsNoNamesAndNoNetworkDetails(t *testing.T) {
	t.Parallel()
	replies := healthyReplies()
	replies[cmdFVList] = reply{out: samplePerson + "," + sampleUUID + "\n" + sampleAgent + "," + sampleUUID + "\n"}
	u, _, _ := comebackUnit(replies, platformtest.PowerState{Sleep: "0", Restart: "1"})
	r, err := u.Comeback(t.Context(), comebackInput())
	if err != nil {
		t.Fatalf("Comeback: %v", err)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, private := range []string{samplePerson, sampleAgent, sampleUUID, "made-up network text"} {
		if strings.Contains(string(data), private) {
			t.Errorf("the report contains %q: %s", private, data)
		}
	}
	if f := factOf(t, r, power.FactPersonUnlocks); !strings.Contains(f.Detail, "disk: 2") || !strings.Contains(f.Detail, "people: 1") {
		t.Fatalf("detail = %q, want the two counts", f.Detail)
	}
}

func TestComebackStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	u, _, _ := comebackUnit(healthyReplies(), platformtest.PowerState{Sleep: "0", Restart: "1"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := u.Comeback(ctx, comebackInput()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Comeback after a cancel = %v, want Canceled", err)
	}
}
