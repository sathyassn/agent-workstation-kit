package firewall

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys for the firewall unit.
const (
	ConfigKeyMDNS           contract.ConfigKey = "firewall.mdns"
	ConfigKeyMDNSInterfaces contract.ConfigKey = "firewall.mdns_interfaces"
	ConfigKeyMeshInterface  contract.ConfigKey = "firewall.mesh_interface"
	ConfigKeySSHPort        contract.ConfigKey = "ssh.port"
	ConfigKeyRemoteAccess   contract.ConfigKey = "network.remote_access"
	ConfigKeyContext        contract.ConfigKey = "machine.context"
)

// Supported OS names, defaults, and Avahi paths.
const (
	OSLinux = "linux"
	OSMacOS = "macos"

	DefaultAvahiConfigPath = "/etc/avahi/avahi-daemon.conf"
	DefaultLinuxMeshIface  = "tailscale0"
	DefaultMacOSMeshIface  = "utun0"
	DefaultSSHPort         = 22
	MDNSPort               = 5353

	contextWork     = "work"
	contextPersonal = "personal"
	valOn           = "on"
	valOff          = "off"

	avahiKeyDenyIfaces         = "deny-interfaces"
	avahiKeyAllowIfaces        = "allow-interfaces"
	avahiKeyPublishWorkstation = "publish-workstation"
)

// MDNSMode selects how multicast DNS (5353/udp) is handled by the firewall.
type MDNSMode string

// Supported mDNS modes (TSK-038 AC-1).
const (
	MDNSOff          MDNSMode = "off"
	MDNSOn           MDNSMode = "on"
	MDNSOnInterfaces MDNSMode = "on-interfaces"
)

// Sentinel errors returned by the firewall unit.
var (
	ErrInvalidConfig       = errors.New("firewall: invalid configuration")
	ErrDeadManRequired     = errors.New("firewall: armed dead-man timer or console-only confirmation required")
	ErrMeshListenerSevered = errors.New("firewall: change would sever the proven mesh-VPN SSH path")
	ErrPlanUnknown         = errors.New("firewall: plan id not found; run Plan before Apply")
	ErrPlanDrifted         = errors.New("firewall: host state changed since plan")
	ErrBackupMissing       = errors.New("firewall: backup missing for receipt change")
	ErrChecksumMismatch    = errors.New("firewall: backup checksum does not match receipt")
)

var ifaceNamePattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,15}$`)

var knownFirewallKeys = map[contract.ConfigKey]bool{
	ConfigKeyMDNS:           true,
	ConfigKeyMDNSInterfaces: true,
	ConfigKeyMeshInterface:  true,
}

// Config holds validated firewall unit settings.
type Config struct {
	OS             string
	MDNS           MDNSMode
	MDNSInterfaces []string
	MeshInterface  string
	SSHPort        int
	RemoteAccess   bool
	Context        string
}

// ParseConfig validates inputs and applies defaults (TSK-038 AC-1, AC-4):
//   - firewall.mdns defaults to "off" on work machines.
//   - "on-interfaces" requires a non-empty list of valid, non-mesh LAN interfaces.
//   - Any mesh-VPN interface in firewall.mdns_interfaces is refused with the field path.
func ParseConfig(osName string, raw map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	if osName != OSLinux && osName != OSMacOS {
		return Config{}, nil, fmt.Errorf("%w: unsupported OS %q", ErrInvalidConfig, osName)
	}
	for k := range raw {
		if strings.HasPrefix(string(k), "firewall.") && !knownFirewallKeys[k] {
			return Config{}, nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, k)
		}
	}

	machineCtx := contextWork
	if v := strings.ToLower(strings.TrimSpace(raw[ConfigKeyContext])); v != "" {
		if v != contextWork && v != contextPersonal {
			return Config{}, nil, fmt.Errorf("%w: %s must be %q or %q", ErrInvalidConfig, ConfigKeyContext, contextWork, contextPersonal)
		}
		machineCtx = v
	}

	var nonDefaults []contract.ConfigKey

	meshIface := DefaultLinuxMeshIface
	if osName == OSMacOS {
		meshIface = DefaultMacOSMeshIface
	}
	if v := strings.TrimSpace(raw[ConfigKeyMeshInterface]); v != "" {
		if !ifaceNamePattern.MatchString(v) {
			return Config{}, nil, fmt.Errorf("%w: %s invalid interface name %q", ErrInvalidConfig, ConfigKeyMeshInterface, v)
		}
		meshIface = v
		nonDefaults = append(nonDefaults, ConfigKeyMeshInterface)
	}

	sshPort := DefaultSSHPort
	if v := strings.TrimSpace(raw[ConfigKeySSHPort]); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil || p < 1 || p > 65535 {
			return Config{}, nil, fmt.Errorf("%w: %s must be 1..65535", ErrInvalidConfig, ConfigKeySSHPort)
		}
		sshPort = p
		if sshPort != DefaultSSHPort {
			nonDefaults = append(nonDefaults, ConfigKeySSHPort)
		}
	}

	remoteAccess := true
	if v := strings.ToLower(strings.TrimSpace(raw[ConfigKeyRemoteAccess])); v != "" {
		switch v {
		case valOn, "true":
			remoteAccess = true
		case valOff, "false":
			remoteAccess = false
			nonDefaults = append(nonDefaults, ConfigKeyRemoteAccess)
		default:
			return Config{}, nil, fmt.Errorf("%w: %s must be on or off", ErrInvalidConfig, ConfigKeyRemoteAccess)
		}
	}

	mdns := MDNSOff
	if v := strings.ToLower(strings.TrimSpace(raw[ConfigKeyMDNS])); v != "" {
		switch MDNSMode(v) {
		case MDNSOff:
			mdns = MDNSOff
		case MDNSOn:
			mdns = MDNSOn
			nonDefaults = append(nonDefaults, ConfigKeyMDNS)
		case MDNSOnInterfaces:
			mdns = MDNSOnInterfaces
			nonDefaults = append(nonDefaults, ConfigKeyMDNS)
		default:
			return Config{}, nil, fmt.Errorf("%w: %s must be off, on, or on-interfaces", ErrInvalidConfig, ConfigKeyMDNS)
		}
	}

	var mdnsIfaces []string
	if v := strings.TrimSpace(raw[ConfigKeyMDNSInterfaces]); v != "" {
		seen := make(map[string]bool)
		for _, tok := range strings.Split(v, ",") {
			name := strings.TrimSpace(tok)
			if name == "" {
				return Config{}, nil, fmt.Errorf("%w: %s contains an empty interface entry", ErrInvalidConfig, ConfigKeyMDNSInterfaces)
			}
			if !ifaceNamePattern.MatchString(name) {
				return Config{}, nil, fmt.Errorf("%w: %s contains invalid interface %q", ErrInvalidConfig, ConfigKeyMDNSInterfaces, name)
			}
			if isMeshInterface(name, meshIface) {
				return Config{}, nil, fmt.Errorf("%w: %s cannot include mesh-VPN interface %q", ErrInvalidConfig, ConfigKeyMDNSInterfaces, name)
			}
			if !seen[name] {
				seen[name] = true
				mdnsIfaces = append(mdnsIfaces, name)
			}
		}
		slices.Sort(mdnsIfaces)
		nonDefaults = append(nonDefaults, ConfigKeyMDNSInterfaces)
	}

	if mdns == MDNSOnInterfaces && len(mdnsIfaces) == 0 {
		return Config{}, nil, fmt.Errorf("%w: %s requires a non-empty list when %s=%s", ErrInvalidConfig, ConfigKeyMDNSInterfaces, ConfigKeyMDNS, MDNSOnInterfaces)
	}
	if mdns != MDNSOnInterfaces && len(mdnsIfaces) > 0 {
		return Config{}, nil, fmt.Errorf("%w: %s is only valid when %s=%s", ErrInvalidConfig, ConfigKeyMDNSInterfaces, ConfigKeyMDNS, MDNSOnInterfaces)
	}

	slices.Sort(nonDefaults)
	return Config{
		OS:             osName,
		MDNS:           mdns,
		MDNSInterfaces: mdnsIfaces,
		MeshInterface:  meshIface,
		SSHPort:        sshPort,
		RemoteAccess:   remoteAccess,
		Context:        machineCtx,
	}, nonDefaults, nil
}

func isMeshInterface(name, configuredMesh string) bool {
	low := strings.ToLower(name)
	if low == strings.ToLower(configuredMesh) {
		return true
	}
	return strings.HasPrefix(low, "tailscale") || strings.HasPrefix(low, "ts") && len(low) > 2 && low[2] >= '0' && low[2] <= '9'
}

// FilterNonMeshInterfaces removes loopback and mesh-VPN interfaces from raw,
// returning a sorted, deduplicated slice of LAN interfaces.
func FilterNonMeshInterfaces(raw []string, meshIface string) []string {
	seen := make(map[string]bool, len(raw))
	var out []string
	for _, item := range raw {
		name := strings.TrimSpace(item)
		if name == "" || name == "lo" || name == "lo0" || isMeshInterface(name, meshIface) {
			continue
		}
		if !ifaceNamePattern.MatchString(name) {
			continue
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// PlanNotices returns operator-facing disclosures required by TSK-038 AC-3 & AC-4.
func PlanNotices(cfg Config) []string {
	var notices []string
	if cfg.MDNS == MDNSOff {
		notices = append(notices,
			"firewall.mdns=off (default from registry/presets.toml [defaults.firewall], TSK-038): automatic printer, AirPlay, and cast discovery stop working; printers added by hand keep working")
	}
	if cfg.OS == OSMacOS {
		notices = append(notices,
			"macOS mDNS gap: mDNSResponder cannot be turned off and mDNS cannot be limited per interface; Application Firewall stealth mode and Bonjour incoming-block are managed instead (on-interfaces behaves as on), and pf is never touched")
	}
	return notices
}

// RenderAvahiConfig updates /etc/avahi/avahi-daemon.conf so that:
//   - [server] sets deny-interfaces=<meshIface> and (when mode != off)
//     allow-interfaces=<comma-separated allowIfaces> (removing allow-interfaces
//     when mode == off).
//   - [publish] always sets publish-workstation=no.
//
// Unrelated sections, lines, and comments are preserved.
func RenderAvahiConfig(existing []byte, mode MDNSMode, allowIfaces []string, meshIface string) []byte {
	type section struct {
		name  string // "" for header before first [section]
		lines []string
	}
	var sections []section
	cur := section{}
	if len(existing) > 0 {
		raw := strings.TrimSuffix(string(existing), "\n")
		for _, line := range strings.Split(raw, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
				sections = append(sections, cur)
				cur = section{name: strings.ToLower(strings.TrimSpace(trimmed[1 : len(trimmed)-1])), lines: []string{line}}
				continue
			}
			cur.lines = append(cur.lines, line)
		}
	}
	sections = append(sections, cur)

	sortedAllow := slices.Clone(allowIfaces)
	slices.Sort(sortedAllow)

	findOrAdd := func(secName string) int {
		for i := range sections {
			if sections[i].name == secName {
				return i
			}
		}
		sections = append(sections, section{name: secName, lines: []string{"[" + secName + "]"}})
		return len(sections) - 1
	}

	// Update [server]: preserve operator's existing deny-interfaces entries and
	// append meshIface if absent.
	srvIdx := findOrAdd("server")
	mergedDeny := mergeDenyInterfaces(sections[srvIdx].lines, meshIface)
	srvSet := map[string]string{
		avahiKeyDenyIfaces: strings.Join(mergedDeny, ","),
	}
	srvRemove := map[string]bool{}
	if mode == MDNSOff || len(sortedAllow) == 0 {
		srvRemove[avahiKeyAllowIfaces] = true
	} else {
		srvSet[avahiKeyAllowIfaces] = strings.Join(sortedAllow, ",")
	}
	sections[srvIdx].lines = updateINISection(sections[srvIdx].lines, srvSet, srvRemove, []string{avahiKeyDenyIfaces, avahiKeyAllowIfaces})

	// Update [publish]
	pubIdx := findOrAdd("publish")
	pubSet := map[string]string{
		avahiKeyPublishWorkstation: "no",
	}
	sections[pubIdx].lines = updateINISection(sections[pubIdx].lines, pubSet, nil, []string{avahiKeyPublishWorkstation})

	var out []string
	for _, s := range sections {
		if len(s.lines) == 0 {
			continue
		}
		out = append(out, s.lines...)
	}
	return []byte(strings.Join(out, "\n") + "\n")
}

func mergeDenyInterfaces(lines []string, meshIface string) []string {
	var out []string
	hasMesh := false
	seen := make(map[string]bool)
	for _, line := range lines {
		k, ok := parseINIKey(line)
		if !ok || k != avahiKeyDenyIfaces {
			continue
		}
		_, val, _ := strings.Cut(strings.TrimSpace(line), "=")
		for _, tok := range strings.Split(val, ",") {
			name := strings.TrimSpace(tok)
			if name == "" {
				continue
			}
			low := strings.ToLower(name)
			if low == strings.ToLower(meshIface) {
				hasMesh = true
			}
			if !seen[low] {
				seen[low] = true
				out = append(out, name)
			}
		}
	}
	if !hasMesh {
		out = append(out, meshIface)
	}
	return out
}

func updateINISection(lines []string, set map[string]string, remove map[string]bool, order []string) []string {
	written := make(map[string]bool, len(set))
	var out []string
	for _, line := range lines {
		k, ok := parseINIKey(line)
		if ok {
			if remove[k] {
				continue
			}
			if val, managed := set[k]; managed {
				if !written[k] {
					out = append(out, k+"="+val)
					written[k] = true
				}
				continue
			}
		}
		out = append(out, line)
	}
	for _, k := range order {
		if val, ok := set[k]; ok && !written[k] {
			out = append(out, k+"="+val)
			written[k] = true
		}
	}
	return out
}

func parseINIKey(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	k, _, ok := strings.Cut(trimmed, "=")
	if !ok {
		return "", false
	}
	return strings.ToLower(strings.TrimSpace(k)), true
}

// ParseAvahiSections parses [section] -> key -> values from avahi-daemon.conf.
func ParseAvahiSections(raw []byte) map[string]map[string][]string {
	res := make(map[string]map[string][]string)
	curSec := ""
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			curSec = strings.ToLower(strings.TrimSpace(trimmed[1 : len(trimmed)-1]))
			if res[curSec] == nil {
				res[curSec] = make(map[string][]string)
			}
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		if res[curSec] == nil {
			res[curSec] = make(map[string][]string)
		}
		key := strings.ToLower(strings.TrimSpace(k))
		res[curSec][key] = append(res[curSec][key], strings.TrimSpace(v))
	}
	return res
}

// CheckAvahiConfig verifies publish-workstation=no, mesh-VPN exclusion, and
// allow-interfaces for mode.
func CheckAvahiConfig(raw []byte, mode MDNSMode, wantAllow []string, meshIface string) []string {
	secs := ParseAvahiSections(raw)
	var issues []string

	pub := secs["publish"][avahiKeyPublishWorkstation]
	if len(pub) != 1 || strings.ToLower(pub[0]) != "no" {
		issues = append(issues, fmt.Sprintf("[publish] publish-workstation=%v (want [no])", pub))
	}

	deny := secs["server"][avahiKeyDenyIfaces]
	denyHasMesh := false
	for _, d := range deny {
		for _, tok := range strings.Split(d, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), meshIface) {
				denyHasMesh = true
			}
		}
	}
	if !denyHasMesh {
		issues = append(issues, fmt.Sprintf("[server] deny-interfaces=%v missing mesh interface %q", deny, meshIface))
	}

	allow := secs["server"][avahiKeyAllowIfaces]
	if mode == MDNSOff || len(wantAllow) == 0 {
		if len(allow) > 0 {
			issues = append(issues, fmt.Sprintf("[server] allow-interfaces=%v should be unset when mdns=%s and no LAN interfaces are selected", allow, mode))
		}
		return issues
	}

	sortedWant := slices.Clone(wantAllow)
	slices.Sort(sortedWant)
	wantJoined := strings.Join(sortedWant, ",")
	if len(allow) != 1 || allow[0] != wantJoined {
		issues = append(issues, fmt.Sprintf("[server] allow-interfaces=%v (want [%s])", allow, wantJoined))
	}
	return issues
}
