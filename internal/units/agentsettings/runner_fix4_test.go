package agentsettings_test

import (
	"encoding/json"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func TestFix4_H10_RunnerBundleDoesNotInjectUnrelatedSandboxExclusions(t *testing.T) {
	t.Parallel()

	disabled := false
	cases := []struct {
		name string
		opts agentsettings.BundleOptions
	}{
		{name: "standard", opts: agentsettings.BundleOptions{Tier: "standard"}},
		{name: "full", opts: agentsettings.BundleOptions{Tier: "full"}},
		{name: "minimal", opts: agentsettings.BundleOptions{Tier: "minimal"}},
		{name: "standard opt-out", opts: agentsettings.BundleOptions{Tier: "standard", AgentJobsInCeiling: &disabled}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := agentsettings.MergeAgentSettingsBundle([]byte("{}\n"), tc.opts)
			if err != nil {
				t.Fatalf("MergeAgentSettingsBundle(%s): %v", tc.name, err)
			}
			var raw map[string]any
			if err := json.Unmarshal(out, &raw); err != nil {
				t.Fatalf("unmarshal output: %v\n%s", err, out)
			}
			if _, hasSandbox := raw["sandbox"]; hasSandbox {
				t.Fatalf("H10: %s injected unexpected sandbox section when starting from {}:\n%s", tc.name, out)
			}
		})
	}
}
