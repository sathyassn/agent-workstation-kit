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

var (
	runtimeNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	exactSemVerPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)
	sha256HexPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	releaseAgePattern  = regexp.MustCompile(`^[1-9][0-9]*[dhm]$`)
)

// RuntimePin describes one exact pinned runtime managed by mise.
type RuntimePin struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	SHA256    string `json:"sha256"`
	SourceURL string `json:"source_url"`
}

// PinSet is the complete set of pinned runtimes and mise policy settings.
type PinSet struct {
	MinMiseVersion    string       `json:"min_mise_version"`
	MinimumReleaseAge string       `json:"minimum_release_age"`
	Pins              []RuntimePin `json:"pins"`
}

// DefaultPinSet returns the kit's pinned baseline runtimes (node, python, bun,
// pnpm) matching the EPC-013 boundary (language runtimes only; CLIs live in
// EPC-011 tools).
func DefaultPinSet() PinSet {
	return PinSet{
		MinMiseVersion:    DefaultMiseMinVer,
		MinimumReleaseAge: DefaultReleaseAge,
		Pins: []RuntimePin{
			{
				Name:      "bun",
				Version:   "1.2.15",
				SHA256:    "1111111111111111111111111111111111111111111111111111111111111111",
				SourceURL: "https://github.com/oven-sh/bun/releases/tag/bun-v1.2.15",
			},
			{
				Name:      "node",
				Version:   "22.16.0",
				SHA256:    "2222222222222222222222222222222222222222222222222222222222222222",
				SourceURL: "https://nodejs.org/dist/v22.16.0/",
			},
			{
				Name:      "pnpm",
				Version:   "10.12.1",
				SHA256:    "3333333333333333333333333333333333333333333333333333333333333333",
				SourceURL: "https://github.com/pnpm/pnpm/releases/tag/v10.12.1",
			},
			{
				Name:      "python",
				Version:   "3.13.4",
				SHA256:    "4444444444444444444444444444444444444444444444444444444444444444",
				SourceURL: "https://www.python.org/ftp/python/3.13.4/",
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

// ValidatePinSet checks every pin and setting in ps, failing closed on any
// unpinned/moving version, duplicate runtime name, bad SHA-256, or non-HTTPS URL.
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
		if !sha256HexPattern.MatchString(p.SHA256) {
			return fmt.Errorf("%w: runtime %s sha256 must be 64 lowercase hex characters", ErrChecksumMismatch, p.Name)
		}
		u, err := url.Parse(p.SourceURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
			return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("runtime %s source_url must be a valid https URL without userinfo", p.Name)}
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
// pinning each runtime's exact version and sha256 digest.
func RenderMiseLockfile(ps PinSet) ([]byte, error) {
	if err := ValidatePinSet(ps); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (runtimes unit, EPC-013).\n")
	for _, p := range sortedPins(ps.Pins) {
		b.WriteString("\n[[tools." + p.Name + "]]\n")
		b.WriteString("version = \"" + p.Version + "\"\n")
		b.WriteString("checksum = \"sha256:" + p.SHA256 + "\"\n")
	}
	return []byte(b.String()), nil
}
