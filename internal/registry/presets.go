package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// PresetPurpose names a workstation purpose defined in registry/presets.toml.
type PresetPurpose string

// PresetTier names a preset tier defined in registry/presets.toml.
type PresetTier string

// Supported workstation purposes and tiers in registry/presets.toml.
const (
	PurposeDeveloper PresetPurpose = "developer"
	PurposeAgentHost PresetPurpose = "agent-host"

	TierMinimal  PresetTier = "minimal"
	TierStandard PresetTier = "standard"
	TierFull     PresetTier = "full"
)

// ErrInvalidPresets reports malformed or inconsistent registry/presets.toml data.
var ErrInvalidPresets = errors.New("invalid presets registry")

// Presets is the decoded registry/presets.toml document.
type Presets struct {
	SchemaVersion  int                    `toml:"schema_version"`
	DefaultPurpose PresetPurpose          `toml:"default_purpose"`
	DefaultTier    PresetTier             `toml:"default_tier"`
	Tiers          map[string]TierSpec    `toml:"tier"`
	Purposes       map[string]PurposeSpec `toml:"purpose"`
	Defaults       PresetDefaults         `toml:"defaults"`
}

// TierSpec describes one tier entry in registry/presets.toml.
type TierSpec struct {
	Extends     PresetTier        `toml:"extends"`
	AllFeasible bool              `toml:"all_feasible"`
	Units       []contract.UnitID `toml:"units"`
}

// PurposeSpec describes one purpose entry in registry/presets.toml.
type PurposeSpec struct {
	Topology     contract.Topology `toml:"topology"`
	RemoteAccess bool              `toml:"remote_access"`
	Units        []contract.UnitID `toml:"units"`
}

// PresetDefaults holds the best-practice defaults tables in registry/presets.toml.
type PresetDefaults struct {
	Resources  map[string]any            `toml:"resources"`
	FormFactor map[string]map[string]any `toml:"form_factor"`
	Indexing   IndexingDefaults          `toml:"indexing"`
	Firewall   FirewallDefaults          `toml:"firewall"`
}

// FirewallDefaults holds [defaults.firewall] from registry/presets.toml. The
// firewall unit reads and validates it.
type FirewallDefaults struct {
	MDNS string `toml:"mdns"`
}

// IndexingDefaults holds [defaults.indexing] from registry/presets.toml.
type IndexingDefaults struct {
	MacOSDevelopmentVolumes string `toml:"macos_development_volumes"`
	KeepSpotlight           bool   `toml:"keep_spotlight"`
}

// Valid reports whether p is a supported preset purpose.
func (p PresetPurpose) Valid() bool {
	return p == PurposeDeveloper || p == PurposeAgentHost
}

// Valid reports whether t is a supported preset tier.
func (t PresetTier) Valid() bool {
	return t == TierMinimal || t == TierStandard || t == TierFull
}

// ParsePresets decodes and validates registry/presets.toml bytes.
func ParsePresets(data []byte) (Presets, error) {
	var doc Presets
	md, err := toml.Decode(string(data), &doc)
	if err != nil {
		return Presets{}, fmt.Errorf("%w: %w", ErrInvalidPresets, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return Presets{}, fmt.Errorf("%w: unknown keys %v", ErrInvalidPresets, undecoded)
	}
	if doc.SchemaVersion != 1 {
		return Presets{}, fmt.Errorf("%w: schema_version = %d, want 1", ErrInvalidPresets, doc.SchemaVersion)
	}
	if !doc.DefaultPurpose.Valid() || !doc.DefaultTier.Valid() {
		return Presets{}, fmt.Errorf("%w: invalid default purpose or tier", ErrInvalidPresets)
	}
	if doc.Defaults.Indexing.MacOSDevelopmentVolumes != "off" && doc.Defaults.Indexing.MacOSDevelopmentVolumes != "on" {
		return Presets{}, fmt.Errorf("%w: defaults.indexing.macos_development_volumes = %q",
			ErrInvalidPresets, doc.Defaults.Indexing.MacOSDevelopmentVolumes)
	}
	for _, tier := range []PresetTier{TierMinimal, TierStandard, TierFull} {
		if _, _, err := doc.tierUnits(tier); err != nil {
			return Presets{}, err
		}
	}
	for _, purpose := range []PresetPurpose{PurposeDeveloper, PurposeAgentHost} {
		if _, ok := doc.Purposes[string(purpose)]; !ok {
			return Presets{}, fmt.Errorf("%w: missing purpose %q", ErrInvalidPresets, purpose)
		}
	}
	return doc, nil
}

// LoadEmbeddedPresets reads and validates registry/presets.toml embedded via
// wskit.RegistryFS().
func LoadEmbeddedPresets() (Presets, error) {
	data, err := fs.ReadFile(wskit.RegistryFS(), "registry/presets.toml")
	if err != nil {
		return Presets{}, fmt.Errorf("read embedded registry/presets.toml: %w", err)
	}
	return ParsePresets(data)
}

// IncludesUnit reports whether unit is selected by default for purpose and tier.
func (p Presets) IncludesUnit(purpose PresetPurpose, tier PresetTier, unit contract.UnitID) (bool, error) {
	if !purpose.Valid() {
		return false, fmt.Errorf("%w: unknown purpose %q", ErrInvalidPresets, purpose)
	}
	if !tier.Valid() {
		return false, fmt.Errorf("%w: unknown tier %q", ErrInvalidPresets, tier)
	}
	if !unit.Valid() {
		return false, fmt.Errorf("%w: unknown unit %q", ErrInvalidPresets, unit)
	}
	tierUnits, all, err := p.tierUnits(tier)
	if err != nil {
		return false, err
	}
	if all {
		return true, nil
	}
	if slices.Contains(tierUnits, unit) {
		return true, nil
	}
	return slices.Contains(p.Purposes[string(purpose)].Units, unit), nil
}

func (p Presets) tierUnits(tier PresetTier) ([]contract.UnitID, bool, error) {
	var units []contract.UnitID
	all := false
	seen := make(map[PresetTier]bool)
	for tier != "" {
		row, ok := p.Tiers[string(tier)]
		if !ok || !tier.Valid() || seen[tier] {
			return nil, false, fmt.Errorf("%w: invalid tier inheritance at %q", ErrInvalidPresets, tier)
		}
		seen[tier] = true
		units = append(units, row.Units...)
		all = all || row.AllFeasible
		tier = row.Extends
	}
	return units, all, nil
}
