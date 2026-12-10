package packages

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys for the packages unit.
const (
	ConfigKeyPinsJSON contract.ConfigKey = "packages.pins_json"
)

// Platform names and managed file names.
const (
	OSLinux = "linux"
	OSMacOS = "macos"

	DefaultStateDir    = "/var/lib/agent-workstation-kit"
	DefaultAPTPrefsDir = "/etc/apt/preferences.d"
	DefaultSystemdDir  = "/etc/systemd/system"

	APTPinsFilename       = "90-agent-workstation-kit-pins"
	GuardManifestFilename = "packages-s5-guards.json"
)

// PackageKind identifies how a package is installed.
type PackageKind string

// Supported package kinds.
const (
	KindAPT         PackageKind = "apt"
	KindBrewFormula PackageKind = "brew-formula"
	KindBrewCask    PackageKind = "brew-cask"
)

// Valid reports whether k is a supported PackageKind.
func (k PackageKind) Valid() bool {
	return k == KindAPT || k == KindBrewFormula || k == KindBrewCask
}

// PackageSpec defines one exact-pinned OS package.
type PackageSpec struct {
	Name    string      `json:"name"`
	Version string      `json:"version"`
	Kind    PackageKind `json:"kind"`
}

// GuardManifest is the durable JSON record of pinned packages and S5-guarded
// systemd services written during Apply.
type GuardManifest struct {
	OS              string        `json:"os"`
	Packages        []PackageSpec `json:"packages"`
	S5MaskedUnits   []string      `json:"s5_masked_units"`
	ReleaseBoundary string        `json:"release_boundary"`
}

var (
	pkgNamePattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9.+@_-]{0,63}$`)
	exactPinPattern   = regexp.MustCompile(`^[0-9][0-9A-Za-z.+:~_-]{0,63}$`)
	movingTagKeywords = map[string]bool{
		"latest": true,
		"stable": true,
		"lts":    true,
		"any":    true,
	}
)

const (
	pkgGit           = "git"
	pkgJQ            = "jq"
	pkgNoMachine     = "nomachine"
	pkgOpenSSHServer = "openssh-server"
)

// DefaultLinuxPackages returns the pinned Ubuntu baseline packages including
// openssh-server and nomachine (whose daemons stay masked until S5).
func DefaultLinuxPackages() []PackageSpec {
	return []PackageSpec{
		{Name: "curl", Version: "8.5.0-2ubuntu10.6", Kind: KindAPT},
		{Name: pkgGit, Version: "1:2.43.0-1ubuntu7.2", Kind: KindAPT},
		{Name: pkgJQ, Version: "1.7.1-3build1", Kind: KindAPT},
		{Name: pkgNoMachine, Version: "8.16.1-1", Kind: KindAPT},
		{Name: pkgOpenSSHServer, Version: "1:9.6p1-3ubuntu13.9", Kind: KindAPT},
		{Name: "ufw", Version: "0.36.2-6", Kind: KindAPT},
		{Name: "zsh", Version: "5.9-6ubuntu2", Kind: KindAPT},
	}
}

// DefaultMacOSPackages returns the pinned macOS Homebrew baseline packages.
func DefaultMacOSPackages() []PackageSpec {
	return []PackageSpec{
		{Name: pkgGit, Version: "2.49.0", Kind: KindBrewFormula},
		{Name: pkgJQ, Version: "1.7.1", Kind: KindBrewFormula},
		{Name: "mise", Version: "2026.8.0", Kind: KindBrewFormula},
		{Name: "tmux", Version: "3.5a", Kind: KindBrewFormula},
	}
}

// ValidateExactPin rejects empty, wildcard, moving-tag, or metacharacter
// package version pins (EPC-013 AC-1).
func ValidateExactPin(ver string) error {
	trimmed := strings.TrimSpace(ver)
	if trimmed == "" || trimmed != ver || strings.ContainsAny(ver, "*?[]{} \t\n\r;|&$`") {
		return fmt.Errorf("%w: version %q must be an exact non-wildcard pin", ErrPinUnavailable, ver)
	}
	if movingTagKeywords[strings.ToLower(ver)] || !exactPinPattern.MatchString(ver) {
		return fmt.Errorf("%w: version %q must be an exact pinned version", ErrPinUnavailable, ver)
	}
	return nil
}

// ValidatePackageSpecs validates every package spec for osName.
func ValidatePackageSpecs(osName string, pkgs []PackageSpec) error {
	if osName != OSLinux && osName != OSMacOS {
		return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("unsupported os %q", osName)}
	}
	if len(pkgs) == 0 {
		return &ValidationError{Field: ConfigKeyPinsJSON, Message: "at least one pinned package is required"}
	}
	seen := make(map[string]bool, len(pkgs))
	for _, p := range pkgs {
		if !pkgNamePattern.MatchString(p.Name) {
			return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("invalid package name %q", p.Name)}
		}
		if !p.Kind.Valid() {
			return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("invalid package kind %q for %s", p.Kind, p.Name)}
		}
		if osName == OSLinux && p.Kind != KindAPT {
			return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("linux package %s must use kind %q", p.Name, KindAPT)}
		}
		if osName == OSMacOS && p.Kind == KindAPT {
			return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("macos package %s cannot use kind %q", p.Name, KindAPT)}
		}
		key := string(p.Kind) + ":" + p.Name
		if seen[key] {
			return &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("duplicate package pin %s", key)}
		}
		seen[key] = true
		if err := ValidateExactPin(p.Version); err != nil {
			return fmt.Errorf("package %s: %w", p.Name, err)
		}
	}
	return nil
}

// ParsePackageSpecs parses optional packages.pins_json or returns the OS defaults.
func ParsePackageSpecs(osName string, cfg map[contract.ConfigKey]string) ([]PackageSpec, error) {
	raw, ok := cfg[ConfigKeyPinsJSON]
	if !ok {
		var defaults []PackageSpec
		switch osName {
		case OSLinux:
			defaults = DefaultLinuxPackages()
		case OSMacOS:
			defaults = DefaultMacOSPackages()
		default:
			return nil, &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("unsupported os %q", osName)}
		}
		return defaults, ValidatePackageSpecs(osName, defaults)
	}
	if strings.TrimSpace(raw) == "" {
		return nil, &ValidationError{Field: ConfigKeyPinsJSON, Message: "must not be empty when set"}
	}
	var pkgs []PackageSpec
	if err := json.Unmarshal([]byte(raw), &pkgs); err != nil {
		return nil, &ValidationError{Field: ConfigKeyPinsJSON, Message: fmt.Sprintf("invalid JSON: %v", err)}
	}
	if err := ValidatePackageSpecs(osName, pkgs); err != nil {
		return nil, err
	}
	return pkgs, nil
}

// S5GuardedServices returns the Linux systemd units that MUST be masked before
// package installation and kept masked until S5 (EPC-013 AC-2):
//   - openssh-server -> ssh.service, ssh.socket (released by firewall+ssh in S5)
//   - nomachine      -> nxserver.service (released by remote-desktop after s5-disarm)
func S5GuardedServices(osName string, pkgs []PackageSpec) []string {
	if osName != OSLinux {
		return []string{}
	}
	set := map[string]bool{}
	for _, p := range pkgs {
		switch p.Name {
		case pkgOpenSSHServer:
			set["ssh.service"] = true
			set["ssh.socket"] = true
		case pkgNoMachine:
			set["nxserver.service"] = true
		}
	}
	out := make([]string, 0, len(set))
	for unit := range set {
		out = append(out, unit)
	}
	slices.Sort(out)
	return out
}

func sortedSpecs(pkgs []PackageSpec) []PackageSpec {
	out := slices.Clone(pkgs)
	slices.SortFunc(out, func(a, b PackageSpec) int {
		if c := strings.Compare(string(a.Kind), string(b.Kind)); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// RenderAPTPinFile renders deterministic APT preferences pinning exact versions.
func RenderAPTPinFile(pkgs []PackageSpec) ([]byte, error) {
	if err := ValidatePackageSpecs(OSLinux, pkgs); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (packages unit, EPC-013).\n")
	for _, p := range sortedSpecs(pkgs) {
		b.WriteString("\nPackage: " + p.Name + "\n")
		b.WriteString("Pin: version " + p.Version + "\n")
		b.WriteString("Pin-Priority: 1001\n")
	}
	return []byte(b.String()), nil
}

// RenderGuardManifest renders the deterministic JSON manifest recording pinned
// packages and S5-masked systemd units.
func RenderGuardManifest(osName string, pkgs []PackageSpec, masked []string) ([]byte, error) {
	if err := ValidatePackageSpecs(osName, pkgs); err != nil {
		return nil, err
	}
	m := GuardManifest{
		OS:              osName,
		Packages:        sortedSpecs(pkgs),
		S5MaskedUnits:   slices.Clone(masked),
		ReleaseBoundary: "ssh released in S5 firewall+ssh transaction; nomachine released by remote-desktop after s5-disarm",
	}
	if m.S5MaskedUnits == nil {
		m.S5MaskedUnits = []string{}
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal guard manifest: %w", err)
	}
	return append(raw, '\n'), nil
}
