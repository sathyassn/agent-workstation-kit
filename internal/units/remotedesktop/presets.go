package remotedesktop

import (
	"fmt"
	"io/fs"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
)

type presetsFile struct {
	Defaults struct {
		RemoteDesktop struct {
			ModeLocalLogin string `toml:"mode_local_login"`
			ModeHeadless   string `toml:"mode_headless"`
			ModeReason     string `toml:"mode_reason"`
			Privacy        *bool  `toml:"privacy"`
			PrivacyReason  string `toml:"privacy_reason"`
		} `toml:"remote_desktop"`
	} `toml:"defaults"`
}

// PresetDefault holds the defaults loaded from embedded registry/presets.toml.
type PresetDefault struct {
	ModeLocalLogin Mode
	ModeHeadless   Mode
	ModeReason     string
	Privacy        bool
	PrivacyReason  string
	SourceRef      string
}

// PresetDefaults reads [defaults.remote_desktop] from embedded registry/presets.toml.
func PresetDefaults() (PresetDefault, error) {
	data, err := fs.ReadFile(wskit.RegistryFS(), "registry/presets.toml")
	if err != nil {
		return PresetDefault{}, fmt.Errorf("read embedded registry/presets.toml: %w", err)
	}
	var doc presetsFile
	if _, err := toml.Decode(string(data), &doc); err != nil {
		return PresetDefault{}, fmt.Errorf("decode registry/presets.toml: %w", err)
	}
	rd := doc.Defaults.RemoteDesktop
	localMode := Mode(rd.ModeLocalLogin)
	headlessMode := Mode(rd.ModeHeadless)
	if !localMode.Valid() || !headlessMode.Valid() || rd.ModeReason == "" || rd.Privacy == nil || rd.PrivacyReason == "" {
		return PresetDefault{}, fmt.Errorf("%w: registry/presets.toml missing valid [defaults.remote_desktop]", ErrInvalidConfig)
	}
	return PresetDefault{
		ModeLocalLogin: localMode,
		ModeHeadless:   headlessMode,
		ModeReason:     rd.ModeReason,
		Privacy:        *rd.Privacy,
		PrivacyReason:  rd.PrivacyReason,
		SourceRef:      "docs/11-primary-sources.md",
	}, nil
}
