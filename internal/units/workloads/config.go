package workloads

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys accepted by workloads.Unit.Plan.
const (
	ConfigKeyAgentAccount    contract.ConfigKey = "workloads.agent_account"
	ConfigKeyRuntime         contract.ConfigKey = "workloads.runtime"
	ConfigKeyHeadlessDisplay contract.ConfigKey = "workloads.headless_display"
	ConfigKeyBinaryPath      contract.ConfigKey = "workloads.binary_path"
)

// Runtime identifies the rootless container runtime managed by workloads.
type Runtime string

// Supported rootless container runtimes (root-equivalent Docker daemon is forbidden).
const (
	RuntimePodman Runtime = "podman"
	RuntimeColima Runtime = "colima"
	RuntimeNone   Runtime = "none"
)

const (
	configSchemaVersion = 1
	osLinux             = "linux"
	osDarwin            = "darwin"
	valOn               = "on"
	valOff              = "off"
)

var accountPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// Config is the validated workloads unit configuration.
type Config struct {
	AgentAccount    string
	Runtime         Runtime
	HeadlessDisplay bool
	BinaryPath      string
}

// ConfigRecord is persisted at /etc/wskit/workloads.toml (Linux) or
// ~/.config/wskit/workloads.toml (macOS).
type ConfigRecord struct {
	SchemaVersion   int     `toml:"schema_version"`
	AgentAccount    string  `toml:"agent_account"`
	Runtime         Runtime `toml:"runtime"`
	HeadlessDisplay bool    `toml:"headless_display"`
	BinaryPath      string  `toml:"binary_path,omitempty"`
	WasRuntimeReady bool    `toml:"was_runtime_ready"`
}

// ParseConfig validates inputs against OS-appropriate defaults and fails closed
// on unknown keys, root/ask accounts, or disallowed runtimes.
func ParseConfig(goos string, raw map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	for k := range raw {
		switch k {
		case ConfigKeyAgentAccount, ConfigKeyRuntime, ConfigKeyHeadlessDisplay, ConfigKeyBinaryPath:
		default:
			return Config{}, nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, k)
		}
	}

	defaultRuntime := RuntimePodman
	defaultHeadless := goos == osLinux
	cfg := Config{
		Runtime:         defaultRuntime,
		HeadlessDisplay: defaultHeadless,
	}
	var nonDefaults []contract.ConfigKey

	account := strings.TrimSpace(raw[ConfigKeyAgentAccount])
	if account == "" || strings.EqualFold(account, "ask") || strings.EqualFold(account, "root") {
		return Config{}, nil, fmt.Errorf("%w: %s is required and must not be 'ask' or 'root'", ErrInvalidConfig, ConfigKeyAgentAccount)
	}
	if !accountPattern.MatchString(account) {
		return Config{}, nil, fmt.Errorf("%w: invalid %s %q", ErrInvalidConfig, ConfigKeyAgentAccount, account)
	}
	cfg.AgentAccount = account
	nonDefaults = append(nonDefaults, ConfigKeyAgentAccount)

	if v, ok := raw[ConfigKeyRuntime]; ok {
		rt := Runtime(strings.ToLower(strings.TrimSpace(v)))
		switch rt {
		case RuntimePodman, RuntimeNone:
			cfg.Runtime = rt
		case RuntimeColima:
			if goos != osDarwin {
				return Config{}, nil, fmt.Errorf("%w: runtime %q is only supported on macOS", ErrInvalidConfig, rt)
			}
			cfg.Runtime = rt
		default:
			return Config{}, nil, fmt.Errorf("%w: unsupported runtime %q (use podman, colima on macOS, or none)", ErrInvalidConfig, v)
		}
		if cfg.Runtime != defaultRuntime {
			nonDefaults = append(nonDefaults, ConfigKeyRuntime)
		}
	}

	if v, ok := raw[ConfigKeyHeadlessDisplay]; ok {
		b, err := parseOnOff(v, ConfigKeyHeadlessDisplay)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.HeadlessDisplay = b
		if b != defaultHeadless {
			nonDefaults = append(nonDefaults, ConfigKeyHeadlessDisplay)
		}
	}

	if v, ok := raw[ConfigKeyBinaryPath]; ok {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			if !filepath.IsAbs(trimmed) || containsControlOrSpace(trimmed) || hasTraversalSegment(trimmed) {
				return Config{}, nil, fmt.Errorf("%w: %s %q must be a clean absolute path", ErrInvalidConfig, ConfigKeyBinaryPath, v)
			}
			cfg.BinaryPath = filepath.Clean(trimmed)
			nonDefaults = append(nonDefaults, ConfigKeyBinaryPath)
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

// ParseConfigRecord parses workloads.toml.
func ParseConfigRecord(data []byte) (ConfigRecord, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return ConfigRecord{SchemaVersion: configSchemaVersion}, nil
	}
	var rec ConfigRecord
	if _, err := toml.Decode(string(data), &rec); err != nil {
		return ConfigRecord{}, fmt.Errorf("%w: parse workloads config: %w", ErrInvalidConfig, err)
	}
	if rec.SchemaVersion != 0 && rec.SchemaVersion != configSchemaVersion {
		return ConfigRecord{}, fmt.Errorf("%w: unsupported workloads schema_version %d", ErrInvalidConfig, rec.SchemaVersion)
	}
	return rec, nil
}

// RenderConfigRecord renders a deterministic workloads.toml.
func RenderConfigRecord(rec ConfigRecord) []byte {
	var b strings.Builder
	b.WriteString("# Managed by wskit workloads unit (EPC-019).\n")
	b.WriteString("schema_version = " + strconv.Itoa(configSchemaVersion) + "\n")
	b.WriteString("agent_account = " + strconv.Quote(rec.AgentAccount) + "\n")
	b.WriteString("runtime = " + strconv.Quote(string(rec.Runtime)) + "\n")
	b.WriteString("headless_display = " + strconv.FormatBool(rec.HeadlessDisplay) + "\n")
	if rec.BinaryPath != "" {
		b.WriteString("binary_path = " + strconv.Quote(rec.BinaryPath) + "\n")
	}
	b.WriteString("was_runtime_ready = " + strconv.FormatBool(rec.WasRuntimeReady) + "\n")
	return []byte(b.String())
}

func hasTraversalSegment(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

func containsControlOrSpace(s string) bool {
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
