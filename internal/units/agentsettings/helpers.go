package agentsettings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	managedBegin          = "# >>> agent-workstation-kit agent-settings >>>"
	managedEnd            = "# <<< agent-workstation-kit agent-settings <<<"
	settingsLocalFileName = "settings.local.json"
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
	root, err := parseJSONObject(existing)
	if err != nil {
		return nil, fmt.Errorf("parse claude settings: %w", err)
	}

	perms := ensureMap(root, "permissions")
	perms["defaultMode"] = cfg.ClaudeMode
	if cfg.ClaudeMode == claudeModeBypass {
		root["skipDangerousModePermissionPrompt"] = true
	} else {
		delete(root, "skipDangerousModePermissionPrompt")
	}

	// AC-13 (TSK-051): set user-scope Claude instructions route by default.
	pluginCfgs := ensureMap(root, "pluginConfigs")
	agentsPlugin := ensureMap(pluginCfgs, "cc-plugin-agents-md@builtin")
	opts := ensureMap(agentsPlugin, "options")
	opts["instructionFiles"] = ClaudeInstructionFilesValue

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal claude settings: %w", err)
	}
	return append(out, '\n'), nil
}

// RenderAgySettings merges agentMode and the narrow AC-9 Orca orchestration
// permission rule into existing agy settings.json without duplicating entries
// or dropping unrelated user settings.
func RenderAgySettings(existing []byte, cfg Config) ([]byte, error) {
	root, err := parseJSONObject(existing)
	if err != nil {
		return nil, fmt.Errorf("parse agy settings: %w", err)
	}
	root["agentMode"] = cfg.AgyMode

	perms := ensureMap(root, "permissions")
	var allow []string
	if rawAllow, ok := perms["allow"]; ok && rawAllow != nil {
		if arr, ok := rawAllow.([]any); ok {
			for _, item := range arr {
				if s, ok := item.(string); ok {
					allow = append(allow, s)
				}
			}
		}
	}
	if !slices.Contains(allow, AgyOrcaAllowRule) {
		allow = append(allow, AgyOrcaAllowRule)
	}
	perms["allow"] = allow

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal agy settings: %w", err)
	}
	return append(out, '\n'), nil
}

// RenderCodexConfig updates the kit-managed block in Codex config.toml with
// approval_policy and default_permissions while preserving unrelated user TOML.
func RenderCodexConfig(existing []byte, cfg Config) []byte {
	body := fmt.Sprintf("approval_policy = %q\ndefault_permissions = %q", cfg.CodexApproval, codexDefaultPerms)
	return upsertManagedBlock(existing, body)
}

// RenderGrokConfig updates the kit-managed block in Grok config.toml with
// [ui] permission_mode while preserving unrelated user TOML.
func RenderGrokConfig(existing []byte, cfg Config) []byte {
	body := fmt.Sprintf("[ui]\npermission_mode = %q", cfg.GrokMode)
	return upsertManagedBlock(existing, body)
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
		trusted = append(trusted, clean)
		header := fmt.Sprintf("[projects.%q]", clean)
		if !strings.Contains(content, header) {
			additions = append(additions, fmt.Sprintf("%s\ntrust_level = \"trusted\"", header))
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
			obj, err := parseJSONObject(raw)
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

func parseJSONObject(raw []byte) (map[string]any, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("unmarshal json object: %w", err)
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

func upsertManagedBlock(existing []byte, body string) []byte {
	block := managedBegin + "\n" + body + "\n" + managedEnd + "\n"
	content := string(existing)
	start := strings.Index(content, managedBegin)
	end := strings.Index(content, managedEnd)
	if start >= 0 && end > start {
		afterEnd := end + len(managedEnd)
		if afterEnd < len(content) && content[afterEnd] == '\n' {
			afterEnd++
		}
		return []byte(content[:start] + block + content[afterEnd:])
	}
	if len(content) > 0 && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return []byte(content + block)
}
