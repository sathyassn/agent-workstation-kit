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
// top-level approval_policy and default_permissions while removing any
// pre-existing duplicate top-level copies of those keys outside the managed
// block and preserving unrelated user TOML and any existing [table] sections.
func RenderCodexConfig(existing []byte, cfg Config) []byte {
	cleaned := stripTopLevelTOMLKeys(existing, "approval_policy", "default_permissions")
	body := fmt.Sprintf("approval_policy = %q\ndefault_permissions = %q", cfg.CodexApproval, codexDefaultPerms)
	return upsertTopLevelManagedBlock(cleaned, body)
}

// RenderGrokConfig updates [ui] permission_mode in Grok config.toml while
// preserving unrelated user TOML. If a [ui] table (with or without a trailing
// # comment) already exists outside a managed block, permission_mode is
// updated inside that [ui] table without emitting a duplicate [ui] header.
func RenderGrokConfig(existing []byte, cfg Config) []byte {
	body := fmt.Sprintf("[ui]\npermission_mode = %q", cfg.GrokMode)
	content := string(existing)
	if strings.Contains(content, managedBegin) && strings.Contains(content, managedEnd) {
		return upsertManagedBlock(existing, body)
	}
	if hasTOMLTable(content, "[ui]") {
		return upsertKeyInTOMLTable(existing, "[ui]", "permission_mode", fmt.Sprintf("%q", cfg.GrokMode))
	}
	return upsertManagedBlock(existing, body)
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

	if origMode, ok := orig["agentMode"]; ok {
		root["agentMode"] = origMode
	} else {
		delete(root, "agentMode")
	}

	origHadOrca := false
	if origPerms, ok := orig["permissions"].(map[string]any); ok && origPerms != nil {
		if rawAllow, ok := origPerms["allow"].([]any); ok {
			for _, item := range rawAllow {
				if s, ok := item.(string); ok && s == AgyOrcaAllowRule {
					origHadOrca = true
					break
				}
			}
		}
	}

	if origHadOrca {
		perms := ensureMap(root, "permissions")
		var allow []string
		if rawAllow, ok := perms["allow"].([]any); ok {
			for _, item := range rawAllow {
				if s, ok := item.(string); ok {
					allow = append(allow, s)
				}
			}
		}
		if !slices.Contains(allow, AgyOrcaAllowRule) {
			allow = append(allow, AgyOrcaAllowRule)
		}
		perms["allow"] = allow
	} else if perms, ok := root["permissions"].(map[string]any); ok && perms != nil {
		if rawAllow, ok := perms["allow"].([]any); ok {
			kept := make([]string, 0, len(rawAllow))
			for _, item := range rawAllow {
				if s, ok := item.(string); ok && s != AgyOrcaAllowRule {
					kept = append(kept, s)
				}
			}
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
		if !hasTOMLTable(content, header) {
			additions = append(additions, fmt.Sprintf("%s\ntrust_level = \"trusted\"", header))
			trusted = append(trusted, clean)
		} else if tomlTableHasKeyValue(content, header, "trust_level", `"trusted"`) {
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

func upsertTopLevelManagedBlock(existing []byte, body string) []byte {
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
	// Insert before the first [table] header so top-level keys stay at TOML root.
	lines := strings.SplitAfter(content, "\n")
	offset := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			prefix := content[:offset]
			if len(prefix) > 0 && !strings.HasSuffix(prefix, "\n") {
				prefix += "\n"
			}
			return []byte(prefix + block + "\n" + content[offset:])
		}
		offset += len(line)
	}
	if len(content) > 0 && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return []byte(content + block)
}

func stripTopLevelTOMLKeys(existing []byte, keys ...string) []byte {
	if len(existing) == 0 {
		return existing
	}
	lines := strings.SplitAfter(string(existing), "\n")
	var out strings.Builder
	inManaged := false
	inTable := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == managedBegin {
			inManaged = true
		}
		if !inManaged && !inTable {
			noComment := stripTOMLComment(trimmed)
			if strings.HasPrefix(noComment, "[") {
				inTable = true
			} else if matchesTOMLKey(noComment, keys...) {
				continue
			}
		}
		out.WriteString(line)
		if trimmed == managedEnd {
			inManaged = false
		}
	}
	return []byte(out.String())
}

func matchesTOMLKey(trimmed string, keys ...string) bool {
	for _, k := range keys {
		if strings.HasPrefix(trimmed, k) {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, k))
			if strings.HasPrefix(rest, "=") {
				return true
			}
		}
	}
	return false
}

func stripTOMLComment(s string) string {
	inQuote := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inQuote {
			escaped = true
			continue
		}
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if c == '#' && !inQuote {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func hasTOMLTable(content, header string) bool {
	for _, line := range strings.Split(content, "\n") {
		if stripTOMLComment(strings.TrimSpace(line)) == header {
			return true
		}
	}
	return false
}

func tomlTableHasKeyValue(content, header, key, wantVal string) bool {
	inTable := false
	for _, line := range strings.Split(content, "\n") {
		trimmed := stripTOMLComment(strings.TrimSpace(line))
		if strings.HasPrefix(trimmed, "[") {
			if inTable {
				return false
			}
			if trimmed == header {
				inTable = true
			}
			continue
		}
		if inTable && matchesTOMLKey(trimmed, key) {
			val := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(trimmed, key)), "="))
			return val == wantVal
		}
	}
	return false
}

func upsertKeyInTOMLTable(existing []byte, header, key, renderedVal string) []byte {
	lines := strings.Split(string(existing), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	inTable := false
	keyUpdated := false
	tableEnd := len(lines)
	for i, line := range lines {
		trimmed := stripTOMLComment(strings.TrimSpace(line))
		if strings.HasPrefix(trimmed, "[") {
			if inTable {
				tableEnd = i
				break
			}
			if trimmed == header {
				inTable = true
			}
			continue
		}
		if inTable && strings.HasPrefix(trimmed, key) {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, key))
			if strings.HasPrefix(rest, "=") {
				lines[i] = key + " = " + renderedVal
				keyUpdated = true
				break
			}
		}
	}
	if !keyUpdated {
		inserted := make([]string, 0, len(lines)+1)
		inserted = append(inserted, lines[:tableEnd]...)
		inserted = append(inserted, key+" = "+renderedVal)
		inserted = append(inserted, lines[tableEnd:]...)
		lines = inserted
	}
	return []byte(strings.Join(lines, "\n") + "\n")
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
