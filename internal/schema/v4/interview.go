package v4

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// InterviewMode selects quick or custom interview depth (AC-3).
type InterviewMode string

// Supported interview modes.
const (
	ModeQuick  InterviewMode = "quick"
	ModeCustom InterviewMode = "custom"
)

// InterviewQuestion describes one ordered interview step (AC-3, AC-5).
type InterviewQuestion struct {
	ID      string   `json:"id"`
	Key     string   `json:"key,omitempty"`
	Prompt  string   `json:"prompt"`
	Options []string `json:"options,omitempty"`
}

// InterviewQuestions returns the ordered questions for mode: purpose, then
// tier, then topology, then who uses the login, optional custom fields, then
// plan preview (AC-3).
func InterviewQuestions(mode InterviewMode) ([]InterviewQuestion, error) {
	if mode != ModeQuick && mode != ModeCustom {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedMode, mode)
	}
	qs := []InterviewQuestion{
		{ID: "purpose", Key: KeyPurpose, Prompt: "Choose workstation purpose", Options: []string{valPurposeDeveloper, valPurposeAgentHost}},
		{ID: "tier", Key: KeyTier, Prompt: "Choose preset tier", Options: []string{valTierMinimal, valTierStandard, valTierFull}},
		{ID: "topology", Key: KeyTopology, Prompt: "Choose account topology (blank for purpose default)", Options: []string{valTopologySingle, valTopologySeparate}},
		{ID: "login_used_by", Key: KeyLoginUsedBy, Prompt: "Who uses this login? No answer means a person", Options: []string{valLoginPerson, valLoginAgentsOnly}},
	}
	if mode == ModeCustom {
		qs = append(qs,
			InterviewQuestion{ID: "machine_name", Key: KeyMachineName, Prompt: "Machine technical name (blank for derived default)"},
			InterviewQuestion{ID: "remote_desktop", Key: KeyRemoteDesktopMode, Prompt: "Remote desktop mode", Options: []string{valRDNone, valRDNoMachine, valRDScreenSharing}},
			InterviewQuestion{ID: "tools", Key: KeyTools, Prompt: "Comma-separated optional tools"},
			InterviewQuestion{ID: "mcp", Key: KeyMCP, Prompt: "Comma-separated optional MCP servers"},
		)
	}
	qs = append(qs,
		InterviewQuestion{ID: "git_name", Key: KeyGitName, Prompt: "Git commit author name (no guessed default)"},
		InterviewQuestion{ID: "git_email", Key: KeyGitEmail, Prompt: "Git commit author email (no guessed default)"},
		InterviewQuestion{ID: "plan", Prompt: "Review the generated configuration and plan"},
	)
	return qs, nil
}

// InterviewAnswers represents JSON-serialisable answers for `interview --json`
// and `--answers` (AC-5).
type InterviewAnswers struct {
	Mode   InterviewMode     `json:"mode"`
	Values map[string]string `json:"values"`
}

// MutationOp names a CLI mutation operation (--set, --add, --remove).
type MutationOp string

// Supported CLI mutation verbs (AC-4).
const (
	OpSet    MutationOp = "set"
	OpAdd    MutationOp = "add"
	OpRemove MutationOp = "remove"
)

// Mutation represents one CLI --set, --add, or --remove flag (AC-4).
type Mutation struct {
	Op    MutationOp
	Key   string
	Value string
}

// ApplyInterviewAnswers resolves an EffectiveConfig from interview answers
// (AC-4, AC-5).
func ApplyInterviewAnswers(osDef OSDefaults, fileValues map[string]string, ans InterviewAnswers) (EffectiveConfig, error) {
	if ans.Mode != "" && ans.Mode != ModeQuick && ans.Mode != ModeCustom {
		return EffectiveConfig{}, fmt.Errorf("%w: %q", ErrUnsupportedMode, ans.Mode)
	}
	var layers []LayerInput
	if len(fileValues) > 0 {
		layers = append(layers, LayerInput{Layer: LayerFile, Values: fileValues})
	}
	if len(ans.Values) > 0 {
		layers = append(layers, LayerInput{Layer: LayerCLI, Values: ans.Values})
	}
	return Resolve(osDef, layers...)
}

// ApplyCLIMutations applies --set, --add, and --remove flags on top of
// optional --config file values, producing the exact same EffectiveConfig and
// Digest as equivalent InterviewAnswers (AC-4).
func ApplyCLIMutations(osDef OSDefaults, fileValues map[string]string, muts []Mutation) (EffectiveConfig, error) {
	specs := catalogByKey()
	cliVals := make(map[string]string)
	mutatedLists := make(map[string]bool)

	for _, m := range muts {
		if err := ValidateNoSecrets(m.Key, m.Value); err != nil {
			return EffectiveConfig{}, err
		}
		spec, ok := specs[m.Key]
		if !ok {
			return EffectiveConfig{}, fmt.Errorf("%w: %q", ErrUnknownKey, m.Key)
		}
		switch m.Op {
		case OpSet:
			cliVals[m.Key] = m.Value
			if spec.Type == typeList {
				mutatedLists[m.Key] = true
			}
		case OpAdd:
			if spec.Type != typeList {
				return EffectiveConfig{}, fmt.Errorf("%w: --add only supported on list keys, got %q", ErrInvalidConfig, m.Key)
			}
			if containsControlChar(m.Value) {
				return EffectiveConfig{}, fmt.Errorf("%w: %s contains disallowed control characters", ErrInvalidConfig, m.Key)
			}
			if !mutatedLists[m.Key] {
				cliVals[m.Key] = fileValues[m.Key]
				mutatedLists[m.Key] = true
			}
			items := parseList(cliVals[m.Key])
			item := strings.TrimSpace(m.Value)
			if item != "" && !slices.Contains(items, item) {
				items = append(items, item)
				slices.Sort(items)
			}
			cliVals[m.Key] = strings.Join(items, ",")
		case OpRemove:
			if spec.Type != typeList {
				return EffectiveConfig{}, fmt.Errorf("%w: --remove only supported on list keys, got %q", ErrInvalidConfig, m.Key)
			}
			if containsControlChar(m.Value) {
				return EffectiveConfig{}, fmt.Errorf("%w: %s contains disallowed control characters", ErrInvalidConfig, m.Key)
			}
			if !mutatedLists[m.Key] {
				cliVals[m.Key] = fileValues[m.Key]
				mutatedLists[m.Key] = true
			}
			items := parseList(cliVals[m.Key])
			target := strings.TrimSpace(m.Value)
			filtered := make([]string, 0, len(items))
			for _, it := range items {
				if it != target {
					filtered = append(filtered, it)
				}
			}
			cliVals[m.Key] = strings.Join(filtered, ",")
		default:
			return EffectiveConfig{}, fmt.Errorf("%w: unknown mutation op %q", ErrInvalidConfig, m.Op)
		}
	}

	var layers []LayerInput
	if len(fileValues) > 0 {
		layers = append(layers, LayerInput{Layer: LayerFile, Values: maps.Clone(fileValues)})
	}
	if len(cliVals) > 0 {
		layers = append(layers, LayerInput{Layer: LayerCLI, Values: cliVals})
	}
	return Resolve(osDef, layers...)
}

// RenderReferenceMarkdown generates the canonical Schema 4 Markdown reference
// checked for staleness in CI (AC-2).
func RenderReferenceMarkdown() string {
	var b strings.Builder
	b.WriteString("# Configuration schema reference (Schema 4)\n\n")
	b.WriteString("[Documentation home](../README.md)\n\n")
	b.WriteString("Generated from `internal/schema/v4` (`EPC-025`, schema library scope; CLI wiring for `wskit config explain` and `interview` follows under `EPC-003`). Do not edit by hand; update `internal/schema/v4/schema.go` and regenerate.\n\n")
	b.WriteString("## Precedence layers\n\n")
	b.WriteString("1. `default` (built-in schema default)\n")
	b.WriteString("2. `derived` (computed from purpose, tier, topology, or host OS)\n")
	b.WriteString("3. `preset` (named preset defaults)\n")
	b.WriteString("4. `file` (`--config` TOML file)\n")
	b.WriteString("5. `cli` (`--set`, `--add`, `--remove`, or `--answers` / interview)\n\n")
	b.WriteString("Secrets are never stored in configuration files (`ErrSecretForbidden`).\n\n")
	b.WriteString("## Fields\n\n")
	b.WriteString("| Key | Type | Default / Source | Risk | Why |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, f := range Catalog() {
		src := "`" + f.Default + "`"
		switch {
		case f.Derived:
			src = "derived"
		case f.RequiresPrompt:
			src = "prompted (no default)"
		case f.Default == "":
			src = "empty"
		}
		b.WriteString("| `" + f.Key + "` | `" + f.Type + "` | " + src + " | " + f.Risk + " | " + f.Why + " |\n")
	}
	return b.String()
}
