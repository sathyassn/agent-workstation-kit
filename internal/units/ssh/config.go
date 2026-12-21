package ssh

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys for the ssh unit.
const (
	ConfigKeyAllowUsers    contract.ConfigKey = "ssh.allow_users"
	ConfigKeyPort          contract.ConfigKey = "ssh.port"
	ConfigKeyListenAddress contract.ConfigKey = "ssh.listen_address"
	ConfigKeyRemoteAccess  contract.ConfigKey = "network.remote_access"
)

// Platform names and canonical default sshd paths.
// On macOS, /etc is a symlink to /private/etc, which O_NOFOLLOW refuses;
// use the canonical /private/etc path directly.
const (
	OSLinux = "linux"
	OSMacOS = "macos"

	DefaultDropInPath          = "/etc/ssh/sshd_config.d/00-agent-workstation-kit.conf"
	DefaultMacOSDropInPath     = "/private/etc/ssh/sshd_config.d/00-agent-workstation-kit.conf"
	DefaultSSHDConfigPath      = "/etc/ssh/sshd_config"
	DefaultMacOSSSHDConfigPath = "/private/etc/ssh/sshd_config"
	DefaultPort                = 22

	maxIncludeDepth = 8

	kwPermitRootLogin       = "permitrootlogin"
	kwPasswordAuth          = "passwordauthentication"
	kwKbdInteractiveAuth    = "kbdinteractiveauthentication"
	kwChallengeResponseAuth = "challengeresponseauthentication"
	kwPermitEmptyPasswords  = "permitemptypasswords"
	kwPubkeyAuth            = "pubkeyauthentication"
	kwX11Forwarding         = "x11forwarding"
	kwAllowUsers            = "allowusers"
	kwMatch                 = "match"
	kwInclude               = "include"
	kwAddressFamily         = "addressfamily"
	kwDenyUsers             = "denyusers"
	valYes                  = "yes"
	valNo                   = "no"
	forbiddenRootUser       = "root"
)

var usernamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

var sshdSensitiveKeywords = map[string]bool{
	kwPermitRootLogin:       true,
	kwPasswordAuth:          true,
	kwKbdInteractiveAuth:    true,
	kwChallengeResponseAuth: true,
	kwPermitEmptyPasswords:  true,
	kwPubkeyAuth:            true,
	kwX11Forwarding:         true,
	kwAllowUsers:            true,
}

// Config holds the validated ssh unit configuration.
type Config struct {
	AllowUsers    []string
	Port          int
	ListenAddress string
	RemoteAccess  bool
}

// ParseConfig validates ssh.allow_users, optional ssh.port, optional
// ssh.listen_address, and network.remote_access ("on" default, or "off").
func ParseConfig(osName string, cfg map[contract.ConfigKey]string) (Config, []contract.ConfigKey, error) {
	if osName != OSLinux && osName != OSMacOS {
		return Config{}, nil, &ValidationError{Field: ConfigKeyAllowUsers, Message: fmt.Sprintf("unsupported os %q", osName)}
	}
	rawUsers := strings.TrimSpace(cfg[ConfigKeyAllowUsers])
	if rawUsers == "" {
		return Config{}, nil, &ValidationError{Field: ConfigKeyAllowUsers, Message: "at least one allowed non-root username is required"}
	}
	seen := map[string]bool{}
	var users []string
	for _, part := range strings.Split(rawUsers, ",") {
		u := strings.TrimSpace(part)
		if !usernamePattern.MatchString(u) || u == forbiddenRootUser {
			return Config{}, nil, &ValidationError{Field: ConfigKeyAllowUsers, Message: fmt.Sprintf("invalid or forbidden username %q", u)}
		}
		if !seen[u] {
			seen[u] = true
			users = append(users, u)
		}
	}
	slices.Sort(users)

	var nonDefaults []contract.ConfigKey
	port := DefaultPort
	if rawPort, ok := cfg[ConfigKeyPort]; ok {
		trimmed := strings.TrimSpace(rawPort)
		p, err := strconv.Atoi(trimmed)
		if err != nil || p < 1 || p > 65535 {
			return Config{}, nil, &ValidationError{Field: ConfigKeyPort, Message: fmt.Sprintf("invalid port %q (want 1..65535)", rawPort)}
		}
		port = p
		if port != DefaultPort {
			nonDefaults = append(nonDefaults, ConfigKeyPort)
		}
	}

	listenAddr := ""
	if rawAddr, ok := cfg[ConfigKeyListenAddress]; ok {
		trimmed := strings.TrimSpace(rawAddr)
		if trimmed == "" {
			return Config{}, nil, &ValidationError{Field: ConfigKeyListenAddress, Message: "must not be empty when set"}
		}
		addr, err := netip.ParseAddr(trimmed)
		// Reject IPv6 zone identifiers (addr.Zone() != "") because netip.ParseAddr
		// permits arbitrary strings after '%', including embedded newlines/directives.
		if err != nil || addr.IsUnspecified() || addr.Zone() != "" {
			return Config{}, nil, &ValidationError{Field: ConfigKeyListenAddress, Message: fmt.Sprintf("invalid listen address %q", rawAddr)}
		}
		listenAddr = addr.String()
		nonDefaults = append(nonDefaults, ConfigKeyListenAddress)
	}

	remoteAccess := true
	if rawRemote, ok := cfg[ConfigKeyRemoteAccess]; ok {
		switch strings.ToLower(strings.TrimSpace(rawRemote)) {
		case "on", "true":
			remoteAccess = true
		case "off", "false":
			remoteAccess = false
			nonDefaults = append(nonDefaults, ConfigKeyRemoteAccess)
		default:
			return Config{}, nil, &ValidationError{Field: ConfigKeyRemoteAccess, Message: fmt.Sprintf("invalid remote_access %q (want on or off)", rawRemote)}
		}
	}

	return Config{
		AllowUsers:    users,
		Port:          port,
		ListenAddress: listenAddr,
		RemoteAccess:  remoteAccess,
	}, nonDefaults, nil
}

// RenderSSHDConfig renders the deterministic hardened sshd_config.d drop-in.
func RenderSSHDConfig(c Config) []byte {
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (ssh unit, EPC-015).\n")
	b.WriteString("Port " + strconv.Itoa(c.Port) + "\n")
	if c.ListenAddress != "" {
		b.WriteString("ListenAddress " + c.ListenAddress + "\n")
	}
	b.WriteString("PermitRootLogin no\n")
	b.WriteString("PasswordAuthentication no\n")
	b.WriteString("KbdInteractiveAuthentication no\n")
	b.WriteString("PubkeyAuthentication yes\n")
	b.WriteString("PermitEmptyPasswords no\n")
	b.WriteString("X11Forwarding no\n")
	b.WriteString("AllowUsers " + strings.Join(c.AllowUsers, " ") + "\n")
	return []byte(b.String())
}

// ParseSSHDEffectiveOutput parses `sshd -T` output into lowercase key -> values.
func ParseSSHDEffectiveOutput(raw string) map[string][]string {
	values := make(map[string][]string)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		idx := strings.IndexAny(line, " \t")
		if idx <= 0 {
			continue
		}
		key := strings.ToLower(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if val != "" {
			values[key] = append(values[key], val)
		}
	}
	return values
}

// CheckEffectivePolicy verifies that `sshd -T` effective output enforces all
// hardened directives, the configured Port, AllowUsers (without root), and
// optional ListenAddress.
func CheckEffectivePolicy(raw string, cfg Config) error {
	values := ParseSSHDEffectiveOutput(raw)
	required := []struct {
		key  string
		want string
	}{
		{kwPermitRootLogin, "no"},
		{kwPasswordAuth, "no"},
		{kwKbdInteractiveAuth, "no"},
		{kwPubkeyAuth, valYes},
		{kwPermitEmptyPasswords, "no"},
		{kwX11Forwarding, "no"},
	}
	for _, req := range required {
		got := values[req.key]
		if len(got) != 1 || strings.ToLower(got[0]) != req.want {
			return fmt.Errorf("%w: %s=%v (want %s)", ErrPolicyViolation, req.key, got, req.want)
		}
	}
	wantPort := strconv.Itoa(cfg.Port)
	if !slices.Contains(values["port"], wantPort) {
		return fmt.Errorf("%w: port=%v does not include %s", ErrPolicyViolation, values["port"], wantPort)
	}
	wantAllowed := make(map[string]bool, len(cfg.AllowUsers))
	for _, u := range cfg.AllowUsers {
		wantAllowed[u] = true
	}
	allowed := map[string]bool{}
	for _, entry := range values[kwAllowUsers] {
		for _, tok := range strings.Fields(entry) {
			if tok == forbiddenRootUser {
				return fmt.Errorf("%w: allowusers includes forbidden root", ErrPolicyViolation)
			}
			if !wantAllowed[tok] {
				return fmt.Errorf("%w: allowusers includes unexpected user %q (want %v)", ErrPolicyViolation, tok, cfg.AllowUsers)
			}
			allowed[tok] = true
		}
	}
	for _, u := range cfg.AllowUsers {
		if !allowed[u] {
			return fmt.Errorf("%w: allowusers missing %q (got %v)", ErrPolicyViolation, u, values[kwAllowUsers])
		}
	}
	if cfg.ListenAddress != "" {
		if err := CheckEffectiveListener(raw, cfg.ListenAddress, cfg.Port); err != nil {
			return fmt.Errorf("%w: %w", ErrPolicyViolation, err)
		}
	}
	return nil
}

// CheckEffectiveListener verifies that `sshd -T` effective output listens on
// addr:port (either explicitly or via wildcard 0.0.0.0 / :: on that port).
func CheckEffectiveListener(raw, addr string, port int) error {
	targetAddr, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("invalid mesh listener address %q: %w", addr, err)
	}
	values := ParseSSHDEffectiveOutput(raw)
	if len(values[kwAddressFamily]) > 0 {
		switch strings.ToLower(values[kwAddressFamily][0]) {
		case "any", "":
		case "inet":
			if !targetAddr.Is4() {
				return fmt.Errorf("effective sshd addressfamily inet excludes IPv6 listener %s:%d", addr, port)
			}
		case "inet6":
			if !targetAddr.Is6() {
				return fmt.Errorf("effective sshd addressfamily inet6 excludes IPv4 listener %s:%d", addr, port)
			}
		default:
			return fmt.Errorf("unsupported effective sshd addressfamily %q", values[kwAddressFamily][0])
		}
	}
	wantPort := strconv.Itoa(port)
	if len(values["listenaddress"]) == 0 {
		// sshd defaults to listening on all addresses when ListenAddress is unset.
		if slices.Contains(values["port"], wantPort) {
			return nil
		}
		return fmt.Errorf("port %d not active in effective sshd config", port)
	}
	for _, entry := range values["listenaddress"] {
		hostStr, portStr, ok := splitListenAddress(entry)
		if !ok {
			continue
		}
		if portStr != "" && portStr != wantPort {
			continue
		}
		if portStr == "" && !slices.Contains(values["port"], wantPort) {
			continue
		}
		la, err := netip.ParseAddr(hostStr)
		if err != nil {
			continue
		}
		if la == targetAddr {
			return nil
		}
		if la.IsUnspecified() && la.Is4() == targetAddr.Is4() {
			return nil
		}
	}
	return fmt.Errorf("effective sshd listenaddress %v does not cover %s:%d", values["listenaddress"], addr, port)
}

func splitListenAddress(entry string) (host, port string, ok bool) {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return "", "", false
	}
	if strings.HasPrefix(entry, "[") {
		end := strings.Index(entry, "]")
		if end <= 1 {
			return "", "", false
		}
		host = entry[1:end]
		rest := entry[end+1:]
		if rest == "" {
			return host, "", true
		}
		if strings.HasPrefix(rest, ":") {
			return host, rest[1:], true
		}
		return "", "", false
	}
	if strings.Count(entry, ":") == 1 {
		h, p, _ := strings.Cut(entry, ":")
		return h, p, true
	}
	return entry, "", true
}

// ScanSSHDMatchBlocks recursively scans configPath and any Include directives
// (up to depth 8) and fails closed if any Match block sets a hardened keyword.
// Caller Match state is restored after each included file, matching OpenSSH.
func ScanSSHDMatchBlocks(configPath string) error {
	baseDir := filepath.Dir(configPath)
	return scanMatchFile(configPath, baseDir, 0, false)
}

func scanMatchFile(path, baseDir string, depth int, insideMatch bool) error {
	if depth > maxIncludeDepth {
		return fmt.Errorf("%w: sshd Include nesting exceeds %d", ErrPolicyViolation, maxIncludeDepth)
	}
	raw, err := os.ReadFile(path) //nolint:gosec // configured sshd_config scan path
	if err != nil {
		return fmt.Errorf("%w: cannot read sshd config %s: %w", ErrPolicyViolation, path, err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields, err := splitSSHDTokens(line)
		if err != nil {
			return fmt.Errorf("%w: parse %s: %w", ErrPolicyViolation, path, err)
		}
		if len(fields) == 0 {
			continue
		}
		keyword := strings.ToLower(fields[0])
		switch {
		case keyword == kwMatch:
			insideMatch = true
		case keyword == kwInclude:
			for _, pattern := range fields[1:] {
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join(baseDir, pattern)
				}
				matches, err := filepath.Glob(pattern)
				if err != nil {
					return fmt.Errorf("%w: invalid Include pattern %q: %w", ErrPolicyViolation, pattern, err)
				}
				slices.Sort(matches)
				for _, inc := range matches {
					// OpenSSH restores caller Match state after each included file.
					if err := scanMatchFile(inc, baseDir, depth+1, insideMatch); err != nil {
						return err
					}
				}
			}
		case insideMatch && sshdSensitiveKeywords[keyword]:
			return fmt.Errorf("%w: Match block in %s sets hardened keyword %s", ErrPolicyViolation, path, keyword)
		}
	}
	return nil
}

// splitSSHDTokens parses one sshd_config line into tokens, supporting double-
// and single-quoted paths containing spaces, optional '=' separator after the
// keyword, and '#' comments outside quotes.
func splitSSHDTokens(line string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	var quoteChar byte
	hasToken := false
	seenEq := false

	flush := func() {
		if hasToken {
			tokens = append(tokens, cur.String())
			cur.Reset()
			hasToken = false
		}
	}

	for i := 0; i < len(line); i++ {
		ch := line[i]
		if quoteChar != 0 {
			if ch == quoteChar {
				quoteChar = 0
				continue
			}
			cur.WriteByte(ch)
			hasToken = true
			continue
		}
		switch ch {
		case '#':
			flush()
			return tokens, nil
		case '"', '\'':
			quoteChar = ch
			hasToken = true
		case ' ', '\t', '\r':
			flush()
		case '=':
			if !seenEq && (len(tokens) == 0 || (len(tokens) == 1 && !hasToken)) {
				seenEq = true
				flush()
			} else {
				cur.WriteByte(ch)
				hasToken = true
			}
		default:
			cur.WriteByte(ch)
			hasToken = true
		}
	}
	if quoteChar != 0 {
		return nil, fmt.Errorf("unterminated quote in line %q", strings.TrimSpace(line))
	}
	flush()
	return tokens, nil
}

func canonicalPath(p string) string {
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	dir := filepath.Dir(cleaned)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(resolvedDir, filepath.Base(cleaned))
	}
	return cleaned
}
