package auditagent

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys accepted by auditagent.Unit.Plan.
const (
	ConfigKeyAgentAccount  contract.ConfigKey = "audit_agent.agent_account"
	ConfigKeyRequireChecks contract.ConfigKey = "audit_agent.require_checks"
)

const (
	summarySchemaVersion = 1

	checkAgentSettings = "agent-settings"
	checkMCP           = "mcp"
	checkShell         = "shell"
	checkTools         = "tools"
)

var (
	accountPattern   = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	secretTokenRegex = regexp.MustCompile(`(?i)(bearer\s+[A-Za-z0-9._~+/=-]+|gh[pousr]_[A-Za-z0-9_]+|tskey-[A-Za-z0-9_-]+|sk-[A-Za-z0-9_-]+)`)
)

func allAgentChecks() [4]string {
	return [4]string{checkAgentSettings, checkMCP, checkShell, checkTools}
}

// Config is the validated audit-agent unit configuration.
type Config struct {
	ExportPath    string
	AgentAccount  string
	RequireChecks []string
}

// SummaryRecord is the redacted, non-authoritative agent-account summary JSON
// written by audit-agent. Agent-owned files are never authority for root steps
// or stable tagging (root EPC-023 verifies receipts live).
type SummaryRecord struct {
	SchemaVersion int                    `json:"schema_version"`
	Unit          contract.UnitID        `json:"unit"`
	OS            string                 `json:"os"`
	Account       string                 `json:"account"`
	Passed        bool                   `json:"passed"`
	Checks        []contract.CheckResult `json:"checks"`
}

// ParseConfig validates inputs and fails closed on unknown keys, root/ask
// accounts, invalid default export paths, or unknown check names.
func ParseConfig(defaultExportPath string, raw map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	for k := range raw {
		switch k {
		case ConfigKeyAgentAccount, ConfigKeyRequireChecks:
		default:
			return Config{}, nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, k)
		}
	}

	defaults := allAgentChecks()
	cfg := Config{
		ExportPath:    filepath.Clean(defaultExportPath),
		RequireChecks: slices.Clone(defaults[:]),
	}
	var nonDefaults []contract.ConfigKey

	if defaultExportPath == "" || !filepath.IsAbs(defaultExportPath) || hasTraversalSegment(defaultExportPath) {
		return Config{}, nil, fmt.Errorf("%w: invalid export path %q", ErrInvalidConfig, defaultExportPath)
	}

	if v, ok := raw[ConfigKeyAgentAccount]; ok {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			if strings.EqualFold(trimmed, "ask") || strings.EqualFold(trimmed, "root") || !accountPattern.MatchString(trimmed) {
				return Config{}, nil, fmt.Errorf("%w: invalid %s %q", ErrInvalidConfig, ConfigKeyAgentAccount, v)
			}
			cfg.AgentAccount = trimmed
			nonDefaults = append(nonDefaults, ConfigKeyAgentAccount)
		}
	}

	if v, ok := raw[ConfigKeyRequireChecks]; ok {
		checks, err := parseCheckList(v)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.RequireChecks = checks
		if !slices.Equal(checks, defaults[:]) {
			nonDefaults = append(nonDefaults, ConfigKeyRequireChecks)
		}
	}

	return cfg, nonDefaults, nil
}

func parseCheckList(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: %s must name at least one S8b check", ErrInvalidConfig, ConfigKeyRequireChecks)
	}
	allow := allAgentChecks()
	seen := make(map[string]bool)
	var out []string
	for _, part := range strings.Split(trimmed, ",") {
		c := strings.TrimSpace(part)
		if !slices.Contains(allow[:], c) {
			return nil, fmt.Errorf("%w: unknown S8b check %q (allowed: %v)", ErrInvalidConfig, c, allow)
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out, nil
}

// RedactDetail masks token-like patterns before writing the public export summary.
func RedactDetail(s string) string {
	return secretTokenRegex.ReplaceAllString(s, "[REDACTED]")
}

func hasTraversalSegment(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}
