package runtimes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// ConfigKeyRepos names the managed repositories whose pinned toolchains the
// unit installs. Its value is a JSON array of absolute, clean directory paths.
const ConfigKeyRepos contract.ConfigKey = "runtimes.repos"

// Pin files the unit reads in each managed repository, in discovery order.
const (
	PinFileGoMod             = "go.mod"
	PinFileRustToolchain     = "rust-toolchain"
	PinFileRustToolchainTOML = "rust-toolchain.toml"
	PinFileNvmrc             = ".nvmrc"
	PinFileNodeVersion       = ".node-version"
	PinFileToolVersions      = ".tool-versions"
	PinFileMiseTOML          = "mise.toml"
	PinFileDotMiseTOML       = ".mise.toml"
)

// Toolchains the unit installs from repository pins, named as mise core tools.
const (
	ToolGo     = "go"
	ToolNode   = "node"
	ToolRust   = "rust"
	ToolPython = "python"
)

const (
	// maxPinFileBytes bounds how much of one pin file the unit accepts. OSHost
	// applies the same bound to every file it reads, before reading.
	maxPinFileBytes = 1 << 20
	// miseInstall is the mise subcommand that installs tools.
	miseInstall = "install"
	// msgEmptyWhenSet rejects a configuration key that is set but empty.
	msgEmptyWhenSet = "must not be empty when set"
	// msgPinFileTooLarge refuses a pin file over maxPinFileBytes.
	msgPinFileTooLarge = "pin file is larger than 1 MiB"
)

// pinFileOrder is the fixed order in which pin files are read in a repository.
var pinFileOrder = []string{
	PinFileGoMod,
	PinFileRustToolchain,
	PinFileRustToolchainTOML,
	PinFileNvmrc,
	PinFileNodeVersion,
	PinFileToolVersions,
	PinFileMiseTOML,
	PinFileDotMiseTOML,
}

// idiomaticPinFiles are pin files mise reads only when the tool is listed in
// its idiomatic_version_file_enable_tools setting.
var idiomaticPinFiles = map[string]bool{
	PinFileGoMod:             true,
	PinFileRustToolchain:     true,
	PinFileRustToolchainTOML: true,
	PinFileNvmrc:             true,
	PinFileNodeVersion:       true,
}

// toolAliases maps the tool names used in .tool-versions and mise.toml to the
// mise core tool the unit installs. Any other name is unsupported.
var toolAliases = map[string]string{
	ToolGo:     ToolGo,
	"golang":   ToolGo,
	ToolNode:   ToolNode,
	"nodejs":   ToolNode,
	ToolRust:   ToolRust,
	ToolPython: ToolPython,
}

// RepoPin is one exact toolchain version that a managed repository pins.
// Files lists every pin file in the repository that names this version.
type RepoPin struct {
	Repo    string
	Tool    string
	Version string
	Files   []string
}

// RepoPinError is the diagnostic for a repository pin the unit refuses. It
// names the repository, the pin file and the version, and unwraps to the
// sentinel that classifies the refusal.
type RepoPinError struct {
	Repo    string
	File    string
	Tool    string
	Version string
	Reason  string
	Err     error
}

func (e *RepoPinError) Error() string {
	var parts []string
	if e.Repo != "" {
		parts = append(parts, "repository "+e.Repo)
	}
	if e.File != "" {
		parts = append(parts, "pin file "+e.File)
	}
	if e.Tool != "" {
		parts = append(parts, "tool "+e.Tool)
	}
	if e.Version != "" {
		parts = append(parts, fmt.Sprintf("version %q", e.Version))
	}
	var b strings.Builder
	b.WriteString(strings.Join(parts, ", "))
	b.WriteString(": " + e.Reason)
	if e.Err != nil {
		b.WriteString(": " + e.Err.Error())
	}
	return b.String()
}

func (e *RepoPinError) Unwrap() error { return e.Err }

// rawPin is one tool version read from a single pin file, before conflict
// checks across the repository.
type rawPin struct {
	tool    string
	version string
}

// pinParseError is a parse failure inside one pin file; DiscoverRepoPins
// wraps it in a RepoPinError naming the repository and file.
type pinParseError struct {
	tool    string
	version string
	reason  string
	err     error
}

func (e *pinParseError) Error() string { return e.reason }

func (e *pinParseError) Unwrap() error { return e.err }

func invalidPin(tool, version, reason string) *pinParseError {
	return &pinParseError{tool: tool, version: version, reason: reason, err: ErrRepoPinInvalid}
}

// ParseRepoRoots reads runtimes.repos. It returns nil when the key is unset.
func ParseRepoRoots(cfg map[contract.ConfigKey]string) ([]string, error) {
	raw, ok := cfg[ConfigKeyRepos]
	if !ok {
		return nil, nil
	}
	if strings.TrimSpace(raw) == "" {
		return nil, &ValidationError{Field: ConfigKeyRepos, Message: msgEmptyWhenSet}
	}
	var repos []string
	if err := json.Unmarshal([]byte(raw), &repos); err != nil {
		return nil, &ValidationError{Field: ConfigKeyRepos, Message: fmt.Sprintf("invalid JSON array of paths: %v", err)}
	}
	if len(repos) == 0 {
		return nil, &ValidationError{Field: ConfigKeyRepos, Message: "must name at least one repository when set"}
	}
	seen := make(map[string]bool, len(repos))
	for _, r := range repos {
		if r == "" || !filepath.IsAbs(r) || filepath.Clean(r) != r {
			return nil, &ValidationError{Field: ConfigKeyRepos, Message: fmt.Sprintf("repository path %q must be absolute and clean", r)}
		}
		if seen[r] {
			return nil, &ValidationError{Field: ConfigKeyRepos, Message: fmt.Sprintf("duplicate repository path %q", r)}
		}
		seen[r] = true
	}
	slices.Sort(repos)
	return repos, nil
}

// ParsePinFile parses one pin file's bytes and returns the exact tool
// versions it pins. A file that pins nothing returns no pins and no error.
func ParsePinFile(name string, data []byte) ([]RepoPin, error) {
	raws, err := parsePinFile(name, data)
	if err != nil {
		return nil, pinFileError("", name, err)
	}
	out := make([]RepoPin, 0, len(raws))
	for _, r := range raws {
		out = append(out, RepoPin{Tool: r.tool, Version: r.version, Files: []string{name}})
	}
	return out, nil
}

func parsePinFile(name string, data []byte) ([]rawPin, error) {
	switch name {
	case PinFileGoMod:
		return parseGoMod(data)
	case PinFileRustToolchain:
		return parseRustToolchainLegacy(data)
	case PinFileRustToolchainTOML:
		return parseRustToolchainTOML(data)
	case PinFileNvmrc, PinFileNodeVersion:
		return parseNodeVersionFile(data)
	case PinFileToolVersions:
		return parseToolVersions(data)
	case PinFileMiseTOML, PinFileDotMiseTOML:
		return parseMiseTOML(data)
	default:
		return nil, invalidPin("", "", "unknown pin file")
	}
}

// exactVersion validates an exact X.Y.Z version for tool.
func exactVersion(tool, version string) (rawPin, error) {
	if !exactSemVerPattern.MatchString(version) {
		return rawPin{}, invalidPin(tool, version, "not an exact X.Y.Z version")
	}
	return rawPin{tool: tool, version: version}, nil
}

func parseGoMod(data []byte) ([]rawPin, error) {
	// modfile.Parse, not ParseLax: ParseLax skips the toolchain directive.
	f, err := modfile.Parse(PinFileGoMod, data, nil)
	if err != nil {
		return nil, &pinParseError{tool: ToolGo, reason: fmt.Sprintf("cannot parse: %v", err), err: ErrRepoPinInvalid}
	}
	goLine := ""
	if f.Go != nil {
		goLine = f.Go.Version
	}
	if f.Toolchain != nil {
		name := f.Toolchain.Name
		ver, ok := strings.CutPrefix(name, "go")
		if !ok {
			return nil, invalidPin(ToolGo, name, "toolchain directive must name goX.Y.Z")
		}
		pin, err := exactVersion(ToolGo, ver)
		if err != nil {
			return nil, err
		}
		if goLine != "" && !semver.IsValid("v"+goLine) {
			return nil, invalidPin(ToolGo, goLine, "go directive cannot be compared with the toolchain version")
		}
		if goLine != "" && semver.Compare("v"+ver, "v"+goLine) < 0 {
			return nil, &pinParseError{
				tool: ToolGo, version: ver,
				reason: fmt.Sprintf("toolchain go%s is older than the go %s directive", ver, goLine),
				err:    ErrRepoPinConflict,
			}
		}
		return []rawPin{pin}, nil
	}
	if goLine == "" {
		return nil, nil
	}
	pin, err := exactVersion(ToolGo, goLine)
	if err != nil {
		return nil, err
	}
	return []rawPin{pin}, nil
}

// pinLines returns the non-empty lines of data with # comments removed.
func pinLines(data []byte) []string {
	var out []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

type rustToolchainFile struct {
	Toolchain struct {
		Channel string `toml:"channel"`
	} `toml:"toolchain"`
}

func parseRustToolchainTOML(data []byte) ([]rawPin, error) {
	var f rustToolchainFile
	if _, err := toml.Decode(string(data), &f); err != nil {
		return nil, &pinParseError{tool: ToolRust, reason: fmt.Sprintf("cannot parse TOML: %v", err), err: ErrRepoPinInvalid}
	}
	if f.Toolchain.Channel == "" {
		return nil, invalidPin(ToolRust, "", "[toolchain] channel is missing")
	}
	pin, err := exactVersion(ToolRust, f.Toolchain.Channel)
	if err != nil {
		return nil, err
	}
	return []rawPin{pin}, nil
}

func parseRustToolchainLegacy(data []byte) ([]rawPin, error) {
	if strings.Contains(string(data), "[toolchain]") {
		return parseRustToolchainTOML(data)
	}
	lines := pinLines(data)
	switch len(lines) {
	case 0:
		return nil, invalidPin(ToolRust, "", "file is empty")
	case 1:
		pin, err := exactVersion(ToolRust, lines[0])
		if err != nil {
			return nil, err
		}
		return []rawPin{pin}, nil
	default:
		return nil, invalidPin(ToolRust, "", "expected one channel line")
	}
}

func parseNodeVersionFile(data []byte) ([]rawPin, error) {
	lines := pinLines(data)
	switch len(lines) {
	case 0:
		return nil, invalidPin(ToolNode, "", "file is empty")
	case 1:
		pin, err := exactVersion(ToolNode, strings.TrimPrefix(lines[0], "v"))
		if err != nil {
			return nil, err
		}
		return []rawPin{pin}, nil
	default:
		return nil, invalidPin(ToolNode, "", "expected one version line")
	}
}

func canonicalTool(name string) (string, error) {
	tool, ok := toolAliases[name]
	if !ok {
		return "", &pinParseError{tool: name, reason: "unsupported tool; supported tools are go, node, rust and python", err: ErrRepoPinUnsupported}
	}
	return tool, nil
}

// singleExactVersion validates every version a pin file names for tool and
// requires them to agree: the unit installs and activates exactly one
// version per tool, so a fallback list with a second version is a conflict.
func singleExactVersion(tool string, versions []string) (rawPin, error) {
	if len(versions) == 0 {
		return rawPin{}, invalidPin(tool, "", "names no version")
	}
	var first rawPin
	for i, v := range versions {
		pin, err := exactVersion(tool, v)
		if err != nil {
			return rawPin{}, err
		}
		if i == 0 {
			first = pin
			continue
		}
		if pin.version != first.version {
			return rawPin{}, &pinParseError{
				tool: tool, version: pin.version,
				reason: fmt.Sprintf("names more than one version (%q and %q); pin exactly one", first.version, pin.version),
				err:    ErrRepoPinConflict,
			}
		}
	}
	return first, nil
}

// addRawPin appends pin unless the file already pins its tool: the same
// version is a harmless repeat, a different one is a conflict.
func addRawPin(out []rawPin, pin rawPin) ([]rawPin, error) {
	for _, cur := range out {
		if cur.tool != pin.tool {
			continue
		}
		if cur.version != pin.version {
			return nil, &pinParseError{
				tool: pin.tool, version: pin.version,
				reason: fmt.Sprintf("pins the tool twice, as %q and %q", cur.version, pin.version),
				err:    ErrRepoPinConflict,
			}
		}
		return out, nil
	}
	return append(out, pin), nil
}

func parseToolVersions(data []byte) ([]rawPin, error) {
	var out []rawPin
	for _, line := range pinLines(data) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, invalidPin(fields[0], "", "line names a tool without a version")
		}
		tool, err := canonicalTool(fields[0])
		if err != nil {
			return nil, err
		}
		pin, err := singleExactVersion(tool, fields[1:])
		if err != nil {
			return nil, err
		}
		if out, err = addRawPin(out, pin); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type miseFile struct {
	Tools map[string]any `toml:"tools"`
}

func parseMiseTOML(data []byte) ([]rawPin, error) {
	var f miseFile
	if _, err := toml.Decode(string(data), &f); err != nil {
		return nil, &pinParseError{reason: fmt.Sprintf("cannot parse TOML: %v", err), err: ErrRepoPinInvalid}
	}
	names := make([]string, 0, len(f.Tools))
	for name := range f.Tools {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]rawPin, 0, len(names))
	for _, name := range names {
		tool, err := canonicalTool(name)
		if err != nil {
			return nil, err
		}
		vers, err := miseToolVersions(tool, f.Tools[name])
		if err != nil {
			return nil, err
		}
		pin, err := singleExactVersion(tool, vers)
		if err != nil {
			return nil, err
		}
		if out, err = addRawPin(out, pin); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// miseToolVersions reads every version in a mise.toml tool value: a version
// string, a non-empty list of version strings or tables, or a table with a
// version key. Any other shape is invalid.
func miseToolVersions(tool string, v any) ([]string, error) {
	switch val := v.(type) {
	case string:
		return []string{val}, nil
	case []any:
		if len(val) == 0 {
			break
		}
		out := make([]string, 0, len(val))
		for _, item := range val {
			switch it := item.(type) {
			case string:
				out = append(out, it)
			case map[string]any:
				vers, err := miseToolVersions(tool, it)
				if err != nil {
					return nil, err
				}
				out = append(out, vers...)
			default:
				return nil, invalidPin(tool, "", "every list entry must be a version string or a table with a version key")
			}
		}
		return out, nil
	case map[string]any:
		if s, ok := val["version"].(string); ok {
			return []string{s}, nil
		}
	}
	return nil, invalidPin(tool, "", "tool value must be a version string, a list of versions or a table with a version key")
}

// DiscoverRepoPins reads every pin file in each repository without changing
// anything, and returns one pin per repository and tool. It fails closed on a
// missing repository, an unreadable, unparseable or inexact pin, an
// unsupported tool, or two pin files in one repository naming different
// versions of the same tool.
func DiscoverRepoPins(ctx context.Context, host Host, repos []string) ([]RepoPin, error) {
	var out []RepoPin
	for _, repo := range repos {
		pins, err := discoverRepo(ctx, host, repo)
		if err != nil {
			return nil, err
		}
		out = append(out, pins...)
	}
	return out, nil
}

func discoverRepo(ctx context.Context, host Host, repo string) ([]RepoPin, error) {
	st, err := host.ReadFile(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("read repository %s: %w", repo, err)
	}
	if !st.Exists || st.Symlink || st.Regular {
		return nil, &RepoPinError{Repo: repo, Reason: "repository is missing, a link or not a directory", Err: ErrInvalidConfig}
	}
	byTool := map[string]*RepoPin{}
	var tools []string
	for _, name := range pinFileOrder {
		path := filepath.Join(repo, name)
		fst, err := host.ReadFile(ctx, path)
		if errors.Is(err, ErrFileTooLarge) {
			return nil, &RepoPinError{Repo: repo, File: name, Reason: msgPinFileTooLarge, Err: errors.Join(ErrRepoPinInvalid, err)}
		}
		if err != nil {
			return nil, fmt.Errorf("read pin file %s: %w", path, err)
		}
		if !fst.Exists {
			continue
		}
		if fst.Symlink || !fst.Regular {
			return nil, &RepoPinError{Repo: repo, File: name, Reason: "pin file is a link or not a regular file", Err: ErrRepoPinInvalid}
		}
		if len(fst.Data) > maxPinFileBytes {
			return nil, &RepoPinError{Repo: repo, File: name, Reason: msgPinFileTooLarge, Err: ErrRepoPinInvalid}
		}
		raws, err := parsePinFile(name, fst.Data)
		if err != nil {
			return nil, pinFileError(repo, name, err)
		}
		for _, r := range raws {
			cur, ok := byTool[r.tool]
			if !ok {
				byTool[r.tool] = &RepoPin{Repo: repo, Tool: r.tool, Version: r.version, Files: []string{name}}
				tools = append(tools, r.tool)
				continue
			}
			if cur.Version != r.version {
				return nil, &RepoPinError{
					Repo: repo, File: name, Tool: r.tool, Version: r.version,
					Reason: fmt.Sprintf("conflicts with version %q pinned in %s", cur.Version, strings.Join(cur.Files, ", ")),
					Err:    ErrRepoPinConflict,
				}
			}
			if !slices.Contains(cur.Files, name) {
				cur.Files = append(cur.Files, name)
			}
		}
	}
	slices.Sort(tools)
	out := make([]RepoPin, 0, len(tools))
	for _, t := range tools {
		out = append(out, *byTool[t])
	}
	return out, nil
}

// pinFileError turns a parse failure in one pin file into a RepoPinError.
func pinFileError(repo, name string, err error) error {
	var pe *pinParseError
	if errors.As(err, &pe) {
		return &RepoPinError{Repo: repo, File: name, Tool: pe.tool, Version: pe.version, Reason: pe.reason, Err: pe.err}
	}
	return &RepoPinError{Repo: repo, File: name, Reason: "cannot parse", Err: errors.Join(ErrRepoPinInvalid, err)}
}

// ToolInstall is one distinct tool version the repository pins require.
type ToolInstall struct {
	Tool    string
	Version string
}

// Spec returns the mise tool@version argument.
func (t ToolInstall) Spec() string { return t.Tool + "@" + t.Version }

// distinctInstalls returns the sorted distinct tool versions in pins.
func distinctInstalls(pins []RepoPin) []ToolInstall {
	seen := map[ToolInstall]bool{}
	var out []ToolInstall
	for _, p := range pins {
		ti := ToolInstall{Tool: p.Tool, Version: p.Version}
		if !seen[ti] {
			seen[ti] = true
			out = append(out, ti)
		}
	}
	slices.SortFunc(out, func(a, b ToolInstall) int { return strings.Compare(a.Spec(), b.Spec()) })
	return out
}

// idiomaticTools returns the sorted tools whose pins come from a file mise
// reads only when idiomatic_version_file_enable_tools lists the tool.
func idiomaticTools(pins []RepoPin) []string {
	var out []string
	for _, p := range pins {
		for _, f := range p.Files {
			if idiomaticPinFiles[f] && !slices.Contains(out, p.Tool) {
				out = append(out, p.Tool)
			}
		}
	}
	slices.Sort(out)
	return out
}

// firstPinFor returns the first repository pin for ti, for diagnostics.
func firstPinFor(pins []RepoPin, ti ToolInstall) RepoPin {
	for _, p := range pins {
		if p.Tool == ti.Tool && p.Version == ti.Version {
			return p
		}
	}
	return RepoPin{Tool: ti.Tool, Version: ti.Version}
}

func equalRepoPins(a, b []RepoPin) bool {
	return slices.EqualFunc(a, b, func(x, y RepoPin) bool {
		return x.Repo == y.Repo && x.Tool == y.Tool && x.Version == y.Version && slices.Equal(x.Files, y.Files)
	})
}
