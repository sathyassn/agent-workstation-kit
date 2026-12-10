package firewall

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// MDNSMode selects how multicast DNS (5353/udp) is handled by the firewall unit.
type MDNSMode string

// Supported MDNSMode values.
const (
	MDNSOff          MDNSMode = "off"
	MDNSOn           MDNSMode = "on"
	MDNSOnInterfaces MDNSMode = "on-interfaces"
)

// AllMDNSModes returns every valid MDNSMode in canonical order.
func AllMDNSModes() []MDNSMode {
	return []MDNSMode{MDNSOff, MDNSOn, MDNSOnInterfaces}
}

// Valid reports whether m is a supported MDNSMode.
func (m MDNSMode) Valid() bool {
	return slices.Contains(AllMDNSModes(), m)
}

// String returns the canonical string form of m.
func (m MDNSMode) String() string { return string(m) }

// Configuration keys read by the firewall unit.
const (
	ConfigKeyMDNS           contract.ConfigKey = "firewall.mdns"
	ConfigKeyMDNSInterfaces contract.ConfigKey = "firewall.mdns_interfaces"
	ConfigKeyMeshInterface  contract.ConfigKey = "firewall.mesh_interface"
	ConfigKeyProfileKind    contract.ConfigKey = "profile"
)

// Default interface and platform constants.
const (
	DefaultMeshInterface = "tailscale0"
	PlatformLinux        = "linux"
	PlatformMacOS        = "macos"
	ProfileWork          = "work"
	ProfilePersonal      = "personal"

	presetsRegistryPath    = "registry/presets.toml"
	sourcesRegistryPath    = "registry/sources.toml"
	meshPrefixTailscale    = "tailscale"
	loopbackLinux          = "lo"
	loopbackMacOS          = "lo0"
	errReasonMeshForbidden = "mesh-VPN interface is forbidden for mDNS"
)

// ErrInvalidMDNSConfig is wrapped by ValidationError when a firewall mDNS
// configuration value is rejected.
var ErrInvalidMDNSConfig = errors.New("invalid firewall mDNS configuration")

// ValidationError reports a configuration validation failure with the exact
// dotted field path.
type ValidationError struct {
	Field  string
	Value  string
	Reason string
}

// Error formats the validation error with its field path.
func (e *ValidationError) Error() string {
	if e.Value == "" {
		return fmt.Sprintf("%s: %s", e.Field, e.Reason)
	}
	return fmt.Sprintf("%s (%q): %s", e.Field, e.Value, e.Reason)
}

// Unwrap lets errors.Is match ErrInvalidMDNSConfig.
func (e *ValidationError) Unwrap() error { return ErrInvalidMDNSConfig }

var ifaceNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,14}$`)

// PresetDefault describes the embedded work-machine default for firewall.mdns
// and its provenance from registry/presets.toml and registry/sources.toml.
type PresetDefault struct {
	Mode       MDNSMode
	Reason     string
	SourceID   string
	SourceName string
	References []string
}

type presetsDoc struct {
	Defaults struct {
		Firewall struct {
			MDNS       string `toml:"mdns"`
			MDNSReason string `toml:"mdns_reason"`
			MDNSSource string `toml:"mdns_source"`
		} `toml:"firewall"`
	} `toml:"defaults"`
}

type sourcesDoc struct {
	Sources []struct {
		ID      string `toml:"id"`
		URL     string `toml:"url"`
		Purpose string `toml:"purpose"`
	} `toml:"source"`
}

// LoadPresetDefault reads the work-machine mDNS default, its reason and its
// source from the embedded registry files.
func LoadPresetDefault() (PresetDefault, error) {
	return loadPresetDefaultFromFS(wskit.RegistryFS())
}

func loadPresetDefaultFromFS(reg fs.FS) (PresetDefault, error) {
	rawPresets, err := fs.ReadFile(reg, presetsRegistryPath)
	if err != nil {
		return PresetDefault{}, fmt.Errorf("read %s: %w", presetsRegistryPath, err)
	}
	var p presetsDoc
	if _, err := toml.Decode(string(rawPresets), &p); err != nil {
		return PresetDefault{}, fmt.Errorf("decode %s: %w", presetsRegistryPath, err)
	}
	mode := MDNSMode(strings.TrimSpace(p.Defaults.Firewall.MDNS))
	if !mode.Valid() {
		return PresetDefault{}, fmt.Errorf("%w: preset %s has unsupported mdns value %q",
			ErrInvalidMDNSConfig, presetsRegistryPath, p.Defaults.Firewall.MDNS)
	}
	sourceID := strings.TrimSpace(p.Defaults.Firewall.MDNSSource)
	reason := strings.TrimSpace(p.Defaults.Firewall.MDNSReason)
	if sourceID == "" || reason == "" {
		return PresetDefault{}, fmt.Errorf("%w: preset %s must set mdns_reason and mdns_source",
			ErrInvalidMDNSConfig, presetsRegistryPath)
	}

	rawSources, err := fs.ReadFile(reg, sourcesRegistryPath)
	if err != nil {
		return PresetDefault{}, fmt.Errorf("read %s: %w", sourcesRegistryPath, err)
	}
	var s sourcesDoc
	if _, err := toml.Decode(string(rawSources), &s); err != nil {
		return PresetDefault{}, fmt.Errorf("decode %s: %w", sourcesRegistryPath, err)
	}
	for _, src := range s.Sources {
		if src.ID != sourceID {
			continue
		}
		var refs []string
		if src.URL != "" {
			refs = []string{src.URL}
		}
		return PresetDefault{
			Mode:       mode,
			Reason:     reason,
			SourceID:   sourceID,
			SourceName: src.Purpose,
			References: refs,
		}, nil
	}
	return PresetDefault{}, fmt.Errorf("%w: source %q not found in %s",
		ErrInvalidMDNSConfig, sourceID, sourcesRegistryPath)
}

// ResolvedConfig is the validated firewall mDNS configuration for a run.
type ResolvedConfig struct {
	Mode          MDNSMode
	Interfaces    []string
	MeshInterface string
	ProfileKind   string
	FromDefault   bool
	Default       PresetDefault
}

// IsMeshInterface reports whether name refers to the configured mesh-VPN
// interface or any tailscale* interface.
func IsMeshInterface(name, meshInterface string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	mesh := strings.TrimSpace(meshInterface)
	if mesh == "" {
		mesh = DefaultMeshInterface
	}
	lower := strings.ToLower(trimmed)
	return lower == strings.ToLower(mesh) || strings.HasPrefix(lower, meshPrefixTailscale)
}

// IsLoopbackInterface reports whether name is a loopback interface.
func IsLoopbackInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == loopbackLinux || lower == loopbackMacOS
}

// ValidateMDNS validates an mDNS mode and optional interface list against the
// mesh-VPN exclusion rules and returns normalised values.
func ValidateMDNS(modeRaw string, interfaces []string, meshInterface string) (MDNSMode, []string, error) {
	mode := MDNSMode(strings.TrimSpace(modeRaw))
	if !mode.Valid() {
		return "", nil, &ValidationError{
			Field:  string(ConfigKeyMDNS),
			Value:  modeRaw,
			Reason: "must be one of off, on, on-interfaces",
		}
	}

	mesh := strings.TrimSpace(meshInterface)
	if mesh == "" {
		mesh = DefaultMeshInterface
	}

	var cleaned []string
	seen := make(map[string]bool, len(interfaces))
	for _, raw := range interfaces {
		iface := strings.TrimSpace(raw)
		if iface == "" {
			return "", nil, &ValidationError{
				Field:  string(ConfigKeyMDNSInterfaces),
				Value:  raw,
				Reason: "interface name must not be empty",
			}
		}
		if !ifaceNameRe.MatchString(iface) {
			return "", nil, &ValidationError{
				Field:  string(ConfigKeyMDNSInterfaces),
				Value:  iface,
				Reason: "must be a valid network interface name (1-15 ASCII letters, digits, '.', '_', ':', '-')",
			}
		}
		if IsMeshInterface(iface, mesh) {
			return "", nil, &ValidationError{
				Field:  string(ConfigKeyMDNSInterfaces),
				Value:  iface,
				Reason: errReasonMeshForbidden,
			}
		}
		if IsLoopbackInterface(iface) {
			return "", nil, &ValidationError{
				Field:  string(ConfigKeyMDNSInterfaces),
				Value:  iface,
				Reason: "loopback interface is not a LAN interface",
			}
		}
		if seen[iface] {
			return "", nil, &ValidationError{
				Field:  string(ConfigKeyMDNSInterfaces),
				Value:  iface,
				Reason: "duplicate interface name",
			}
		}
		seen[iface] = true
		cleaned = append(cleaned, iface)
	}

	switch mode {
	case MDNSOnInterfaces:
		if len(cleaned) == 0 {
			return "", nil, &ValidationError{
				Field:  string(ConfigKeyMDNSInterfaces),
				Reason: "must list at least one trusted LAN interface when firewall.mdns is on-interfaces",
			}
		}
	case MDNSOff, MDNSOn:
		if len(cleaned) > 0 {
			return "", nil, &ValidationError{
				Field:  string(ConfigKeyMDNSInterfaces),
				Value:  strings.Join(cleaned, ","),
				Reason: "must be empty unless firewall.mdns is on-interfaces",
			}
		}
	}

	slices.Sort(cleaned)
	return mode, cleaned, nil
}

// ResolveConfig extracts, defaults and validates firewall mDNS settings from
// unit inputs.
func ResolveConfig(in contract.Inputs) (ResolvedConfig, error) {
	preset, err := LoadPresetDefault()
	if err != nil {
		return ResolvedConfig{}, err
	}

	profileKind := strings.TrimSpace(in.Config[ConfigKeyProfileKind])
	if profileKind == "" {
		profileKind = ProfileWork
	}

	mesh := strings.TrimSpace(in.Config[ConfigKeyMeshInterface])
	if mesh == "" {
		mesh = DefaultMeshInterface
	}

	rawMode, hasMode := in.Config[ConfigKeyMDNS]
	fromDefault := false
	if !hasMode {
		rawMode = string(preset.Mode)
		fromDefault = true
	}

	var ifaceList []string
	if rawIfaces, ok := in.Config[ConfigKeyMDNSInterfaces]; ok && strings.TrimSpace(rawIfaces) != "" {
		for _, part := range strings.Split(rawIfaces, ",") {
			ifaceList = append(ifaceList, strings.TrimSpace(part))
		}
	}

	mode, cleaned, err := ValidateMDNS(rawMode, ifaceList, mesh)
	if err != nil {
		return ResolvedConfig{}, err
	}

	return ResolvedConfig{
		Mode:          mode,
		Interfaces:    cleaned,
		MeshInterface: mesh,
		ProfileKind:   profileKind,
		FromDefault:   fromDefault,
		Default:       preset,
	}, nil
}
