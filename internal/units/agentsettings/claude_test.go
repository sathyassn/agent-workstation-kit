package agentsettings_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func excluded(t *testing.T, settings []byte) []string {
	t.Helper()
	var doc struct {
		Sandbox struct {
			ExcludedCommands []string `json:"excludedCommands"`
		} `json:"sandbox"`
	}
	if err := json.Unmarshal(settings, &doc); err != nil {
		t.Fatalf("rendered settings are not JSON: %v\n%s", err, settings)
	}
	return doc.Sandbox.ExcludedCommands
}

func TestTemplateRendersOrcaSeatCLI(t *testing.T) {
	out, err := agentsettings.ClaudeSettingsTemplate()
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"sandbox\": {\n    \"excludedCommands\": [\n      \"orca *\",\n      \"orca-seat-cli *\"\n    ]\n  }\n}\n"
	if string(out) != want {
		t.Fatalf("template =\n%s\nwant\n%s", out, want)
	}
	if !strings.Contains(string(out), `"orca-seat-cli *"`) {
		t.Fatal(`template lacks "orca-seat-cli *"`)
	}
}

func TestEveryExclusionIsExactWithReasonAndUndo(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range agentsettings.ClaudeSandboxExclusions() {
		if e.Command == "" || e.Reason == "" || e.Undo == "" {
			t.Errorf("incomplete exclusion %+v", e)
		}
		if strings.TrimSpace(e.Command) != e.Command || seen[e.Command] {
			t.Errorf("exclusion %q is padded or repeated", e.Command)
		}
		seen[e.Command] = true
		if !strings.Contains(e.Undo, e.Command) {
			t.Errorf("undo for %q does not name it", e.Command)
		}
	}
	if !seen["orca-seat-cli *"] || !seen["orca *"] {
		t.Fatalf("exclusions = %v; want orca * kept and orca-seat-cli * added", seen)
	}
}

func TestMergeKeepsEverythingElse(t *testing.T) {
	existing := []byte(`{
  "permissions": {"allow": ["Bash(make check)"], "deny": ["Read(./.env)"], "defaultMode": "acceptEdits"},
  "sandbox": {
    "enabled": true,
    "failIfUnavailable": true,
    "autoAllowBashIfSandboxed": true,
    "excludedCommands": ["herdr *", "/srv/agent/.config/orca/linux-orca-cli-shim/orca *", "orca *"],
    "network": {"allowedDomains": ["github.com"]}
  },
  "env": {"MSG": "a<b>&c"},
  "hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "guard"}]}]}
}`)
	out, err := agentsettings.MergeClaudeSettings(existing)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"herdr *", "/srv/agent/.config/orca/linux-orca-cli-shim/orca *", "orca *", "orca-seat-cli *"}
	if got := excluded(t, out); !slices.Equal(got, want) {
		t.Fatalf("excludedCommands = %q, want %q", got, want)
	}
	var before, after map[string]any
	if err := json.Unmarshal(existing, &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &after); err != nil {
		t.Fatal(err)
	}
	beforeSandbox := before["sandbox"].(map[string]any)
	afterSandbox := after["sandbox"].(map[string]any)
	delete(beforeSandbox, "excludedCommands")
	delete(afterSandbox, "excludedCommands")
	b, _ := json.Marshal(before)
	a, _ := json.Marshal(after)
	if string(a) != string(b) {
		t.Fatalf("other settings changed:\nbefore %s\nafter  %s", b, a)
	}
	if !strings.Contains(string(out), `"a<b>&c"`) {
		t.Fatalf("values were re-escaped:\n%s", out)
	}
}

func TestMergeIsIdempotentAndNeverDuplicates(t *testing.T) {
	once, err := agentsettings.MergeClaudeSettings([]byte(`{"sandbox":{"excludedCommands":["orca-seat-cli *"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	twice, err := agentsettings.MergeClaudeSettings(once)
	if err != nil {
		t.Fatal(err)
	}
	if string(once) != string(twice) {
		t.Fatalf("second merge changed the file:\n%s\n%s", once, twice)
	}
	if got := excluded(t, twice); !slices.Equal(got, []string{"orca-seat-cli *", "orca *"}) {
		t.Fatalf("excludedCommands = %q", got)
	}
}

func TestMergeAddsSandboxWhenAbsent(t *testing.T) {
	out, err := agentsettings.MergeClaudeSettings([]byte(`{"theme":"dark"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := excluded(t, out); !slices.Contains(got, "orca-seat-cli *") {
		t.Fatalf("excludedCommands = %q", got)
	}
	if !strings.Contains(string(out), `"theme": "dark"`) {
		t.Fatalf("theme lost:\n%s", out)
	}
}

func TestMergeRefusesShapesItCannotEdit(t *testing.T) {
	for _, in := range []string{
		`[]`, `null`, `"text"`, `{`, `{} {}`,
		`{"sandbox": []}`, `{"sandbox": null}`, `{"sandbox": "on"}`,
		`{"sandbox": {"excludedCommands": "orca *"}}`,
		`{"sandbox": {"excludedCommands": null}}`,
		`{"sandbox": {"excludedCommands": [1, 2]}}`,
		// Trailing closing delimiters after the object (review M1).
		`{}]`, `{}}`, `{"sandbox": {}}]`, `{"sandbox": {"excludedCommands": []}}}`,
		// Non-string list elements (review M2).
		`{"sandbox":{"excludedCommands":["existing *",null]}}`,
		`{"sandbox":{"excludedCommands":[true]}}`,
		`{"sandbox":{"excludedCommands":[{}]}}`,
		`{"sandbox":{"excludedCommands":[["orca *"]]}}`,
		// Duplicate keys a map would collapse (review M3).
		`{"sandbox": {}, "sandbox": {"excludedCommands": ["x"]}}`,
		`{"sandbox": {}, "sandbox": {}}`,
		`{"sandbox": {"excludedCommands": ["a"], "excludedCommands": ["b"]}}`,
		`{"sandbox": {"enabled": true, "enabled": false}}`,
	} {
		if _, err := agentsettings.MergeClaudeSettings([]byte(in)); !errors.Is(err, agentsettings.ErrSettingsShape) {
			t.Errorf("MergeClaudeSettings(%s) = %v, want ErrSettingsShape", in, err)
		}
	}
}
