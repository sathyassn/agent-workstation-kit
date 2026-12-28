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

// Options of the part, under [browser_tunnel] in the file of --config.
const (
	// ConfigKeyAlias is the name under which the person's machine knows this
	// workstation. It turns the hook on.
	ConfigKeyAlias contract.ConfigKey = "browser_tunnel.alias"
	// ConfigKeyTimeoutSeconds is how long a sign-in address is kept.
	ConfigKeyTimeoutSeconds contract.ConfigKey = "browser_tunnel.timeout_seconds"
	// ConfigKeyWorkstations are the workstations that this machine signs in for.
	ConfigKeyWorkstations contract.ConfigKey = "browser_tunnel.workstations"
	// ConfigKeyTopology is a choice for the whole machine. Agents with an account of
	// their own have no hook.
	ConfigKeyTopology contract.ConfigKey = "topology"
)

// Bounds of SPC-002.
const (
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

	// MaxURLBytes is the longest address of a sign-in.
	MaxURLBytes = 16 << 10
)

// Errors of the package.
var (
	ErrInvalidConfig     = errors.New("browser-tunnel: not valid")
	ErrInvalidHandle     = errors.New("browser-tunnel: this is not a handle")
	ErrInvalidPort       = errors.New("browser-tunnel: the port must be in 1024..65535")
	ErrHandleNotFound    = errors.New("browser-tunnel: handle not found")
	ErrHandleAlreadyUsed = errors.New("browser-tunnel: handle already used")
	ErrHandleExpired     = errors.New("browser-tunnel: handle expired")
	ErrPortInUse         = errors.New("browser-tunnel: the port is in use")
	ErrSupervisorAck     = errors.New("browser-tunnel: the job of the tunnel did not start")
	ErrForwardNotReady   = errors.New("browser-tunnel: the tunnel did not open")
	ErrOtherForwards     = errors.New("browser-tunnel: your SSH settings would open more than this tunnel")
	// ErrOpensMore means that ssh was seen to listen somewhere else too.
	ErrOpensMore = errors.New("browser-tunnel: ssh opened more than this tunnel")
)

var (
	handlePattern  = regexp.MustCompile(`^[A-Z2-7]{26}$`)
	programPattern = regexp.MustCompile(`^/[A-Za-z0-9._/@+-]+$`)
)

// Keys are the options that the part takes from --config.
func Keys() []contract.ConfigKey {
	return []contract.ConfigKey{ConfigKeyAlias, ConfigKeyTimeoutSeconds, ConfigKeyWorkstations}
}

// Config are the options of the part.
type Config struct {
	Alias          string
	TimeoutSeconds int
	Workstations   []Workstation
}

// ParseConfig reads the options. given is false when raw names none of them.
func ParseConfig(raw map[contract.ConfigKey]string) (c Config, given bool, err error) {
	c.TimeoutSeconds = DefaultTimeoutSeconds
	for _, key := range Keys() {
		_, ok := raw[key]
		given = given || ok
	}
	if !given {
		return c, false, nil
	}
	if c.Alias = raw[ConfigKeyAlias]; c.Alias != "" {
		if err := ValidateAlias(c.Alias); err != nil {
			return Config{}, true, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, ConfigKeyAlias, err)
		}
	}
	if text, ok := raw[ConfigKeyTimeoutSeconds]; ok {
		if c.Alias == "" {
			return Config{}, true, fmt.Errorf("%w: %s goes with %s, on the workstation. On your own machine use --time-limit of `wskit tunnel auth`",
				ErrInvalidConfig, ConfigKeyTimeoutSeconds, ConfigKeyAlias)
		}
		if c.TimeoutSeconds, err = parseTimeout(text); err != nil {
			return Config{}, true, fmt.Errorf("%w: %s %w", ErrInvalidConfig, ConfigKeyTimeoutSeconds, err)
		}
	}
	if c.Workstations, err = ParseWorkstations(raw[ConfigKeyWorkstations]); err != nil {
		return Config{}, true, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, ConfigKeyWorkstations, err)
	}
	return c, true, nil
}

func parseTimeout(text string) (int, error) {
	n, err := strconv.Atoi(text)
	if err != nil || n < MinTimeoutSeconds || n > MaxTimeoutSeconds {
		return 0, fmt.Errorf("must be a number of seconds from %d to %d", MinTimeoutSeconds, MaxTimeoutSeconds)
	}
	return n, nil
}

// ValidateHandle checks the form of a handle: exactly 26 base32 characters.
func ValidateHandle(handle string) error {
	if !handlePattern.MatchString(handle) {
		return fmt.Errorf("%w: it must have 26 uppercase base32 characters", ErrInvalidHandle)
	}
	return nil
}

// ValidatePort checks the bounds of a port.
func ValidatePort(port int) error {
	if port < MinTunnelPort || port > MaxTunnelPort {
		return fmt.Errorf("%w: got %d", ErrInvalidPort, port)
	}
	return nil
}

// ValidateTimeLimit checks how long a tunnel may stay open.
func ValidateTimeLimit(limit time.Duration) error {
	if limit < MinTimeoutSeconds*time.Second || limit > MaxTimeoutSeconds*time.Second {
		return fmt.Errorf("%w: the time limit must be from %d to %d seconds", ErrInvalidConfig, MinTimeoutSeconds, MaxTimeoutSeconds)
	}
	return nil
}

// Forward is what ssh opens for one tunnel: the same port on each address of Listen, and
// behind them the port of Target, as the workstation understands that name.
type Forward struct {
	// Listen holds LoopbackIPv4, LoopbackIPv6 or both.
	Listen []string `json:"listen"`
	// Target is one of these addresses or LoopbackHost. For LoopbackHost the workstation
	// tries all addresses of that name, so it reaches a program on either of them.
	Target string `json:"target"`
	Port   int    `json:"port"`
}

func loopbackAddress(addr string) bool { return addr == LoopbackIPv4 || addr == LoopbackIPv6 }

func (f Forward) validate() error {
	if err := ValidatePort(f.Port); err != nil {
		return err
	}
	if len(f.Listen) == 0 {
		return fmt.Errorf("%w: a tunnel without an address of this machine", ErrInvalidConfig)
	}
	for i, addr := range f.Listen {
		if !loopbackAddress(addr) || slices.Contains(f.Listen[:i], addr) {
			return fmt.Errorf("%w: a tunnel cannot listen on %q", ErrInvalidConfig, addr)
		}
	}
	if f.Target != LoopbackHost && !loopbackAddress(f.Target) {
		return fmt.Errorf("%w: a tunnel cannot lead to %q", ErrInvalidConfig, f.Target)
	}
	return nil
}

// RedirectTarget describes the parsed redirect_uri from a remote sign-in URL. Forward is
// empty when the sign-in needs none.
type RedirectTarget struct {
	NeedsForward bool
	Forward
}

// parseSignInURL accepts only an address that a browser opens. It never repeats
// the address, because it can hold a secret.
func parseSignInURL(text string) (*url.URL, error) {
	text = strings.TrimSpace(text)
	if len(text) > MaxURLBytes {
		return nil, fmt.Errorf("%w: the sign-in address is longer than %d bytes", ErrInvalidConfig, MaxURLBytes)
	}
	u, err := url.Parse(text)
	if err != nil || u.Host == "" || (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) {
		return nil, fmt.Errorf("%w: the sign-in address is not an http or https address", ErrInvalidConfig)
	}
	return u, nil
}

// SignInHost is the part of a sign-in address that may be shown: who asks for the
// sign-in. A name with letters that look like others is shown in ASCII.
func SignInHost(authURL string) (string, error) {
	u, err := parseSignInURL(authURL)
	if err != nil {
		return "", err
	}
	return strings.Trim(strconv.QuoteToASCII(u.Scheme+"://"+u.Host), `"`), nil
}

// ParseRedirectURI extracts redirect_uri from authURL's query string ONLY
// (SPC-002). A forward is requested ONLY when the redirect_uri host is exactly
// localhost, 127.0.0.1, or ::1 and its port is in 1024..65535.
func ParseRedirectURI(authURL string) (RedirectTarget, error) {
	u, err := parseSignInURL(authURL)
	if err != nil {
		return RedirectTarget{}, err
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
	listen := []string{host}
	switch host {
	case LoopbackHost: // a browser takes either address for this name
		listen = []string{LoopbackIPv4, LoopbackIPv6}
	case LoopbackIPv4, LoopbackIPv6:
	default:
		return RedirectTarget{NeedsForward: false}, nil
	}
	return RedirectTarget{NeedsForward: true, Forward: Forward{Listen: listen, Target: host, Port: port}}, nil
}

// FormatHostPort formats addr:port (wrapping IPv6 ::1 in brackets).
func FormatHostPort(addr string, port int) string {
	return net.JoinHostPort(addr, strconv.Itoa(port))
}

// ValidateProgram requires an absolute path that a shell file can name safely.
func ValidateProgram(p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || !programPattern.MatchString(p) {
		return fmt.Errorf("%w: %q must be an absolute path of letters, digits and . _ / @ + -", ErrInvalidConfig, p)
	}
	return nil
}
