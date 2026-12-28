package agentsettings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	managedBegin          = "# >>> agent-workstation-kit agent-settings >>>"
	managedEnd            = "# <<< agent-workstation-kit agent-settings <<<"
	settingsLocalFileName = "settings.local.json"

	permissionsKey      = "permissions"
	claudeModeKey       = "defaultMode"
	claudeSkipPromptKey = "skipDangerousModePermissionPrompt"
	agyModeKey          = "agentMode"
	codexApprovalKey    = "approval_policy"
	codexPermsKey       = "default_permissions"
	codexSandboxKey     = "sandbox_mode"
	codexReviewerKey    = "approvals_reviewer"
	claudePluginsKey    = "pluginConfigs"
	claudeAgentsPlugin  = "cc-plugin-agents-md@builtin"
	grokTable           = "ui"
	grokModeKey         = "permission_mode"
	grokOldModeKey      = "approval_mode"
)

// claudePlaceholderNames returns the exact 11 file names that the Claude Code
// Linux sandbox leaves as 0-byte read-only placeholders in .claude (AC-8).
func claudePlaceholderNames() [11]string {
	return [11]string{
		"agents",
		"commands",
		"hooks",
		"skills",
		"workflows",
		"routines",
		"output-styles",
		"launch.json",
		"loop.md",
		"scheduled_tasks.json",
		settingsLocalFileName,
	}
}

// RenderClaudeSettings merges the declared user-scope Claude Code settings
// (permissions.defaultMode, skipDangerousModePermissionPrompt, and the AC-13
// instructions route) into existing JSON without clobbering unrelated keys.
func RenderClaudeSettings(existing []byte, cfg Config) ([]byte, error) {
	out, err := editJSON(existing, func(root map[string]any) {
		ensureMap(root, permissionsKey)[claudeModeKey] = cfg.ClaudeMode
		if cfg.ClaudeMode == claudeModeBypass {
			root[claudeSkipPromptKey] = true
		} else {
			delete(root, claudeSkipPromptKey)
		}
		setClaudeInstructions(root)
	})
	if err != nil {
		return nil, fmt.Errorf("claude settings: %w", err)
	}
	return out, nil
}

// setClaudeInstructions sets the user-scope Claude instructions route (AC-13,
// TSK-051).
func setClaudeInstructions(root map[string]any) {
	plugin := ensureMap(ensureMap(root, claudePluginsKey), claudeAgentsPlugin)
	ensureMap(plugin, "options")["instructionFiles"] = ClaudeInstructionFilesValue
}

// RenderAgySettings merges agentMode and the narrow AC-9 Orca orchestration
// permission rule into existing agy settings.json without duplicating entries
// or dropping unrelated user settings.
func RenderAgySettings(existing []byte, cfg Config) ([]byte, error) {
	out, err := editJSON(existing, func(root map[string]any) {
		root[agyModeKey] = cfg.AgyMode
		addAgyAllowRule(root)
	})
	if err != nil {
		return nil, fmt.Errorf("agy settings: %w", err)
	}
	return out, nil
}

func hasAgyAllowRule(root map[string]any) bool {
	perms, _ := root[permissionsKey].(map[string]any)
	allow, _ := perms["allow"].([]any)
	return slices.Contains(allow, any(AgyOrcaAllowRule))
}

// addAgyAllowRule adds the one narrow rule of AC-9. It keeps every other rule.
func addAgyAllowRule(root map[string]any) {
	if hasAgyAllowRule(root) {
		return
	}
	perms := ensureMap(root, permissionsKey)
	allow, _ := perms["allow"].([]any)
	perms["allow"] = append(allow, AgyOrcaAllowRule)
}

// RenderCodexConfig updates the kit-managed block in Codex config.toml with
// top-level approval_policy and default_permissions while removing any
// pre-existing duplicate top-level copies of those keys outside the managed
// block and preserving unrelated user TOML and any existing [table] sections.
func RenderCodexConfig(existing []byte, cfg Config) []byte {
	cleaned := removeTopLevelKeys(keepForeignLines(existing), codexApprovalKey, codexPermsKey)
	body := fmt.Sprintf("%s = %q\n%s = %q", codexApprovalKey, cfg.CodexApproval, codexPermsKey, codexDefaultPerms)
	out := upsertTopLevelManagedBlock(cleaned, body)
	if sameTOML(existing, out) {
		return existing
	}
	return out
}

// RenderGrokConfig updates [ui] permission_mode in Grok config.toml while
// preserving unrelated user TOML. If a [ui] table (with or without a trailing
// # comment) already exists outside a managed block, permission_mode is
// updated inside that [ui] table without emitting a duplicate [ui] header.
func RenderGrokConfig(existing []byte, cfg Config) []byte {
	header := "[" + grokTable + "]"
	mode := fmt.Sprintf("%q", cfg.GrokMode)
	var out []byte
	if hasTOMLTable(existing, header) {
		// Also when the table is in the block: Grok can add its own keys there.
		out = upsertKeyInTOMLTable(existing, header, grokModeKey, mode)
	} else {
		out = appendBlock(existing, header+"\n"+grokModeKey+" = "+mode)
	}
	if sameTOML(existing, out) {
		return existing
	}
	return out
}

// StripKitKeysFromAgySettings removes only kit-owned keys (AgyOrcaAllowRule
// from permissions.allow and agentMode) from a rewritten agy settings.json,
// preserving agy's own runtime keys.
func StripKitKeysFromAgySettings(existing []byte) ([]byte, error) {
	return RestoreKitKeysFromAgyBackup(existing, nil)
}

// RestoreKitKeysFromAgyBackup restores only kit-owned keys (agentMode and
// AgyOrcaAllowRule presence in permissions.allow) in a rewritten agy
// settings.json to match backup (or removes them when backup is empty),
// preserving agy's own runtime keys.
func RestoreKitKeysFromAgyBackup(live, backup []byte) ([]byte, error) {
	root, err := parseJSONObject(live)
	if err != nil {
		return nil, fmt.Errorf("parse live agy settings: %w", err)
	}
	orig, err := parseJSONObject(backup)
	if err != nil {
		return nil, fmt.Errorf("parse backup agy settings: %w", err)
	}

	if place, want := otherForm(kindAgy, root); place != "" {
		return nil, fmt.Errorf("live agy settings: %s is not %s", place, want)
	}

	if origMode, ok := orig["agentMode"]; ok {
		root["agentMode"] = origMode
	} else {
		delete(root, "agentMode")
	}

	if hasAgyAllowRule(orig) {
		addAgyAllowRule(root)
	} else if perms, ok := root["permissions"].(map[string]any); ok && perms != nil {
		if rawAllow, ok := perms["allow"].([]any); ok {
			kept := slices.DeleteFunc(slices.Clone(rawAllow), func(item any) bool { return item == any(AgyOrcaAllowRule) })
			if len(kept) == 0 {
				delete(perms, "allow")
			} else {
				perms["allow"] = kept
			}
		}
		if len(perms) == 0 {
			delete(root, "permissions")
		}
	}

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal agy settings: %w", err)
	}
	return append(out, '\n'), nil
}

// RepoCandidate describes one local git repository considered for Codex folder
// trust sync (AC-6).
type RepoCandidate struct {
	Path  string
	Owner string
}

// SyncCodexTrust adds [projects."<path>"] trust_level = "trusted" entries for
// repositories whose Owner is in allowOwners, excluding third-party clones
// (AC-6). It returns the updated TOML bytes and the sorted list of trusted
// repository paths added/present.
func SyncCodexTrust(existing []byte, repos []RepoCandidate, allowOwners []string) ([]byte, []string) {
	allowed := make(map[string]bool, len(allowOwners))
	for _, o := range allowOwners {
		if trimmed := strings.TrimSpace(o); trimmed != "" {
			allowed[strings.ToLower(trimmed)] = true
		}
	}
	content := string(existing)
	var trusted []string
	var additions []string
	for _, r := range repos {
		if !allowed[strings.ToLower(strings.TrimSpace(r.Owner))] {
			continue
		}
		clean := filepath.Clean(r.Path)
		header := fmt.Sprintf("[projects.%q]", clean)
		if !hasTOMLTable(existing, header) {
			additions = append(additions, fmt.Sprintf("%s\ntrust_level = \"trusted\"", header))
			trusted = append(trusted, clean)
		} else if tomlTableHasKeyValue(existing, header, "trust_level", `"trusted"`) {
			trusted = append(trusted, clean)
		}
	}
	slices.Sort(trusted)
	if len(additions) == 0 {
		return existing, trusted
	}
	if len(content) > 0 && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	if len(content) > 0 && !strings.HasSuffix(content, "\n\n") {
		content += "\n"
	}
	content += strings.Join(additions, "\n\n") + "\n"
	return []byte(content), trusted
}

// ScanClaudePlaceholders returns exact paths of 0-byte read-only regular files
// in claudeDir matching the 11 known Claude Code Linux sandbox placeholder
// names (AC-8). Unrelated empty files and non-empty files are untouched.
func ScanClaudePlaceholders(claudeDir string) ([]string, error) {
	var found []string
	for _, name := range claudePlaceholderNames() {
		full := filepath.Join(claudeDir, name)
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("lstat %s: %w", full, err)
		}
		if info.Mode().IsRegular() && info.Size() == 0 && info.Mode().Perm()&0o222 == 0 {
			found = append(found, full)
		}
	}
	slices.Sort(found)
	return found, nil
}

// RemoveClaudePlaceholders removes only the exact-path placeholder candidates
// returned by ScanClaudePlaceholders when no sandboxed process is active
// (AC-8). Removal is strictly on-demand and never runs automatically.
func RemoveClaudePlaceholders(claudeDir string, activeSandboxPIDs int) ([]string, error) {
	if activeSandboxPIDs > 0 {
		return nil, fmt.Errorf("%w: %d sandboxed process(es) active", ErrSandboxActive, activeSandboxPIDs)
	}
	candidates, err := ScanClaudePlaceholders(claudeDir)
	if err != nil {
		return nil, err
	}
	removed := make([]string, 0, len(candidates))
	for _, p := range candidates {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove placeholder %s: %w", p, err)
		}
		removed = append(removed, p)
	}
	return removed, nil
}

// DetectProjectModeOverrides inspects codeRoots for project-level
// .claude/settings.json or .claude/settings.local.json files that override
// permissions.defaultMode (AC-5).
func DetectProjectModeOverrides(codeRoots []string) ([]string, error) {
	var overrides []string
	for _, root := range codeRoots {
		for _, rel := range []string{"settings.json", settingsLocalFileName} {
			p := filepath.Join(root, ".claude", rel)
			raw, err := os.ReadFile(p) //nolint:gosec // operator-configured code root
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("read %s: %w", p, err)
			}
			obj, err := readJSONObject(raw)
			if err != nil {
				continue
			}
			if perms, ok := obj["permissions"].(map[string]any); ok {
				if mode, ok := perms["defaultMode"].(string); ok && strings.TrimSpace(mode) != "" {
					overrides = append(overrides, p)
				}
			}
		}
	}
	slices.Sort(overrides)
	return overrides, nil
}

// parseJSONObject reads a settings file that can be written again. A file with a
// double key cannot: one of the two values would be lost.
func parseJSONObject(raw []byte) (map[string]any, error) {
	root, err := readJSONObject(raw)
	if err != nil {
		return nil, err
	}
	if place := doubleKey(raw); place != "" {
		return nil, fmt.Errorf("read JSON settings: %s is there twice", place)
	}
	return root, nil
}

// doubleKey returns the place of the first key that a group of a JSON file has
// twice. raw must be valid JSON. It is empty without one.
func doubleKey(raw []byte) string {
	return findDoubleKey(json.NewDecoder(bytes.NewReader(raw)), "")
}

func findDoubleKey(dec *json.Decoder, at string) string {
	start, err := dec.Token()
	if err != nil || (start != json.Delim('{') && start != json.Delim('[')) {
		return ""
	}
	seen := map[string]bool{}
	for i := 0; dec.More(); i++ {
		place := fmt.Sprintf("%s[%d]", at, i)
		if start == json.Delim('{') {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return ""
			}
			if place = name; at != "" {
				place = at + "." + name
			}
			if seen[name] {
				return place
			}
			seen[name] = true
		}
		if found := findDoubleKey(dec, place); found != "" {
			return found
		}
	}
	_, _ = dec.Token() // the end of the group or the list
	return ""
}

func readJSONObject(raw []byte) (map[string]any, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}, nil
	}
	var out map[string]any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber() // a large number of a program must come out as it went in
	if err := dec.Decode(&out); err != nil {
		// The message of the reader is not used, because it repeats what stands there.
		var at *json.SyntaxError
		if errors.As(err, &at) {
			return nil, fmt.Errorf("read JSON settings: byte %d is not valid JSON", at.Offset)
		}
		return nil, errors.New("read JSON settings: the file is not one complete group of settings")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("read JSON settings: there is more after the first object")
	}
	if out == nil {
		return map[string]any{}, nil
	}
	return out, nil
}

func ensureMap(parent map[string]any, key string) map[string]any {
	if existing, ok := parent[key].(map[string]any); ok && existing != nil {
		return existing
	}
	m := map[string]any{}
	parent[key] = m
	return m
}
