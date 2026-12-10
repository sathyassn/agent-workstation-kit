package agentsettings

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	orcaConfigLinuxRel = ".config/orca/claude-profiles"
	orcaConfigMacOSRel = "Library/Application Support/orca/claude-profiles"
	profileHomeSubdir  = "home"
)

// DiscoveryOptions controls where Claude config homes and parent CLAUDE.md
// files are located. All paths are logical paths; when Root is non-empty, disk
// inspections resolve under Root to match engine.Options.Root.
type DiscoveryOptions struct {
	// Root is an optional test filesystem root prefix (matching engine.Options.Root).
	Root string
	// OS is "linux" or "macos" (or "darwin", normalised to "macos"). Empty defaults to runtime.GOOS.
	OS string
	// HomeDir is the target account's home directory. When empty, discovery
	// uses only explicit ExtraClaudeHomes and AgentManagerProfileDirs.
	HomeDir string
	// ExtraClaudeHomes adds explicit user-scope Claude config homes (for
	// example from CLAUDE_CONFIG_DIR). Project-scope paths are refused.
	ExtraClaudeHomes []string
	// AgentManagerProfileDirs overrides or extends the agent-manager profile
	// root directories scanned for per-profile Claude config homes.
	AgentManagerProfileDirs []string
	// CodeRoots are configured code root directories (for parent CLAUDE.md
	// inspection and project-scope refusal).
	CodeRoots []string
	// WorkspaceRoots are configured workspace root directories (for parent
	// CLAUDE.md inspection and project-scope refusal).
	WorkspaceRoots []string
}

// ClaudeHome describes one discovered user-scope Claude Code config home.
type ClaudeHome struct {
	// Dir is the logical directory path of the Claude config home.
	Dir string
	// SettingsPath is the logical path of settings.json inside Dir.
	SettingsPath string
	// Source describes why this home was discovered (e.g. "user-default",
	// "agent-manager-profile", "explicit").
	Source string
	// DirExists reports whether Dir currently exists on disk.
	DirExists bool
}

const (
	homeSourceUserDefault   = "user-default"
	homeSourceProfile       = "agent-manager-profile"
	homeSourceExplicit      = "explicit"
	darwinGOOS              = "darwin"
	claudeConfigMarkerFile  = ".claude.json"
	claudeCredentialsMarker = ".credentials.json"
)

// NormaliseOS maps GOOS / platform names into "linux" or "macos".
func NormaliseOS(osName string) string {
	v := strings.ToLower(strings.TrimSpace(osName))
	if v == "" {
		v = runtime.GOOS
	}
	if v == darwinGOOS {
		return OSMacOS
	}
	return v
}

// AgentManagerClaudeProfilesRel returns the relative path from a user's home
// directory to the agent manager's per-profile Claude config homes folder.
func AgentManagerClaudeProfilesRel(osName string) string {
	if NormaliseOS(osName) == OSMacOS {
		return orcaConfigMacOSRel
	}
	return orcaConfigLinuxRel
}

func resolveDiskPath(root, logical string) string {
	clean := filepath.Clean(logical)
	if root == "" {
		return clean
	}
	return filepath.Join(root, clean)
}

func isDirNoFollow(path string) (exists bool, isDir bool, isSymlink bool, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, false, nil
		}
		return false, false, false, fmt.Errorf("lstat %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return true, false, true, nil
	}
	return true, info.IsDir(), false, nil
}

// DiscoverClaudeHomes finds every user-scope Claude config home for opts:
// the user's default ~/.claude, every per-profile home under the OS's
// agent-manager directory, and any explicit ExtraClaudeHomes.
//
// It refuses any project-scope path (a .claude directory inside a configured
// code or workspace root, or a settings.local.json path) with
// ErrProjectScopeRefused, and skips symbolic links discovered in profile
// directories.
func DiscoverClaudeHomes(opts DiscoveryOptions) ([]ClaudeHome, error) {
	osName := NormaliseOS(opts.OS)
	allRoots := combineRoots(opts.CodeRoots, opts.WorkspaceRoots)
	defaultUserHome := ""
	if opts.HomeDir != "" {
		defaultUserHome = filepath.Clean(filepath.Join(opts.HomeDir, ClaudeDirName))
	}

	byDir := make(map[string]ClaudeHome)
	addCandidate := func(dir, source string, strictRefusal bool) error {
		cleanDir := filepath.Clean(dir)
		if isProjectScopeDir(cleanDir, defaultUserHome, allRoots) {
			if strictRefusal {
				return fmt.Errorf("%w: %q", ErrProjectScopeRefused, cleanDir)
			}
			return nil
		}
		diskDir := resolveDiskPath(opts.Root, cleanDir)
		exists, isDir, isLink, err := isDirNoFollow(diskDir)
		if err != nil {
			return err
		}
		if isLink {
			if strictRefusal {
				return fmt.Errorf("%w: %q", ErrSymlinkTarget, cleanDir)
			}
			return nil
		}
		if exists && !isDir {
			if strictRefusal {
				return fmt.Errorf("%w: claude config home %q is not a directory", ErrInvalidConfig, cleanDir)
			}
			return nil
		}
		if _, seen := byDir[cleanDir]; seen {
			return nil
		}
		byDir[cleanDir] = ClaudeHome{
			Dir:          cleanDir,
			SettingsPath: filepath.Join(cleanDir, ClaudeSettingsFilename),
			Source:       source,
			DirExists:    exists && isDir,
		}
		return nil
	}

	if defaultUserHome != "" {
		if err := addCandidate(defaultUserHome, homeSourceUserDefault, false); err != nil {
			return nil, err
		}
	}

	profileRoots := make([]string, 0, 1+len(opts.AgentManagerProfileDirs))
	if opts.HomeDir != "" {
		profileRoots = append(profileRoots, filepath.Join(opts.HomeDir, filepath.FromSlash(AgentManagerClaudeProfilesRel(osName))))
	}
	for _, d := range opts.AgentManagerProfileDirs {
		if strings.TrimSpace(d) != "" {
			profileRoots = append(profileRoots, filepath.Clean(d))
		}
	}
	slices.Sort(profileRoots)
	profileRoots = slices.Compact(profileRoots)

	for _, profileRoot := range profileRoots {
		homes, err := discoverProfileHomes(opts.Root, profileRoot)
		if err != nil {
			return nil, err
		}
		for _, h := range homes {
			if err := addCandidate(h, homeSourceProfile, false); err != nil {
				return nil, err
			}
		}
	}

	for _, extra := range opts.ExtraClaudeHomes {
		trimmed := strings.TrimSpace(extra)
		if trimmed == "" {
			continue
		}
		if filepath.Base(trimmed) == ClaudeLocalSettingsFilename {
			return nil, fmt.Errorf("%w: %q", ErrProjectScopeRefused, trimmed)
		}
		if err := addCandidate(trimmed, homeSourceExplicit, true); err != nil {
			return nil, err
		}
	}

	out := make([]ClaudeHome, 0, len(byDir))
	for _, h := range byDir {
		out = append(out, h)
	}
	slices.SortFunc(out, func(a, b ClaudeHome) int {
		return strings.Compare(a.Dir, b.Dir)
	})
	return out, nil
}

// discoverProfileHomes inspects an agent-manager claude-profiles directory.
// Each non-symlink child directory represents one profile: if <profile>/home
// exists as a non-symlink directory, that subdirectory is the Claude config
// home (matching Orca's layout); otherwise the profile directory itself is
// returned when it is a directory.
func discoverProfileHomes(root, profileRoot string) ([]string, error) {
	diskRoot := resolveDiskPath(root, profileRoot)
	exists, isDir, isLink, err := isDirNoFollow(diskRoot)
	if err != nil {
		return nil, err
	}
	if !exists || !isDir || isLink {
		return nil, nil
	}
	entries, err := os.ReadDir(diskRoot)
	if err != nil {
		return nil, fmt.Errorf("read profile directory %q: %w", profileRoot, err)
	}
	var homes []string
	for _, ent := range entries {
		if ent.Type()&os.ModeSymlink != 0 || !ent.IsDir() {
			continue
		}
		profLogical := filepath.Join(profileRoot, ent.Name())
		homeLogical := filepath.Join(profLogical, profileHomeSubdir)
		homeDisk := resolveDiskPath(root, homeLogical)
		hExists, hIsDir, hIsLink, err := isDirNoFollow(homeDisk)
		if err != nil {
			return nil, err
		}
		if hIsLink {
			continue
		}
		if hExists && hIsDir {
			homes = append(homes, homeLogical)
			continue
		}
		// Direct layout where the profile folder itself is the Claude config home.
		if isDirectClaudeProfileDir(resolveDiskPath(root, profLogical)) {
			homes = append(homes, profLogical)
		}
	}
	return homes, nil
}

func isDirectClaudeProfileDir(diskDir string) bool {
	for _, marker := range []string{ClaudeSettingsFilename, claudeConfigMarkerFile, claudeCredentialsMarker} {
		if _, err := os.Lstat(filepath.Join(diskDir, marker)); err == nil {
			return true
		}
	}
	// Also treat an empty profile directory (no "home" subdir) as a direct
	// Claude profile home when it contains no non-Claude subdirs.
	entries, err := os.ReadDir(diskDir)
	return err == nil && len(entries) == 0
}

// isProjectScopeDir reports whether dir is a project-scope .claude folder
// inside any configured code root or workspace root.
func isProjectScopeDir(dir, defaultUserHome string, roots []string) bool {
	cleanDir := filepath.Clean(dir)
	if defaultUserHome != "" && cleanDir == filepath.Clean(defaultUserHome) {
		return false
	}
	for _, r := range roots {
		cleanRoot := filepath.Clean(r)
		if cleanRoot == "" || cleanRoot == "." {
			continue
		}
		if cleanDir == filepath.Join(cleanRoot, ClaudeDirName) {
			return true
		}
		rel, err := filepath.Rel(cleanRoot, cleanDir)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		if filepath.Base(cleanDir) == ClaudeDirName || slices.Contains(strings.Split(rel, string(filepath.Separator)), ClaudeDirName) {
			return true
		}
	}
	return false
}

// DiscoverParentClaudeMDs returns the sorted, deduplicated logical paths of
// <root>/CLAUDE.md for every configured code root and workspace root.
func DiscoverParentClaudeMDs(codeRoots, workspaceRoots []string) []string {
	roots := combineRoots(codeRoots, workspaceRoots)
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		out = append(out, filepath.Join(r, ClaudeMDFilename))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func combineRoots(groups ...[]string) []string {
	var out []string
	for _, g := range groups {
		for _, r := range g {
			trimmed := strings.TrimSpace(r)
			if trimmed == "" {
				continue
			}
			out = append(out, filepath.Clean(trimmed))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func parsePathList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n'
	})
	var out []string
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, filepath.Clean(trimmed))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
