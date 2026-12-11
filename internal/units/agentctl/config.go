package agentctl

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys accepted by agentctl.Unit.Plan.
const (
	ConfigKeyAgentAccount contract.ConfigKey = "agentctl.agent_account"
	ConfigKeyBinaryPath   contract.ConfigKey = "agentctl.binary_path"
	ConfigKeySubcommands  contract.ConfigKey = "agentctl.subcommands"
)

const (
	configSchemaVersion = 1
	defaultBinaryPath   = "/opt/agent-workstation-kit/bin/agentctl"
	binaryBaseName      = "agentctl"
	subcommandVersion   = "version"
)

var accountPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

func allowedSubcommands() [5]string {
	return [5]string{"observe", "restart", "session", "status", subcommandVersion}
}

// Config is the validated agentctl unit configuration.
type Config struct {
	AgentAccount string
	BinaryPath   string
	Subcommands  []string
}

// ConfigRecord is persisted at /etc/agentctl/config.toml.
type ConfigRecord struct {
	SchemaVersion int      `toml:"schema_version"`
	AgentAccount  string   `toml:"agent_account"`
	BinaryPath    string   `toml:"binary_path"`
	Subcommands   []string `toml:"subcommands"`
}

// ParseConfig validates inputs and fails closed on unknown keys, root/ask
// accounts, non-agentctl binaries, wildcards, or non-allowlisted subcommands.
func ParseConfig(raw map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	for k := range raw {
		switch k {
		case ConfigKeyAgentAccount, ConfigKeyBinaryPath, ConfigKeySubcommands:
		default:
			return Config{}, nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, k)
		}
	}

	cfg := Config{
		BinaryPath:  defaultBinaryPath,
		Subcommands: []string{subcommandVersion},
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

	if v, ok := raw[ConfigKeyBinaryPath]; ok {
		trimmed := strings.TrimSpace(v)
		if err := validateBinaryPathSyntax(trimmed); err != nil {
			return Config{}, nil, err
		}
		cfg.BinaryPath = filepath.Clean(trimmed)
		if cfg.BinaryPath != defaultBinaryPath {
			nonDefaults = append(nonDefaults, ConfigKeyBinaryPath)
		}
	}

	if v, ok := raw[ConfigKeySubcommands]; ok {
		subs, err := parseSubcommands(v)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.Subcommands = subs
		if !slices.Equal(subs, []string{subcommandVersion}) {
			nonDefaults = append(nonDefaults, ConfigKeySubcommands)
		}
	}

	return cfg, nonDefaults, nil
}

func validateBinaryPathSyntax(p string) error {
	if p == "" || containsControlOrSpace(p) {
		return fmt.Errorf("%w: %s must be a clean absolute path without whitespace", ErrInvalidConfig, ConfigKeyBinaryPath)
	}
	if !filepath.IsAbs(p) || hasTraversalSegment(p) {
		return fmt.Errorf("%w: %s %q must be a clean absolute path", ErrInvalidConfig, ConfigKeyBinaryPath, p)
	}
	clean := filepath.Clean(p)
	if filepath.Base(clean) != binaryBaseName {
		return fmt.Errorf("%w: %s basename must be %q (never wskit)", ErrUntrustedBinary, ConfigKeyBinaryPath, binaryBaseName)
	}
	if strings.Contains(strings.ToLower(clean), "wskit") {
		return fmt.Errorf("%w: %s must not reference wskit", ErrUntrustedBinary, ConfigKeyBinaryPath)
	}
	return nil
}

func parseSubcommands(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: %s must name at least one allowlisted subcommand", ErrInvalidConfig, ConfigKeySubcommands)
	}
	allow := allowedSubcommands()
	seen := make(map[string]bool)
	var out []string
	for _, part := range strings.Split(trimmed, ",") {
		sub := strings.TrimSpace(part)
		if !slices.Contains(allow[:], sub) {
			return nil, fmt.Errorf("%w: subcommand %q is not in exact allowlist %v", ErrInvalidConfig, sub, allow)
		}
		if !seen[sub] {
			seen[sub] = true
			out = append(out, sub)
		}
	}
	slices.Sort(out)
	return out, nil
}

// RenderSudoers renders a deterministic /etc/sudoers.d/agentctl file naming
// only agentctl with exact allowlisted subcommands (EPC-019 AC-1).
func RenderSudoers(cfg Config) ([]byte, error) {
	var b strings.Builder
	b.WriteString("# Managed by wskit agentctl unit (EPC-019).\n")
	for _, sub := range cfg.Subcommands {
		b.WriteString(cfg.AgentAccount + " ALL=(root) NOPASSWD: " + cfg.BinaryPath + " " + sub + "\n")
	}
	out := []byte(b.String())
	if err := ValidateSudoersRule(out, cfg); err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateSudoersRule enforces EPC-019 AC-1 invariants on a sudoers file:
// every non-comment rule line names ONLY cfg.BinaryPath (basename agentctl,
// never wskit) with an exact allowlisted subcommand and zero wildcards.
func ValidateSudoersRule(data []byte, cfg Config) error {
	allow := allowedSubcommands()
	ruleCount := 0
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(strings.ToLower(line), "wskit") {
			return fmt.Errorf("%w: sudoers rule must never name wskit", ErrInvalidSudoers)
		}
		if strings.ContainsAny(line, "*?[];|&`$") {
			return fmt.Errorf("%w: sudoers rule must not contain wildcards or shell metacharacters", ErrInvalidSudoers)
		}
		prefix := cfg.AgentAccount + " ALL=(root) NOPASSWD: " + cfg.BinaryPath + " "
		if !strings.HasPrefix(line, prefix) {
			return fmt.Errorf("%w: unexpected sudoers rule line %q", ErrInvalidSudoers, line)
		}
		sub := strings.TrimPrefix(line, prefix)
		if !slices.Contains(allow[:], sub) || !slices.Contains(cfg.Subcommands, sub) {
			return fmt.Errorf("%w: sudoers rule subcommand %q is not allowlisted", ErrInvalidSudoers, sub)
		}
		ruleCount++
	}
	if ruleCount != len(cfg.Subcommands) {
		return fmt.Errorf("%w: sudoers rule count=%d, want %d", ErrInvalidSudoers, ruleCount, len(cfg.Subcommands))
	}
	return nil
}

// ParseConfigRecord parses /etc/agentctl/config.toml.
func ParseConfigRecord(data []byte) (ConfigRecord, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return ConfigRecord{SchemaVersion: configSchemaVersion}, nil
	}
	var rec ConfigRecord
	if _, err := toml.Decode(string(data), &rec); err != nil {
		return ConfigRecord{}, fmt.Errorf("%w: parse agentctl config: %w", ErrInvalidConfig, err)
	}
	if rec.SchemaVersion != 0 && rec.SchemaVersion != configSchemaVersion {
		return ConfigRecord{}, fmt.Errorf("%w: unsupported agentctl schema_version %d", ErrInvalidConfig, rec.SchemaVersion)
	}
	return rec, nil
}

// RenderConfigRecord renders a deterministic /etc/agentctl/config.toml.
func RenderConfigRecord(cfg Config) []byte {
	subs := slices.Clone(cfg.Subcommands)
	slices.Sort(subs)
	var b strings.Builder
	b.WriteString("# Managed by wskit agentctl unit (EPC-019).\n")
	b.WriteString("schema_version = " + strconv.Itoa(configSchemaVersion) + "\n")
	b.WriteString("agent_account = " + strconv.Quote(cfg.AgentAccount) + "\n")
	b.WriteString("binary_path = " + strconv.Quote(cfg.BinaryPath) + "\n")
	b.WriteString("subcommands = [")
	for i, s := range subs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(strconv.Quote(s))
	}
	b.WriteString("]\n")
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
