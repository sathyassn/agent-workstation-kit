package doctor

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys accepted by doctor.Unit.Plan.
const (
	ConfigKeyAccountTopology contract.ConfigKey = "doctor.account_topology"
	ConfigKeyRemoteDesktop   contract.ConfigKey = "doctor.remote_desktop"
	ConfigKeyDeclaredGrants  contract.ConfigKey = "doctor.declared_grants"
)

const (
	osLinux  = "linux"
	osDarwin = "darwin"

	topologySingle   = "single"
	topologySeparate = "separate"

	rdNone          = "none"
	rdNoMachine     = "nomachine"
	rdScreenSharing = "screen-sharing"

	grantVPNSudoers   = "vpn-sudoers"
	grantAgentRuntime = "agent-runtime"
	grantMDNSPolicy   = "mdns-policy"

	reportSchemaVersion = 1
)

var (
	pemPrivateKeyRegex = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:\\n|[\s\S])*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	secretTokenRegex   = regexp.MustCompile(`(?i)(bearer\s+[A-Za-z0-9._~+/=-]+|github_pat_[A-Za-z0-9_]+|gh[pousr]_[A-Za-z0-9_]+|glpat-[A-Za-z0-9_-]+|xox[abp]-[A-Za-z0-9-]+|tskey-[A-Za-z0-9_-]+|\bsk-[A-Za-z0-9_-]+|AKIA[0-9A-Z]{16}|--password(?:=|\s+)[^\s"\\]+|\b(?:password|passwd|token|api_key|apikey|secret)\s*[:=]\s*[^\s"',}\\]+)`)
)

func allowedGrants() [3]string {
	return [3]string{grantVPNSudoers, grantAgentRuntime, grantMDNSPolicy}
}

// Config is the validated doctor unit configuration.
type Config struct {
	AccountTopology string
	RemoteDesktop   string
	DeclaredGrants  []string
	FullReportPath  string
	ExportPath      string
}

// ParseConfig validates inputs and fails closed on unknown keys, unsupported
// OS values, invalid account topology, invalid remote-desktop mode, unknown
// grant names, or invalid default paths.
func ParseConfig(goos, defaultReportPath, defaultExportPath string, raw map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	if goos != osLinux && goos != osDarwin {
		return Config{}, nil, fmt.Errorf("%w: unsupported OS %q", ErrInvalidConfig, goos)
	}
	for k := range raw {
		switch k {
		case ConfigKeyAccountTopology, ConfigKeyRemoteDesktop, ConfigKeyDeclaredGrants:
		default:
			return Config{}, nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, k)
		}
	}
	if !isCleanAbsPath(defaultReportPath) {
		return Config{}, nil, fmt.Errorf("%w: invalid report path %q", ErrInvalidConfig, defaultReportPath)
	}
	if !isCleanAbsPath(defaultExportPath) {
		return Config{}, nil, fmt.Errorf("%w: invalid export path %q", ErrInvalidConfig, defaultExportPath)
	}

	cfg := Config{
		AccountTopology: topologySeparate,
		RemoteDesktop:   rdNone,
		DeclaredGrants:  []string{},
		FullReportPath:  filepath.Clean(defaultReportPath),
		ExportPath:      filepath.Clean(defaultExportPath),
	}
	var nonDefaults []contract.ConfigKey

	if v, ok := raw[ConfigKeyAccountTopology]; ok {
		trimmed := strings.TrimSpace(v)
		switch trimmed {
		case topologySingle, topologySeparate:
			cfg.AccountTopology = trimmed
			if trimmed != topologySeparate {
				nonDefaults = append(nonDefaults, ConfigKeyAccountTopology)
			}
		default:
			return Config{}, nil, fmt.Errorf("%w: %s must be %q or %q, got %q", ErrInvalidConfig, ConfigKeyAccountTopology, topologySingle, topologySeparate, v)
		}
	}

	if v, ok := raw[ConfigKeyRemoteDesktop]; ok {
		trimmed := strings.TrimSpace(v)
		if !validRemoteDesktop(goos, trimmed) {
			return Config{}, nil, fmt.Errorf("%w: invalid %s %q for %s", ErrInvalidConfig, ConfigKeyRemoteDesktop, v, goos)
		}
		cfg.RemoteDesktop = trimmed
		if trimmed != rdNone {
			nonDefaults = append(nonDefaults, ConfigKeyRemoteDesktop)
		}
	}

	if v, ok := raw[ConfigKeyDeclaredGrants]; ok {
		grants, err := parseGrantList(v)
		if err != nil {
			return Config{}, nil, err
		}
		cfg.DeclaredGrants = grants
		if len(grants) > 0 {
			nonDefaults = append(nonDefaults, ConfigKeyDeclaredGrants)
		}
	}

	return cfg, nonDefaults, nil
}

func validRemoteDesktop(goos, mode string) bool {
	switch mode {
	case rdNone, rdNoMachine:
		return true
	case rdScreenSharing:
		return goos == osDarwin
	default:
		return false
	}
}

func parseGrantList(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}, nil
	}
	allow := allowedGrants()
	seen := make(map[string]bool)
	var out []string
	for _, part := range strings.Split(trimmed, ",") {
		g := strings.TrimSpace(part)
		if !slices.Contains(allow[:], g) {
			return nil, fmt.Errorf("%w: unknown grant %q (allowed: %v)", ErrInvalidConfig, g, allow)
		}
		if !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	slices.Sort(out)
	return out, nil
}

func isCleanAbsPath(p string) bool {
	if p == "" || !filepath.IsAbs(p) {
		return false
	}
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return false
		}
	}
	return true
}

// RedactString masks PEM private keys, vendor/API tokens, and password
// assignments before writing either the full root report, the public export
// summary, or emitted events (EPC-022 AC-7).
func RedactString(s string) string {
	s = pemPrivateKeyRegex.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	return secretTokenRegex.ReplaceAllString(s, "[REDACTED]")
}
