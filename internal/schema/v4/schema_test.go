package v4_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v4 "github.com/sathyassn/agent-workstation-kit/internal/schema/v4"
)

func TestExplainLayersDerivedDefaultsAndSecurityValidation(t *testing.T) {
	t.Parallel()
	osDef := v4.OSDefaults{Timezone: "America/New_York", Locale: "en_GB.UTF-8"}

	// AC-1 + AC-6 + presets.toml alignment:
	// agent-host -> derived topology=separate, admin=admin, agent=agent;
	// blank derived answers ("", "   ") are treated as unset so derived defaults apply.
	eff, err := v4.Resolve(
		osDef,
		v4.LayerInput{Layer: v4.LayerPreset, Values: map[string]string{v4.KeyTier: "full"}},
		v4.LayerInput{Layer: v4.LayerFile, Values: map[string]string{v4.KeyPurpose: "agent-host", v4.KeyMachineName: "   "}},
		v4.LayerInput{Layer: v4.LayerCLI, Values: map[string]string{v4.KeyRemoteDesktopMode: "nomachine", v4.KeyTopology: ""}},
	)
	if err != nil {
		t.Fatalf("Resolve(agent-host): %v", err)
	}
	if eff.SchemaVersion != v4.SchemaVersion {
		t.Fatalf("SchemaVersion = %d, want %d", eff.SchemaVersion, v4.SchemaVersion)
	}
	if eff.Values[v4.KeyTopology] != "separate" {
		t.Fatalf("derived topology for agent-host = %q, want separate", eff.Values[v4.KeyTopology])
	}
	if eff.Values[v4.KeyMachineName] != "agent-host-full-01" {
		t.Fatalf("derived machine.name = %q, want agent-host-full-01", eff.Values[v4.KeyMachineName])
	}
	if eff.Values[v4.KeyMeshHostname] != "agent-host-full-01" {
		t.Fatalf("derived mesh_vpn.hostname = %q, want agent-host-full-01", eff.Values[v4.KeyMeshHostname])
	}
	if !slices.Equal(eff.Lists[v4.KeyMeshTags], []string{"tag:agent-host", "tag:full"}) {
		t.Fatalf("derived mesh_vpn.tags = %v, want [tag:agent-host tag:full]", eff.Lists[v4.KeyMeshTags])
	}
	if eff.Values[v4.KeyAdminAccount] != "admin" || eff.Values[v4.KeyAgentAccount] != "agent" {
		t.Fatalf("separate accounts = (%q, %q), want (admin, agent)", eff.Values[v4.KeyAdminAccount], eff.Values[v4.KeyAgentAccount])
	}
	if eff.Values[v4.KeyTimezone] != "America/New_York" || eff.Values[v4.KeyLocale] != "en_GB.UTF-8" {
		t.Fatalf("derived OS defaults = (%q, %q)", eff.Values[v4.KeyTimezone], eff.Values[v4.KeyLocale])
	}
	if eff.Values[v4.KeyGitName] != "" || eff.Values[v4.KeyGitEmail] != "" {
		t.Fatalf("git identity MUST NOT have a guessed default, got (%q, %q)", eff.Values[v4.KeyGitName], eff.Values[v4.KeyGitEmail])
	}

	// developer -> derived topology=single, agent=admin.
	devEff, err := v4.Resolve(osDef, v4.LayerInput{Layer: v4.LayerFile, Values: map[string]string{v4.KeyPurpose: "developer", v4.KeyTier: "minimal"}})
	if err != nil {
		t.Fatalf("Resolve(developer): %v", err)
	}
	if devEff.Values[v4.KeyTopology] != "single" || devEff.Values[v4.KeyAgentAccount] != "admin" {
		t.Fatalf("developer derived topology/agent = (%q, %q), want (single, admin)", devEff.Values[v4.KeyTopology], devEff.Values[v4.KeyAgentAccount])
	}

	// Verify Explain carries exact layer provenance for preset, file, cli, derived, default.
	byKey := make(map[string]v4.ExplainRow, len(eff.Explain))
	for _, row := range eff.Explain {
		byKey[row.Key] = row
	}
	if byKey[v4.KeyTier].Layer != v4.LayerPreset ||
		byKey[v4.KeyPurpose].Layer != v4.LayerFile ||
		byKey[v4.KeyRemoteDesktopMode].Layer != v4.LayerCLI ||
		byKey[v4.KeyTopology].Layer != v4.LayerDerived ||
		byKey[v4.KeyMachineName].Layer != v4.LayerDerived ||
		byKey[v4.KeyMeshAuthMethod].Layer != v4.LayerDefault {
		t.Fatalf("unexpected Explain layer attribution: %+v", byKey)
	}

	// Finding 4: separate topology MUST refuse admin == agent AND reserved system accounts.
	if _, err := v4.Resolve(osDef, v4.LayerInput{Layer: v4.LayerCLI, Values: map[string]string{
		v4.KeyPurpose:      "agent-host",
		v4.KeyAdminAccount: "sameuser",
		v4.KeyAgentAccount: "sameuser",
	}}); !errors.Is(err, v4.ErrInvalidConfig) {
		t.Fatalf("separate admin==agent = %v, want ErrInvalidConfig", err)
	}
	for _, reserved := range []string{"root", "nobody", "www-data", "sshd"} {
		if _, err := v4.Resolve(osDef, v4.LayerInput{Layer: v4.LayerCLI, Values: map[string]string{v4.KeyAgentAccount: reserved}}); !errors.Is(err, v4.ErrInvalidConfig) {
			t.Fatalf("reserved account %q = %v, want ErrInvalidConfig", reserved, err)
		}
	}

	// Finding 5 & 6: refuse control chars / invalid patterns AND never echo raw rejected value in error!
	for _, tc := range []struct {
		name string
		key  string
		val  string
	}{
		{"bad_machine_name", v4.KeyMachineName, "SENSITIVE_BAD_NAME!"},
		{"newline_git_name", v4.KeyGitName, "SENSITIVE\nINJECTED"},
		{"bad_timezone", v4.KeyTimezone, "SENSITIVE/../../etc"},
		{"bad_locale", v4.KeyLocale, "SENSITIVE_LOCALE"},
		{"bad_mesh_tag", v4.KeyMeshTags, "SENSITIVE_NO_PREFIX"},
		{"bad_tool_item", v4.KeyTools, "SENSITIVE BAD TOOL"},
		{"bad_git_email", v4.KeyGitEmail, "SENSITIVE-not-an-email"},
	} {
		_, err := v4.Resolve(osDef, v4.LayerInput{Layer: v4.LayerCLI, Values: map[string]string{tc.key: tc.val}})
		if !errors.Is(err, v4.ErrInvalidConfig) {
			t.Fatalf("%s = %v, want ErrInvalidConfig", tc.name, err)
		}
		if strings.Contains(err.Error(), "SENSITIVE") {
			t.Fatalf("%s error echoed raw rejected value: %q", tc.name, err.Error())
		}
	}

	// Unknown keys and secrets fail closed.
	if _, err := v4.Resolve(osDef, v4.LayerInput{Layer: v4.LayerCLI, Values: map[string]string{"unknown.key": "1"}}); !errors.Is(err, v4.ErrUnknownKey) {
		t.Fatalf("unknown key = %v, want ErrUnknownKey", err)
	}
	if _, err := v4.Resolve(osDef, v4.LayerInput{Layer: v4.LayerCLI, Values: map[string]string{"mesh_vpn.api_token": "abc"}}); !errors.Is(err, v4.ErrSecretForbidden) {
		t.Fatalf("secret key = %v, want ErrSecretForbidden", err)
	}
	tokVal := "tskey-" + "synthetic-999"
	if _, err := v4.Resolve(osDef, v4.LayerInput{Layer: v4.LayerCLI, Values: map[string]string{v4.KeyGitName: tokVal}}); !errors.Is(err, v4.ErrSecretForbidden) {
		t.Fatalf("secret value = %v, want ErrSecretForbidden", err)
	}
}

func TestInterviewOrderAndCLIMutationDigestParity(t *testing.T) {
	t.Parallel()
	// AC-3: purpose -> tier -> topology -> ... -> plan in both quick and custom modes.
	for _, mode := range []v4.InterviewMode{v4.ModeQuick, v4.ModeCustom} {
		qs, err := v4.InterviewQuestions(mode)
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
	osDef := v4.OSDefaults{Timezone: "UTC", Locale: "en_US.UTF-8"}
	fileVals := map[string]string{
		v4.KeyTools: "example-tool-a,example-tool-b",
		v4.KeyMCP:   "github",
	}
	gitEmail := "dev" + "@example.invalid"

	fromInterview, err := v4.ApplyInterviewAnswers(osDef, fileVals, v4.InterviewAnswers{
		Mode: v4.ModeCustom,
		Values: map[string]string{
			v4.KeyPurpose:  "developer",
			v4.KeyTier:     "standard",
			v4.KeyTopology: "single",
			v4.KeyTools:    "example-tool-b,example-tool-c",
			v4.KeyGitName:  "Lab Dev",
			v4.KeyGitEmail: gitEmail,
		},
	})
	if err != nil {
		t.Fatalf("ApplyInterviewAnswers: %v", err)
	}

	fromCLI, err := v4.ApplyCLIMutations(osDef, fileVals, []v4.Mutation{
		{Op: v4.OpSet, Key: v4.KeyPurpose, Value: "developer"},
		{Op: v4.OpSet, Key: v4.KeyTier, Value: "standard"},
		{Op: v4.OpSet, Key: v4.KeyTopology, Value: "single"},
		{Op: v4.OpRemove, Key: v4.KeyTools, Value: "example-tool-a"},
		{Op: v4.OpAdd, Key: v4.KeyTools, Value: "example-tool-c"},
		{Op: v4.OpSet, Key: v4.KeyGitName, Value: "Lab Dev"},
		{Op: v4.OpSet, Key: v4.KeyGitEmail, Value: gitEmail},
	})
	if err != nil {
		t.Fatalf("ApplyCLIMutations: %v", err)
	}

	if fromInterview.Digest() != fromCLI.Digest() {
		t.Fatalf("digest mismatch: interview=%s cli=%s\ninterview=%+v\ncli=%+v", fromInterview.Digest(), fromCLI.Digest(), fromInterview.Values, fromCLI.Values)
	}
	wantTools := []string{"example-tool-b", "example-tool-c"}
	if !slices.Equal(fromCLI.Lists[v4.KeyTools], wantTools) {
		t.Fatalf("tools list = %v, want %v", fromCLI.Lists[v4.KeyTools], wantTools)
	}
	// Untouched mcp.enabled from --config MUST keep LayerFile!
	for _, row := range fromCLI.Explain {
		if row.Key == v4.KeyMCP && row.Layer != v4.LayerFile {
			t.Fatalf("untouched %s layer = %q, want %q", v4.KeyMCP, row.Layer, v4.LayerFile)
		}
		if row.Key == v4.KeyTools && row.Layer != v4.LayerCLI {
			t.Fatalf("mutated %s layer = %q, want %q", v4.KeyTools, row.Layer, v4.LayerCLI)
		}
	}
}

func TestGeneratedReferenceIsCurrent(t *testing.T) {
	t.Parallel()
	// AC-2: generated docs/reference/config-schema.md MUST stay current in CI.
	refPath := filepath.Join("..", "..", "..", "docs", "reference", "config-schema.md")
	got, err := os.ReadFile(refPath) //nolint:gosec // repo reference doc
	if err != nil {
		t.Fatalf("read %s: %v", refPath, err)
	}
	want := v4.RenderReferenceMarkdown()
	if string(got) != want {
		t.Fatalf("%s is stale; regenerate from v4.RenderReferenceMarkdown()", refPath)
	}
}
