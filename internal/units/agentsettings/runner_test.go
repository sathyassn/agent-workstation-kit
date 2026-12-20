package agentsettings_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
)

func TestH1AgentSettingsBundleWiresResourceRunnerByTierAndSupportsOptOut(t *testing.T) {
	t.Parallel()

	for _, tier := range []string{"standard", "full"} {
		t.Run(tier+" tier wires resource runner by default", func(t *testing.T) {
			t.Parallel()
			out, err := agentsettings.MergeAgentSettingsBundle([]byte(`{"env":{"EXISTING":"1"}}`), agentsettings.BundleOptions{
				Tier:          tier,
				MacOSAgentQoS: "utility",
			})
			if err != nil {
				t.Fatalf("MergeAgentSettingsBundle(%s): %v", tier, err)
			}
			spec, err := agentsettings.ParseResourceRunner(out)
			if err != nil {
				t.Fatalf("ParseResourceRunner: %v", err)
			}
			if !spec.Enabled {
				t.Fatalf("tier %s did not enable resource runner: %s", tier, out)
			}
			if !slices.Equal(spec.ArgvPrefix, []string{"wskit", "resource-limits", "run-job", "--apply", "--"}) {
				t.Fatalf("ArgvPrefix = %v", spec.ArgvPrefix)
			}
			if spec.MacOSQoS != "utility" {
				t.Fatalf("MacOSQoS = %q, want utility", spec.MacOSQoS)
			}
			if slices.Contains(excluded(t, out), "wskit resource-limits run-job *") {
				t.Fatalf("sandbox.excludedCommands must not exclude arbitrary command wrapper:\n%s", out)
			}
			if !strings.Contains(string(out), `"EXISTING": "1"`) {
				t.Fatalf("existing env lost:\n%s", out)
			}
		})
	}

	t.Run("opt-out disables and removes runner wiring on standard tier", func(t *testing.T) {
		t.Parallel()
		enabledBytes, err := agentsettings.MergeAgentSettingsBundle(nil, agentsettings.BundleOptions{Tier: "standard"})
		if err != nil {
			t.Fatal(err)
		}
		disabled := false
		optOutBytes, err := agentsettings.MergeAgentSettingsBundle(enabledBytes, agentsettings.BundleOptions{
			Tier:               "standard",
			AgentJobsInCeiling: &disabled,
		})
		if err != nil {
			t.Fatalf("MergeAgentSettingsBundle(opt-out): %v", err)
		}
		spec, err := agentsettings.ParseResourceRunner(optOutBytes)
		if err != nil {
			t.Fatalf("ParseResourceRunner(opt-out): %v", err)
		}
		if spec.Enabled || len(spec.ArgvPrefix) != 0 {
			t.Fatalf("opt-out left runner enabled: %+v\n%s", spec, optOutBytes)
		}
		if slices.Contains(excluded(t, optOutBytes), "wskit resource-limits run-job *") {
			t.Fatalf("opt-out kept resource runner sandbox exclusion:\n%s", optOutBytes)
		}
	})

	t.Run("minimal tier omits resource runner wiring", func(t *testing.T) {
		t.Parallel()
		out, err := agentsettings.MergeAgentSettingsBundle(nil, agentsettings.BundleOptions{Tier: "minimal"})
		if err != nil {
			t.Fatalf("MergeAgentSettingsBundle(minimal): %v", err)
		}
		spec, err := agentsettings.ParseResourceRunner(out)
		if err != nil {
			t.Fatalf("ParseResourceRunner(minimal): %v", err)
		}
		if spec.Enabled {
			t.Fatalf("minimal tier should not enable resource runner: %+v", spec)
		}
	})
}
