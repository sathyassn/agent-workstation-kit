package agentsettings

import (
	"encoding/json"
	"fmt"
	"io/fs"

	"github.com/BurntSushi/toml"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys read from contract.Inputs.Config.
const (
	// ConfigClaudeInstructionsRoute selects the Claude Code user-scope
	// instructionFiles setting value ("claude-md-and-agents-md" or "off").
	ConfigClaudeInstructionsRoute contract.ConfigKey = "agent_settings.claude_instructions_route"

	// ConfigClaudeRemoveParentImport controls whether the unit removes
	// standalone @AGENTS.md imports from managed parent CLAUDE.md files.
	ConfigClaudeRemoveParentImport contract.ConfigKey = "agent_settings.claude_remove_parent_agents_import"

	// ConfigPersonOwnedClaudeMD lists comma-separated parent CLAUDE.md paths
	// the person marked as theirs so the unit never edits them.
	ConfigPersonOwnedClaudeMD contract.ConfigKey = "agent_settings.person_owned_claude_md"

	// ConfigCodeRoots lists comma-separated configured code root directories.
	ConfigCodeRoots contract.ConfigKey = "agent_settings.code_roots"

	// ConfigWorkspaceRoots lists comma-separated configured workspace root directories.
	ConfigWorkspaceRoots contract.ConfigKey = "agent_settings.workspace_roots"
)

// Supported values for ConfigClaudeInstructionsRoute.
const (
	// RouteClaudeMDAndAgentsMD configures Claude Code to load both CLAUDE.md
	// and workspace AGENTS.md natively without @AGENTS.md external imports.
	RouteClaudeMDAndAgentsMD = "claude-md-and-agents-md"

	// RouteOff opts out of managing the Claude instructions route setting.
	RouteOff = "off"
)

// Supported OS identifiers used by path discovery and guided hand-overs.
const (
	OSLinux = "linux"
	OSMacOS = "macos"
)

// Canonical file names and JSON keys used by Claude Code and Codex.
const (
	ClaudeDirName               = ".claude"
	ClaudeSettingsFilename      = "settings.json"
	ClaudeLocalSettingsFilename = "settings.local.json"
	ClaudeMDFilename            = "CLAUDE.md"
	ClaudeKeyPluginConfigs      = "pluginConfigs"
	ClaudeKeyAgentsMDPlugin     = "cc-plugin-agents-md@builtin"
	ClaudeKeyOptions            = "options"
	ClaudeKeyInstructionFiles   = "instructionFiles"
	ClaudeInstructionFilesPath  = "pluginConfigs.cc-plugin-agents-md@builtin.options.instructionFiles"

	CodexDirName         = ".codex"
	CodexConfigFilename  = "config.toml"
	CodexTrustLevelKey   = "trust_level"
	CodexTrustLevelValue = "trusted"
)

// Check names returned in contract.Result.Checks and doctor reports.
const (
	CheckClaudeInstructionsRoute contract.CheckName = "claude-instructions-route"
	CheckParentClaudeMDImport    contract.CheckName = "parent-claude-md-agents-import"
	CheckProjectScopeOption      contract.CheckName = "claude-project-scope-instruction-files"
)

// Reason constants shown in plans and explanations.
const (
	ReasonClaudeInstructionsRoute = "reads workspace AGENTS.md in every project and worktree without triggering Claude Code's external-imports approval prompt; project settings ignore this option so it is set at user scope in every Claude config home"
	ReasonRemoveParentImport      = "removes @AGENTS.md import from parent CLAUDE.md so worktrees do not trigger Claude Code's external-imports prompt once the user-scope instructions route is enabled"
)

const (
	presetsRegistryPath = "registry/presets.toml"
	sourcesRegistryPath = "registry/sources.toml"
	schemaVersionOne    = 1
	explainSchemaVer    = 1
	boolTrue            = "true"
	boolFalse           = "false"
)

// Defaults holds the best-practice defaults loaded from registry/presets.toml.
type Defaults struct {
	ClaudeInstructionsRoute        string
	ClaudeRemoveParentAgentsImport bool
}

type presetsRegistry struct {
	SchemaVersion int `toml:"schema_version"`
	Defaults      struct {
		AgentSettings struct {
			ClaudeInstructionsRoute        string `toml:"claude_instructions_route"`
			ClaudeRemoveParentAgentsImport *bool  `toml:"claude_remove_parent_agents_import"`
		} `toml:"agent_settings"`
	} `toml:"defaults"`
}

// SourceEntry is one curated reference record from registry/sources.toml.
type SourceEntry struct {
	ID           string   `toml:"id"`
	Unit         string   `toml:"unit"`
	Topic        string   `toml:"topic"`
	Settings     []string `toml:"settings"`
	URL          string   `toml:"url"`
	Purpose      string   `toml:"purpose"`
	LastVerified string   `toml:"last_verified"`
}

type sourcesRegistry struct {
	SchemaVersion int           `toml:"schema_version"`
	Sources       []SourceEntry `toml:"source"`
}

// LoadDefaults reads the agent-settings defaults from the embedded
// registry/presets.toml file.
func LoadDefaults() (Defaults, error) {
	return LoadDefaultsFromFS(wskit.RegistryFS())
}

// LoadDefaultsFromFS reads the agent-settings defaults from registry/presets.toml
// inside fsys.
func LoadDefaultsFromFS(fsys fs.FS) (Defaults, error) {
	raw, err := fs.ReadFile(fsys, presetsRegistryPath)
	if err != nil {
		return Defaults{}, fmt.Errorf("%w: read %s: %w", ErrPresetLoad, presetsRegistryPath, err)
	}
	var doc presetsRegistry
	if _, err := toml.Decode(string(raw), &doc); err != nil {
		return Defaults{}, fmt.Errorf("%w: decode %s: %w", ErrPresetLoad, presetsRegistryPath, err)
	}
	if doc.SchemaVersion != schemaVersionOne {
		return Defaults{}, fmt.Errorf("%w: schema_version = %d, want %d", ErrPresetLoad, doc.SchemaVersion, schemaVersionOne)
	}
	route := doc.Defaults.AgentSettings.ClaudeInstructionsRoute
	if !validClaudeRoute(route) {
		return Defaults{}, fmt.Errorf("%w: invalid claude_instructions_route %q", ErrPresetLoad, route)
	}
	removeParent := true
	if doc.Defaults.AgentSettings.ClaudeRemoveParentAgentsImport != nil {
		removeParent = *doc.Defaults.AgentSettings.ClaudeRemoveParentAgentsImport
	}
	return Defaults{
		ClaudeInstructionsRoute:        route,
		ClaudeRemoveParentAgentsImport: removeParent,
	}, nil
}

// LoadSources reads the curated primary sources for the agent-settings unit
// from the embedded registry/sources.toml file.
func LoadSources() ([]SourceEntry, error) {
	return LoadSourcesFromFS(wskit.RegistryFS())
}

// LoadSourcesFromFS reads the curated primary sources for the agent-settings
// unit from registry/sources.toml inside fsys.
func LoadSourcesFromFS(fsys fs.FS) ([]SourceEntry, error) {
	raw, err := fs.ReadFile(fsys, sourcesRegistryPath)
	if err != nil {
		return nil, fmt.Errorf("%w: read %s: %w", ErrSourcesLoad, sourcesRegistryPath, err)
	}
	var doc sourcesRegistry
	md, err := toml.Decode(string(raw), &doc)
	if err != nil {
		return nil, fmt.Errorf("%w: decode %s: %w", ErrSourcesLoad, sourcesRegistryPath, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("%w: unknown keys in %s: %v", ErrSourcesLoad, sourcesRegistryPath, undecoded)
	}
	if doc.SchemaVersion != schemaVersionOne {
		return nil, fmt.Errorf("%w: schema_version = %d, want %d", ErrSourcesLoad, doc.SchemaVersion, schemaVersionOne)
	}
	var out []SourceEntry
	for _, s := range doc.Sources {
		if s.ID == "" || s.Unit == "" || s.URL == "" || s.Purpose == "" || s.LastVerified == "" {
			return nil, fmt.Errorf("%w: incomplete source entry %+v", ErrSourcesLoad, s)
		}
		if s.Unit == string(contract.UnitAgentSettings) {
			out = append(out, s)
		}
	}
	return out, nil
}

// ExplainSetting returns the structured contract.Explain description for a
// setting owned by the agent-settings unit, populated with sources from
// registry/sources.toml.
func ExplainSetting(key contract.ConfigKey) (contract.Explain, error) {
	defs, err := LoadDefaults()
	if err != nil {
		return contract.Explain{}, err
	}
	srcs, err := LoadSources()
	if err != nil {
		return contract.Explain{}, err
	}
	explainSources := make([]contract.ExplainSource, 0, len(srcs))
	for _, s := range srcs {
		explainSources = append(explainSources, contract.ExplainSource{
			URL:          s.URL,
			Purpose:      s.Purpose,
			LastVerified: s.LastVerified,
		})
	}

	switch key {
	case ConfigClaudeInstructionsRoute:
		rawDef, err := json.Marshal(defs.ClaudeInstructionsRoute)
		if err != nil {
			return contract.Explain{}, fmt.Errorf("marshal default: %w", err)
		}
		return contract.Explain{
			SchemaVersion:    explainSchemaVer,
			Subject:          string(ConfigClaudeInstructionsRoute),
			What:             fmt.Sprintf("Sets user-scope %s in every managed Claude Code config home.", ClaudeInstructionFilesPath),
			Why:              ReasonClaudeInstructionsRoute,
			Options:          []string{RouteClaudeMDAndAgentsMD, RouteOff},
			Default:          rawDef,
			Risk:             string(contract.RiskLow),
			Undo:             "Run `wskit agent-settings revert` to restore each user-scope settings.json file from its backup, or remove the instructionFiles key manually.",
			ManualEquivalent: fmt.Sprintf("Set %s to %q in ~/.claude/settings.json and every agent-manager Claude profile home settings.json.", ClaudeInstructionFilesPath, RouteClaudeMDAndAgentsMD),
			Sources:          explainSources,
		}, nil
	case ConfigClaudeRemoveParentImport:
		rawDef, err := json.Marshal(defs.ClaudeRemoveParentAgentsImport)
		if err != nil {
			return contract.Explain{}, fmt.Errorf("marshal default: %w", err)
		}
		return contract.Explain{
			SchemaVersion:    explainSchemaVer,
			Subject:          string(ConfigClaudeRemoveParentImport),
			What:             "Removes standalone @AGENTS.md import lines from managed parent CLAUDE.md files in configured code and workspace roots while leaving person-owned CLAUDE.md files untouched.",
			Why:              ReasonRemoveParentImport,
			Options:          []string{boolTrue, boolFalse},
			Default:          rawDef,
			Risk:             string(contract.RiskLow),
			Undo:             "Run `wskit agent-settings revert` to restore each backed-up CLAUDE.md file byte-for-byte.",
			ManualEquivalent: "Remove the standalone @AGENTS.md import line from each parent CLAUDE.md in your code and workspace roots.",
			Sources:          explainSources,
		}, nil
	default:
		return contract.Explain{}, fmt.Errorf("%w: unknown setting %q", ErrInvalidConfig, key)
	}
}

func validClaudeRoute(v string) bool {
	return v == RouteClaudeMDAndAgentsMD || v == RouteOff
}
