package agentsettings_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func TestFix5_M_MergeAgentSettingsBundleWithResultReportsDecodedLegacyRemovals(t *testing.T) {
	t.Parallel()

	t.Run("unicode-escaped legacy exclusion is removed and reported", func(t *testing.T) {
		t.Parallel()
		in := []byte(`{"sandbox":{"excludedCommands":["wskit resource-limits run-job \u002a","keep-me *"]}}`)
		res, err := agentsettings.MergeAgentSettingsBundleWithResult(in, agentsettings.BundleOptions{Tier: "standard"})
		if err != nil {
			t.Fatalf("MergeAgentSettingsBundleWithResult: %v", err)
		}
		if !slices.Equal(res.RemovedLegacyExclusions, []string{"wskit resource-limits run-job *"}) {
			t.Fatalf("RemovedLegacyExclusions = %v, want [wskit resource-limits run-job *]", res.RemovedLegacyExclusions)
		}
		var doc map[string]any
		if err := json.Unmarshal(res.Data, &doc); err != nil {
			t.Fatalf("unmarshal merged output: %v", err)
		}
		sb := doc["sandbox"].(map[string]any)
		cmds := sb["excludedCommands"].([]any)
		if len(cmds) != 1 || cmds[0] != "keep-me *" {
			t.Fatalf("excludedCommands = %v, want [keep-me *]", cmds)
		}
	})

	t.Run("unrelated field containing legacy string is not falsely reported", func(t *testing.T) {
		t.Parallel()
		in := []byte(`{"notes":"wskit resource-limits run-job *","sandbox":{"excludedCommands":["keep-me *"]}}`)
		res, err := agentsettings.MergeAgentSettingsBundleWithResult(in, agentsettings.BundleOptions{Tier: "standard"})
		if err != nil {
			t.Fatalf("MergeAgentSettingsBundleWithResult: %v", err)
		}
		if len(res.RemovedLegacyExclusions) != 0 {
			t.Fatalf("RemovedLegacyExclusions = %v, want empty", res.RemovedLegacyExclusions)
		}
	})
}
