package workspace

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys accepted by workspace.Unit.Plan.
const (
	ConfigKeyRoot    contract.ConfigKey = "workspace.root"
	ConfigKeySubdirs contract.ConfigKey = "workspace.subdirs"
	ConfigKeyRepos   contract.ConfigKey = "workspace.repos"
)

const (
	manifestSchemaVersion = 1
	schemeSSH             = "ssh"
)

var (
	repoNamePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	scpURLPattern     = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[A-Za-z0-9._/-]+$`)
	invalidRefChars   = " \t\r\n~^:?*[\\"
	defaultSubdirList = []string{"projects", "scratch"}
)

// RepoSpec declares one Git repository to check out inside the workspace.
type RepoSpec struct {
	Name   string `json:"name" toml:"name"`
	URL    string `json:"url" toml:"url"`
	Branch string `json:"branch,omitempty" toml:"branch,omitempty"`
	Path   string `json:"path,omitempty" toml:"path,omitempty"`
}

// Config is the validated workspace unit configuration.
type Config struct {
	Root    string
	Subdirs []string
	Repos   []RepoSpec
}

// ManagedRepoRecord tracks one repository in ~/.config/wskit/workspace.toml.
type ManagedRepoRecord struct {
	Name         string `toml:"name"`
	Path         string `toml:"path"`
	URL          string `toml:"url"`
	Branch       string `toml:"branch,omitempty"`
	CreatedByKit bool   `toml:"created_by_kit"`
}

// Manifest is persisted at ~/.config/wskit/workspace.toml to record kit-owned
// directories and repositories without ever claiming pre-existing user data.
type Manifest struct {
	SchemaVersion int                 `toml:"schema_version"`
	Root          string              `toml:"root"`
	CreatedDirs   []string            `toml:"created_dirs"`
	Repos         []ManagedRepoRecord `toml:"repos"`
}

// ParseConfig validates inputs against defaults and returns Config plus
// non-default keys.
func ParseConfig(defaultRoot string, raw map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	cfg := Config{
		Root:    defaultRoot,
		Subdirs: slices.Clone(defaultSubdirList),
		Repos:   []RepoSpec{},
	}
	var nonDefaults []contract.ConfigKey

	if v, ok := raw[ConfigKeyRoot]; ok {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return Config{}, nil, fmt.Errorf("%w: %s cannot be empty", ErrInvalidConfig, ConfigKeyRoot)
		}
		cfg.Root = trimmed
		if trimmed != defaultRoot {
			nonDefaults = append(nonDefaults, ConfigKeyRoot)
		}
	}
	if err := validateAbsolutePath(cfg.Root, string(ConfigKeyRoot)); err != nil {
		return Config{}, nil, err
	}
	cfg.Root = filepath.Clean(cfg.Root)

	if v, ok := raw[ConfigKeySubdirs]; ok {
		nonDefaults = append(nonDefaults, ConfigKeySubdirs)
		subdirs, err := parseSubdirs(v)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.Subdirs = subdirs
	}

	if v, ok := raw[ConfigKeyRepos]; ok {
		nonDefaults = append(nonDefaults, ConfigKeyRepos)
		repos, err := parseRepos(v)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.Repos = repos
	}

	return cfg, nonDefaults, nil
}

func validateAbsolutePath(p, field string) error {
	if p == "" || containsControlChar(p) {
		return fmt.Errorf("%w: %s contains empty or control characters", ErrInvalidConfig, field)
	}
	if !filepath.IsAbs(p) {
		return fmt.Errorf("%w: %s must be an absolute path", ErrInvalidConfig, field)
	}
	if hasTraversalSegment(p) {
		return fmt.Errorf("%w: %s must not contain '..' segments", ErrInvalidConfig, field)
	}
	cleaned := filepath.Clean(p)
	if cleaned == "/" {
		return fmt.Errorf("%w: %s cannot be filesystem root '/'", ErrInvalidConfig, field)
	}
	return nil
}

func parseSubdirs(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}, nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, part := range strings.Split(trimmed, ",") {
		sub := strings.TrimSpace(part)
		if sub == "" {
			return nil, fmt.Errorf("%w: empty entry in %s", ErrInvalidConfig, ConfigKeySubdirs)
		}
		clean, err := validateRelativePath(sub, string(ConfigKeySubdirs))
		if err != nil {
			return nil, err
		}
		if seen[clean] {
			return nil, fmt.Errorf("%w: duplicate subdir %q", ErrInvalidConfig, clean)
		}
		seen[clean] = true
		out = append(out, clean)
	}
	slices.Sort(out)
	return out, nil
}

func parseRepos(raw string) ([]RepoSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []RepoSpec{}, nil
	}
	var specs []RepoSpec
	if err := json.Unmarshal([]byte(trimmed), &specs); err != nil {
		return nil, fmt.Errorf("%w: parse %s JSON: %w", ErrInvalidConfig, ConfigKeyRepos, err)
	}
	seenNames := make(map[string]bool, len(specs))
	seenPaths := make([]string, 0, len(specs))
	out := make([]RepoSpec, 0, len(specs))
	for i, s := range specs {
		name := strings.TrimSpace(s.Name)
		if !repoNamePattern.MatchString(name) || name == "." || name == ".." {
			return nil, fmt.Errorf("%w: repo[%d] invalid name %q", ErrInvalidConfig, i, s.Name)
		}
		if seenNames[name] {
			return nil, fmt.Errorf("%w: duplicate repo name %q", ErrInvalidConfig, name)
		}
		seenNames[name] = true

		repoURL := strings.TrimSpace(s.URL)
		if err := ValidateRepoURL(repoURL); err != nil {
			return nil, fmt.Errorf("repo %q: %w", name, err)
		}

		branch := strings.TrimSpace(s.Branch)
		if branch != "" {
			if err := ValidateBranchName(branch); err != nil {
				return nil, fmt.Errorf("repo %q: %w", name, err)
			}
		}

		relPath := strings.TrimSpace(s.Path)
		if relPath == "" {
			relPath = name
		}
		cleanPath, err := validateRelativePath(relPath, "repo.path")
		if err != nil {
			return nil, fmt.Errorf("repo %q: %w", name, err)
		}
		for _, prev := range seenPaths {
			if prev == cleanPath || isNestedPath(prev, cleanPath) || isNestedPath(cleanPath, prev) {
				return nil, fmt.Errorf("%w: repo %q path %q overlaps %q", ErrInvalidConfig, name, cleanPath, prev)
			}
		}
		seenPaths = append(seenPaths, cleanPath)
		out = append(out, RepoSpec{
			Name:   name,
			URL:    repoURL,
			Branch: branch,
			Path:   cleanPath,
		})
	}
	slices.SortFunc(out, func(a, b RepoSpec) int {
		return strings.Compare(a.Path, b.Path)
	})
	return out, nil
}

// ValidateRepoURL validates a Git remote URL and rejects unsafe protocols,
// embedded credentials, control characters, and flag-injection prefixes.
func ValidateRepoURL(raw string) error {
	if raw == "" || containsControlChar(raw) {
		return fmt.Errorf("%w: empty or control characters in URL", ErrUnsafeURL)
	}
	if strings.HasPrefix(raw, "-") {
		return fmt.Errorf("%w: URL must not start with '-'", ErrUnsafeURL)
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "ext::") {
		return fmt.Errorf("%w: git ext:: helper protocol is forbidden", ErrUnsafeURL)
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("%w: invalid URL syntax", ErrUnsafeURL)
		}
		scheme := strings.ToLower(u.Scheme)
		if u.User != nil {
			_, hasPassword := u.User.Password()
			if scheme != schemeSSH || hasPassword || u.User.Username() == "" {
				return fmt.Errorf("%w: embedded credentials in URL are forbidden", ErrUnsafeURL)
			}
		}
		switch scheme {
		case "https", schemeSSH:
			if u.Hostname() == "" {
				return fmt.Errorf("%w: %s URL must include a hostname", ErrUnsafeURL, u.Scheme)
			}
			return nil
		case "file":
			if u.Host != "" && u.Host != "localhost" {
				return fmt.Errorf("%w: file:// URL must target local path", ErrUnsafeURL)
			}
			if !filepath.IsAbs(u.Path) || hasTraversalSegment(u.Path) {
				return fmt.Errorf("%w: file:// URL must be a clean absolute path", ErrUnsafeURL)
			}
			return nil
		default:
			return fmt.Errorf("%w: unsupported URL scheme %q (use https, ssh, or file)", ErrUnsafeURL, u.Scheme)
		}
	}
	if scpURLPattern.MatchString(raw) {
		if hasTraversalSegment(strings.SplitN(raw, ":", 2)[1]) {
			return fmt.Errorf("%w: SCP-style URL must not contain '..'", ErrUnsafeURL)
		}
		return nil
	}
	return fmt.Errorf("%w: URL must be https://, ssh://, file://, or user@host:path", ErrUnsafeURL)
}

// ValidateBranchName checks that branch is a safe Git branch name.
func ValidateBranchName(branch string) error {
	if branch == "" || containsControlChar(branch) {
		return fmt.Errorf("%w: invalid branch name", ErrInvalidConfig)
	}
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") {
		return fmt.Errorf("%w: invalid branch name %q", ErrInvalidConfig, branch)
	}
	if strings.Contains(branch, "..") || strings.Contains(branch, "@{") || strings.Contains(branch, "//") {
		return fmt.Errorf("%w: invalid branch name %q", ErrInvalidConfig, branch)
	}
	if strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") {
		return fmt.Errorf("%w: invalid branch name %q", ErrInvalidConfig, branch)
	}
	if strings.ContainsAny(branch, invalidRefChars) {
		return fmt.Errorf("%w: invalid branch name %q", ErrInvalidConfig, branch)
	}
	return nil
}

func validateRelativePath(p, field string) (string, error) {
	if p == "" || containsControlChar(p) {
		return "", fmt.Errorf("%w: %s contains empty or control characters", ErrInvalidConfig, field)
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") {
		return "", fmt.Errorf("%w: %s %q must be relative", ErrInvalidConfig, field, p)
	}
	if hasTraversalSegment(p) {
		return "", fmt.Errorf("%w: %s %q must not contain '..'", ErrInvalidConfig, field, p)
	}
	clean := filepath.Clean(p)
	if clean == "." || clean == "" || strings.HasPrefix(clean, "..") {
		return "", fmt.Errorf("%w: %s %q is invalid", ErrInvalidConfig, field, p)
	}
	return clean, nil
}

func hasTraversalSegment(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isNestedPath(parent, child string) bool {
	return strings.HasPrefix(child, parent+string(filepath.Separator))
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ParseManifest parses ~/.config/wskit/workspace.toml. Empty input returns an
// empty Manifest.
func ParseManifest(data []byte) (Manifest, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return Manifest{SchemaVersion: manifestSchemaVersion}, nil
	}
	var m Manifest
	if _, err := toml.Decode(string(data), &m); err != nil {
		return Manifest{}, fmt.Errorf("%w: parse workspace manifest: %w", ErrInvalidConfig, err)
	}
	if m.SchemaVersion != 0 && m.SchemaVersion != manifestSchemaVersion {
		return Manifest{}, fmt.Errorf("%w: unsupported workspace manifest schema_version %d", ErrInvalidConfig, m.SchemaVersion)
	}
	return m, nil
}

// RenderManifest renders a deterministic ~/.config/wskit/workspace.toml.
func RenderManifest(m Manifest) []byte {
	dirs := slices.Clone(m.CreatedDirs)
	slices.Sort(dirs)
	repos := slices.Clone(m.Repos)
	slices.SortFunc(repos, func(a, b ManagedRepoRecord) int {
		return strings.Compare(a.Path, b.Path)
	})
	var b strings.Builder
	b.WriteString("# Managed by wskit workspace unit (EPC-021).\n")
	b.WriteString("schema_version = " + strconv.Itoa(manifestSchemaVersion) + "\n")
	b.WriteString("root = " + strconv.Quote(m.Root) + "\n")
	b.WriteString("created_dirs = [")
	for i, d := range dirs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(strconv.Quote(d))
	}
	b.WriteString("]\n")
	for _, r := range repos {
		b.WriteString("\n[[repos]]\n")
		b.WriteString("name = " + strconv.Quote(r.Name) + "\n")
		b.WriteString("path = " + strconv.Quote(r.Path) + "\n")
		b.WriteString("url = " + strconv.Quote(r.URL) + "\n")
		if r.Branch != "" {
			b.WriteString("branch = " + strconv.Quote(r.Branch) + "\n")
		}
		b.WriteString("created_by_kit = " + strconv.FormatBool(r.CreatedByKit) + "\n")
	}
	return []byte(b.String())
}
