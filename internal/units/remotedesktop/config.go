package remotedesktop

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys for the remote-desktop unit.
const (
	ConfigKeyMode          contract.ConfigKey = "remote_desktop.mode"
	ConfigKeyPrivacy       contract.ConfigKey = "remote_desktop.privacy"
	ConfigKeyContext       contract.ConfigKey = "machine.context"
	ConfigKeyServerCfgPath contract.ConfigKey = "remote_desktop.server_cfg_path"
	ConfigKeyNodeCfgPath   contract.ConfigKey = "remote_desktop.node_cfg_path"
)

// Supported operating systems and default NoMachine configuration paths.
const (
	OSLinux = "linux"
	OSMacOS = "macos"

	DefaultLinuxServerCfgPath = "/usr/NX/etc/server.cfg"
	DefaultLinuxNodeCfgPath   = "/usr/NX/etc/node.cfg"
	DefaultMacOSServerCfgPath = "/Applications/NoMachine.app/Contents/Frameworks/etc/server.cfg"
	DefaultMacOSNodeCfgPath   = "/Applications/NoMachine.app/Contents/Frameworks/etc/node.cfg"
)

// Mode selects how remote desktop attaches to a graphical session.
type Mode string

// Supported remote desktop session modes.
const (
	// ModePhysical shares the local physical console session (NoMachine
	// CreateDisplay 0, PhysicalDesktopSharing 1) so one account never runs
	// two desktops, duplicate audio stacks, or a second keyring daemon.
	ModePhysical Mode = "physical"
	// ModeVirtual creates a headless virtual display (CreateDisplay 1) for
	// headless Linux machines only; refused on macOS.
	ModeVirtual Mode = "virtual"
)

// NoMachine directive keys managed by this unit.
const (
	nxKeyCreateDisplay        = "CreateDisplay"
	nxKeyPhysicalSharing      = "PhysicalDesktopSharing"
	nxKeyScreenBlanking       = "EnableScreenBlanking"
	nxKeyScreenBlankingEffect = "EnableScreenBlankingEffect"
	nxKeyLockScreen           = "EnableLockScreen"
	nxValOn                   = "1"
	nxValOff                  = "0"
	contextPersonal           = "personal"
	contextWork               = "work"
	boolOn                    = "on"
	boolOff                   = "off"
	boolTrue                  = "true"
	boolFalse                 = "false"
)

// Sentinel errors returned by the remote-desktop unit.
var (
	ErrInvalidConfig    = errors.New("remotedesktop: invalid configuration")
	ErrUnsupportedMode  = errors.New("remotedesktop: mode not supported on this OS")
	ErrFirewallRequired = errors.New("remotedesktop: active firewall required before releasing remote desktop")
	ErrS5DisarmRequired = errors.New("remotedesktop: S5 dead-man disarm barrier required before releasing remote desktop")
	ErrPlanUnknown      = errors.New("remotedesktop: plan id not found; run Plan before Apply")
	ErrPlanDrifted      = errors.New("remotedesktop: host state changed since plan")
	ErrBackupMissing    = errors.New("remotedesktop: backup missing for receipt change")
	ErrChecksumMismatch = errors.New("remotedesktop: backup checksum does not match receipt")
)

// Config holds the parsed, validated remote-desktop settings.
type Config struct {
	OS            string
	Mode          Mode
	Privacy       bool
	Context       string
	ServerCfgPath string
	NodeCfgPath   string
}

var knownConfigKeys = map[contract.ConfigKey]bool{
	ConfigKeyMode:          true,
	ConfigKeyPrivacy:       true,
	ConfigKeyServerCfgPath: true,
	ConfigKeyNodeCfgPath:   true,
}

// ParseConfig validates inputs and applies best-practice defaults:
//   - remote_desktop.mode defaults to "physical" ("virtual" is refused on macOS).
//   - remote_desktop.privacy defaults to true for work machines and false for
//     personal machines.
func ParseConfig(osName string, raw map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	if osName != OSLinux && osName != OSMacOS {
		return Config{}, nil, fmt.Errorf("%w: unsupported OS %q", ErrInvalidConfig, osName)
	}

	for k := range raw {
		if strings.HasPrefix(string(k), "remote_desktop.") && !knownConfigKeys[k] {
			return Config{}, nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, k)
		}
	}

	machineCtx := contextWork
	if v := strings.ToLower(strings.TrimSpace(raw[ConfigKeyContext])); v != "" {
		if v != contextWork && v != contextPersonal {
			return Config{}, nil, fmt.Errorf("%w: %s must be %q or %q", ErrInvalidConfig, ConfigKeyContext, contextWork, contextPersonal)
		}
		machineCtx = v
	}

	var nonDefaults []contract.ConfigKey

	mode := ModePhysical
	if v := strings.ToLower(strings.TrimSpace(raw[ConfigKeyMode])); v != "" {
		switch Mode(v) {
		case ModePhysical:
			mode = ModePhysical
		case ModeVirtual:
			if osName == OSMacOS {
				return Config{}, nil, fmt.Errorf("%w: on macOS, Screen Sharing and NoMachine always share the physical session; %q is not supported", ErrUnsupportedMode, ModeVirtual)
			}
			mode = ModeVirtual
			nonDefaults = append(nonDefaults, ConfigKeyMode)
		default:
			return Config{}, nil, fmt.Errorf("%w: %s must be %q or %q", ErrInvalidConfig, ConfigKeyMode, ModePhysical, ModeVirtual)
		}
	}

	defaultPrivacy := machineCtx != contextPersonal
	privacy := defaultPrivacy
	if v := strings.ToLower(strings.TrimSpace(raw[ConfigKeyPrivacy])); v != "" {
		parsed, ok := parseBoolSetting(v)
		if !ok {
			return Config{}, nil, fmt.Errorf("%w: %s must be on/off or true/false", ErrInvalidConfig, ConfigKeyPrivacy)
		}
		privacy = parsed
		if privacy != defaultPrivacy {
			nonDefaults = append(nonDefaults, ConfigKeyPrivacy)
		}
	}

	serverPath := DefaultLinuxServerCfgPath
	nodePath := DefaultLinuxNodeCfgPath
	if osName == OSMacOS {
		serverPath = DefaultMacOSServerCfgPath
		nodePath = DefaultMacOSNodeCfgPath
	}
	if v := strings.TrimSpace(raw[ConfigKeyServerCfgPath]); v != "" {
		if err := validateConfigPath(ConfigKeyServerCfgPath, v); err != nil {
			return Config{}, nil, err
		}
		serverPath = filepath.Clean(v)
		nonDefaults = append(nonDefaults, ConfigKeyServerCfgPath)
	}
	if v := strings.TrimSpace(raw[ConfigKeyNodeCfgPath]); v != "" {
		if err := validateConfigPath(ConfigKeyNodeCfgPath, v); err != nil {
			return Config{}, nil, err
		}
		nodePath = filepath.Clean(v)
		nonDefaults = append(nonDefaults, ConfigKeyNodeCfgPath)
	}

	slices.Sort(nonDefaults)
	return Config{
		OS:            osName,
		Mode:          mode,
		Privacy:       privacy,
		Context:       machineCtx,
		ServerCfgPath: serverPath,
		NodeCfgPath:   nodePath,
	}, nonDefaults, nil
}

func parseBoolSetting(v string) (bool, bool) {
	switch v {
	case boolOn, boolTrue:
		return true, true
	case boolOff, boolFalse:
		return false, true
	default:
		return false, false
	}
}

func validateConfigPath(key contract.ConfigKey, p string) error {
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return fmt.Errorf("%w: %s contains control characters", ErrInvalidConfig, key)
		}
	}
	if !filepath.IsAbs(p) {
		return fmt.Errorf("%w: %s must be an absolute path", ErrInvalidConfig, key)
	}
	return nil
}

// DesiredServerDirectives returns the ordered key/value pairs managed in
// NoMachine's server.cfg for cfg.
func DesiredServerDirectives(cfg Config) [][2]string {
	createDisplay := nxValOff
	if cfg.Mode == ModeVirtual {
		createDisplay = nxValOn
	}
	privacyVal := nxValOff
	if cfg.Privacy {
		privacyVal = nxValOn
	}
	return [][2]string{
		{nxKeyCreateDisplay, createDisplay},
		{nxKeyScreenBlanking, privacyVal},
		{nxKeyScreenBlankingEffect, nxValOff},
		{nxKeyLockScreen, privacyVal},
	}
}

// DesiredNodeDirectives returns the ordered key/value pairs managed in
// NoMachine's node.cfg for cfg.
func DesiredNodeDirectives(cfg Config) [][2]string {
	physSharing := nxValOn
	if cfg.Mode == ModeVirtual {
		physSharing = nxValOff
	}
	privacyVal := nxValOff
	if cfg.Privacy {
		privacyVal = nxValOn
	}
	return [][2]string{
		{nxKeyPhysicalSharing, physSharing},
		{nxKeyScreenBlanking, privacyVal},
		{nxKeyScreenBlankingEffect, nxValOff},
		{nxKeyLockScreen, privacyVal},
	}
}

// RenderNXConfig updates existing NoMachine configuration content with the
// managed directives in order, preserving unrelated lines and comments and
// deduplicating any repeated occurrences of a managed key.
func RenderNXConfig(existing []byte, directives [][2]string) []byte {
	wantMap := make(map[string]string, len(directives))
	for _, kv := range directives {
		wantMap[kv[0]] = kv[1]
	}
	written := make(map[string]bool, len(directives))

	var outLines []string
	if len(existing) > 0 {
		raw := strings.TrimSuffix(string(existing), "\n")
		for _, line := range strings.Split(raw, "\n") {
			key, ok := parseNXDirectiveKey(line)
			if ok {
				if val, managed := wantMap[key]; managed {
					if !written[key] {
						outLines = append(outLines, key+" "+val)
						written[key] = true
					}
					continue
				}
			}
			outLines = append(outLines, line)
		}
	}
	for _, kv := range directives {
		if !written[kv[0]] {
			outLines = append(outLines, kv[0]+" "+kv[1])
			written[kv[0]] = true
		}
	}
	return []byte(strings.Join(outLines, "\n") + "\n")
}

// ParseNXKeyValues extracts active (non-comment) key -> values from a NoMachine
// server.cfg or node.cfg file.
func ParseNXKeyValues(raw []byte) map[string][]string {
	out := make(map[string][]string)
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		out[fields[0]] = append(out[fields[0]], strings.Join(fields[1:], " "))
	}
	return out
}

// CheckNXDirectives verifies that every managed directive appears once with
// the exact desired value in raw.
func CheckNXDirectives(raw []byte, directives [][2]string) []string {
	parsed := ParseNXKeyValues(raw)
	var issues []string
	for _, kv := range directives {
		vals := parsed[kv[0]]
		if len(vals) == 0 {
			issues = append(issues, fmt.Sprintf("missing %s (want %s)", kv[0], kv[1]))
			continue
		}
		if len(vals) > 1 {
			issues = append(issues, fmt.Sprintf("duplicate %s entries %v (want single %s)", kv[0], vals, kv[1]))
			continue
		}
		if vals[0] != kv[1] {
			issues = append(issues, fmt.Sprintf("%s=%q (want %q)", kv[0], vals[0], kv[1]))
		}
	}
	return issues
}

func parseNXDirectiveKey(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", false
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return "", false
	}
	return fields[0], true
}

// PlanNotices returns operator-facing notices and gap disclosures required by
// EPC-017 and TSK-048 for the chosen OS, mode, and privacy settings.
func PlanNotices(cfg Config) []string {
	var notices []string
	switch cfg.OS {
	case OSLinux:
		if cfg.Mode == ModeVirtual {
			notices = append(notices,
				"virtual mode warning: the login keyring stays locked in a virtual desktop; unlock it manually or via the keyring unlock path, and never log in locally at the console while a virtual session is active")
		}
		if cfg.Privacy {
			notices = append(notices,
				"Wayland limit: NoMachine screen blanking hides the physical display (plain blank, no fade effect) and locks on disconnect, but does not block local keyboard or pointer input on Wayland")
		}
	case OSMacOS:
		notices = append(notices,
			"macOS shares the physical console session; Screen Sharing Standard mode scales the remote display, while High Performance mode requires Apple silicon on both sides, macOS 14+, UDP 5900-5902, ~75 Mbps wired preferred, and caps Dynamic Resolution at 3840x2160 or 1920x1080 HiDPI (ultrawide 5K2K cannot match 1:1)")
		if cfg.Privacy {
			notices = append(notices,
				"macOS privacy gap: plain Screen Sharing does not provide curtain mode without Apple Remote Desktop or MDM; enable lock on disconnect and follow docs/remote-desktop.md")
		}
	}
	return notices
}
