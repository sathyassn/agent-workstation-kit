package agentsettings

import (
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys accepted by agentsettings.Unit.Plan.
const (
	ConfigKeyClaudeMode    contract.ConfigKey = "agent_settings.claude_mode"
	ConfigKeyCodexApproval contract.ConfigKey = "agent_settings.codex_approval"
	ConfigKeyGrokMode      contract.ConfigKey = "agent_settings.grok_mode"
	ConfigKeyAgyMode       contract.ConfigKey = "agent_settings.agy_mode"
)

const (
	claudeModeBypass  = "bypassPermissions"
	claudeModeDefault = "default"
	claudeModePlan    = "plan"

	codexApprovalNever     = "never"
	codexApprovalOnRequest = "on-request"
	codexDefaultPerms      = ":workspace"

	grokModeAuto          = "auto"
	grokModeAlwaysApprove = "always-approve"

	agyModeAuto        = "auto"
	agyModeAcceptEdits = "accept-edits"
	agyModePlan        = "plan"

	// AgyOrcaAllowRule is the single narrow permission rule granting agy workers
	// access to Orca orchestration reporting commands without prompting (AC-9).
	AgyOrcaAllowRule = "command(regex:orca orchestration (worker-done|check|ask|reply|send)( .*)?)"

	// ClaudeInstructionFilesValue is the default user-scope Claude instructions
	// route value (AC-13, TSK-051).
	ClaudeInstructionFilesValue = "claude-md-and-agents-md"
)

// SandboxException documents one narrow sandbox exception with exact command,
// reason, and undo instructions (AC-2).
type SandboxException struct {
	Command string `json:"command"`
	Reason  string `json:"reason"`
	Undo    string `json:"undo"`
}

// ValidateSandboxException enforces AC-2: every exception names an exact
// command, reason, and undo.
func ValidateSandboxException(ex SandboxException) error {
	if strings.TrimSpace(ex.Command) == "" || strings.TrimSpace(ex.Reason) == "" || strings.TrimSpace(ex.Undo) == "" {
		return fmt.Errorf("%w: sandbox exception requires non-empty command, reason, and undo", ErrInvalidConfig)
	}
	return nil
}

// Config is the validated agent-settings unit configuration.
type Config struct {
	ClaudeMode    string
	CodexApproval string
	GrokMode      string
	AgyMode       string
}

// ParseConfig validates inputs and fails closed on unknown keys or unsupported
// mode values for Claude Code, Codex, Grok, or agy.
func ParseConfig(raw map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	for k := range raw {
		switch k {
		case ConfigKeyClaudeMode, ConfigKeyCodexApproval, ConfigKeyGrokMode, ConfigKeyAgyMode:
		default:
			return Config{}, nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, k)
		}
	}

	cfg := Config{
		ClaudeMode:    claudeModeBypass,
		CodexApproval: codexApprovalNever,
		GrokMode:      grokModeAuto,
		AgyMode:       agyModeAuto,
	}
	var nonDefaults []contract.ConfigKey

	if v, ok := raw[ConfigKeyClaudeMode]; ok {
		trimmed := strings.TrimSpace(v)
		switch trimmed {
		case claudeModeBypass, claudeModeDefault, claudeModePlan:
			cfg.ClaudeMode = trimmed
			if trimmed != claudeModeBypass {
				nonDefaults = append(nonDefaults, ConfigKeyClaudeMode)
			}
		default:
			return Config{}, nil, fmt.Errorf("%w: invalid %s %q", ErrInvalidConfig, ConfigKeyClaudeMode, v)
		}
	}

	if v, ok := raw[ConfigKeyCodexApproval]; ok {
		trimmed := strings.TrimSpace(v)
		switch trimmed {
		case codexApprovalNever, codexApprovalOnRequest:
			cfg.CodexApproval = trimmed
			if trimmed != codexApprovalNever {
				nonDefaults = append(nonDefaults, ConfigKeyCodexApproval)
			}
		default:
			return Config{}, nil, fmt.Errorf("%w: invalid %s %q", ErrInvalidConfig, ConfigKeyCodexApproval, v)
		}
	}

	if v, ok := raw[ConfigKeyGrokMode]; ok {
		trimmed := strings.TrimSpace(v)
		switch trimmed {
		case grokModeAuto, grokModeAlwaysApprove:
			cfg.GrokMode = trimmed
			if trimmed != grokModeAuto {
				nonDefaults = append(nonDefaults, ConfigKeyGrokMode)
			}
		default:
			return Config{}, nil, fmt.Errorf("%w: invalid %s %q", ErrInvalidConfig, ConfigKeyGrokMode, v)
		}
	}

	if v, ok := raw[ConfigKeyAgyMode]; ok {
		trimmed := strings.TrimSpace(v)
		switch trimmed {
		case agyModeAuto, agyModeAcceptEdits, agyModePlan:
			cfg.AgyMode = trimmed
			if trimmed != agyModeAuto {
				nonDefaults = append(nonDefaults, ConfigKeyAgyMode)
			}
		default:
			return Config{}, nil, fmt.Errorf("%w: invalid %s %q", ErrInvalidConfig, ConfigKeyAgyMode, v)
		}
	}

	return cfg, nonDefaults, nil
}
