package platform

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Supported GOOS identifiers.
const (
	Linux  = "linux"
	Darwin = "darwin"
)

const macOSIDPrefix = "macos-"

// ErrUnsupported reports a target outside the platform registry.
var ErrUnsupported = errors.New("unsupported platform")

// Target describes the selected supported release and architecture.
type Target struct {
	ID string `json:"id"`
	contract.PlatformFacts
}

// Support contains the approved architectures and evidence for a release.
type Support struct {
	ID            string
	OS            string
	Architectures []string
	SupportEnds   string `toml:"support_ends"`
	Evidence      string
}

// Registry is the set of platforms eligible for planning.
type Registry struct {
	SchemaVersion int       `toml:"schema_version"`
	Platforms     []Support `toml:"platform"`
}

// ReadRegistry decodes and validates the platform registry.
func ReadRegistry(data []byte) (Registry, error) {
	var reg Registry
	meta, err := toml.Decode(string(data), &reg)
	if err != nil {
		return Registry{}, fmt.Errorf("decode platform registry: %w", err)
	}
	if reg.SchemaVersion != 1 || len(meta.Undecoded()) != 0 || len(reg.Platforms) == 0 {
		return Registry{}, errors.New("invalid platform registry")
	}
	seen := make(map[string]bool, len(reg.Platforms))
	for _, row := range reg.Platforms {
		distro, version, ok := strings.Cut(row.ID, "-")
		supportedOS := (distro == "ubuntu" && row.OS == Linux) || (distro == "macos" && row.OS == Darwin)
		if !ok || version == "" || seen[row.ID] || row.Evidence == "" ||
			len(row.Architectures) == 0 || !supportedOS {
			return Registry{}, errors.New("invalid platform registry entry")
		}
		seen[row.ID] = true
	}
	return reg, nil
}

// Resolve admits only registry rows. Explicit previews use the first architecture
// in the row when the selector omits it, so cross-OS fixtures are reproducible.
func (r Registry) Resolve(ctx context.Context, selector string) (Target, error) {
	if err := ctx.Err(); err != nil {
		return Target{}, fmt.Errorf("resolve platform: %w", err)
	}
	var id, arch, hostOS string
	if selector != "" {
		id, arch, _ = strings.Cut(selector, "/")
		if strings.Contains(selector, "/") && arch == "" {
			return Target{}, fmt.Errorf("%w: missing preview architecture", ErrUnsupported)
		}
	} else {
		var err error
		id, err = hostID(ctx)
		if err != nil {
			return Target{}, err
		}
		arch, hostOS = runtime.GOARCH, runtime.GOOS
	}
	for _, row := range r.Platforms {
		if id != row.ID || (hostOS != "" && hostOS != row.OS) {
			continue
		}
		if arch == "" {
			arch = row.Architectures[0]
		}
		if !slices.Contains(row.Architectures, arch) {
			return Target{}, fmt.Errorf("%w: %s supports %s", ErrUnsupported, row.ID, strings.Join(row.Architectures, ", "))
		}
		_, version, _ := strings.Cut(row.ID, "-")
		return Target{ID: row.ID, PlatformFacts: contract.PlatformFacts{OS: row.OS, Arch: arch, OSVersion: version}}, nil
	}
	return Target{}, r.unsupported(id)
}

// unsupported suggests the closest release in the same OS family, or lists
// the available releases if the detected family has no registry row.
func (r Registry) unsupported(id string) error {
	family, version, _ := strings.Cut(id, "-")
	want, err := strconv.ParseFloat(version, 64)
	nearest := ""
	distance := 1e9
	var supported []string
	for _, row := range r.Platforms {
		supported = append(supported, row.ID)
		name, value, _ := strings.Cut(row.ID, "-")
		if name != family || err != nil {
			continue
		}
		n, parseErr := strconv.ParseFloat(value, 64)
		if parseErr == nil && (n-want)*(n-want) < distance {
			nearest, distance = row.ID, (n-want)*(n-want)
		}
	}
	if nearest != "" {
		return fmt.Errorf("%w: %s. Nearest listed release is %s", ErrUnsupported, id, nearest)
	}
	return fmt.Errorf("%w: %s. Listed releases are %s", ErrUnsupported, id, strings.Join(supported, ", "))
}

func hostID(ctx context.Context) (string, error) {
	switch runtime.GOOS {
	case Linux:
		data, err := os.ReadFile("/etc/os-release")
		if errors.Is(err, fs.ErrNotExist) {
			data, err = os.ReadFile("/usr/lib/os-release")
		}
		if err != nil {
			return "", fmt.Errorf("read OS release: %w", err)
		}
		return linuxID(string(data))
	case Darwin:
		release, err := macOSRelease(ctx)
		if err != nil {
			return "", err
		}
		major, _, _ := strings.Cut(release, ".")
		if _, err := strconv.Atoi(major); err != nil {
			return "", fmt.Errorf("%w: invalid macOS version", ErrUnsupported)
		}
		return macOSIDPrefix + major, nil
	default:
		return runtime.GOOS, nil
	}
}

// macOSRelease returns the full version, such as "27.2".
func macOSRelease(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "/usr/bin/sw_vers", "-productVersion").Output()
	if err != nil {
		return "", fmt.Errorf("read macOS version: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func linuxID(data string) (string, error) {
	fields := make(map[string]string, 2)
	for line := range strings.Lines(data) {
		key, val, _ := strings.Cut(strings.TrimSpace(line), "=")
		if key == "ID" || key == "VERSION_ID" {
			fields[key] = strings.Trim(val, `"'`)
		}
	}
	if fields["ID"] == "" || fields["VERSION_ID"] == "" {
		return "", fmt.Errorf("%w: missing OS release ID or version", ErrUnsupported)
	}
	return fields["ID"] + "-" + fields["VERSION_ID"], nil
}

// DetectFormFactor uses host facts only for a native plan. When chassis and
// battery information is unavailable, use the conservative portable defaults.
func DetectFormFactor(ctx context.Context) contract.FormFactor {
	switch runtime.GOOS {
	case Linux:
		entries, powerErr := os.ReadDir("/sys/class/power_supply")
		for _, entry := range entries {
			kind, err := os.ReadFile("/sys/class/power_supply/" + entry.Name() + "/type")
			if err == nil && strings.TrimSpace(string(kind)) == "Battery" {
				return contract.FormFactorPortable
			}
		}
		data, err := os.ReadFile("/sys/class/dmi/id/chassis_type")
		if err == nil && powerErr == nil {
			return linuxFormFactor(strings.TrimSpace(string(data)))
		}
	case Darwin:
		model, modelErr := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "hw.model").Output()
		power, powerErr := exec.CommandContext(ctx, "/usr/bin/pmset", "-g", "batt").Output()
		if strings.HasPrefix(string(model), "MacBook") || strings.Contains(string(power), "InternalBattery") {
			return contract.FormFactorPortable
		}
		if modelErr == nil && powerErr == nil {
			return contract.FormFactorFixed
		}
	}
	return contract.FormFactorPortable
}

func linuxFormFactor(chassis string) contract.FormFactor {
	switch chassis {
	case "3", "4", "5", "6", "7", "13", "15", "16", "17", "23", "24", "28", "29", "35", "36":
		return contract.FormFactorFixed
	default:
		return contract.FormFactorPortable
	}
}
