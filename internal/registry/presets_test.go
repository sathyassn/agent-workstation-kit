package registry

import (
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func TestLoadEmbeddedPresetsIndexingDefaultAllTiers(t *testing.T) {
	t.Parallel()

	p, err := LoadEmbeddedPresets()
	if err != nil {
		t.Fatalf("LoadEmbeddedPresets: %v", err)
	}
	if p.Defaults.Indexing.MacOSDevelopmentVolumes != "off" {
		t.Errorf("defaults.indexing.macos_development_volumes = %q, want %q", p.Defaults.Indexing.MacOSDevelopmentVolumes, "off")
	}
	if p.Defaults.Indexing.KeepSpotlight {
		t.Errorf("defaults.indexing.keep_spotlight = true, want false")
	}

	for _, purpose := range []PresetPurpose{PurposeDeveloper, PurposeAgentHost} {
		for _, tier := range []PresetTier{TierMinimal, TierStandard, TierFull} {
			included, err := p.IncludesUnit(purpose, tier, contract.UnitIndexing)
			if err != nil {
				t.Fatalf("IncludesUnit(%s, %s, indexing): %v", purpose, tier, err)
			}
			if !included {
				t.Errorf("indexing must be on by default for %s/%s", purpose, tier)
			}
		}
	}
}

func TestIndexingSourcesRegistered(t *testing.T) {
	t.Parallel()

	s, err := LoadEmbeddedSources()
	if err != nil {
		t.Fatalf("LoadEmbeddedSources: %v", err)
	}
	got := SourcesForUnit(s, contract.UnitIndexing)
	// The other Apple references are about a separate volume, which the part no
	// longer makes.
	if len(got) != 1 || !strings.Contains(got[0].URL, "prevent-spotlight-searches-in-files") {
		t.Fatalf("SourcesForUnit(indexing) = %+v, want the guide to the list Search Privacy", got)
	}
}
