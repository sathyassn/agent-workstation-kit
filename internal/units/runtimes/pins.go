package runtimes

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys for the runtimes unit.
const (
	ConfigKeyPinsJSON contract.ConfigKey = "runtimes.pins_json"
)

// Managed mise file paths relative to $HOME.
const (
	MiseConfigRelPath   = ".config/mise/config.toml"
	MiseLockfileRelPath = ".config/mise/mise.lock"
	DefaultMiseMinVer   = "2026.8.0"
	DefaultReleaseAge   = "7d"
)

// Supported Mise lockfile platform identifiers.
const (
	PlatformLinuxX64   = "linux-x64"
	PlatformLinuxARM64 = "linux-arm64"
	PlatformMacOSX64   = "macos-x64"
	PlatformMacOSARM64 = "macos-arm64"
)

var (
	runtimeNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	// exactSemVerPattern is SemVer 2.0.0 without build metadata: an optional
	// prerelease is one or more dot-separated identifiers, each non-empty,
	// and a numeric identifier has no leading zero.
	exactSemVerPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)` +
		`(-(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?$`)
	sha256HexPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	releaseAgePattern = regexp.MustCompile(`^[1-9][0-9]*[dhm]$`)
	allowedPlatforms  = map[string]bool{
		PlatformLinuxX64:   true,
		PlatformLinuxARM64: true,
		PlatformMacOSX64:   true,
		PlatformMacOSARM64: true,
	}
)

// PlatformArtifact pins one platform-specific downloadable runtime archive
// in Mise 2026.8.0 lockfile format ([tools.<name>.platforms.<os-arch>]).
type PlatformArtifact struct {
	Platform string `json:"platform"`
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
}

// RuntimePin describes one exact pinned runtime managed by mise.
type RuntimePin struct {
	Name      string             `json:"name"`
	Version   string             `json:"version"`
	Platforms []PlatformArtifact `json:"platforms"`
}

// PinSet is the complete set of pinned runtimes and mise policy settings.
type PinSet struct {
	MinMiseVersion    string       `json:"min_mise_version"`
	MinimumReleaseAge string       `json:"minimum_release_age"`
	Pins              []RuntimePin `json:"pins"`
}

// DefaultPinSet returns the kit's verified baseline runtime pin set.
// Digests for Node.js v24.18.0 come verbatim from the official upstream
// https://nodejs.org/dist/v24.18.0/SHASUMS256.txt; additional runtimes
// (python, bun, pnpm) are supplied via runtimes.pins_json once their
// per-platform upstream SHA-256 digests are pinned.
func DefaultPinSet() PinSet {
	return PinSet{
		MinMiseVersion:    DefaultMiseMinVer,
		MinimumReleaseAge: DefaultReleaseAge,
		Pins: []RuntimePin{
			{
				Name:    ToolNode,
				Version: "24.18.0",
				Platforms: []PlatformArtifact{
					{
						Platform: PlatformLinuxARM64,
						URL:      "https://nodejs.org/dist/v24.18.0/node-v24.18.0-linux-arm64.tar.gz",
						SHA256:   "6b4484c2190274175df9aa8f28e2d758a819cb1c1fe6ab481e2f95b463ab8508",
					},
					{
						Platform: PlatformLinuxX64,
						URL:      "https://nodejs.org/dist/v24.18.0/node-v24.18.0-linux-x64.tar.gz",
						SHA256:   "783130984963db7ba9cbd01089eaf2c2efb055c7c1693c943174b967b3050cb8",
					},
					{
						Platform: PlatformMacOSARM64,
						URL:      "https://nodejs.org/dist/v24.18.0/node-v24.18.0-darwin-arm64.tar.gz",
						SHA256:   "e1a97e14c99c803e96c7339403282ea05a499c32f8d83defe9ef5ec66f979ed1",
					},
					{
						Platform: PlatformMacOSX64,
						URL:      "https://nodejs.org/dist/v24.18.0/node-v24.18.0-darwin-x64.tar.gz",
						SHA256:   "dfd0dbd3e721503434df7b7205e719f61b3a3a31b2bcf9729b8b91fea240f080",
					},
				},
			},
		},
	}
}

// ValidateExactSemVer requires a strict X.Y.Z (optional prerelease) version
// with no leading zeroes, no "v" prefix, and no moving tags ("latest", "lts").
func ValidateExactSemVer(ver string) error {
	if !exactSemVerPattern.MatchString(ver) {
		return fmt.Errorf("%w: version %q must be an exact X.Y.Z semver pin", ErrPinUnavailable, ver)
	}
	return nil
}

// ValidatePinSet checks every pin, platform artefact, and setting in ps,
// failing closed on any moving version, duplicate name/platform, bad SHA-256,
// or non-HTTPS URL.
func ValidatePinSet(ps PinSet) error {
	if err := ValidateExactSemVer(ps.MinMiseVersion); err != nil {
		return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("min_mise_version %q is not exact semver", ps.MinMiseVersion)}
	}
	if !releaseAgePattern.MatchString(ps.MinimumReleaseAge) {
		return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("minimum_release_age %q must match <n>[d|h|m]", ps.MinimumReleaseAge)}
	}
	if len(ps.Pins) == 0 {
		return &ValidationError{Field: ConfigKeyPinsJSON, Message: "at least one runtime pin is required"}
	}
	seen := make(map[string]bool, len(ps.Pins))
	for _, p := range ps.Pins {
		if !runtimeNamePattern.MatchString(p.Name) {
			return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("invalid runtime name %q", p.Name)}
		}
		if seen[p.Name] {
			return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("duplicate runtime pin %q", p.Name)}
		}
		seen[p.Name] = true
		if err := ValidateExactSemVer(p.Version); err != nil {
			return fmt.Errorf("runtime %s: %w", p.Name, err)
		}
		if len(p.Platforms) == 0 {
			return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("runtime %s must declare at least one platform artefact", p.Name)}
		}
		seenPlat := make(map[string]bool, len(p.Platforms))
		for _, a := range p.Platforms {
			if !allowedPlatforms[a.Platform] {
				return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("runtime %s unsupported platform %q", p.Name, a.Platform)}
			}
			if seenPlat[a.Platform] {
				return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("runtime %s duplicate platform %q", p.Name, a.Platform)}
			}
			seenPlat[a.Platform] = true
			if !sha256HexPattern.MatchString(a.SHA256) {
				return fmt.Errorf("%w: runtime %s (%s) sha256 must be 64 lowercase hex characters", ErrChecksumMismatch, p.Name, a.Platform)
			}
			u, err := url.Parse(a.URL)
			if err != nil || u.Scheme != schemeHTTPS || u.Hostname() == "" || u.User != nil {
				return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("runtime %s (%s) url must be a valid https URL without userinfo", p.Name, a.Platform)}
			}
		}
	}
	return nil
}

// ParsePinSet parses optional runtimes.pins_json overrides or returns
// DefaultPinSet when unset, always validating the resulting PinSet.
func ParsePinSet(cfg map[contract.ConfigKey]string) (PinSet, bool, error) {
	raw, ok := cfg[ConfigKeyPinsJSON]
	if !ok {
		ps := DefaultPinSet()
		return ps, false, ValidatePinSet(ps)
	}
	if strings.TrimSpace(raw) == "" {
		return PinSet{}, false, &ValidationError{Field: ConfigKeyPinsJSON, Message: msgEmptyWhenSet}
	}
	var pins []RuntimePin
	if err := json.Unmarshal([]byte(raw), &pins); err != nil {
		return PinSet{}, false, &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("invalid JSON: %v", err)}
	}
	ps := PinSet{
		MinMiseVersion:    DefaultMiseMinVer,
		MinimumReleaseAge: DefaultReleaseAge,
		Pins:              pins,
	}
	if err := ValidatePinSet(ps); err != nil {
		return PinSet{}, false, err
	}
	return ps, true, nil
}

func sortedPins(pins []RuntimePin) []RuntimePin {
	out := slices.Clone(pins)
	slices.SortFunc(out, func(a, b RuntimePin) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func sortedArtifacts(arts []PlatformArtifact) []PlatformArtifact {
	out := slices.Clone(arts)
	slices.SortFunc(out, func(a, b PlatformArtifact) int {
		return strings.Compare(a.Platform, b.Platform)
	})
	return out
}

// RenderMiseConfig produces deterministic ~/.config/mise/config.toml bytes.
func RenderMiseConfig(ps PinSet) ([]byte, error) {
	return RenderMiseConfigWithRepoPins(ps, nil)
}

// RenderMiseConfigWithRepoPins produces the managed config.toml bytes and,
// when repository pins come from idiomatic files (go.mod, rust-toolchain,
// .nvmrc, .node-version), enables those tools in
// idiomatic_version_file_enable_tools so mise activates the pinned version
// inside each repository without any change to the repository.
func RenderMiseConfigWithRepoPins(ps PinSet, repoPins []RepoPin) ([]byte, error) {
	if err := ValidatePinSet(ps); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (runtimes unit, EPC-013).\n")
	b.WriteString("min_version = \"" + ps.MinMiseVersion + "\"\n\n")
	b.WriteString("[settings]\n")
	b.WriteString("lockfile = true\n")
	b.WriteString("minimum_release_age = \"" + ps.MinimumReleaseAge + "\"\n")
	if tools := idiomaticTools(repoPins); len(tools) > 0 {
		b.WriteString("idiomatic_version_file_enable_tools = [\"" + strings.Join(tools, "\", \"") + "\"]\n")
	}
	b.WriteString("\n")
	b.WriteString("[tools]\n")
	for _, p := range sortedPins(ps.Pins) {
		b.WriteString(p.Name + " = \"" + p.Version + "\"\n")
	}
	return []byte(b.String()), nil
}

// RenderMiseLockfile produces deterministic ~/.config/mise/mise.lock bytes
// using Mise 2026.8.0's per-platform lockfile table format:
// [tools.<name>.platforms.<os-arch>] with url and sha256 checksum.
func RenderMiseLockfile(ps PinSet) ([]byte, error) {
	if err := ValidatePinSet(ps); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (runtimes unit, EPC-013).\n")
	b.WriteString("lockfile_version = 1\n")
	for _, p := range sortedPins(ps.Pins) {
		b.WriteString("\n[[tools." + p.Name + "]]\n")
		b.WriteString("version = \"" + p.Version + "\"\n")
		for _, a := range sortedArtifacts(p.Platforms) {
			b.WriteString("\n[tools." + p.Name + ".platforms." + a.Platform + "]\n")
			b.WriteString("url = \"" + a.URL + "\"\n")
			b.WriteString("checksum = \"sha256:" + a.SHA256 + "\"\n")
		}
	}
	return []byte(b.String()), nil
}
