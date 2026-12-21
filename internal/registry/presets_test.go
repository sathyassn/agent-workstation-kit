package registry

import (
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
	if len(got) < 4 {
		t.Fatalf("SourcesForUnit(indexing) returned %d sources, want at least 4 Apple references", len(got))
	}
}
