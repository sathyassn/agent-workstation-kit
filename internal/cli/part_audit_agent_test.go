package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/auditagent"
)

const (
	auditRecord = ".local/state/agent-workstation-kit/" + auditagent.RecordFilename
	// auditOptions leave out mcp, so that only the tests that need it apply it.
	auditOptions = "[audit_agent]\nrequire_checks = [\"agent-settings\", \"shell\", \"tools\"]\n"
)

var (
	applyAudit  = []string{"audit-agent", "apply", "--apply"}
	revertAudit = []string{"audit-agent", "revert"}
)

// newAuditHome is an account whose parts are real. Only mise is a stand-in.
func newAuditHome(t *testing.T) *toolsHome {
	t.Helper()
	h := newToolsHome(t)
	desktop := &linux.GSettingsProvider{
		Runner: platformtest.NewGSettingsRunner(platformtest.GSettingsState{
			HasBaseSchema: true, HasAppSchema: true, ShowInLockScreen: "true", SettingsDaemonEnable: "true",
		}),
		CheckBinary:  func(string) error { return nil },
		CheckSession: func(context.Context) (bool, string, error) { return true, "", nil },
	}
	h.adjust = func(o *Options) {
		o.AgentSettingsOS = platform.Darwin // so that nothing asks for the settings of a desktop
		o.AgentSettingsProvider, o.AgentSettingsGeteuid = desktop, o.geteuid
	}
	if err := os.MkdirAll(h.path(filepath.Dir(loginClaude)), 0o700); err != nil {
		t.Fatal(err)
	}
	h.write(t, loginClaude, "{}\n")
	h.write(t, optionsFile, auditOptions)
	return h
}

// newCheckedHome has every part that auditOptions names.
func newCheckedHome(t *testing.T) *toolsHome {
	t.Helper()
	h := newAuditHome(t)
	h.ok(t, applyShell...)
	h.ok(t, applyTools...)
	h.ok(t, answerArgs("agents-only")...)
	return h
}

func TestAuditAgentWholeCircle(t *testing.T) {
	h := newAuditHome(t)
	h.unchanged(t, func() {
		for _, verb := range []string{"plan", "apply"} {
			says(t, h.ok(t, h.withOptions("audit-agent", verb)...), "create "+h.path(auditRecord), "blocked: agent-settings is not applied",
				"blocked: shell is not applied. Apply it first with `wskit shell apply`", "blocked: tools is not applied")
		}
		h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", "shell is not applied"}, h.withOptions(applyAudit...)...)
		h.fails(t, contract.ExitFailed, nil, h.withOptions("audit-agent", "verify")...)
		says(t, h.ok(t, "audit-agent", "status"), "not in place", "no changes recorded")
		says(t, h.ok(t, revertAudit...), "Nothing to undo")
	})
	h.ok(t, applyShell...)
	h.ok(t, applyTools...)
	h.ok(t, answerArgs("agents-only")...)
	h.unchanged(t, func() {
		out := h.ok(t, h.withOptions("audit-agent", "apply")...)
		if says(t, out, "create "+h.path(auditRecord), "In place: agent-settings, shell, tools."); strings.Contains(out, "blocked") {
			t.Errorf("the preview is blocked:\n%s", out)
		}
	})
	says(t, h.ok(t, h.withOptions(applyAudit...)...), "Applied audit-agent", "wskit audit-agent revert")
	record := h.read(t, auditRecord)
	says(t, record, `"unit": "audit-agent"`, "\"in_place\": [\n    \"agent-settings\",\n    \"shell\",\n    \"tools\"\n  ]", `"not_available": []`)

	// From here on nobody repeats the options.
	h.unchanged(t, func() {
		says(t, h.ok(t, "audit-agent", "verify"), "audit-agent: verified", "PASS shell: ok", "PASS last-apply: ok")
		status := h.ok(t, "audit-agent", "status")
		if says(t, status, "audit-agent: in place", "can take the changes back"); strings.Contains(status, "note:") || strings.Contains(status, "differs") {
			t.Errorf("the status has something to say:\n%s", status)
		}
	})
	says(t, h.ok(t, applyAudit...), "no file changes needed")
	if got := h.read(t, auditRecord); got != record {
		t.Fatalf("a second apply wrote\n%s", got)
	}
	h.unchanged(t, func() { says(t, h.ok(t, revertAudit...), "remove    "+h.path(auditRecord)) })
	h.ok(t, h.approved(t, revertAudit)...)
	if got := h.read(t, auditRecord); got != "(absent)" {
		t.Fatalf("after the undo the record is\n%s", got)
	}
	h.unchanged(t, func() { says(t, h.ok(t, revertAudit...), "Nothing to undo") })
	says(t, h.ok(t, "shell", "status"), "shell: in place")
}

// Without options every part counts. mcp writes into the settings of agent-settings, and
// both are in place after that.
func TestAuditAgentWithoutOptions(t *testing.T) {
	h := newCheckedHome(t)
	h.fails(t, contract.ExitRefused, []string{"mcp is not applied"}, applyAudit...)
	h.ok(t, applyMCP...)
	says(t, h.ok(t, "audit-agent", "plan"), "In place: agent-settings, mcp, shell, tools.")
	h.ok(t, applyAudit...)
	says(t, h.read(t, auditRecord), "\"agent-settings\",\n    \"mcp\",\n    \"shell\",\n    \"tools\"\n  ]", `"not_available": []`)
	says(t, h.ok(t, "audit-agent", "status"), "audit-agent: in place")
	says(t, h.ok(t, "audit-agent", "verify"), "PASS agent-settings: ok", "PASS mcp: ok")
}

// Something breaks after the check. Every command names it, and the record stays.
func TestAuditAgentNamesAPartThatBroke(t *testing.T) {
	for name, tc := range map[string]struct {
		breaks func(t *testing.T, h *toolsHome)
		says   string
	}{
		"an edited file of shell": {func(t *testing.T, h *toolsHome) { t.Helper(); h.write(t, pluginsFile, "mine\n") }, "shell was changed by somebody: "},
		"a tool that is gone": {func(t *testing.T, h *toolsHome) {
			t.Helper()
			h.mise(t, "installed", "gh@"+h.list.Versions["gh"][0])
		}, "a check of tools fails: "},
		"a mode that Claude Code dropped": {func(t *testing.T, h *toolsHome) { t.Helper(); h.write(t, loginClaude, "{}\n") }, "a check of agent-settings fails: "},
		"an undo of shell":                {func(t *testing.T, h *toolsHome) { t.Helper(); h.ok(t, h.approved(t, revertShell)...) }, "shell is not applied"},
		"an open run of shell":            {func(t *testing.T, h *toolsHome) { t.Helper(); h.openRun(t, contract.UnitShell) }, "shell could not be checked: "},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCheckedHome(t)
			h.ok(t, h.withOptions(applyAudit...)...)
			wantHealth(t, h.asked(t, contract.UnitAuditAgent), health.InPlace)
			tc.breaks(t, h)
			h.unchanged(t, func() {
				says(t, h.fails(t, contract.ExitFailed, nil, "audit-agent", "verify").stdout, "FAIL ", tc.says)
				wantHealth(t, h.asked(t, contract.UnitAuditAgent), health.Failing, tc.says)
				if name == "an open run of shell" { // it keeps every apply and undo out
					return
				}
				says(t, h.ok(t, "audit-agent", "status"), "not in place", tc.says, "can take the changes back")
				says(t, h.ok(t, "audit-agent", "plan"), "blocked: "+tc.says)
				h.fails(t, contract.ExitRefused, []string{tc.says}, applyAudit...)
			})
		})
	}
}

func TestAuditAgentOptionsThatCannotBeUsed(t *testing.T) {
	h := newCheckedHome(t)
	for name, tc := range map[string]struct {
		text string
		says string
	}{
		"damaged":         {"[audit_agent\n", "TOML"},
		"an unknown part": {"[audit_agent]\nrequire_checks = [\"power\"]\n", `names "power"`},
		"no part":         {"[audit_agent]\nrequire_checks = []\n", "one or more of agent-settings, mcp, shell, tools"},
		"a number":        {"[audit_agent]\nrequire_checks = [1]\n", "a list must hold text"},
		"a typing error":  {"[audit_agent]\nrequire_check = [\"shell\"]\n", "unknown TOML keys"},
		"another account": {auditOptions + "[accounts]\nagent = \"somebody-else\"\n", "name somebody-else as the account of the agents"},
	} {
		h.write(t, optionsFile, tc.text)
		h.unchanged(t, func() {
			if r := h.fails(t, contract.ExitRefused, []string{tc.says}, h.withOptions(applyAudit...)...); r.stdout != "" {
				t.Errorf("%s: %s", name, r.stdout)
			}
		})
	}
	if err := os.Remove(h.path(optionsFile)); err != nil {
		t.Fatal(err)
	}
	h.unchanged(t, func() { h.fails(t, contract.ExitFailed, []string{"no such file"}, h.withOptions(applyAudit...)...) })
}

// A record that no journal knows is somebody else's, also with the wanted content.
func TestAuditAgentLeavesARecordItDidNotWrite(t *testing.T) {
	h := newCheckedHome(t)
	h.ok(t, h.withOptions(applyAudit...)...)
	for _, name := range []string{"journal/audit-agent", auditagent.RecordFilename} {
		if err := os.Rename(h.path(".local/state/agent-workstation-kit/"+name), h.path("moved-"+filepath.Base(name))); err != nil {
			t.Fatal(err)
		}
	}
	for _, text := range []string{"mine\n", h.read(t, "moved-"+auditagent.RecordFilename)} {
		h.write(t, auditRecord, text)
		h.unchanged(t, func() {
			const reason = " exists and wskit did not write it"
			says(t, h.ok(t, h.withOptions("audit-agent", "plan")...), "blocked: "+h.path(auditRecord)+reason)
			h.fails(t, contract.ExitRefused, []string{h.path(auditRecord) + reason}, h.withOptions(applyAudit...)...)
			h.fails(t, contract.ExitFailed, nil, h.withOptions("audit-agent", "verify")...)
			says(t, h.ok(t, "audit-agent", "status"), "not in place")
		})
	}
	if err := os.Remove(h.path(auditRecord)); err != nil {
		t.Fatal(err)
	}
	h.ok(t, h.withOptions(applyAudit...)...)
}

// An edit could take a part out of the check. So a command without options then asks
// every part, also mcp, which the last apply had left out.
func TestAuditAgentLeavesAnEditedRecord(t *testing.T) {
	h := newCheckedHome(t)
	h.ok(t, applyMCP...)
	h.ok(t, h.withOptions(applyAudit...)...)
	record := h.read(t, auditRecord)
	h.write(t, auditRecord, strings.Replace(record, "\"shell\",\n    ", "", 1))
	h.unchanged(t, func() {
		for _, args := range [][]string{applyAudit, h.withOptions(applyAudit...), revertAudit} {
			h.fails(t, contract.ExitDriftFound, []string{h.path(auditRecord)}, args...)
		}
		says(t, h.fails(t, contract.ExitFailed, nil, "audit-agent", "verify").stdout, "was changed after wskit wrote it")
		wantHealth(t, h.asked(t, contract.UnitAuditAgent), health.Changed, h.path(auditRecord))
	})
	h.write(t, auditRecord, record)
	h.ok(t, "audit-agent", "verify")
	h.ok(t, h.approved(t, revertAudit)...)
}

// A link or a folder stands where the record belongs. Every command says what it is,
// and apply and undo leave it and what it leads to alone.
func TestAuditAgentLeavesALinkAndAFolder(t *testing.T) {
	for name, tc := range map[string]struct {
		put  func(h *toolsHome) error
		says string
	}{
		"a link": {func(h *toolsHome) error { return os.Symlink(h.path("elsewhere"), h.path(auditRecord)) }, " is a link, and wskit keeps a file there"},
		"a folder": {func(h *toolsHome) error {
			return errors.Join(os.Mkdir(h.path(auditRecord), 0o700), os.WriteFile(h.path(auditRecord+"/mine"), nil, 0o600))
		}, " is a folder, and wskit keeps a file there"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCheckedHome(t)
			wrong := h.path(auditRecord) + tc.says
			put := func() {
				t.Helper()
				if err := tc.put(h); err != nil {
					t.Fatal(err)
				}
			}
			refused := func() {
				t.Helper()
				says(t, h.ok(t, h.withOptions("audit-agent", "plan")...), "blocked: "+wrong, "Move it away first")
				h.fails(t, contract.ExitRefused, []string{wrong}, h.withOptions(applyAudit...)...)
				says(t, h.fails(t, contract.ExitFailed, nil, h.withOptions("audit-agent", "verify")...).stdout, "FAIL last-apply: "+wrong)
			}
			h.write(t, "elsewhere", "mine\n")
			put()
			h.unchanged(t, func() {
				refused()
				says(t, h.ok(t, revertAudit...), "Nothing to undo")
			})
			if err := os.RemoveAll(h.path(auditRecord)); err != nil {
				t.Fatal(err)
			}

			// Now with an apply that the undo could take back.
			h.ok(t, h.withOptions(applyAudit...)...)
			if err := os.Rename(h.path(auditRecord), h.path("elsewhere")); err != nil {
				t.Fatal(err)
			}
			put()
			h.unchanged(t, func() {
				refused()
				says(t, h.ok(t, "audit-agent", "status"), "differs: "+wrong)
				wantHealth(t, h.asked(t, contract.UnitAuditAgent), health.Changed, wrong)
				h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(auditRecord)}, revertAudit...)
			})
			if err := errors.Join(os.RemoveAll(h.path(auditRecord)), os.Rename(h.path("elsewhere"), h.path(auditRecord))); err != nil {
				t.Fatal(err)
			}
			h.ok(t, "audit-agent", "verify")
			h.ok(t, h.approved(t, revertAudit)...)
		})
	}
}

// The apply was cut off after its write. The steps that the message shows bring the
// state from before, and the part goes on.
func TestAuditAgentAfterAnInterruption(t *testing.T) {
	needsNoPutBack(t)
	h := newCheckedHome(t)
	h.ok(t, h.withOptions(applyAudit...)...)
	h.openRun(t, contract.UnitAuditAgent)
	var message string
	h.unchanged(t, func() {
		for _, args := range [][]string{h.withOptions(applyAudit...), revertAudit, {"audit-agent", "status"}} {
			h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume", "by hand"}, args...)
		}
		message = h.fails(t, contract.ExitRefused, []string{
			"of audit-agent was interrupted", h.path(auditRecord) + ": it was not there before the run",
		}, putBackArgs...).stderr
	})
	for _, m := range shownCommand.FindAllStringSubmatch(message, -1) {
		if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", m[1]).CombinedOutput(); err != nil { //nolint:gosec // the command under test
			t.Fatalf("%s: %v\n%s", m[1], err, out)
		}
	}
	if got := h.read(t, auditRecord); got != "(absent)" {
		t.Fatalf("the record is\n%s", got)
	}
	closeByHand(t, message)
	h.ok(t, h.withOptions(applyAudit...)...)
	h.ok(t, h.approved(t, revertAudit)...)
}

// The put-back left a record that somebody had changed after the cut.
func TestAuditAgentNamesARecordThatAnUndoLeft(t *testing.T) {
	h := newCheckedHome(t)
	h.ok(t, h.withOptions(applyAudit...)...)
	h.openRun(t, contract.UnitAuditAgent)
	h.editAfterCrash(t, contract.UnitAuditAgent, auditRecord, "TOKEN of somebody\n")
	h.unchanged(t, func() {
		const reason = "an earlier undo left "
		texts := []string{
			h.fails(t, contract.ExitRefused, []string{reason + h.path(auditRecord)}, h.withOptions(applyAudit...)...).stderr,
			h.ok(t, h.withOptions("audit-agent", "plan")...),
			h.fails(t, contract.ExitFailed, nil, h.withOptions("audit-agent", "verify")...).stdout,
			h.ok(t, "audit-agent", "status"),
		}
		for _, text := range texts {
			if says(t, text, reason); strings.Contains(text, "TOKEN") || strings.Contains(text, "did not write it") {
				t.Errorf("the text says too much:\n%s", text)
			}
		}
	})
	if err := os.Remove(h.path(auditRecord)); err != nil {
		t.Fatal(err)
	}
	h.ok(t, h.withOptions(applyAudit...)...)
}

func TestAuditAgentJSON(t *testing.T) {
	h := newCheckedHome(t)
	validateJSON(t, compileSchema(t, "plan"), []byte(h.ok(t, h.withOptions("audit-agent", "plan", "--json")...)))
	validateJSON(t, compileSchema(t, "explain"), []byte(h.ok(t, "audit-agent", "explain", "--json")))
	h.ok(t, h.withOptions(applyAudit...)...)
	validateJSON(t, compileSchema(t, "status"), []byte(h.ok(t, "audit-agent", "status", "--json")))
}

func TestAuditAgentNeverRunsAsRoot(t *testing.T) {
	h := newCheckedHome(t)
	adjust := h.adjust
	h.adjust = func(o *Options) {
		adjust(o)
		o.geteuid = func() int { return 0 }
	}
	h.unchanged(t, func() {
		for _, args := range [][]string{applyAudit, revertAudit, {"audit-agent", "plan"}} {
			h.fails(t, contract.ExitRefused, []string{"not as root"}, args...)
		}
	})
}

// setup comes to this part after the parts that it asks.
func TestSetupChecksTheAccountLast(t *testing.T) {
	h, l := newAuditHome(t), newSetupLab(t)
	h.answersRuntimesToo(t)
	h.write(t, optionsFile, "[agent_settings]\nlogin_used_by = \"agents-only\"\n"+auditOptions)
	readable := false
	l.parts.Parts[contract.UnitAccounts] = needed(l, &readable)
	args := []string{"--unit", "audit-agent", "--config", h.path(optionsFile), "--apply", "--done", stepOtherAccounts}
	code, text := accountSetup(t, l, h.recoveryHome, nil, args...)
	if code != contract.ExitDone || !strings.Contains(text, "mcp: in place") || !strings.Contains(text, "audit-agent: in place") {
		t.Fatalf("setup = %d\n%s", code, text)
	}
	if strings.LastIndex(text, "Applied ") != strings.Index(text, "Applied audit-agent") {
		t.Errorf("audit-agent is not the last part:\n%s", text)
	}
}
