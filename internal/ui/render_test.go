package ui_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/events"
	"github.com/sathyassn/agent-workstation-kit/internal/ui"
)

const envUpdateGolden = "WSKIT_UPDATE_GOLDEN"

func compileSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()

	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.AssertFormat()

	entries, err := fs.ReadDir(wskit.SchemaFS(), "schema/json")
	if err != nil {
		t.Fatalf("read embedded schema/json: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".schema.json") {
			continue
		}
		schemaPath := path.Join("schema/json", entry.Name())
		raw, err := fs.ReadFile(wskit.SchemaFS(), schemaPath)
		if err != nil {
			t.Fatalf("read schema %s: %v", schemaPath, err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("unmarshal schema %s: %v", schemaPath, err)
		}
		url := "https://github.com/sathyassn/agent-workstation-kit/" + schemaPath
		if err := compiler.AddResource(url, doc); err != nil {
			t.Fatalf("add resource %s: %v", url, err)
		}
	}

	targetURL := "https://github.com/sathyassn/agent-workstation-kit/" + path.Join("schema/json", name+".schema.json")
	s, err := compiler.Compile(targetURL)
	if err != nil {
		t.Fatalf("compile schema %s: %v", name, err)
	}
	return s
}

func assertValidSchema(t *testing.T, s *jsonschema.Schema, data []byte) {
	t.Helper()
	val, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("not valid JSON: %v\nraw: %q", err, string(data))
	}
	if err := s.Validate(val); err != nil {
		t.Fatalf("JSON failed schema validation: %v\nraw: %s", err, string(data))
	}
}

func checkSnapshot(t *testing.T, name, got string) {
	t.Helper()
	goldenPath := filepath.Join("..", "..", "testdata", "ui", name+".golden")
	if os.Getenv(envUpdateGolden) == "1" {
		if err := os.MkdirAll(filepath.Dir(goldenPath), 0o750); err != nil {
			t.Fatalf("create testdata/ui: %v", err)
		}
		if err := os.WriteFile(goldenPath, []byte(got), 0o600); err != nil {
			t.Fatalf("write snapshot %s: %v", goldenPath, err)
		}
		return
	}
	want, err := os.ReadFile(goldenPath) //nolint:gosec // fixed repository fixture path
	if err != nil {
		t.Fatalf("read snapshot %s (set %s=1 to create): %v", goldenPath, envUpdateGolden, err)
	}
	if got != string(want) {
		t.Fatalf("snapshot %s mismatch (set %s=1 to update)\n--- got ---\n%s--- want ---\n%s", goldenPath, envUpdateGolden, got, string(want))
	}
}

func assertNoANSIOrAnimation(t *testing.T, stream, content string) {
	t.Helper()
	if strings.ContainsRune(content, '\x1b') {
		t.Errorf("%s contains ANSI escape sequence: %q", stream, content)
	}
	if strings.ContainsRune(content, '\r') {
		t.Errorf("%s contains carriage return (animation): %q", stream, content)
	}
}

func sampleDescribe() contract.Description {
	return contract.Description{
		Unit:           contract.UnitSSH,
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitAccounts, contract.UnitFirewall, contract.UnitMeshVPN},
		Capabilities:   []contract.Capability{"systemd", "sshd"},
		OwnedPaths:     []string{"/etc/ssh/sshd_config.d/50-agent-workstation-kit.conf"},
		OwnedStateKeys: []contract.StateKey{"sshd.allow_users", "sshd.password_auth"},
		Irreversible:   nil,
		DeclaredEnv:    []string{"WSKIT_SSH_MODE"},
	}
}

func samplePlanPending() contract.Plan {
	const digestA = contract.Digest("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	const digestB = contract.Digest("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	const digestC = contract.Digest("cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc")
	return contract.Plan{
		ID:     contract.PlanID("plan-acme-ws-001-ssh-001"),
		Unit:   contract.UnitSSH,
		Digest: contract.Digest("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
		Changes: []contract.Change{
			{
				Target: "/etc/ssh/sshd_config.d/50-agent-workstation-kit.conf",
				Action: contract.ActionReplace,
				Before: digestA,
				After:  digestB,
				Risk:   contract.RiskHigh,
			},
			{
				Target: "/etc/ssh/sshd_config.d/90-lab.conf",
				Action: contract.ActionCreate,
				After:  digestC,
				Risk:   contract.RiskLow,
			},
		},
		NonDefaults: []contract.ConfigKey{"network.ssh.port"},
	}
}

func samplePlanSkipped() contract.Plan {
	skipped := contract.OutcomeSkipped
	return contract.Plan{
		ID:        contract.PlanID("plan-lab-ws-01-snapshots-002"),
		Unit:      contract.UnitSnapshots,
		Digest:    contract.Digest("fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"),
		BlockedBy: []string{"unsupported on darwin"},
		Outcome:   &skipped,
	}
}

func sampleHandover() contract.Handover {
	undo := "Run sudo /opt/agent-workstation-kit/bin/wskit ssh revert --apply"
	return contract.Handover{
		SchemaVersion: 1,
		Machine:       "acme-ws-001",
		Account:       "admin-01",
		Step:          "Enrol mesh VPN and verify SSH access from a second device",
		Command: contract.HandoverCommand{
			Argv:    []string{"sudo", "/opt/agent-workstation-kit/bin/wskit", "setup", "--stage", "remote", "--apply"},
			Display: "sudo /opt/agent-workstation-kit/bin/wskit setup --stage remote --apply --approve-plan SHORT-DIGEST",
		},
		Why:    "Root remote-access changes require typed approval and a live second session.",
		Verify: contract.HandoverVerify{Argv: []string{"wskit", "status", "--json"}},
		Undo:   &undo,
		Probe:  &contract.Probe{Argv: []string{"wskit", "next", "--json"}},
		Status: contract.HandoverOpen,
	}
}

func sampleNext() contract.Next {
	stage := contract.StageRemote
	unit := contract.UnitSSH
	owner := "admin-01"
	gate := "G1"
	logPath := "/var/log/agent-workstation-kit/run-lab-ws-01-ssh.jsonl"
	outcome := contract.OutcomeDeferred
	ho := sampleHandover()
	return contract.Next{
		SchemaVersion: 1,
		RunID:         contract.RunID("run-lab-ws-01-20261123T120500Z"),
		Stage:         &stage,
		Unit:          &unit,
		Owner:         &owner,
		Root:          true,
		Gate:          &gate,
		PreviewArgv:   []string{"sudo", "/opt/agent-workstation-kit/bin/wskit", "ssh", "apply"},
		ApplyArgv:     []string{"sudo", "/opt/agent-workstation-kit/bin/wskit", "ssh", "apply", "--apply"},
		Handover:      &ho,
		Probe:         &contract.Probe{Argv: []string{"wskit", "next", "--json"}},
		LogPath:       &logPath,
		BlockedBy:     []string{"gate G1 access readiness"},
		Outcome:       &outcome,
	}
}

func sampleStatus() contract.Status {
	const digest1 = contract.Digest("1111111111111111111111111111111111111111111111111111111111111111")
	const digest2 = contract.Digest("2222222222222222222222222222222222222222222222222222222222222222")
	const digest3 = contract.Digest("3333333333333333333333333333333333333333333333333333333333333333")
	return contract.Status{
		Unit:    contract.UnitFirewall,
		Applied: true,
		LastReceipt: &contract.Receipt{
			RunID:      contract.RunID("run-acme-ws-001-20261123T121500Z"),
			Unit:       contract.UnitFirewall,
			PlanDigest: digest1,
			Changes: []contract.AppliedChange{
				{
					Change: contract.Change{
						Target: "/etc/ufw/user.rules",
						Action: contract.ActionReplace,
						Before: digest2,
						After:  digest3,
						Risk:   contract.RiskHigh,
					},
					Backup: contract.BackupRef("backup-acme-ws-001-firewall-001"),
				},
			},
			Time:    time.Date(2026, 11, 23, 12, 15, 30, 0, time.UTC),
			Outcome: contract.OutcomeVerified,
		},
	}
}

func sampleExplain() contract.Explain {
	return contract.Explain{
		SchemaVersion:    1,
		Subject:          "ssh",
		What:             "Hardens OpenSSH for named-user key-only login over the mesh VPN.",
		Why:              "Prevents password guessing and restricts administrative access.",
		Options:          []string{"enabled", "disabled"},
		Default:          json.RawMessage(`"enabled"`),
		Risk:             "high: misconfiguration can lock out remote logins.",
		Undo:             "Run wskit ssh revert --apply.",
		ManualEquivalent: "Install /etc/ssh/sshd_config.d/50-agent-workstation-kit.conf and reload ssh.",
		Sources: []contract.ExplainSource{
			{
				URL:          "https://man.openbsd.org/sshd_config",
				Purpose:      "Authoritative OpenSSH server configuration manual",
				LastVerified: "2026-11-22",
			},
		},
	}
}

func sampleFailure() contract.Failure {
	backup := contract.BackupRef("backup-acme-ws-001-ssh-001")
	return contract.Failure{
		SchemaVersion: 1,
		Unit:          contract.UnitSSH,
		Step:          contract.StepVerify,
		ErrorClass:    "verify",
		Message:       "sshd -t rejected the generated drop-in file",
		Suggested:     "Inspect the log, fix the profile setting and re-run wskit ssh apply.",
		Log:           "/var/log/agent-workstation-kit/run-acme-ws-001-ssh.jsonl",
		Backup:        &backup,
	}
}

func sampleCLIError() contract.CLIError {
	rule := "root-staged-binary-only"
	return contract.CLIError{
		SchemaVersion: 1,
		Code:          contract.ExitNotStagedRoot,
		Class:         "refused",
		Message:       "root execution must run from the staged binary",
		Rule:          &rule,
	}
}

func sampleEvents() []contract.Event {
	base := time.Date(2026, 11, 23, 12, 20, 0, 0, time.UTC)
	runID := contract.RunID("run-acme-ws-001-20261123T122000Z")
	return []contract.Event{
		{
			Seq:   1,
			Time:  base,
			RunID: runID,
			Unit:  contract.UnitSSH,
			Step:  contract.StepApply,
			Kind:  contract.EventStepStart,
			Text:  "starting apply for ssh",
		},
		{
			Seq:   2,
			Time:  base.Add(time.Second),
			RunID: runID,
			Unit:  contract.UnitSSH,
			Step:  contract.StepApply,
			Kind:  contract.EventCommand,
			Text:  "running sshd -t",
			Data:  map[contract.DataKey]string{contract.DataArgv0: "sshd"},
		},
		{
			Seq:   3,
			Time:  base.Add(2 * time.Second),
			RunID: runID,
			Unit:  contract.UnitSSH,
			Step:  contract.StepApply,
			Kind:  contract.EventOutput,
			Text:  "SUPPRESSED_TOOL_OUTPUT_LINE_1",
		},
		{
			Seq:   4,
			Time:  base.Add(3 * time.Second),
			RunID: runID,
			Unit:  contract.UnitSSH,
			Step:  contract.StepApply,
			Kind:  contract.EventChange,
			Text:  "replaced /etc/ssh/sshd_config.d/50-agent-workstation-kit.conf",
			Data: map[contract.DataKey]string{
				contract.DataPath:   "/etc/ssh/sshd_config.d/50-agent-workstation-kit.conf",
				contract.DataAction: string(contract.ActionReplace),
				contract.DataDigest: "4444444444444444444444444444444444444444444444444444444444444444",
			},
		},
		{
			Seq:   5,
			Time:  base.Add(4 * time.Second),
			RunID: runID,
			Unit:  contract.UnitSSH,
			Step:  contract.StepApply,
			Kind:  contract.EventProgress,
			Text:  "reloading sshd",
			Data:  map[contract.DataKey]string{contract.DataCount: "1"},
		},
		{
			Seq:   6,
			Time:  base.Add(5 * time.Second),
			RunID: runID,
			Unit:  contract.UnitSSH,
			Step:  contract.StepApply,
			Kind:  contract.EventCoalesced,
			Text:  "4 progress updates skipped",
			Data:  map[contract.DataKey]string{contract.DataCount: "4"},
		},
		{
			Seq:   7,
			Time:  base.Add(6 * time.Second),
			RunID: runID,
			Unit:  contract.UnitSSH,
			Step:  contract.StepApply,
			Kind:  contract.EventWarning,
			Text:  "dead-man timer remains armed until verified",
		},
		{
			Seq:   8,
			Time:  base.Add(7 * time.Second),
			RunID: runID,
			Unit:  contract.UnitSSH,
			Step:  contract.StepApply,
			Kind:  contract.EventStepEnd,
			Text:  "finished apply for ssh",
		},
	}
}

func TestJSONSnapshotsAndSchemaFraming(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		schema string
		render func(fe ui.Frontend) error
	}{
		{name: "json-describe", schema: "describe", render: func(fe ui.Frontend) error { return fe.RenderDescribe(sampleDescribe()) }},
		{name: "json-plan-pending", schema: "plan", render: func(fe ui.Frontend) error { return fe.RenderPlan(samplePlanPending()) }},
		{name: "json-plan-skipped", schema: "plan", render: func(fe ui.Frontend) error { return fe.RenderPlan(samplePlanSkipped()) }},
		{name: "json-next", schema: "next", render: func(fe ui.Frontend) error { return fe.RenderNext(sampleNext()) }},
		{name: "json-status", schema: "status", render: func(fe ui.Frontend) error { return fe.RenderStatus(sampleStatus()) }},
		{name: "json-explain", schema: "explain", render: func(fe ui.Frontend) error { return fe.RenderExplain(sampleExplain()) }},
		{name: "json-handover", schema: "handover", render: func(fe ui.Frontend) error { return fe.RenderHandover(sampleHandover()) }},
		{name: "json-failure", schema: "failure", render: func(fe ui.Frontend) error { return fe.RenderFailure(sampleFailure()) }},
		{name: "json-error", schema: "error", render: func(fe ui.Frontend) error { return fe.RenderError(sampleCLIError()) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			schema := compileSchema(t, tc.schema)
			var out, errOut bytes.Buffer
			fe, err := ui.New(ui.Options{
				Profile: ui.ResolveProfile(ui.ModeInput{JSON: true}),
				Stdout:  &out,
				Stderr:  &errOut,
			})
			if err != nil {
				t.Fatalf("ui.New: %v", err)
			}
			if err := tc.render(fe); err != nil {
				t.Fatalf("render %s: %v", tc.name, err)
			}
			if errOut.Len() != 0 {
				t.Fatalf("expected empty stderr for result-only render, got %q", errOut.String())
			}
			assertNoANSIOrAnimation(t, "stdout", out.String())
			assertValidSchema(t, schema, out.Bytes())
			checkSnapshot(t, tc.name, out.String())
		})
	}
}

func TestJSONStreamSeparationEventsAndResult(t *testing.T) {
	t.Parallel()

	eventSchema := compileSchema(t, "event")
	statusSchema := compileSchema(t, "status")

	var out, errOut bytes.Buffer
	fe, err := ui.New(ui.Options{
		Profile: ui.ResolveProfile(ui.ModeInput{
			JSON:      true,
			StdoutTTY: true,
			StderrTTY: true,
			Getenv:    envFunc(map[string]string{ui.EnvPlain: ui.EnvPlainEnabled}),
		}),
		Stdout: &out,
		Stderr: &errOut,
	})
	if err != nil {
		t.Fatalf("ui.New: %v", err)
	}
	if fe.Mode() != ui.ModeJSON {
		t.Fatalf("Mode() = %q, want %q", fe.Mode(), ui.ModeJSON)
	}

	for _, ev := range sampleEvents() {
		if err := fe.RenderEvent(ev); err != nil {
			t.Fatalf("RenderEvent(seq=%d): %v", ev.Seq, err)
		}
	}
	if err := fe.RenderStatus(sampleStatus()); err != nil {
		t.Fatalf("RenderStatus: %v", err)
	}

	// Stdout must contain exactly one valid status JSON document.
	if got := strings.Count(out.String(), "\n"); got != 1 {
		t.Fatalf("stdout line count = %d, want 1: %q", got, out.String())
	}
	assertValidSchema(t, statusSchema, out.Bytes())

	// Stderr must contain ONLY JSON-line events, never EventOutput.
	errText := errOut.String()
	sc := bufio.NewScanner(strings.NewReader(errText))
	var count int
	for sc.Scan() {
		line := sc.Bytes()
		count++
		assertValidSchema(t, eventSchema, line)
		if bytes.Contains(line, []byte("SUPPRESSED_TOOL_OUTPUT_LINE_1")) {
			t.Fatalf("tool output leaked to JSON stderr: %s", line)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan stderr: %v", err)
	}
	// sampleEvents has 8 events, 1 of which is EventOutput -> 7 lines on stderr.
	if count != 7 {
		t.Fatalf("JSON event lines on stderr = %d, want 7", count)
	}

	checkSnapshot(t, "json-events-stderr", errText)

	// Second result on stdout must be refused so stdout stays one valid JSON document.
	if err := fe.RenderError(sampleCLIError()); !errors.Is(err, ui.ErrResultAlreadyWritten) {
		t.Fatalf("second stdout result err = %v, want ErrResultAlreadyWritten", err)
	}
}

func TestPlainSnapshots(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		wantStderr bool
		render     func(fe ui.Frontend) error
	}{
		{name: "plain-describe", render: func(fe ui.Frontend) error { return fe.RenderDescribe(sampleDescribe()) }},
		{name: "plain-plan-pending", render: func(fe ui.Frontend) error { return fe.RenderPlan(samplePlanPending()) }},
		{name: "plain-plan-skipped", render: func(fe ui.Frontend) error { return fe.RenderPlan(samplePlanSkipped()) }},
		{name: "plain-next", render: func(fe ui.Frontend) error { return fe.RenderNext(sampleNext()) }},
		{name: "plain-status", render: func(fe ui.Frontend) error { return fe.RenderStatus(sampleStatus()) }},
		{name: "plain-explain", render: func(fe ui.Frontend) error { return fe.RenderExplain(sampleExplain()) }},
		{name: "plain-handover", render: func(fe ui.Frontend) error { return fe.RenderHandover(sampleHandover()) }},
		{name: "plain-failure", wantStderr: true, render: func(fe ui.Frontend) error { return fe.RenderFailure(sampleFailure()) }},
		{name: "plain-error", wantStderr: true, render: func(fe ui.Frontend) error { return fe.RenderError(sampleCLIError()) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out, errOut bytes.Buffer
			fe, err := ui.New(ui.Options{
				Profile: ui.ResolveProfile(ui.ModeInput{Plain: true}),
				Stdout:  &out,
				Stderr:  &errOut,
			})
			if err != nil {
				t.Fatalf("ui.New: %v", err)
			}
			if err := tc.render(fe); err != nil {
				t.Fatalf("render %s: %v", tc.name, err)
			}
			assertNoANSIOrAnimation(t, "stdout", out.String())
			assertNoANSIOrAnimation(t, "stderr", errOut.String())
			if tc.wantStderr {
				if out.Len() != 0 {
					t.Fatalf("expected empty stdout, got %q", out.String())
				}
				checkSnapshot(t, tc.name, errOut.String())
				return
			}
			if errOut.Len() != 0 {
				t.Fatalf("expected empty stderr, got %q", errOut.String())
			}
			checkSnapshot(t, tc.name, out.String())
		})
	}
}

func TestPlainEventsSnapshot(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer
	fe, err := ui.New(ui.Options{
		Profile: ui.ResolveProfile(ui.ModeInput{Plain: true}),
		Stdout:  &out,
		Stderr:  &errOut,
	})
	if err != nil {
		t.Fatalf("ui.New: %v", err)
	}
	for _, ev := range sampleEvents() {
		if err := fe.RenderEvent(ev); err != nil {
			t.Fatalf("RenderEvent(seq=%d): %v", ev.Seq, err)
		}
	}
	if out.Len() != 0 {
		t.Fatalf("plain events wrote to stdout: %q", out.String())
	}
	assertNoANSIOrAnimation(t, "stderr", errOut.String())
	if strings.Contains(errOut.String(), "SUPPRESSED_TOOL_OUTPUT_LINE_1") {
		t.Fatalf("tool output leaked to plain stderr: %q", errOut.String())
	}
	checkSnapshot(t, "plain-events-stderr", errOut.String())
}

func TestAccessibilityNoColorAnimationOrPrompt(t *testing.T) {
	t.Parallel()

	inputs := []struct {
		name string
		in   ui.ModeInput
	}{
		{
			name: "EnvNoColour on tty",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvNoColour: "1", ui.EnvTerm: "xterm-256color"}),
			},
		},
		{
			name: "TERM=dumb on tty",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: ui.TermDumb}),
			},
		},
		{
			name: "non-terminal",
			in: ui.ModeInput{
				StdoutTTY: false,
				StderrTTY: false,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}),
			},
		},
		{
			name: "WSKIT_PLAIN=1",
			in: ui.ModeInput{
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvPlain: ui.EnvPlainEnabled}),
			},
		},
		{
			name: "json mode",
			in: ui.ModeInput{
				JSON:      true,
				StdoutTTY: true,
				StderrTTY: true,
				Getenv:    envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}),
			},
		},
	}

	hostileEvent := contract.Event{
		Seq:   9,
		Time:  time.Date(2026, 11, 23, 12, 25, 0, 0, time.UTC),
		RunID: contract.RunID("run-lab-ws-01-09"),
		Unit:  contract.UnitShell,
		Step:  contract.StepApply,
		Kind:  contract.EventWarning,
		Text:  "\x1b[31mcoloured\x1b[0m\rspinner\nnext",
	}

	for _, tc := range inputs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prof := ui.ResolveProfile(tc.in)
			if prof.Accessibility.Colour {
				t.Fatalf("Colour = true, want false for %s", tc.name)
			}
			if prof.Accessibility.Animation {
				t.Fatalf("Animation = true, want false for %s", tc.name)
			}
			if prof.Accessibility.Prompts {
				t.Fatalf("Prompts = true, want false for %s", tc.name)
			}

			var out, errOut bytes.Buffer
			fe, err := ui.New(ui.Options{
				Profile: prof,
				Stdout:  &out,
				Stderr:  &errOut,
			})
			if err != nil {
				t.Fatalf("ui.New: %v", err)
			}
			if fe.Profile().Mode != fe.Mode() {
				t.Fatalf("Profile().Mode = %q disagrees with Mode() = %q", fe.Profile().Mode, fe.Mode())
			}
			if fe.Profile().Accessibility.Prompts {
				t.Fatalf("Profile().Accessibility.Prompts = true for %s", tc.name)
			}

			if err := fe.RenderEvent(hostileEvent); err != nil {
				t.Fatalf("RenderEvent: %v", err)
			}
			if err := fe.RenderPlan(samplePlanPending()); err != nil {
				t.Fatalf("RenderPlan: %v", err)
			}

			assertNoANSIOrAnimation(t, "stdout", out.String())
			assertNoANSIOrAnimation(t, "stderr", errOut.String())

			if _, err := fe.Prompt(context.Background(), ui.PromptRequest{Label: "secret", Secret: true}); !errors.Is(err, ui.ErrPromptsDisabled) {
				t.Fatalf("Prompt err = %v, want ErrPromptsDisabled", err)
			}
			if _, err := fe.Confirm(context.Background(), ui.ConfirmRequest{Label: "proceed?"}); !errors.Is(err, ui.ErrPromptsDisabled) {
				t.Fatalf("Confirm err = %v, want ErrPromptsDisabled", err)
			}
		})
	}
}

func TestToolOutputNeverReachesTerminalInJSONOrPlain(t *testing.T) {
	t.Parallel()

	const marker = "PRIVATE_TOOL_STDOUT_NEVER_PRINT_THIS_12345"

	modes := []struct {
		name    string
		profile ui.Profile
		verbose bool
		quiet   bool
	}{
		{name: "json-default", profile: ui.ResolveProfile(ui.ModeInput{JSON: true})},
		{name: "json-verbose", profile: ui.ResolveProfile(ui.ModeInput{JSON: true}), verbose: true},
		{name: "json-quiet", profile: ui.ResolveProfile(ui.ModeInput{JSON: true}), quiet: true},
		{name: "plain-default", profile: ui.ResolveProfile(ui.ModeInput{Plain: true})},
		{name: "plain-verbose", profile: ui.ResolveProfile(ui.ModeInput{Plain: true}), verbose: true},
		{name: "plain-quiet", profile: ui.ResolveProfile(ui.ModeInput{Plain: true}), quiet: true},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Run end-to-end through the real events.Sink into ui.ConsumeEvents.
			logPath := filepath.Join(t.TempDir(), "run.jsonl")
			logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // temp test file
			if err != nil {
				t.Fatalf("create run log: %v", err)
			}
			t.Cleanup(func() { _ = logFile.Close() })

			uiCh := make(chan contract.Event, 16)
			sink, err := events.New(events.Options{
				Log: logFile,
				OpenLog: func() (io.ReadCloser, error) {
					return os.Open(logPath) //nolint:gosec // temp test file
				},
				UI: uiCh,
			})
			if err != nil {
				t.Fatalf("events.New: %v", err)
			}

			var out, errOut bytes.Buffer
			fe, err := ui.New(ui.Options{
				Profile: tc.profile,
				Stdout:  &out,
				Stderr:  &errOut,
				Verbose: tc.verbose,
				Quiet:   tc.quiet,
			})
			if err != nil {
				t.Fatalf("ui.New: %v", err)
			}

			consumeErr := make(chan error, 1)
			go func() {
				consumeErr <- ui.ConsumeEvents(context.Background(), fe, uiCh)
			}()

			ts := time.Date(2026, 11, 23, 12, 30, 0, 0, time.UTC)
			runID := contract.RunID("run-acme-ws-001-tool-output")
			sink.Deliver(contract.Event{Seq: 1, Time: ts, RunID: runID, Unit: contract.UnitPackages, Step: contract.StepApply, Kind: contract.EventStepStart, Text: "starting packages"})
			sink.Deliver(contract.Event{Seq: 2, Time: ts, RunID: runID, Unit: contract.UnitPackages, Step: contract.StepApply, Kind: contract.EventOutput, Text: marker})
			sink.Deliver(contract.Event{Seq: 3, Time: ts, RunID: runID, Unit: contract.UnitPackages, Step: contract.StepApply, Kind: contract.EventStepEnd, Text: "finished packages"})

			if err := sink.Close(context.Background()); err != nil {
				t.Fatalf("sink.Close: %v", err)
			}
			close(uiCh)
			if err := <-consumeErr; err != nil {
				t.Fatalf("ConsumeEvents: %v", err)
			}

			if strings.Contains(out.String(), marker) {
				t.Fatalf("tool output reached stdout in %s: %q", tc.name, out.String())
			}
			if strings.Contains(errOut.String(), marker) {
				t.Fatalf("tool output reached stderr in %s: %q", tc.name, errOut.String())
			}

			// Prove the tool output WAS durably recorded in the run log.
			logBytes, err := os.ReadFile(logPath) //nolint:gosec // temp test file
			if err != nil {
				t.Fatalf("read run log: %v", err)
			}
			if !strings.Contains(string(logBytes), marker) {
				t.Fatalf("run log missing tool output marker %q", marker)
			}
		})
	}
}

func TestEventSinkConcurrencyAndFraming(t *testing.T) {
	t.Parallel()

	eventSchema := compileSchema(t, "event")
	var out, errOut bytes.Buffer
	fe, err := ui.New(ui.Options{
		Profile: ui.ResolveProfile(ui.ModeInput{JSON: true}),
		Stdout:  &out,
		Stderr:  &errOut,
	})
	if err != nil {
		t.Fatalf("ui.New: %v", err)
	}
	sink := ui.NewEventSink(fe)

	const goroutines uint64 = 8
	const perG uint64 = 25
	var wg sync.WaitGroup
	wg.Add(int(goroutines))
	for g := range goroutines {
		go func(id uint64) {
			defer wg.Done()
			for i := range perG {
				seq := id*perG + i + 1
				kind := contract.EventProgress
				if i%5 == 0 {
					kind = contract.EventOutput
				}
				sink.Deliver(contract.Event{
					Seq:   seq,
					Time:  time.Date(2026, 11, 23, 12, 40, 0, 0, time.UTC),
					RunID: contract.RunID("run-race-01"),
					Unit:  contract.UnitShell,
					Step:  contract.StepApply,
					Kind:  kind,
					Text:  "concurrent event",
				})
			}
		}(g)
	}
	wg.Wait()
	if err := sink.Err(); err != nil {
		t.Fatalf("EventSink.Err: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("events wrote to stdout: %q", out.String())
	}

	sc := bufio.NewScanner(&errOut)
	var lines int
	for sc.Scan() {
		lines++
		assertValidSchema(t, eventSchema, sc.Bytes())
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan stderr: %v", err)
	}
	// 1 in 5 events is EventOutput (suppressed), so 8 * 20 = 160 lines expected.
	if lines != 160 {
		t.Fatalf("stderr event lines = %d, want 160", lines)
	}
}

func TestNewValidation(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	cases := []struct {
		name string
		opts ui.Options
	}{
		{name: "missing mode", opts: ui.Options{Stdout: &buf, Stderr: &buf}},
		{name: "missing stdout", opts: ui.Options{Profile: ui.ResolveProfile(ui.ModeInput{Plain: true}), Stderr: &buf}},
		{name: "missing stderr", opts: ui.Options{Profile: ui.ResolveProfile(ui.ModeInput{Plain: true}), Stdout: &buf}},
		{name: "verbose and quiet together", opts: ui.Options{
			Profile: ui.ResolveProfile(ui.ModeInput{Plain: true}),
			Stdout:  &buf,
			Stderr:  &buf,
			Verbose: true,
			Quiet:   true,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ui.New(tc.opts); !errors.Is(err, ui.ErrInvalidOptions) {
				t.Fatalf("ui.New(%s) err = %v, want ErrInvalidOptions", tc.name, err)
			}
		})
	}
}

func TestStripANSIAndSingleLine(t *testing.T) {
	t.Parallel()
	in := "\x1b[1;31merror:\x1b[0m \x1b]0;title\x07line1\r\nline2\rline3\n"
	got := ui.SingleLine(ui.StripANSI(in))
	want := "error: line1 line2 line3"
	if got != want {
		t.Fatalf("sanitised = %q, want %q", got, want)
	}
}

// TestPlainErrorKeepsItsLines: a command that an error shows ends where its line
// ends, and no later line can look like a message of its own.
func TestPlainErrorKeepsItsLines(t *testing.T) {
	t.Parallel()
	var out, errOut bytes.Buffer
	fe, err := ui.New(ui.Options{Profile: ui.ResolveProfile(ui.ModeInput{Plain: true}), Stdout: &out, Stderr: &errOut})
	if err != nil {
		t.Fatalf("ui.New: %v", err)
	}
	e := sampleCLIError()
	e.Message = "files stay:\n  /a: edited\n    run: rm '/a'\r\n\nwskit: \x1b[31mall\rgood\x1b[0m\n"
	if err := fe.RenderError(e); err != nil {
		t.Fatalf("RenderError: %v", err)
	}
	want := "wskit: files stay:\n  /a: edited\n    run: rm '/a'\n  wskit: all good\n"
	if errOut.String() != want || out.Len() != 0 {
		t.Fatalf("stderr = %q, stdout = %q; want %q", errOut.String(), out.String(), want)
	}
}

func TestPlainVerboseAndQuiet(t *testing.T) {
	t.Parallel()

	t.Run("verbose includes data keys and digests", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		fe, err := ui.New(ui.Options{
			Profile: ui.ResolveProfile(ui.ModeInput{Plain: true}),
			Stdout:  &out,
			Stderr:  &errOut,
			Verbose: true,
		})
		if err != nil {
			t.Fatalf("ui.New: %v", err)
		}
		if err := fe.RenderPlan(samplePlanPending()); err != nil {
			t.Fatalf("RenderPlan: %v", err)
		}
		if err := fe.RenderStatus(sampleStatus()); err != nil {
			t.Fatalf("RenderStatus: %v", err)
		}
		for _, ev := range sampleEvents() {
			if err := fe.RenderEvent(ev); err != nil {
				t.Fatalf("RenderEvent: %v", err)
			}
		}
		if !strings.Contains(out.String(), "before=aaaa") || !strings.Contains(out.String(), "backup: backup-acme-ws-001-firewall-001") {
			t.Fatalf("verbose stdout missing expected detail:\n%s", out.String())
		}
		if !strings.Contains(errOut.String(), "action=replace") {
			t.Fatalf("verbose stderr missing event data keys:\n%s", errOut.String())
		}
		if strings.Contains(errOut.String(), "SUPPRESSED_TOOL_OUTPUT_LINE_1") {
			t.Fatalf("verbose plain leaked tool output:\n%s", errOut.String())
		}
	})

	t.Run("quiet suppresses events but keeps results and errors", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		fe, err := ui.New(ui.Options{
			Profile: ui.ResolveProfile(ui.ModeInput{Plain: true}),
			Stdout:  &out,
			Stderr:  &errOut,
			Quiet:   true,
		})
		if err != nil {
			t.Fatalf("ui.New: %v", err)
		}
		for _, ev := range sampleEvents() {
			if err := fe.RenderEvent(ev); err != nil {
				t.Fatalf("RenderEvent: %v", err)
			}
		}
		if errOut.Len() != 0 {
			t.Fatalf("quiet mode emitted events on stderr: %q", errOut.String())
		}
		if err := fe.RenderStatus(sampleStatus()); err != nil {
			t.Fatalf("RenderStatus: %v", err)
		}
		if err := fe.RenderError(sampleCLIError()); err != nil {
			t.Fatalf("RenderError: %v", err)
		}
		if !strings.Contains(out.String(), "STATUS firewall") {
			t.Fatalf("quiet mode dropped status result: %q", out.String())
		}
		if !strings.Contains(errOut.String(), "wskit: root execution") {
			t.Fatalf("quiet mode dropped CLI error: %q", errOut.String())
		}
	})
}

func TestTUIFactoryAndConsumeEventsCancel(t *testing.T) {
	t.Parallel()

	var out, errOut bytes.Buffer
	called := false
	fe, err := ui.New(ui.Options{
		Profile: ui.ResolveProfile(ui.ModeInput{StdoutTTY: true, StderrTTY: true}),
		Stdout:  &out,
		Stderr:  &errOut,
		TUIFactory: func(o ui.Options) (ui.Frontend, error) {
			called = true
			return ui.NewPlain(o)
		},
	})
	if err != nil {
		t.Fatalf("ui.New with TUIFactory: %v", err)
	}
	if !called {
		t.Fatal("expected TUIFactory to be invoked for ModeTUI")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ch := make(chan contract.Event)
	if err := ui.ConsumeEvents(ctx, fe, ch); !errors.Is(err, context.Canceled) {
		t.Fatalf("ConsumeEvents cancelled err = %v, want context.Canceled", err)
	}
}

func sampleHandoverQuoted() contract.Handover {
	return contract.Handover{
		SchemaVersion: 1,
		Machine:       "acme-ws-001",
		Account:       "admin-01",
		Step:          "Run root setup with a spaced profile path",
		Command: contract.HandoverCommand{
			Argv: []string{
				"sudo",
				"/opt/agent-workstation-kit/bin/wskit",
				"setup",
				"--config",
				"/etc/agent kit/acme's profile.toml",
				"--note",
				"$(id);true",
			},
		},
		Why: "Root changes with spaces and shell characters must copy cleanly.",
		Verify: contract.HandoverVerify{
			Argv: []string{"wskit", "status", "--config", "/etc/agent kit/acme's profile.toml", "--json"},
		},
		Probe: &contract.Probe{
			Argv: []string{"wskit", "next", "--config", "/etc/agent kit/acme's profile.toml", "--json"},
		},
		Status: contract.HandoverOpen,
	}
}

func sampleNextQuoted() contract.Next {
	stage := contract.StageRemote
	unit := contract.UnitSSH
	owner := "admin-01"
	gate := "G1"
	logPath := "/var/log/agent-workstation-kit/run-lab-ws-01-ssh.jsonl"
	outcome := contract.OutcomeDeferred
	ho := sampleHandoverQuoted()
	return contract.Next{
		SchemaVersion: 1,
		RunID:         contract.RunID("run-lab-ws-01-20261123T120500Z"),
		Stage:         &stage,
		Unit:          &unit,
		Owner:         &owner,
		Root:          true,
		Gate:          &gate,
		PreviewArgv:   []string{"sudo", "/opt/agent-workstation-kit/bin/wskit", "ssh", "apply", "--config", "/etc/agent kit/host 01.toml"},
		ApplyArgv:     []string{"sudo", "/opt/agent-workstation-kit/bin/wskit", "ssh", "apply", "--config", "/etc/agent kit/host 01.toml", "--apply"},
		Handover:      &ho,
		Probe:         &contract.Probe{Argv: []string{"wskit", "next", "--config", "/etc/agent kit/host 01.toml", "--json"}},
		LogPath:       &logPath,
		BlockedBy:     []string{"gate G1 access readiness"},
		Outcome:       &outcome,
	}
}

func TestNoColorDisablesPromptsAndFallbackProfileMatchesPlain(t *testing.T) {
	t.Parallel()

	t.Run("TUIFactory receives Prompts=false under NO_COLOR on tty", func(t *testing.T) { //nolint:misspell // standard env var name
		t.Parallel()
		var out, errOut bytes.Buffer
		var seen ui.Profile
		called := false
		prof := ui.ResolveProfile(ui.ModeInput{
			StdoutTTY: true,
			StderrTTY: true,
			Width:     90,
			Getenv:    envFunc(map[string]string{ui.EnvNoColour: "1", ui.EnvTerm: "xterm-256color"}),
		})
		_, err := ui.New(ui.Options{
			Profile: prof,
			Stdout:  &out,
			Stderr:  &errOut,
			TUIFactory: func(o ui.Options) (ui.Frontend, error) {
				called = true
				seen = o.Profile
				return ui.NewPlain(o)
			},
		})
		if err != nil {
			t.Fatalf("ui.New: %v", err)
		}
		if !called {
			t.Fatal("expected TUIFactory to be called for ModeTUI")
		}
		if seen.Mode != ui.ModeTUI {
			t.Fatalf("TUIFactory saw Mode = %q, want %q", seen.Mode, ui.ModeTUI)
		}
		if !seen.Accessibility.NoColour || seen.Accessibility.Colour || seen.Accessibility.Animation || seen.Accessibility.Prompts {
			t.Fatalf("TUIFactory saw Accessibility = %+v, want NoColour=true and Colour/Animation/Prompts=false", seen.Accessibility)
		}
	})

	t.Run("nil TUIFactory fallback reports plain mode and plain accessibility", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		prof := ui.ResolveProfile(ui.ModeInput{
			StdoutTTY: true,
			StderrTTY: true,
			Width:     60,
			Getenv:    envFunc(map[string]string{ui.EnvTerm: "xterm-256color"}),
		})
		fe, err := ui.New(ui.Options{
			Profile: prof,
			Stdout:  &out,
			Stderr:  &errOut,
		})
		if err != nil {
			t.Fatalf("ui.New: %v", err)
		}
		if fe.Mode() != ui.ModePlain {
			t.Fatalf("Mode() = %q, want %q", fe.Mode(), ui.ModePlain)
		}
		got := fe.Profile()
		if got.Mode != ui.ModePlain {
			t.Fatalf("Profile().Mode = %q, want %q", got.Mode, ui.ModePlain)
		}
		if !got.Accessibility.NoColour || got.Accessibility.Colour || got.Accessibility.Animation || got.Accessibility.Prompts {
			t.Fatalf("fallback Profile().Accessibility = %+v, want plain constraints", got.Accessibility)
		}
		if got.Accessibility.Width != 60 || !got.Accessibility.Narrow {
			t.Fatalf("fallback geometry = (Width=%d, Narrow=%v), want (60, true)", got.Accessibility.Width, got.Accessibility.Narrow)
		}
	})

	t.Run("NewPlain normalises a ModeTUI profile to ModePlain", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		fe, err := ui.NewPlain(ui.Options{
			Profile: ui.ResolveProfile(ui.ModeInput{StdoutTTY: true, StderrTTY: true, Width: 120}),
			Stdout:  &out,
			Stderr:  &errOut,
		})
		if err != nil {
			t.Fatalf("ui.NewPlain: %v", err)
		}
		got := fe.Profile()
		if got.Mode != ui.ModePlain || !got.Accessibility.NoColour || got.Accessibility.Colour || got.Accessibility.Animation || got.Accessibility.Prompts {
			t.Fatalf("NewPlain Profile() = %+v, want ModePlain with plain accessibility", got)
		}
		if got.Accessibility.Width != 120 || got.Accessibility.Narrow {
			t.Fatalf("NewPlain geometry = (Width=%d, Narrow=%v), want (120, false)", got.Accessibility.Width, got.Accessibility.Narrow)
		}
	})
}

func TestPlainArgvShellQuoting(t *testing.T) {
	t.Parallel()

	t.Run("plain-handover-quoted", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		fe, err := ui.New(ui.Options{
			Profile: ui.ResolveProfile(ui.ModeInput{Plain: true}),
			Stdout:  &out,
			Stderr:  &errOut,
		})
		if err != nil {
			t.Fatalf("ui.New: %v", err)
		}
		if err := fe.RenderHandover(sampleHandoverQuoted()); err != nil {
			t.Fatalf("RenderHandover: %v", err)
		}
		if errOut.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", errOut.String())
		}
		assertNoANSIOrAnimation(t, "stdout", out.String())
		checkSnapshot(t, "plain-handover-quoted", out.String())
	})

	t.Run("plain-next-quoted", func(t *testing.T) {
		t.Parallel()
		var out, errOut bytes.Buffer
		fe, err := ui.New(ui.Options{
			Profile: ui.ResolveProfile(ui.ModeInput{Plain: true}),
			Stdout:  &out,
			Stderr:  &errOut,
		})
		if err != nil {
			t.Fatalf("ui.New: %v", err)
		}
		if err := fe.RenderNext(sampleNextQuoted()); err != nil {
			t.Fatalf("RenderNext: %v", err)
		}
		if errOut.Len() != 0 {
			t.Fatalf("expected empty stderr, got %q", errOut.String())
		}
		assertNoANSIOrAnimation(t, "stdout", out.String())
		checkSnapshot(t, "plain-next-quoted", out.String())
	})

	t.Run("shell metacharacters and empty arguments", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			argv []string
			want string
		}{
			{
				name: "empty argument",
				argv: []string{"wskit", "plan", ""},
				want: "wskit plan ''",
			},
			{
				name: "single quote",
				argv: []string{"wskit", "--note", "a'b"},
				want: "wskit --note 'a'\\''b'",
			},
			{
				name: "double quote and dollar and backtick",
				argv: []string{"wskit", `a"b`, "$HOME", "`id`"},
				want: "wskit 'a\"b' '$HOME' '`id`'",
			},
			{
				name: "semicolon pipe glob tilde equals",
				argv: []string{"wskit", "a;b", "a|b", "*.toml", "~/cfg", "--stage=remote"},
				want: "wskit 'a;b' 'a|b' '*.toml' '~/cfg' '--stage=remote'",
			},
			{
				name: "ANSI and newline flattened then quoted",
				argv: []string{"wskit", "\x1b[31mhi\x1b[0m\nthere"},
				want: "wskit 'hi there'",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var out, errOut bytes.Buffer
				fe, err := ui.NewPlain(ui.Options{Stdout: &out, Stderr: &errOut})
				if err != nil {
					t.Fatalf("ui.NewPlain: %v", err)
				}
				h := sampleHandoverQuoted()
				h.Command.Argv = tc.argv
				h.Verify.Argv = tc.argv
				if err := fe.RenderHandover(h); err != nil {
					t.Fatalf("RenderHandover: %v", err)
				}
				wantCmd := "  Command:  " + tc.want + "\n"
				wantVerify := "  Verify:   " + tc.want + "\n"
				if !strings.Contains(out.String(), wantCmd) {
					t.Errorf("missing %q in:\n%s", wantCmd, out.String())
				}
				if !strings.Contains(out.String(), wantVerify) {
					t.Errorf("missing %q in:\n%s", wantVerify, out.String())
				}
			})
		}
	})
}
