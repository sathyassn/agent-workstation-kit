package remotedesktop

import (
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	presetsRegistryPath = "registry/presets.toml"
	sourcesRegistryPath = "registry/sources.toml"
	registrySchemaVer   = 1
	dateLayoutISO       = "2006-01-02"
	httpsPrefix         = "https://"
)

type presetsEnvelope struct {
	SchemaVersion int `toml:"schema_version"`
	Defaults      struct {
		RemoteDesktop struct {
			Mode                 string `toml:"mode"`
			HeadlessMode         string `toml:"headless_mode"`
			PrivacyWork          bool   `toml:"privacy_work"`
			PrivacyPersonal      bool   `toml:"privacy_personal"`
			ScreenBlanking       bool   `toml:"screen_blanking"`
			ScreenBlankingEffect bool   `toml:"screen_blanking_effect"`
			LockOnDisconnect     bool   `toml:"lock_on_disconnect"`
			Activate             string `toml:"activate"`
		} `toml:"remote_desktop"`
	} `toml:"defaults"`
}

type sourcesEnvelope struct {
	SchemaVersion int           `toml:"schema_version"`
	Sources       []SourceEntry `toml:"source"`
}

// LoadDefaults reads the remote-desktop best-practice defaults from the
// embedded registry/presets.toml.
func LoadDefaults() (Defaults, error) {
	return loadDefaultsFromFS(wskit.RegistryFS())
}

func loadDefaultsFromFS(regFS fs.FS) (Defaults, error) {
	data, err := fs.ReadFile(regFS, presetsRegistryPath)
	if err != nil {
		return Defaults{}, fmt.Errorf("%w: read %s: %w", ErrInvalidRegistry, presetsRegistryPath, err)
	}
	var env presetsEnvelope
	if _, err := toml.Decode(string(data), &env); err != nil {
		return Defaults{}, fmt.Errorf("%w: decode %s: %w", ErrInvalidRegistry, presetsRegistryPath, err)
	}
	if env.SchemaVersion != registrySchemaVer {
		return Defaults{}, fmt.Errorf("%w: %s schema_version = %d, want %d", ErrInvalidRegistry, presetsRegistryPath, env.SchemaVersion, registrySchemaVer)
	}
	raw := env.Defaults.RemoteDesktop
	mode := Mode(raw.Mode)
	if !mode.Valid() {
		return Defaults{}, fmt.Errorf("%w: %s defaults.remote_desktop.mode = %q", ErrInvalidRegistry, presetsRegistryPath, raw.Mode)
	}
	headlessMode := Mode(raw.HeadlessMode)
	if !headlessMode.Valid() {
		return Defaults{}, fmt.Errorf("%w: %s defaults.remote_desktop.headless_mode = %q", ErrInvalidRegistry, presetsRegistryPath, raw.HeadlessMode)
	}
	activate := ActivationMode(raw.Activate)
	if !activate.Valid() {
		return Defaults{}, fmt.Errorf("%w: %s defaults.remote_desktop.activate = %q", ErrInvalidRegistry, presetsRegistryPath, raw.Activate)
	}
	return Defaults{
		Mode:                 mode,
		HeadlessMode:         headlessMode,
		PrivacyWork:          raw.PrivacyWork,
		PrivacyPersonal:      raw.PrivacyPersonal,
		ScreenBlanking:       raw.ScreenBlanking,
		ScreenBlankingEffect: raw.ScreenBlankingEffect,
		LockOnDisconnect:     raw.LockOnDisconnect,
		Activate:             activate,
	}, nil
}

// LoadSources reads and validates the authoritative reference sources for the
// remote-desktop unit from the embedded registry/sources.toml.
func LoadSources() ([]SourceEntry, error) {
	return loadSourcesFromFS(wskit.RegistryFS())
}

func loadSourcesFromFS(regFS fs.FS) ([]SourceEntry, error) {
	data, err := fs.ReadFile(regFS, sourcesRegistryPath)
	if err != nil {
		return nil, fmt.Errorf("%w: read %s: %w", ErrInvalidRegistry, sourcesRegistryPath, err)
	}
	var env sourcesEnvelope
	md, err := toml.Decode(string(data), &env)
	if err != nil {
		return nil, fmt.Errorf("%w: decode %s: %w", ErrInvalidRegistry, sourcesRegistryPath, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("%w: %s has unknown keys: %v", ErrInvalidRegistry, sourcesRegistryPath, undecoded)
	}
	if env.SchemaVersion != registrySchemaVer {
		return nil, fmt.Errorf("%w: %s schema_version = %d, want %d", ErrInvalidRegistry, sourcesRegistryPath, env.SchemaVersion, registrySchemaVer)
	}
	seenIDs := make(map[string]bool, len(env.Sources))
	out := make([]SourceEntry, 0, len(env.Sources))
	for _, s := range env.Sources {
		if strings.TrimSpace(s.ID) == "" {
			return nil, fmt.Errorf("%w: %s entry has empty id", ErrInvalidRegistry, sourcesRegistryPath)
		}
		if seenIDs[s.ID] {
			return nil, fmt.Errorf("%w: %s duplicate source id %q", ErrInvalidRegistry, sourcesRegistryPath, s.ID)
		}
		seenIDs[s.ID] = true
		if !strings.HasPrefix(s.URL, httpsPrefix) {
			return nil, fmt.Errorf("%w: %s source %q URL %q must use https://", ErrInvalidRegistry, sourcesRegistryPath, s.ID, s.URL)
		}
		if strings.TrimSpace(s.Purpose) == "" {
			return nil, fmt.Errorf("%w: %s source %q has empty purpose", ErrInvalidRegistry, sourcesRegistryPath, s.ID)
		}
		if _, err := time.Parse(dateLayoutISO, s.LastVerified); err != nil {
			return nil, fmt.Errorf("%w: %s source %q invalid last_verified %q: %w", ErrInvalidRegistry, sourcesRegistryPath, s.ID, s.LastVerified, err)
		}
		if s.Unit == string(contract.UnitRemoteDesktop) {
			cp := s
			cp.Settings = append([]string(nil), s.Settings...)
			out = append(out, cp)
		}
	}
	return out, nil
}
