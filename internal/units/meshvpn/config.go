package meshvpn

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys accepted by meshvpn.Unit.Plan.
const (
	ConfigKeyTailnet   contract.ConfigKey = "mesh_vpn.tailnet"
	ConfigKeyTags      contract.ConfigKey = "mesh_vpn.tags"
	ConfigKeyHostname  contract.ConfigKey = "mesh_vpn.hostname"
	ConfigKeyAcceptDNS contract.ConfigKey = "mesh_vpn.accept_dns"
	ConfigKeySSH       contract.ConfigKey = "mesh_vpn.ssh"
)

const (
	configSchemaVersion = 1
	valOn               = "on"
	valOff              = "off"
)

var (
	tailnetPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	tagPattern      = regexp.MustCompile(`^tag:[a-z0-9][a-z0-9-]{0,62}$`)
	hostnamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Config is the validated mesh-vpn unit configuration.
type Config struct {
	Tailnet   string
	Tags      []string
	Hostname  string
	AcceptDNS bool
	EnableSSH bool
}

// ConfigRecord is persisted at /etc/wskit/mesh-vpn.toml (or macOS equivalent)
// to record desired settings and prior daemon state for safe revert.
type ConfigRecord struct {
	SchemaVersion   int      `toml:"schema_version"`
	Tailnet         string   `toml:"tailnet"`
	Tags            []string `toml:"tags"`
	Hostname        string   `toml:"hostname,omitempty"`
	AcceptDNS       bool     `toml:"accept_dns"`
	EnableSSH       bool     `toml:"enable_ssh"`
	WasDaemonActive bool     `toml:"was_daemon_active"`
}

// ParseConfig validates inputs and returns Config plus non-default keys.
func ParseConfig(raw map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	for k, v := range raw {
		switch k {
		case ConfigKeyTailnet, ConfigKeyTags, ConfigKeyHostname, ConfigKeyAcceptDNS, ConfigKeySSH:
		default:
			return Config{}, nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, k)
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), "tskey-") {
			return Config{}, nil, fmt.Errorf("%w: %s must not contain an auth key (tskey-*)", ErrInvalidConfig, k)
		}
	}

	var cfg Config
	var nonDefaults []contract.ConfigKey

	tailnet := strings.TrimSpace(raw[ConfigKeyTailnet])
	if tailnet == "" || strings.EqualFold(tailnet, "ask") {
		return Config{}, nil, fmt.Errorf("%w: %s is required and must not be 'ask'", ErrInvalidConfig, ConfigKeyTailnet)
	}
	if !tailnetPattern.MatchString(tailnet) || strings.Contains(tailnet, "..") {
		return Config{}, nil, fmt.Errorf("%w: %s %q is not a valid tailnet identifier", ErrInvalidConfig, ConfigKeyTailnet, tailnet)
	}
	cfg.Tailnet = tailnet
	nonDefaults = append(nonDefaults, ConfigKeyTailnet)

	tagsRaw := strings.TrimSpace(raw[ConfigKeyTags])
	if tagsRaw == "" {
		return Config{}, nil, fmt.Errorf("%w: %s must contain at least one tag:* entry", ErrInvalidConfig, ConfigKeyTags)
	}
	seenTags := make(map[string]bool)
	var tags []string
	for _, part := range strings.Split(tagsRaw, ",") {
		t := strings.TrimSpace(part)
		if !tagPattern.MatchString(t) {
			return Config{}, nil, fmt.Errorf("%w: invalid tag %q in %s (expected tag:<lowercase-name>)", ErrInvalidConfig, t, ConfigKeyTags)
		}
		if !seenTags[t] {
			seenTags[t] = true
			tags = append(tags, t)
		}
	}
	slices.Sort(tags)
	cfg.Tags = tags
	nonDefaults = append(nonDefaults, ConfigKeyTags)

	if h, ok := raw[ConfigKeyHostname]; ok {
		trimmed := strings.TrimSpace(h)
		if trimmed != "" {
			if strings.EqualFold(trimmed, "ask") || !hostnamePattern.MatchString(trimmed) {
				return Config{}, nil, fmt.Errorf("%w: invalid %s %q", ErrInvalidConfig, ConfigKeyHostname, trimmed)
			}
			cfg.Hostname = trimmed
			nonDefaults = append(nonDefaults, ConfigKeyHostname)
		}
	}

	if v, ok := raw[ConfigKeyAcceptDNS]; ok {
		b, err := parseOnOff(v, ConfigKeyAcceptDNS)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.AcceptDNS = b
		if b {
			nonDefaults = append(nonDefaults, ConfigKeyAcceptDNS)
		}
	}

	if v, ok := raw[ConfigKeySSH]; ok {
		b, err := parseOnOff(v, ConfigKeySSH)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.EnableSSH = b
		if b {
			nonDefaults = append(nonDefaults, ConfigKeySSH)
		}
	}

	return cfg, nonDefaults, nil
}

func parseOnOff(raw string, key contract.ConfigKey) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case valOn, "true":
		return true, nil
	case valOff, "false", "":
		return false, nil
	default:
		return false, fmt.Errorf("%w: %s=%q must be on or off", ErrInvalidConfig, key, raw)
	}
}

// ParseConfigRecord parses the persisted mesh-vpn TOML record.
func ParseConfigRecord(data []byte) (ConfigRecord, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return ConfigRecord{SchemaVersion: configSchemaVersion}, nil
	}
	var rec ConfigRecord
	if _, err := toml.Decode(string(data), &rec); err != nil {
		return ConfigRecord{}, fmt.Errorf("%w: parse mesh-vpn config: %w", ErrInvalidConfig, err)
	}
	if rec.SchemaVersion != 0 && rec.SchemaVersion != configSchemaVersion {
		return ConfigRecord{}, fmt.Errorf("%w: unsupported mesh-vpn schema_version %d", ErrInvalidConfig, rec.SchemaVersion)
	}
	return rec, nil
}

// RenderConfigRecord renders a deterministic mesh-vpn TOML config file.
func RenderConfigRecord(rec ConfigRecord) []byte {
	tags := slices.Clone(rec.Tags)
	slices.Sort(tags)
	var b strings.Builder
	b.WriteString("# Managed by wskit mesh-vpn unit (EPC-016).\n")
	b.WriteString("schema_version = " + strconv.Itoa(configSchemaVersion) + "\n")
	b.WriteString("tailnet = " + strconv.Quote(rec.Tailnet) + "\n")
	b.WriteString("tags = [")
	for i, t := range tags {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(strconv.Quote(t))
	}
	b.WriteString("]\n")
	if rec.Hostname != "" {
		b.WriteString("hostname = " + strconv.Quote(rec.Hostname) + "\n")
	}
	b.WriteString("accept_dns = " + strconv.FormatBool(rec.AcceptDNS) + "\n")
	b.WriteString("enable_ssh = " + strconv.FormatBool(rec.EnableSSH) + "\n")
	b.WriteString("was_daemon_active = " + strconv.FormatBool(rec.WasDaemonActive) + "\n")
	return []byte(b.String())
}

// HandoverCommand formats the exact interactive sign-in command for the person
// (never embedding auth keys or tokens).
func HandoverCommand(cfg Config) string {
	args := []string{
		"sudo", "tailscale", "up",
		"--advertise-tags=" + strings.Join(cfg.Tags, ","),
		"--accept-dns=" + strconv.FormatBool(cfg.AcceptDNS),
	}
	if cfg.EnableSSH {
		args = append(args, "--ssh")
	}
	if cfg.Hostname != "" {
		args = append(args, "--hostname="+cfg.Hostname)
	}
	return strings.Join(args, " ")
}
