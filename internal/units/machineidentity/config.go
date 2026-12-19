package machineidentity

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Configuration keys and managed block ID for the machine-identity unit.
const (
	ConfigKeyHostname   contract.ConfigKey = "machine.hostname"
	ConfigKeyPrettyName contract.ConfigKey = "machine.pretty_name"
	ConfigKeyLocalName  contract.ConfigKey = "machine.bonjour_name"

	BlockID contract.BlockID = "wskit-machine-identity"
)

// Platform names, default hosts path, and managed block markers.
const (
	OSLinux = "linux"
	OSMacOS = "macos"

	DefaultHostsPath = "/etc/hosts"
	BlockBegin       = "# BEGIN wskit-machine-identity"
	BlockEnd         = "# END wskit-machine-identity"
)

var loopbackIPs = map[string]bool{
	"127.0.0.1": true,
	"127.0.1.1": true,
	"::1":       true,
}

// Config holds the validated machine-identity configuration.
type Config struct {
	Hostname   string
	PrettyName string
	LocalName  string
}

// ParseConfig validates machine.hostname, optional machine.pretty_name, and
// optional machine.bonjour_name (macOS Bonjour LocalHostName).
func ParseConfig(osName string, cfg map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	if osName != OSLinux && osName != OSMacOS {
		return Config{}, nil, &ValidationError{Field: ConfigKeyHostname, Message: fmt.Sprintf("unsupported os %q", osName)}
	}
	hostname := strings.TrimSpace(cfg[ConfigKeyHostname])
	if err := platform.ValidateHostnameStatic(hostname); err != nil {
		return Config{}, nil, &ValidationError{Field: ConfigKeyHostname, Message: err.Error()}
	}

	var nonDefaults []contract.ConfigKey
	pretty := hostname
	if rawPretty, ok := cfg[ConfigKeyPrettyName]; ok {
		trimmed := strings.TrimSpace(rawPretty)
		if trimmed == "" {
			return Config{}, nil, &ValidationError{Field: ConfigKeyPrettyName, Message: "must not be empty when set"}
		}
		if err := platform.ValidateHostnamePretty(trimmed); err != nil {
			return Config{}, nil, &ValidationError{Field: ConfigKeyPrettyName, Message: err.Error()}
		}
		pretty = trimmed
		if pretty != hostname {
			nonDefaults = append(nonDefaults, ConfigKeyPrettyName)
		}
	}

	localName := hostname
	if rawLocal, ok := cfg[ConfigKeyLocalName]; ok {
		trimmed := strings.TrimSpace(rawLocal)
		if err := platform.ValidateHostnameLabel(trimmed); err != nil {
			return Config{}, nil, &ValidationError{Field: ConfigKeyLocalName, Message: err.Error()}
		}
		localName = trimmed
		if localName != hostname {
			nonDefaults = append(nonDefaults, ConfigKeyLocalName)
		}
	} else if osName == OSMacOS {
		if err := platform.ValidateHostnameLabel(localName); err != nil {
			return Config{}, nil, &ValidationError{Field: ConfigKeyLocalName, Message: err.Error()}
		}
	}

	return Config{
		Hostname:   hostname,
		PrettyName: pretty,
		LocalName:  localName,
	}, nonDefaults, nil
}

// ManagedHostsBlock builds the Linux /etc/hosts loopback block for hostname.
func ManagedHostsBlock(hostname string) contract.ManagedBlock {
	return contract.ManagedBlock{
		ID:    BlockID,
		Begin: BlockBegin,
		End:   BlockEnd,
		Body:  "127.0.1.1 " + hostname + "\n",
	}
}

// CheckHostsConflicts inspects every non-comment line outside the managed
// block and refuses any entry that maps hostname to a non-loopback IP.
func CheckHostsConflicts(content, hostname string) error {
	lines := strings.SplitAfter(content, "\n")
	idx := findMarkerLines(lines, BlockID)
	skipStart, skipEnd := -1, -1
	if len(idx) == 2 {
		skipStart, skipEnd = idx[0], idx[1]
	}
	wantLower := strings.ToLower(hostname)
	for i, line := range lines {
		if skipStart >= 0 && i >= skipStart && i <= skipEnd {
			continue
		}
		if cut, _, ok := strings.Cut(line, "#"); ok {
			line = cut
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		ip := fields[0]
		if loopbackIPs[ip] {
			continue
		}
		for _, alias := range fields[1:] {
			if strings.ToLower(alias) == wantLower {
				return fmt.Errorf("%w: hostname %q is already mapped to non-loopback IP %s", ErrHostsConflict, hostname, ip)
			}
		}
	}
	return nil
}

// ApplyManagedBlock computes the exact resulting file bytes when b is ensured
// in existing (matching internal/engine/block.go:67-70 semantics).
func ApplyManagedBlock(existing string, b contract.ManagedBlock) (string, error) {
	body := b.Body
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	block := b.Begin + "\n" + body + b.End + "\n"
	lines := strings.SplitAfter(existing, "\n")
	if existing == "" {
		lines = nil
	}
	idx := findMarkerLines(lines, b.ID)
	switch len(idx) {
	case 0:
		if len(existing) > 0 && !strings.HasSuffix(existing, "\n") {
			return existing + "\n" + block, nil
		}
		return existing + block, nil
	case 2:
		if strings.TrimRight(lines[idx[0]], "\r\n") != b.Begin || strings.TrimRight(lines[idx[1]], "\r\n") != b.End {
			return "", fmt.Errorf("%w: unexpected marker text", ErrInvalidMarkers)
		}
		if !strings.HasSuffix(lines[idx[1]], "\n") {
			block = strings.TrimSuffix(block, "\n")
		}
		return strings.Join(lines[:idx[0]], "") + block + strings.Join(lines[idx[1]+1:], ""), nil
	default:
		return "", fmt.Errorf("%w: found %d marker lines for %s", ErrInvalidMarkers, len(idx), b.ID)
	}
}

// ExtractManagedBlock returns the body between BlockBegin and BlockEnd.
func ExtractManagedBlock(content string) (body string, found bool, err error) {
	lines := strings.SplitAfter(content, "\n")
	idx := findMarkerLines(lines, BlockID)
	switch len(idx) {
	case 0:
		return "", false, nil
	case 2:
		if strings.TrimRight(lines[idx[0]], "\r\n") != BlockBegin || strings.TrimRight(lines[idx[1]], "\r\n") != BlockEnd {
			return "", false, fmt.Errorf("%w: unexpected marker text", ErrInvalidMarkers)
		}
		return strings.Join(lines[idx[0]+1:idx[1]], ""), true, nil
	default:
		return "", false, fmt.Errorf("%w: found %d marker lines for %s", ErrInvalidMarkers, len(idx), BlockID)
	}
}

func findMarkerLines(lines []string, id contract.BlockID) []int {
	var idx []int
	word := string(id)
	for i, l := range lines {
		if slices.Contains(strings.Fields(l), word) {
			idx = append(idx, i)
		}
	}
	return idx
}
