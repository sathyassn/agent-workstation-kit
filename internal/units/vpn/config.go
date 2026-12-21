package vpn

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Config keys the unit reads. Every value is a name, a switch or a number;
// a value that parses as an address or prefix is refused.
const (
	KeyEnabled      contract.ConfigKey = "network.vpn.enabled"
	KeyProvider     contract.ConfigKey = "network.vpn.provider"
	KeyInterface    contract.ConfigKey = "network.vpn.interface"
	KeyDestinations contract.ConfigKey = "network.vpn.destinations"
	KeyMaxRoutes    contract.ConfigKey = "network.vpn.max_routes"

	keyRoot        = "network.vpn."
	keyDestination = "network.vpn.destination."

	fieldKind      = "kind"
	fieldTargets   = "targets"
	fieldCheckPort = "check_port"
	fieldInclude   = "include"
	fieldExclude   = "exclude"

	valueTrue  = "true"
	valueFalse = "false"
	listSep    = ","
)

// Bounds on config values.
const (
	DefaultMaxRoutes   = 64
	MaxRoutesLimit     = 256
	MaxDestinations    = 64
	maxTargetsPerEntry = 32
	maxInterfaceLen    = 15 // IFNAMSIZ - 1 on Linux; macOS names are shorter
	maxNameLen         = 63
	maxHostLen         = 253
)

// Provider is a VPN provider profile.
type Provider string

// Provider profiles. WireGuard is planned, not built.
const (
	ProviderIKEv1XAuthPSK Provider = "ipsec-ikev1-xauth-psk"
	ProviderIKEv2         Provider = "ipsec-ikev2"
)

// AllProviders returns every Provider in a stable order.
func AllProviders() []Provider { return []Provider{ProviderIKEv1XAuthPSK, ProviderIKEv2} }

// Valid reports whether p is a known provider profile.
func (p Provider) Valid() bool { return slices.Contains(AllProviders(), p) }

// Kind is a destination source kind.
type Kind string

// Destination kinds (ADR 0005 section 10c).
const (
	// KindDNS resolves host names through the system resolver.
	KindDNS Kind = "dns"
	// KindSRV resolves a DNS SRV record to hosts, then addresses.
	KindSRV Kind = "srv"
	// KindCloudCluster covers every cluster in a cloud project, with
	// include and exclude lists. It needs a source wired by the caller.
	KindCloudCluster Kind = "cloud-cluster"
)

// AllKinds returns every Kind in a stable order.
func AllKinds() []Kind { return []Kind{KindDNS, KindSRV, KindCloudCluster} }

// Valid reports whether k is a known destination kind.
func (k Kind) Valid() bool { return slices.Contains(AllKinds(), k) }

// Destination is one typed destination entry from config.
type Destination struct {
	Name      string   `json:"name"`
	Kind      Kind     `json:"kind"`
	Targets   []string `json:"targets"`
	Include   []string `json:"include"`
	Exclude   []string `json:"exclude"`
	CheckPort uint16   `json:"check_port"`
}

// Config is the unit's parsed, validated config.
type Config struct {
	Enabled      bool          `json:"enabled"`
	Provider     Provider      `json:"provider"`
	Interface    string        `json:"interface"`
	MaxRoutes    int           `json:"max_routes"`
	Destinations []Destination `json:"destinations"`
	// NonDefaults lists the keys set to a value other than the default.
	NonDefaults []contract.ConfigKey `json:"non_defaults"`
}

var (
	nameRe      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	interfaceRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*$`)
	// hostLabelRe allows a leading underscore so SRV owner names such as
	// _service._tcp.example.org are accepted.
	hostLabelRe = regexp.MustCompile(`^_?[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

// ParseConfig reads the unit's keys from cfg. Keys outside network.vpn. are
// ignored; an unknown key inside it is refused, so a typo cannot silently
// drop a destination. A disabled unit ignores the other keys' values but
// still refuses unknown keys and addresses.
func ParseConfig(cfg map[contract.ConfigKey]string) (Config, error) {
	if err := refuseUnknownKeys(cfg); err != nil {
		return Config{}, err
	}
	if err := refuseAddresses(cfg); err != nil {
		return Config{}, err
	}
	out := Config{MaxRoutes: DefaultMaxRoutes, Destinations: []Destination{}, NonDefaults: []contract.ConfigKey{}}
	switch v := strings.TrimSpace(cfg[KeyEnabled]); v {
	case "", valueFalse:
		return out, nil
	case valueTrue:
		out.Enabled = true
	default:
		return Config{}, fmt.Errorf("%w: %s must be true or false", ErrConfig, KeyEnabled)
	}

	out.Provider = Provider(strings.TrimSpace(cfg[KeyProvider]))
	if !out.Provider.Valid() {
		return Config{}, fmt.Errorf("%w: %s must be one of %v", ErrConfig, KeyProvider, AllProviders())
	}
	out.Interface = strings.TrimSpace(cfg[KeyInterface])
	if err := ValidateInterface(out.Interface); err != nil {
		return Config{}, err
	}
	if raw, ok := cfg[KeyMaxRoutes]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || n < 1 || n > MaxRoutesLimit {
			return Config{}, fmt.Errorf("%w: %s must be 1 to %d", ErrConfig, KeyMaxRoutes, MaxRoutesLimit)
		}
		out.MaxRoutes = n
	}

	names, err := splitList(cfg[KeyDestinations])
	if err != nil || len(names) == 0 {
		return Config{}, fmt.Errorf("%w: %s must list at least one destination name", ErrConfig, KeyDestinations)
	}
	if len(names) > MaxDestinations {
		return Config{}, fmt.Errorf("%w: %s lists %d destinations, at most %d", ErrConfig, KeyDestinations, len(names), MaxDestinations)
	}
	for _, name := range names {
		d, err := parseDestination(cfg, name)
		if err != nil {
			return Config{}, err
		}
		out.Destinations = append(out.Destinations, d)
	}
	slices.SortFunc(out.Destinations, func(a, b Destination) int { return strings.Compare(a.Name, b.Name) })
	if err := refuseUnusedDestinationKeys(cfg, names); err != nil {
		return Config{}, err
	}
	out.NonDefaults = nonDefaults(cfg, out)
	return out, nil
}

// ValidateInterface checks a tunnel interface name.
func ValidateInterface(name string) error {
	if name == "" || len(name) > maxInterfaceLen || !interfaceRe.MatchString(name) {
		return fmt.Errorf("%w: %s must be an interface name of 1 to %d letters, digits, '.', '_' or '-'", ErrConfig, KeyInterface, maxInterfaceLen)
	}
	return nil
}

// ValidateName checks a destination name: lowercase letters, digits and
// hyphens, as shown in status and output.
func ValidateName(name string) error {
	if len(name) > maxNameLen || !nameRe.MatchString(name) {
		return fmt.Errorf("%w: destination name %q must be 1 to %d lowercase letters, digits or '-'", ErrConfig, name, maxNameLen)
	}
	return nil
}

func validateHost(dest, host string) error {
	h := strings.TrimSuffix(host, ".")
	if h == "" || len(h) > maxHostLen {
		return fmt.Errorf("%w: destination %q has an empty or overlong target", ErrConfig, dest)
	}
	labels := strings.Split(h, ".")
	for _, label := range labels {
		if !hostLabelRe.MatchString(label) {
			return fmt.Errorf("%w: destination %q has a target that is not a DNS name", ErrConfig, dest)
		}
	}
	// No top-level domain is all digits, so a name ending in a numeric label
	// is an address or part of one, never a host name.
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return fmt.Errorf("%w: destination %q has a numeric target; give a DNS name", ErrAddressInConfig, dest)
	}
	return nil
}

func destKey(name, field string) contract.ConfigKey {
	return contract.ConfigKey(keyDestination + name + "." + field)
}

func parseDestination(cfg map[contract.ConfigKey]string, name string) (Destination, error) {
	if err := ValidateName(name); err != nil {
		return Destination{}, err
	}
	d := Destination{Name: name, Kind: Kind(strings.TrimSpace(cfg[destKey(name, fieldKind)]))}
	if !d.Kind.Valid() {
		return Destination{}, fmt.Errorf("%w: %s must be one of %v", ErrConfig, destKey(name, fieldKind), AllKinds())
	}
	targets, err := splitList(cfg[destKey(name, fieldTargets)])
	if err != nil || len(targets) == 0 || len(targets) > maxTargetsPerEntry {
		return Destination{}, fmt.Errorf("%w: %s must list 1 to %d names", ErrConfig, destKey(name, fieldTargets), maxTargetsPerEntry)
	}
	for _, t := range targets {
		if d.Kind == KindCloudCluster {
			if err := ValidateName(t); err != nil {
				return Destination{}, fmt.Errorf("%w: destination %q has an invalid project name", ErrConfig, name)
			}
			continue
		}
		if err := validateHost(name, t); err != nil {
			return Destination{}, err
		}
	}
	d.Targets = targets
	if d.Include, err = optionalNames(cfg, name, fieldInclude, d.Kind); err != nil {
		return Destination{}, err
	}
	if d.Exclude, err = optionalNames(cfg, name, fieldExclude, d.Kind); err != nil {
		return Destination{}, err
	}
	port, err := strconv.ParseUint(strings.TrimSpace(cfg[destKey(name, fieldCheckPort)]), 10, 16)
	if err != nil || port == 0 {
		return Destination{}, fmt.Errorf("%w: %s must be a port from 1 to 65535", ErrConfig, destKey(name, fieldCheckPort))
	}
	d.CheckPort = uint16(port)
	return d, nil
}

func optionalNames(cfg map[contract.ConfigKey]string, name, field string, kind Kind) ([]string, error) {
	key := destKey(name, field)
	raw, ok := cfg[key]
	if !ok {
		return []string{}, nil
	}
	if kind != KindCloudCluster {
		return nil, fmt.Errorf("%w: %s applies only to kind %s", ErrConfig, key, KindCloudCluster)
	}
	list, err := splitList(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, key)
	}
	for _, n := range list {
		if err := ValidateName(n); err != nil {
			return nil, fmt.Errorf("%w: %s has an invalid cluster name", ErrConfig, key)
		}
	}
	return list, nil
}

// splitList splits a comma-separated list, trims each item, and refuses
// empty items and duplicates. The result is sorted.
func splitList(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}, nil
	}
	parts := strings.Split(raw, listSep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, fmt.Errorf("%w: empty list item", ErrConfig)
		}
		out = append(out, p)
	}
	slices.Sort(out)
	if len(slices.Compact(slices.Clone(out))) != len(out) {
		return nil, fmt.Errorf("%w: duplicate list item", ErrConfig)
	}
	return out, nil
}

func isOwnKey(k contract.ConfigKey) bool { return strings.HasPrefix(string(k), keyRoot) }

func refuseUnknownKeys(cfg map[contract.ConfigKey]string) error {
	fields := []string{fieldKind, fieldTargets, fieldCheckPort, fieldInclude, fieldExclude}
	for k := range cfg {
		if !isOwnKey(k) {
			continue
		}
		switch k {
		case KeyEnabled, KeyProvider, KeyInterface, KeyDestinations, KeyMaxRoutes:
			continue
		}
		rest, ok := strings.CutPrefix(string(k), keyDestination)
		if ok {
			if i := strings.LastIndex(rest, "."); i > 0 && slices.Contains(fields, rest[i+1:]) {
				continue
			}
		}
		return fmt.Errorf("%w: unknown key %s", ErrConfig, k)
	}
	return nil
}

func refuseUnusedDestinationKeys(cfg map[contract.ConfigKey]string, names []string) error {
	for k := range cfg {
		rest, ok := strings.CutPrefix(string(k), keyDestination)
		if !ok {
			continue
		}
		name := rest[:strings.LastIndex(rest, ".")]
		if !slices.Contains(names, name) {
			return fmt.Errorf("%w: %s belongs to a destination not listed in %s", ErrConfig, k, KeyDestinations)
		}
	}
	return nil
}

// refuseAddresses refuses any own value that holds an address or prefix,
// whatever key it sits under. The error names the key, never the value.
func refuseAddresses(cfg map[contract.ConfigKey]string) error {
	keys := make([]contract.ConfigKey, 0, len(cfg))
	for k := range cfg {
		if isOwnKey(k) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		for item := range strings.SplitSeq(cfg[k], listSep) {
			if looksLikeAddress(strings.TrimSpace(item)) {
				return fmt.Errorf("%w: %s", ErrAddressInConfig, k)
			}
		}
	}
	return nil
}

func looksLikeAddress(s string) bool {
	// A trailing dot (an absolute DNS name) and brackets around an IPv6
	// address do not stop a value from being an address.
	s = strings.TrimSuffix(strings.TrimSpace(s), ".")
	if inner, ok := strings.CutPrefix(s, "["); ok {
		if i := strings.IndexByte(inner, ']'); i >= 0 {
			s = inner[:i]
		}
	}
	if s == "" {
		return false
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return true
	}
	if _, err := netip.ParsePrefix(s); err == nil {
		return true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil && ap.IsValid() {
		return true
	}
	return false
}

func nonDefaults(cfg map[contract.ConfigKey]string, c Config) []contract.ConfigKey {
	out := []contract.ConfigKey{}
	for k := range cfg {
		if !isOwnKey(k) {
			continue
		}
		if k == KeyMaxRoutes && c.MaxRoutes == DefaultMaxRoutes {
			continue
		}
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
