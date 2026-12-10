package firewall

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys accepted in contract.Inputs.Config.
const (
	ConfigKeyMDNS           contract.ConfigKey = "firewall.mdns"
	ConfigKeyMDNSInterfaces contract.ConfigKey = "firewall.mdns_interfaces"
	ConfigKeyMeshInterface  contract.ConfigKey = "network.mesh_interface"
)

// MDNSMode is the closed enum of allowed values for firewall.mdns.
type MDNSMode string

// Allowed firewall.mdns values (TSK-038 AC-1).
const (
	MDNSOff          MDNSMode = "off"
	MDNSOn           MDNSMode = "on"
	MDNSOnInterfaces MDNSMode = "on-interfaces"
)

// Valid reports whether m is a supported MDNSMode.
func (m MDNSMode) Valid() bool {
	switch m {
	case MDNSOff, MDNSOn, MDNSOnInterfaces:
		return true
	default:
		return false
	}
}

// Config is the validated firewall mDNS configuration.
type Config struct {
	Mode           MDNSMode
	Interfaces     []string
	MeshInterfaces []string
	NonDefaults    []contract.ConfigKey
}

// ParseConfig validates firewall.mdns and firewall.mdns_interfaces against the
// preset default and known mesh-VPN interfaces, returning *ValidationError
// with the exact field path on any invalid input (TSK-038 AC-1).
func ParseConfig(raw map[contract.ConfigKey]string, hostMeshIfaces []string) (Config, error) {
	preset, err := PresetDefaults()
	if err != nil {
		return Config{}, err
	}

	meshSet := map[string]bool{}
	for _, m := range hostMeshIfaces {
		if t := strings.TrimSpace(m); t != "" {
			meshSet[t] = true
		}
	}
	if cfgMesh := strings.TrimSpace(raw[ConfigKeyMeshInterface]); cfgMesh != "" {
		meshSet[cfgMesh] = true
	}

	mode := preset.MDNS
	var nonDefaults []contract.ConfigKey
	if val, ok := raw[ConfigKeyMDNS]; ok {
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return Config{}, &ValidationError{
				Field:   ConfigKeyMDNS,
				Message: fmt.Sprintf("must not be empty when set (want %q, %q, or %q)", MDNSOff, MDNSOn, MDNSOnInterfaces),
			}
		}
		m := MDNSMode(trimmed)
		if !m.Valid() {
			return Config{}, &ValidationError{
				Field:   ConfigKeyMDNS,
				Message: fmt.Sprintf("invalid value %q (want %q, %q, or %q)", val, MDNSOff, MDNSOn, MDNSOnInterfaces),
			}
		}
		mode = m
		if mode != preset.MDNS {
			nonDefaults = append(nonDefaults, ConfigKeyMDNS)
		}
	}

	rawIfaces, hasIfacesKey := raw[ConfigKeyMDNSInterfaces]
	parsedIfaces, err := parseInterfaceList(rawIfaces, meshSet)
	if err != nil {
		return Config{}, err
	}

	switch mode {
	case MDNSOnInterfaces:
		if len(parsedIfaces) == 0 {
			return Config{}, &ValidationError{
				Field:   ConfigKeyMDNSInterfaces,
				Message: "must list at least one trusted LAN interface when firewall.mdns is on-interfaces",
			}
		}
		nonDefaults = append(nonDefaults, ConfigKeyMDNSInterfaces)
	case MDNSOff, MDNSOn:
		if hasIfacesKey && len(parsedIfaces) > 0 {
			return Config{}, &ValidationError{
				Field:   ConfigKeyMDNSInterfaces,
				Message: fmt.Sprintf("cannot be set when firewall.mdns is %q", mode),
			}
		}
		parsedIfaces = nil
	}

	meshList := make([]string, 0, len(meshSet))
	for m := range meshSet {
		meshList = append(meshList, m)
	}
	slices.Sort(meshList)

	return Config{
		Mode:           mode,
		Interfaces:     parsedIfaces,
		MeshInterfaces: meshList,
		NonDefaults:    nonDefaults,
	}, nil
}

func parseInterfaceList(raw string, meshSet map[string]bool) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, token := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' }) {
		name := strings.TrimSpace(token)
		if name == "" {
			continue
		}
		if !isValidInterfaceName(name) {
			return nil, &ValidationError{
				Field:   ConfigKeyMDNSInterfaces,
				Message: fmt.Sprintf("invalid interface name %q", name),
			}
		}
		if isMeshInterface(name, meshSet) {
			return nil, &ValidationError{
				Field:   ConfigKeyMDNSInterfaces,
				Message: fmt.Sprintf("mesh-VPN interface %q is not allowed for mDNS", name),
			}
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

func isValidInterfaceName(name string) bool {
	if len(name) == 0 || len(name) > 15 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// isMeshInterface reports whether name is a known or standard mesh-VPN
// interface (such as tailscale0 or wg0).
func isMeshInterface(name string, meshSet map[string]bool) bool {
	if meshSet[name] {
		return true
	}
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, "tailscale") || strings.HasPrefix(lower, "wg")
}
