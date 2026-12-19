package browsertunnel

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys for the browser-tunnel unit.
const (
	ConfigKeyAlias          contract.ConfigKey = "browser_tunnel.alias"
	ConfigKeyTimeoutSeconds contract.ConfigKey = "browser_tunnel.timeout_seconds"
	ConfigKeyHookBinary     contract.ConfigKey = "browser_tunnel.hook_binary"
)

// Supported OS names and SPC-002 bounds.
const (
	OSLinux = "linux"
	OSMacOS = "macos"

	DefaultTimeoutSeconds = 600
	MinTimeoutSeconds     = 30
	MaxTimeoutSeconds     = 3600
	MinTunnelPort         = 1024
	MaxTunnelPort         = 65535
	DefaultAckTimeout     = 10 * time.Second

	LoopbackIPv4 = "127.0.0.1"
	LoopbackIPv6 = "::1"
	LoopbackHost = "localhost"

	schemeHTTP  = "http"
	schemeHTTPS = "https"

	// BlockIDZshenvHook is the managed block ID in ~/.zshenv.
	BlockIDZshenvHook contract.BlockID = "wskit-browser-tunnel-hook"
	// BlockIDSSHInclude is the managed block ID in ~/.ssh/config.
	BlockIDSSHInclude contract.BlockID = "wskit-browser-tunnel-include"
)

// Sentinel errors returned by the browser-tunnel package.
var (
	ErrInvalidConfig     = errors.New("browsertunnel: invalid configuration")
	ErrInvalidAlias      = errors.New("browsertunnel: invalid host alias")
	ErrInvalidHandle     = errors.New("browsertunnel: invalid handle")
	ErrInvalidPort       = errors.New("browsertunnel: port must be in 1024..65535")
	ErrHandleNotFound    = errors.New("browsertunnel: handle not found")
	ErrHandleAlreadyUsed = errors.New("browsertunnel: handle already used")
	ErrHandleExpired     = errors.New("browsertunnel: handle expired")
	ErrPortInUse         = errors.New("browsertunnel: port already in use")
	ErrSupervisorAck     = errors.New("browsertunnel: supervisor job failed to acknowledge before ssh start")
	ErrForwardNotReady   = errors.New("browsertunnel: ssh forward did not become ready")
	ErrPlanUnknown       = errors.New("browsertunnel: plan id not found; run Plan before Apply")
	ErrPlanDrifted       = errors.New("browsertunnel: host state changed since plan")
	ErrBackupMissing     = errors.New("browsertunnel: backup missing for receipt change")
	ErrChecksumMismatch  = errors.New("browsertunnel: backup checksum does not match receipt")
)

var (
	aliasPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	handlePattern     = regexp.MustCompile(`^[A-Z2-7]{26}$`)
	hookBinaryPattern = regexp.MustCompile(`^/[A-Za-z0-9._/@+-]+$`)
)

var knownConfigKeys = map[contract.ConfigKey]bool{
	ConfigKeyAlias:          true,
	ConfigKeyTimeoutSeconds: true,
	ConfigKeyHookBinary:     true,
}

// Config holds validated browser-tunnel unit settings.
type Config struct {
	OS             string
	Alias          string
	TimeoutSeconds int
	HookBinary     string
}

// ParseConfig validates browser-tunnel inputs and applies SPC-002 defaults.
func ParseConfig(osName string, raw map[contract.ConfigKey]string, defaultHookBin string) (Config, []contract.ConfigKey, error) {
	if osName != OSLinux && osName != OSMacOS {
		return Config{}, nil, fmt.Errorf("%w: unsupported OS %q", ErrInvalidConfig, osName)
	}
	for k := range raw {
		if strings.HasPrefix(string(k), "browser_tunnel.") && !knownConfigKeys[k] {
			return Config{}, nil, fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, k)
		}
	}

	var nonDefaults []contract.ConfigKey

	alias := strings.TrimSpace(raw[ConfigKeyAlias])
	if alias == "" {
		return Config{}, nil, fmt.Errorf("%w: %s is required", ErrInvalidConfig, ConfigKeyAlias)
	}
	if err := ValidateAlias(alias); err != nil {
		return Config{}, nil, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, ConfigKeyAlias, err)
	}

	timeoutSec := DefaultTimeoutSeconds
	if v := strings.TrimSpace(raw[ConfigKeyTimeoutSeconds]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < MinTimeoutSeconds || n > MaxTimeoutSeconds {
			return Config{}, nil, fmt.Errorf("%w: %s must be %d..%d", ErrInvalidConfig, ConfigKeyTimeoutSeconds, MinTimeoutSeconds, MaxTimeoutSeconds)
		}
		timeoutSec = n
		if timeoutSec != DefaultTimeoutSeconds {
			nonDefaults = append(nonDefaults, ConfigKeyTimeoutSeconds)
		}
	}

	hookBin := defaultHookBin
	if v := strings.TrimSpace(raw[ConfigKeyHookBinary]); v != "" {
		hookBin = v
		nonDefaults = append(nonDefaults, ConfigKeyHookBinary)
	}
	if osName == OSLinux {
		if err := ValidateHookBinary(hookBin); err != nil {
			return Config{}, nil, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, ConfigKeyHookBinary, err)
		}
	}

	slices.Sort(nonDefaults)
	return Config{
		OS:             osName,
		Alias:          alias,
		TimeoutSeconds: timeoutSec,
		HookBinary:     hookBin,
	}, nonDefaults, nil
}

// ValidateAlias checks SPC-002 host alias syntax: ^[a-z0-9][a-z0-9-]{0,62}$.
func ValidateAlias(alias string) error {
	if !aliasPattern.MatchString(alias) {
		return fmt.Errorf("%w: %q must match ^[a-z0-9][a-z0-9-]{0,62}$", ErrInvalidAlias, alias)
	}
	return nil
}

// ValidateHandle checks SPC-002 handle syntax: exactly 26 base32 characters.
func ValidateHandle(handle string) error {
	if !handlePattern.MatchString(handle) {
		return fmt.Errorf("%w: handle must be 26 uppercase base32 characters", ErrInvalidHandle)
	}
	return nil
}

// ValidatePort checks SPC-002 port bounds: 1024..65535.
func ValidatePort(port int) error {
	if port < MinTunnelPort || port > MaxTunnelPort {
		return fmt.Errorf("%w: got %d", ErrInvalidPort, port)
	}
	return nil
}

// RedirectTarget describes the parsed redirect_uri from a remote sign-in URL.
type RedirectTarget struct {
	NeedsForward bool
	Host         string // "localhost", "127.0.0.1", or "::1" when NeedsForward is true
	BindAddr     string // "127.0.0.1" or "::1"
	Port         int    // 1024..65535 when NeedsForward is true, 0 otherwise
}

// ParseRedirectURI extracts redirect_uri from authURL's query string ONLY
// (SPC-002). A forward is requested ONLY when the redirect_uri host is exactly
// localhost, 127.0.0.1, or ::1 and its port is in 1024..65535.
func ParseRedirectURI(authURL string) (RedirectTarget, error) {
	u, err := url.Parse(strings.TrimSpace(authURL))
	if err != nil || u.Scheme == "" {
		return RedirectTarget{}, fmt.Errorf("%w: invalid sign-in URL", ErrInvalidConfig)
	}
	if u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS {
		return RedirectTarget{}, fmt.Errorf("%w: unsupported URL scheme %q", ErrInvalidConfig, u.Scheme)
	}
	redirRaw := u.Query().Get("redirect_uri")
	if redirRaw == "" {
		return RedirectTarget{NeedsForward: false}, nil
	}
	redir, err := url.Parse(redirRaw)
	if err != nil {
		return RedirectTarget{NeedsForward: false}, nil
	}
	if redir.Scheme != schemeHTTP && redir.Scheme != schemeHTTPS {
		return RedirectTarget{NeedsForward: false}, nil
	}
	host := strings.ToLower(redir.Hostname())
	portStr := redir.Port()
	if portStr == "" {
		return RedirectTarget{NeedsForward: false}, nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < MinTunnelPort || port > MaxTunnelPort {
		return RedirectTarget{NeedsForward: false}, nil
	}
	switch host {
	case LoopbackHost, LoopbackIPv4:
		return RedirectTarget{
			NeedsForward: true,
			Host:         host,
			BindAddr:     LoopbackIPv4,
			Port:         port,
		}, nil
	case LoopbackIPv6:
		return RedirectTarget{
			NeedsForward: true,
			Host:         LoopbackIPv6,
			BindAddr:     LoopbackIPv6,
			Port:         port,
		}, nil
	default:
		return RedirectTarget{NeedsForward: false}, nil
	}
}

// FormatHostPort formats addr:port (wrapping IPv6 ::1 in brackets).
func FormatHostPort(addr string, port int) string {
	return net.JoinHostPort(addr, strconv.Itoa(port))
}

// ValidateHookBinary requires an absolute path free of shell metacharacters,
// quotes, whitespace, and control characters.
func ValidateHookBinary(p string) error {
	if !filepath.IsAbs(p) || !hookBinaryPattern.MatchString(p) {
		return fmt.Errorf("must be a safe absolute path matching %s", hookBinaryPattern.String())
	}
	return nil
}

// RenderZshenvHookBlock returns the managed ~/.zshenv block that exports
// BROWSER (single-quoted) only when SSH_CONNECTION is set (SPC-002).
func RenderZshenvHookBlock(hookBinary string) string {
	return fmt.Sprintf("if [ -n \"${SSH_CONNECTION:-}\" ]; then\n  export BROWSER='%s'\nfi\n", hookBinary)
}

func validateNoControlChars(s string) error {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return fmt.Errorf("contains control character")
		}
	}
	return nil
}
