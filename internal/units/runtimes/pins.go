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
	exactSemVerPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)
	sha256HexPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	releaseAgePattern  = regexp.MustCompile(`^[1-9][0-9]*[dhm]$`)
	allowedPlatforms   = map[string]bool{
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
// Digests for Node.js v22.16.0 come verbatim from the official upstream
// https://nodejs.org/dist/v22.16.0/SHASUMS256.txt; additional runtimes
// (python, bun, pnpm) are supplied via runtimes.pins_json once their
// per-platform upstream SHA-256 digests are pinned.
func DefaultPinSet() PinSet {
	return PinSet{
		MinMiseVersion:    DefaultMiseMinVer,
		MinimumReleaseAge: DefaultReleaseAge,
		Pins: []RuntimePin{
			{
				Name:    "node",
				Version: "22.16.0",
				Platforms: []PlatformArtifact{
					{
						Platform: PlatformLinuxARM64,
						URL:      "https://nodejs.org/dist/v22.16.0/node-v22.16.0-linux-arm64.tar.xz",
						SHA256:   "d4c3d8b6862208f0e0d6e20726a8dc5fb019cba8333c72dfd97b34ceed8d22a4",
					},
					{
						Platform: PlatformLinuxX64,
						URL:      "https://nodejs.org/dist/v22.16.0/node-v22.16.0-linux-x64.tar.xz",
						SHA256:   "030da05e79e596a7076894d8fefac3821d25f0e164bb01edf0302f49b7dafcd0",
					},
					{
						Platform: PlatformMacOSARM64,
						URL:      "https://nodejs.org/dist/v22.16.0/node-v22.16.0-darwin-arm64.tar.xz",
						SHA256:   "838d400f7e66c804e5d11e2ecb61d6e9e878611146baff69d6a2def3cc23f4ac",
					},
					{
						Platform: PlatformMacOSX64,
						URL:      "https://nodejs.org/dist/v22.16.0/node-v22.16.0-darwin-x64.tar.xz",
						SHA256:   "a60e5a543fab5e5105525948c596d4974c617f39606cef76eb94c3bf1df9a06c",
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
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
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
		return PinSet{}, false, &ValidationError{Field: ConfigKeyPinsJSON, Message: "must not be empty when set"}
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
	if err := ValidatePinSet(ps); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (runtimes unit, EPC-013).\n")
	b.WriteString("min_version = \"" + ps.MinMiseVersion + "\"\n\n")
	b.WriteString("[settings]\n")
	b.WriteString("lockfile = true\n")
	b.WriteString("minimum_release_age = \"" + ps.MinimumReleaseAge + "\"\n\n")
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
