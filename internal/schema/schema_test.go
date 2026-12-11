package schema_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/schema"
)

func TestExplainLayersDerivedDefaultsAndSecurityValidation(t *testing.T) {
	t.Parallel()
	osDef := schema.OSDefaults{Timezone: "America/New_York", Locale: "en_GB.UTF-8"}

	// AC-1 + AC-6 + presets.toml alignment:
	// agent-host -> derived topology=separate, admin=admin, agent=agent;
	// blank derived answers ("", "   ") are treated as unset so derived defaults apply.
	eff, err := schema.Resolve(
		osDef,
		schema.LayerInput{Layer: schema.LayerPreset, Values: map[string]string{schema.KeyTier: "full"}},
		schema.LayerInput{Layer: schema.LayerFile, Values: map[string]string{schema.KeyPurpose: "agent-host", schema.KeyMachineName: "   "}},
		schema.LayerInput{Layer: schema.LayerCLI, Values: map[string]string{schema.KeyRemoteDesktopMode: "nomachine", schema.KeyTopology: ""}},
	)
	if err != nil {
		t.Fatalf("Resolve(agent-host): %v", err)
	}
	if eff.SchemaVersion != schema.SchemaVersion {
		t.Fatalf("SchemaVersion = %d, want %d", eff.SchemaVersion, schema.SchemaVersion)
	}
	if eff.Values[schema.KeyTopology] != "separate" {
		t.Fatalf("derived topology for agent-host = %q, want separate", eff.Values[schema.KeyTopology])
	}
	if eff.Values[schema.KeyMachineName] != "agent-host-full-01" {
		t.Fatalf("derived machine.name = %q, want agent-host-full-01", eff.Values[schema.KeyMachineName])
	}
	if eff.Values[schema.KeyMeshHostname] != "agent-host-full-01" {
		t.Fatalf("derived mesh_vpn.hostname = %q, want agent-host-full-01", eff.Values[schema.KeyMeshHostname])
	}
	if !slices.Equal(eff.Lists[schema.KeyMeshTags], []string{"tag:agent-host", "tag:full"}) {
		t.Fatalf("derived mesh_vpn.tags = %v, want [tag:agent-host tag:full]", eff.Lists[schema.KeyMeshTags])
	}
	if eff.Values[schema.KeyAdminAccount] != "admin" || eff.Values[schema.KeyAgentAccount] != "agent" {
		t.Fatalf("separate accounts = (%q, %q), want (admin, agent)", eff.Values[schema.KeyAdminAccount], eff.Values[schema.KeyAgentAccount])
	}
	if eff.Values[schema.KeyTimezone] != "America/New_York" || eff.Values[schema.KeyLocale] != "en_GB.UTF-8" {
		t.Fatalf("derived OS defaults = (%q, %q)", eff.Values[schema.KeyTimezone], eff.Values[schema.KeyLocale])
	}
	if eff.Values[schema.KeyGitName] != "" || eff.Values[schema.KeyGitEmail] != "" {
		t.Fatalf("git identity MUST NOT have a guessed default, got (%q, %q)", eff.Values[schema.KeyGitName], eff.Values[schema.KeyGitEmail])
	}

	// developer -> derived topology=single, agent=admin.
	devEff, err := schema.Resolve(osDef, schema.LayerInput{Layer: schema.LayerFile, Values: map[string]string{schema.KeyPurpose: "developer", schema.KeyTier: "minimal"}})
	if err != nil {
		t.Fatalf("Resolve(developer): %v", err)
	}
	if devEff.Values[schema.KeyTopology] != "single" || devEff.Values[schema.KeyAgentAccount] != "admin" {
		t.Fatalf("developer derived topology/agent = (%q, %q), want (single, admin)", devEff.Values[schema.KeyTopology], devEff.Values[schema.KeyAgentAccount])
	}

	// Verify Explain carries exact layer provenance for preset, file, cli, derived, default.
	byKey := make(map[string]schema.ExplainRow, len(eff.Explain))
	for _, row := range eff.Explain {
		byKey[row.Key] = row
	}
	if byKey[schema.KeyTier].Layer != schema.LayerPreset ||
		byKey[schema.KeyPurpose].Layer != schema.LayerFile ||
		byKey[schema.KeyRemoteDesktopMode].Layer != schema.LayerCLI ||
		byKey[schema.KeyTopology].Layer != schema.LayerDerived ||
		byKey[schema.KeyMachineName].Layer != schema.LayerDerived ||
		byKey[schema.KeyMeshAuthMethod].Layer != schema.LayerDefault {
		t.Fatalf("unexpected Explain layer attribution: %+v", byKey)
	}

	// Finding 4: separate topology MUST refuse admin == agent AND reserved system accounts.
	if _, err := schema.Resolve(osDef, schema.LayerInput{Layer: schema.LayerCLI, Values: map[string]string{
		schema.KeyPurpose:      "agent-host",
		schema.KeyAdminAccount: "sameuser",
		schema.KeyAgentAccount: "sameuser",
	}}); !errors.Is(err, schema.ErrInvalidConfig) {
		t.Fatalf("separate admin==agent = %v, want ErrInvalidConfig", err)
	}
	for _, reserved := range []string{"root", "nobody", "www-data", "sshd"} {
		if _, err := schema.Resolve(osDef, schema.LayerInput{Layer: schema.LayerCLI, Values: map[string]string{schema.KeyAgentAccount: reserved}}); !errors.Is(err, schema.ErrInvalidConfig) {
			t.Fatalf("reserved account %q = %v, want ErrInvalidConfig", reserved, err)
		}
	}

	// Finding 5 & 6: refuse control chars / invalid patterns AND never echo raw rejected value in error!
	for _, tc := range []struct {
		name string
		key  string
		val  string
	}{
		{"bad_machine_name", schema.KeyMachineName, "SENSITIVE_BAD_NAME!"},
		{"newline_git_name", schema.KeyGitName, "SENSITIVE\nINJECTED"},
		{"bad_timezone", schema.KeyTimezone, "SENSITIVE/../../etc"},
		{"bad_locale", schema.KeyLocale, "SENSITIVE_LOCALE"},
		{"bad_mesh_tag", schema.KeyMeshTags, "SENSITIVE_NO_PREFIX"},
		{"bad_tool_item", schema.KeyTools, "SENSITIVE BAD TOOL"},
		{"bad_git_email", schema.KeyGitEmail, "SENSITIVE-not-an-email"},
	} {
		_, err := schema.Resolve(osDef, schema.LayerInput{Layer: schema.LayerCLI, Values: map[string]string{tc.key: tc.val}})
		if !errors.Is(err, schema.ErrInvalidConfig) {
			t.Fatalf("%s = %v, want ErrInvalidConfig", tc.name, err)
		}
		if strings.Contains(err.Error(), "SENSITIVE") {
			t.Fatalf("%s error echoed raw rejected value: %q", tc.name, err.Error())
		}
	}

	// Unknown keys and secrets fail closed.
	if _, err := schema.Resolve(osDef, schema.LayerInput{Layer: schema.LayerCLI, Values: map[string]string{"unknown.key": "1"}}); !errors.Is(err, schema.ErrUnknownKey) {
		t.Fatalf("unknown key = %v, want ErrUnknownKey", err)
	}
	if _, err := schema.Resolve(osDef, schema.LayerInput{Layer: schema.LayerCLI, Values: map[string]string{"mesh_vpn.api_token": "abc"}}); !errors.Is(err, schema.ErrSecretForbidden) {
		t.Fatalf("secret key = %v, want ErrSecretForbidden", err)
	}
	tokVal := "tskey-" + "synthetic-999"
	if _, err := schema.Resolve(osDef, schema.LayerInput{Layer: schema.LayerCLI, Values: map[string]string{schema.KeyGitName: tokVal}}); !errors.Is(err, schema.ErrSecretForbidden) {
		t.Fatalf("secret value = %v, want ErrSecretForbidden", err)
	}
}

func TestInterviewOrderAndCLIMutationDigestParity(t *testing.T) {
	t.Parallel()
	// AC-3: purpose -> tier -> topology -> ... -> plan in both quick and custom modes.
	for _, mode := range []schema.InterviewMode{schema.ModeQuick, schema.ModeCustom} {
		qs, err := schema.InterviewQuestions(mode)
		if err != nil {
			t.Fatalf("InterviewQuestions(%s): %v", mode, err)
		}
		if len(qs) < 4 || qs[0].ID != "purpose" || qs[1].ID != "tier" || qs[2].ID != "topology" || qs[len(qs)-1].ID != "plan" {
			t.Fatalf("InterviewQuestions(%s) order unexpected: %+v", mode, qs)
		}
	}

	// AC-4 + AC-5 + Finding 7: identical answers through interview vs --set/--add/--remove/--config
	// produce the exact same EffectiveConfig and SHA-256 Digest, AND untouched list keys from
	// --config retain LayerFile (not LayerCLI) in Explain!
	osDef := schema.OSDefaults{Timezone: "UTC", Locale: "en_US.UTF-8"}
	fileVals := map[string]string{
		schema.KeyTools: "claude,codex",
		schema.KeyMCP:   "github",
	}
	gitEmail := "dev" + "@example.invalid"

	fromInterview, err := schema.ApplyInterviewAnswers(osDef, fileVals, schema.InterviewAnswers{
		Mode: schema.ModeCustom,
		Values: map[string]string{
			schema.KeyPurpose:  "developer",
			schema.KeyTier:     "standard",
			schema.KeyTopology: "single",
			schema.KeyTools:    "codex,grok",
			schema.KeyGitName:  "Lab Dev",
			schema.KeyGitEmail: gitEmail,
		},
	})
	if err != nil {
		t.Fatalf("ApplyInterviewAnswers: %v", err)
	}

	fromCLI, err := schema.ApplyCLIMutations(osDef, fileVals, []schema.Mutation{
		{Op: schema.OpSet, Key: schema.KeyPurpose, Value: "developer"},
		{Op: schema.OpSet, Key: schema.KeyTier, Value: "standard"},
		{Op: schema.OpSet, Key: schema.KeyTopology, Value: "single"},
		{Op: schema.OpRemove, Key: schema.KeyTools, Value: "claude"},
		{Op: schema.OpAdd, Key: schema.KeyTools, Value: "grok"},
		{Op: schema.OpSet, Key: schema.KeyGitName, Value: "Lab Dev"},
		{Op: schema.OpSet, Key: schema.KeyGitEmail, Value: gitEmail},
	})
	if err != nil {
		t.Fatalf("ApplyCLIMutations: %v", err)
	}

	if fromInterview.Digest() != fromCLI.Digest() {
		t.Fatalf("digest mismatch: interview=%s cli=%s\ninterview=%+v\ncli=%+v", fromInterview.Digest(), fromCLI.Digest(), fromInterview.Values, fromCLI.Values)
	}
	if !slices.Equal(fromCLI.Lists[schema.KeyTools], []string{"codex", "grok"}) {
		t.Fatalf("tools list = %v, want [codex grok]", fromCLI.Lists[schema.KeyTools])
	}
	// Untouched mcp.enabled from --config MUST keep LayerFile!
	for _, row := range fromCLI.Explain {
		if row.Key == schema.KeyMCP && row.Layer != schema.LayerFile {
			t.Fatalf("untouched %s layer = %q, want %q", schema.KeyMCP, row.Layer, schema.LayerFile)
		}
		if row.Key == schema.KeyTools && row.Layer != schema.LayerCLI {
			t.Fatalf("mutated %s layer = %q, want %q", schema.KeyTools, row.Layer, schema.LayerCLI)
		}
	}
}

func TestGeneratedReferenceIsCurrent(t *testing.T) {
	t.Parallel()
	// AC-2: generated docs/reference/config-schema.md MUST stay current in CI.
	refPath := filepath.Join("..", "..", "docs", "reference", "config-schema.md")
	got, err := os.ReadFile(refPath) //nolint:gosec // repo reference doc
	if err != nil {
		t.Fatalf("read %s: %v", refPath, err)
	}
	want := schema.RenderReferenceMarkdown()
	if string(got) != want {
		t.Fatalf("%s is stale; regenerate from schema.RenderReferenceMarkdown()", refPath)
	}
}
