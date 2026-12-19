package registry_test

import (
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

func TestLoadEmbeddedResourceCatalogCoversDefaultsAndSources(t *testing.T) {
	t.Parallel()

	cat, err := registry.LoadEmbeddedResourceCatalog()
	if err != nil {
		t.Fatalf("LoadEmbeddedResourceCatalog: %v", err)
	}
	if len(cat.Entries) == 0 {
		t.Fatal("expected non-empty resource default entries")
	}

	requiredSettings := []string{
		"resources.policy",
		"resources.reserve_fixed_desktop_gib",
		"resources.reserve_fixed_headless_gib",
		"resources.macos_qos",
		"resources.macos_nice",
		"resources.macos_launchd_process_type",
		"resources.macos_launchd_maxfiles_soft",
		"resources.macos_launchd_maxfiles_hard",
		"resources.macos_launchd_maxproc_soft",
		"resources.macos_launchd_maxproc_hard",
		"resources.macos_pressure_warn_action",
		"resources.macos_pressure_critical_action",
	}
	for _, setting := range requiredSettings {
		entry, ok := cat.LookupSetting(setting)
		if !ok {
			t.Errorf("missing resource default %q", setting)
			continue
		}
		if strings.TrimSpace(entry.Info.Reason) == "" {
			t.Errorf("%s has empty reason", setting)
		}
		if strings.TrimSpace(entry.Info.HowToChange) == "" {
			t.Errorf("%s has empty how_to_change", setting)
		}
		if len(entry.Sources) == 0 {
			t.Errorf("%s has no primary sources", setting)
		}
		exp, err := entry.ToExplain()
		if err != nil {
			t.Errorf("%s ToExplain: %v", setting, err)
		}
		if exp.Subject != setting {
			t.Errorf("%s ToExplain subject = %q", setting, exp.Subject)
		}
	}

	// macOS primary sources must be present for resource-limits.
	unitSources := cat.SourcesForUnit(contract.UnitResourceLimits)
	if len(unitSources) < 8 {
		t.Fatalf("expected Linux + macOS + Orca sources for resource-limits, got %d", len(unitSources))
	}

	// M2: resources.macos_qos options must align strictly with valid taskpolicy -c
	// classes (utility, background, maintenance) plus default opt-out, never user-initiated.
	qosEntry, ok := cat.LookupSetting("resources.macos_qos")
	if !ok {
		t.Fatal("missing resources.macos_qos entry")
	}
	joinedOpts := strings.Join(qosEntry.Info.Options, " | ")
	if strings.Contains(joinedOpts, "user-initiated") {
		t.Errorf("resources.macos_qos options must not include unsupported user-initiated: %v", qosEntry.Info.Options)
	}
	for _, want := range []string{"utility", "background", "maintenance", "default"} {
		if !strings.Contains(joinedOpts, want) {
			t.Errorf("resources.macos_qos options missing %q: %v", want, qosEntry.Info.Options)
		}
	}
}
