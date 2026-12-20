package agentsettings_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func TestFix3_H9_RunnerBundleDoesNotExcludeArbitraryWrapperFromSandbox(t *testing.T) {
	t.Parallel()

	for _, tier := range []string{"standard", "full"} {
		t.Run(tier, func(t *testing.T) {
			t.Parallel()
			out, err := agentsettings.MergeAgentSettingsBundle([]byte(`{
				"sandbox": {
					"excludedCommands": ["wskit resource-limits run-job *", "custom-tool *"]
				}
			}`), agentsettings.BundleOptions{Tier: tier})
			if err != nil {
				t.Fatalf("MergeAgentSettingsBundle(%s): %v", tier, err)
			}
			var doc struct {
				Sandbox struct {
					ExcludedCommands []string `json:"excludedCommands"`
				} `json:"sandbox"`
			}
			if err := json.Unmarshal(out, &doc); err != nil {
				t.Fatalf("decode merged settings: %v", err)
			}
			if slices.Contains(doc.Sandbox.ExcludedCommands, "wskit resource-limits run-job *") {
				t.Fatalf("H9: sandbox.excludedCommands still excludes arbitrary wrapper %q: %v",
					"wskit resource-limits run-job *", doc.Sandbox.ExcludedCommands)
			}
			if !slices.Contains(doc.Sandbox.ExcludedCommands, "custom-tool *") {
				t.Fatalf("H9: user exclusion lost: %v", doc.Sandbox.ExcludedCommands)
			}
			spec, err := agentsettings.ParseResourceRunner(out)
			if err != nil {
				t.Fatalf("ParseResourceRunner: %v", err)
			}
			if !spec.Enabled {
				t.Fatalf("H9: runner env should remain enabled for %s tier, got %+v", tier, spec)
			}
		})
	}
}
