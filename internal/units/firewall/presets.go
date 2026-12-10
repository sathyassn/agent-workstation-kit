package firewall

import (
	"fmt"
	"io/fs"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
)

type presetsFile struct {
	Defaults struct {
		Firewall struct {
			MDNS             string `toml:"mdns"`
			MDNSReason       string `toml:"mdns_reason"`
			MDNSStopsWorking string `toml:"mdns_stops_working"`
		} `toml:"firewall"`
	} `toml:"defaults"`
}

// PresetDefault holds the default mDNS setting, its reason, and what stops
// working when it is off, loaded from embedded registry/presets.toml.
type PresetDefault struct {
	MDNS         MDNSMode
	Reason       string
	StopsWorking string
	SourceRef    string
}

// PresetDefaults reads [defaults.firewall] from embedded registry/presets.toml
// so the registry is the single source of truth.
func PresetDefaults() (PresetDefault, error) {
	data, err := fs.ReadFile(wskit.RegistryFS(), "registry/presets.toml")
	if err != nil {
		return PresetDefault{}, fmt.Errorf("read embedded registry/presets.toml: %w", err)
	}
	var doc presetsFile
	if _, err := toml.Decode(string(data), &doc); err != nil {
		return PresetDefault{}, fmt.Errorf("decode registry/presets.toml: %w", err)
	}
	mode := MDNSMode(doc.Defaults.Firewall.MDNS)
	if !mode.Valid() || doc.Defaults.Firewall.MDNSReason == "" || doc.Defaults.Firewall.MDNSStopsWorking == "" {
		return PresetDefault{}, fmt.Errorf("%w: registry/presets.toml missing valid [defaults.firewall]", ErrInvalidConfig)
	}
	return PresetDefault{
		MDNS:         mode,
		Reason:       doc.Defaults.Firewall.MDNSReason,
		StopsWorking: doc.Defaults.Firewall.MDNSStopsWorking,
		SourceRef:    "docs/11-primary-sources.md",
	}, nil
}
