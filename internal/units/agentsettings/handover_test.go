package agentsettings_test

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func compileContractSchema(t *testing.T, schemaName string) *jsonschema.Schema {
	t.Helper()
	raw, err := fs.ReadFile(wskit.SchemaFS(), "schema/json/"+schemaName)
	if err != nil {
		t.Fatalf("read schema %s: %v", schemaName, err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("unmarshal schema %s: %v", schemaName, err)
	}
	c := jsonschema.NewCompiler()
	url := "https://example.test/" + schemaName
	if err := c.AddResource(url, doc); err != nil {
		t.Fatalf("add schema resource: %v", err)
	}
	s, err := c.Compile(url)
	if err != nil {
		t.Fatalf("compile schema %s: %v", schemaName, err)
	}
	return s
}

func validateAgainstSchema(t *testing.T, schema *jsonschema.Schema, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal value: %v", err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("unmarshal JSON instance: %v", err)
	}
	if err := schema.Validate(inst); err != nil {
		t.Fatalf("schema validation failed:\njson: %s\nerr: %v", raw, err)
	}
}

func TestGuidedStepsBothOSesAndSchemaParity(t *testing.T) {
	t.Parallel()

	handoverSchema := compileContractSchema(t, "handover.schema.json")

	for _, tc := range []struct {
		osInput      string
		wantOS       string
		wantOrcaPath string
		wantShotKey  string
	}{
		{
			osInput:      "linux",
			wantOS:       agentsettings.OSLinux,
			wantOrcaPath: "~/.config/orca/",
			wantShotKey:  "-linux.png",
		},
		{
			osInput:      "macos",
			wantOS:       agentsettings.OSMacOS,
			wantOrcaPath: "~/Library/Application Support/orca/",
			wantShotKey:  "-macos.png",
		},
		{
			osInput:      "darwin",
			wantOS:       agentsettings.OSMacOS,
			wantOrcaPath: "~/Library/Application Support/orca/",
			wantShotKey:  "-macos.png",
		},
	} {
		t.Run(tc.osInput, func(t *testing.T) {
			t.Parallel()

			u := agentsettings.New(agentsettings.Options{
				Machine: "acme-ws-001",
				Account: "agent-01",
			})
			steps := u.GuidedSteps(tc.osInput)
			if len(steps) != 2 {
				t.Fatalf("len(GuidedSteps) = %d, want 2", len(steps))
			}

			claudeStep := steps[0]
			codexStep := steps[1]

			for _, step := range steps {
				if step.OS != tc.wantOS {
					t.Errorf("%s: OS = %q, want %q", step.ID, step.OS, tc.wantOS)
				}
				if len(step.NumberedSteps) < 3 {
					t.Errorf("%s: want >= 3 numbered steps, got %d", step.ID, len(step.NumberedSteps))
				}
				if len(step.VerifySteps) == 0 {
					t.Errorf("%s: VerifySteps must not be empty", step.ID)
				}
				if len(step.UndoSteps) == 0 {
					t.Errorf("%s: UndoSteps must not be empty", step.ID)
				}
				if len(step.Screenshots) == 0 || !strings.HasSuffix(step.Screenshots[0].Path, tc.wantShotKey) {
					t.Errorf("%s: screenshots = %+v, want %s slot", step.ID, step.Screenshots, tc.wantShotKey)
				}
				validateAgainstSchema(t, handoverSchema, step.Handover)

				txt := agentsettings.FormatHandoverText(step)
				for _, needle := range []string{"HAND-OVER", "Machine:", "Account:", "Step:", "Command:", "Why:", "Value:", "Verify:", "Undo:", "1. ", "Screenshots:"} {
					if !strings.Contains(txt, needle) {
						t.Errorf("%s: formatted handover missing %q:\n%s", step.ID, needle, txt)
					}
				}
				if !strings.Contains(txt, tc.wantOrcaPath) {
					t.Errorf("%s: formatted handover missing OS path %q:\n%s", step.ID, tc.wantOrcaPath, txt)
				}
			}

			// Claude step carries exact setting path, value, and child-repo verify wording.
			if !strings.Contains(claudeStep.ExactValue, agentsettings.ClaudeInstructionFilesPath) ||
				!strings.Contains(claudeStep.ExactValue, agentsettings.RouteClaudeMDAndAgentsMD) {
				t.Errorf("claude step ExactValue = %q", claudeStep.ExactValue)
			}
			claudeVerify := strings.Join(claudeStep.VerifySteps, " ")
			if !strings.Contains(claudeVerify, "child repository") || !strings.Contains(claudeVerify, "AGENTS.md") || !strings.Contains(claudeVerify, "no external-imports") {
				t.Errorf("claude verify steps should check child repository AGENTS.md and no prompt: %q", claudeVerify)
			}

			// Codex step carries exact trust value and warns about third-party clones.
			if !strings.Contains(codexStep.ExactValue, agentsettings.CodexTrustLevelValue) {
				t.Errorf("codex step ExactValue = %q", codexStep.ExactValue)
			}
			codexJoined := strings.Join(codexStep.NumberedSteps, " ")
			if !strings.Contains(codexJoined, "third-party") || !strings.Contains(codexJoined, "runtime home unchanged") {
				t.Errorf("codex steps should cover third-party exclusion and manager runtime home: %q", codexJoined)
			}
		})
	}
}

func TestRegistryDefaultsSourcesAndExplainParity(t *testing.T) {
	t.Parallel()

	defs, err := agentsettings.LoadDefaults()
	if err != nil {
		t.Fatalf("LoadDefaults: %v", err)
	}
	if defs.ClaudeInstructionsRoute != agentsettings.RouteClaudeMDAndAgentsMD {
		t.Fatalf("default route = %q, want %q", defs.ClaudeInstructionsRoute, agentsettings.RouteClaudeMDAndAgentsMD)
	}
	if !defs.ClaudeRemoveParentAgentsImport {
		t.Fatalf("default claude_remove_parent_agents_import = false, want true")
	}

	sources, err := agentsettings.LoadSources()
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	if len(sources) < 3 {
		t.Fatalf("LoadSources returned %d entries, want >= 3", len(sources))
	}

	explainSchema := compileContractSchema(t, "explain.schema.json")
	for _, key := range []contract.ConfigKey{
		agentsettings.ConfigClaudeInstructionsRoute,
		agentsettings.ConfigClaudeRemoveParentImport,
	} {
		exp, err := agentsettings.ExplainSetting(key)
		if err != nil {
			t.Fatalf("ExplainSetting(%s): %v", key, err)
		}
		if len(exp.Sources) == 0 {
			t.Fatalf("ExplainSetting(%s) returned no sources", key)
		}
		validateAgainstSchema(t, explainSchema, exp)
	}
}
