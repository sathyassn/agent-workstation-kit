package schema_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/schema"
)

func TestExplainLayersDerivedDefaultsAndSecretRefusal(t *testing.T) {
	t.Parallel()
	osDef := schema.OSDefaults{Timezone: "America/New_York", Locale: "en_GB.UTF-8"}

	// AC-1 + AC-6: layered resolution with derived defaults, no guessed git identity.
	eff, err := schema.Resolve(
		osDef,
		schema.LayerInput{Layer: schema.LayerPreset, Values: map[string]string{schema.KeyTier: "hardened"}},
		schema.LayerInput{Layer: schema.LayerFile, Values: map[string]string{schema.KeyPurpose: "lab"}},
		schema.LayerInput{Layer: schema.LayerCLI, Values: map[string]string{schema.KeyRemoteDesktopMode: "nomachine"}},
	)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if eff.SchemaVersion != schema.SchemaVersion {
		t.Fatalf("SchemaVersion = %d, want %d", eff.SchemaVersion, schema.SchemaVersion)
	}
	if eff.Values[schema.KeyMachineName] != "lab-hardened-01" {
		t.Fatalf("derived machine.name = %q, want lab-hardened-01", eff.Values[schema.KeyMachineName])
	}
	if eff.Values[schema.KeyMeshHostname] != "lab-hardened-01" {
		t.Fatalf("derived mesh_vpn.hostname = %q, want lab-hardened-01", eff.Values[schema.KeyMeshHostname])
	}
	if !slices.Equal(eff.Lists[schema.KeyMeshTags], []string{"tag:hardened", "tag:lab"}) {
		t.Fatalf("derived mesh_vpn.tags = %v, want [tag:hardened tag:lab]", eff.Lists[schema.KeyMeshTags])
	}
	if eff.Values[schema.KeyTimezone] != "America/New_York" || eff.Values[schema.KeyLocale] != "en_GB.UTF-8" {
		t.Fatalf("derived OS defaults = (%q, %q)", eff.Values[schema.KeyTimezone], eff.Values[schema.KeyLocale])
	}
	if eff.Values[schema.KeyGitName] != "" || eff.Values[schema.KeyGitEmail] != "" {
		t.Fatalf("git identity MUST NOT have a guessed default, got (%q, %q)", eff.Values[schema.KeyGitName], eff.Values[schema.KeyGitEmail])
	}

	// Verify Explain carries exact layer provenance for preset, file, cli, derived, default.
	byKey := make(map[string]schema.ExplainRow, len(eff.Explain))
	for _, row := range eff.Explain {
		byKey[row.Key] = row
	}
	if byKey[schema.KeyTier].Layer != schema.LayerPreset ||
		byKey[schema.KeyPurpose].Layer != schema.LayerFile ||
		byKey[schema.KeyRemoteDesktopMode].Layer != schema.LayerCLI ||
		byKey[schema.KeyMachineName].Layer != schema.LayerDerived ||
		byKey[schema.KeyMeshAuthMethod].Layer != schema.LayerDefault {
		t.Fatalf("unexpected Explain layer attribution: %+v", byKey)
	}

	// Fail closed on unknown keys, invalid naming pattern, and secrets (AC-6).
	if _, err := schema.Resolve(osDef, schema.LayerInput{Layer: schema.LayerCLI, Values: map[string]string{"unknown.key": "1"}}); !errors.Is(err, schema.ErrUnknownKey) {
		t.Fatalf("unknown key = %v, want ErrUnknownKey", err)
	}
	if _, err := schema.Resolve(osDef, schema.LayerInput{Layer: schema.LayerCLI, Values: map[string]string{schema.KeyMachineName: "INVALID_NAME!"}}); !errors.Is(err, schema.ErrInvalidConfig) {
		t.Fatalf("invalid machine.name = %v, want ErrInvalidConfig", err)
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

	// AC-4 + AC-5: identical answers through interview vs --set/--add/--remove/--config produce
	// the exact same EffectiveConfig and SHA-256 Digest!
	osDef := schema.OSDefaults{Timezone: "UTC", Locale: "en_US.UTF-8"}
	fileVals := map[string]string{
		schema.KeyTools: "claude,codex",
	}
	gitEmail := "dev" + "@example.invalid"

	fromInterview, err := schema.ApplyInterviewAnswers(osDef, fileVals, schema.InterviewAnswers{
		Mode: schema.ModeCustom,
		Values: map[string]string{
			schema.KeyPurpose:  "developer",
			schema.KeyTier:     "standard",
			schema.KeyTopology: "single",
			schema.KeyTools:    "codex,grok",
			schema.KeyMCP:      "github",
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
		{Op: schema.OpAdd, Key: schema.KeyMCP, Value: "github"},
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
	if fromCLI.Values[schema.KeyAgentAccount] != "admin" {
		t.Fatalf("single topology agent account = %q, want admin", fromCLI.Values[schema.KeyAgentAccount])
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
