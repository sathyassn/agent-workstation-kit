package ssh

import (
	"context"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	trustedSSHKeygenBin = "/usr/bin/ssh-keygen"
	kwUseDNS            = "usedns"
	kwUsePAM            = "usepam"
	kwAllowGroups       = "allowgroups"
	kwDenyGroups        = "denygroups"
	kwAuthMethods       = "authenticationmethods"
	kwKbdInteractive    = "kbdinteractiveauthentication"
	kwPubkeyAlgs        = "pubkeyacceptedalgorithms"
	kwAuthorizedKeys    = "authorizedkeysfile"
	valAny              = "any"
	valNone             = "none"
	methodPublicKey     = "publickey"
	methodKbdInt        = "keyboard-interactive"
	methodPassword      = "password"
	wildcardIPv4        = "0.0.0.0"
)

// PlatformListener describes platform socket-activation overrides outside
// sshd_config (Ubuntu 24.04 /etc/systemd/system/ssh.socket(.d/) overrides and
// macOS launchd com.openssh.sshd ssh.plist listeners).
type PlatformListener struct {
	SocketActivated         bool
	SocketOverrideListeners []string
	MacOSLaunchdListeners   []string
}

// EvaluateCandidateSSHDConfig stages mainConfigPath and its Include tree into
// a private 0700 temp directory with dropInPath omitted (removal,
// postRevertDropIn==nil) or substituted with postRevertDropIn bytes
// (replacement), generates an ephemeral Ed25519 host key, and runs native
// `/usr/sbin/sshd -T -f <staged> -h <tmpKey> -C user=...,host=<clientAddr>,addr=<clientAddr>,laddr=...,lport=...`.
func EvaluateCandidateSSHDConfig(ctx context.Context, mainConfigPath, dropInPath string, postRevertDropIn []byte, proof MeshVPNListenerProof) (string, error) {
	if mainConfigPath == "" {
		return "", fmt.Errorf("main sshd_config path is required to evaluate candidate post-revert config")
	}
	if proof.Account == "" {
		return "", fmt.Errorf("proven account is required for sshd -T -C evaluation")
	}
	if err := validateConnSpecToken("proven account", proof.Account); err != nil {
		return "", err
	}
	clientAddr := strings.TrimSpace(proof.ClientAddr)
	if clientAddr == "" {
		return "", fmt.Errorf("proven client address is required for sshd -T -C evaluation")
	}
	if parsedClient, err := netip.ParseAddr(clientAddr); err != nil || parsedClient.Zone() != "" {
		return "", fmt.Errorf("invalid proven client address %q", clientAddr)
	}
	listenAddr := strings.TrimSpace(proof.Address)
	if listenAddr == "" || proof.Port < 1 || proof.Port > 65535 {
		return "", fmt.Errorf("proven listen address and valid port are required for sshd -T -C evaluation")
	}
	if parsedListen, err := netip.ParseAddr(listenAddr); err != nil || parsedListen.Zone() != "" {
		return "", fmt.Errorf("invalid proven listen address %q", listenAddr)
	}

	tmpDir, err := os.MkdirTemp("", "wskit-sshd-cand-*")
	if err != nil {
		return "", fmt.Errorf("create candidate sshd staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	// os.MkdirTemp creates a private 0700 directory on Unix.

	keyPath := filepath.Join(tmpDir, "ephemeral_ed25519")
	keygenCmd := exec.CommandContext(ctx, trustedSSHKeygenBin, "-t", "ed25519", "-N", "", "-f", keyPath, "-q") //nolint:gosec // fixed /usr/bin/ssh-keygen with private 0700 temp path
	if out, err := keygenCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("generate ephemeral sshd host key: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	baseDir := filepath.Dir(mainConfigPath)
	canonDropIn := canonicalPath(dropInPath)
	stagedIdx := 0
	stagedMain, err := stageCandidateFile(tmpDir, mainConfigPath, baseDir, canonDropIn, postRevertDropIn, 0, &stagedIdx)
	if err != nil {
		return "", err
	}
	if stagedMain == "" {
		return "", fmt.Errorf("candidate main sshd_config was omitted")
	}

	// Pass host=<clientAddr> (numeric IP, not DNS hostname) so Match Host
	// evaluates consistently with UseDNS no.
	connSpec := fmt.Sprintf("user=%s,host=%s,addr=%s,laddr=%s,lport=%d",
		proof.Account, clientAddr, clientAddr, listenAddr, proof.Port)
	cmd := exec.CommandContext(ctx, trustedSSHDBin, "-T", "-f", stagedMain, "-h", keyPath, "-C", connSpec) //nolint:gosec // fixed /usr/sbin/sshd with staged temp file and ephemeral key
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("sshd -T -C rejected candidate post-revert config: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// CheckPlatformListener verifies that the effective platform listener covers
// proof.Address:proof.Port:
//   - macOS with launchd listeners: checks MacOSLaunchdListeners
//   - Ubuntu 24.04 socket-activated with /etc/systemd/system/ssh.socket(.d/)
//     overrides: checks SocketOverrideListeners
//   - Otherwise (Ubuntu sshd-socket-generator or standalone sshd.service):
//     checks candidate `sshd -T` port/listenaddress/addressfamily.
func CheckPlatformListener(osName string, pl PlatformListener, candidateRaw string, addr string, port int) error {
	if osName == OSMacOS && len(pl.MacOSLaunchdListeners) > 0 {
		return checkListenEntryList(pl.MacOSLaunchdListeners, addr, port, "macOS launchd ssh.plist")
	}
	if pl.SocketActivated && len(pl.SocketOverrideListeners) > 0 {
		return checkListenEntryList(pl.SocketOverrideListeners, addr, port, "systemd ssh.socket override")
	}
	return CheckEffectiveListener(candidateRaw, addr, port)
}

func checkListenEntryList(entries []string, addr string, port int, source string) error {
	wantAddr, err := netip.ParseAddr(addr)
	if err != nil {
		return fmt.Errorf("invalid proven address %q: %w", addr, err)
	}
	wantPort := strconv.Itoa(port)
	for _, raw := range entries {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		// Support bare port entries (systemd ListenStream=22) and macOS
		// launchd SockServiceName=ssh (port 22).
		if strings.EqualFold(trimmed, "ssh") {
			if wantPort == "22" {
				return nil
			}
			continue
		}
		if isAllDigits(trimmed) {
			if trimmed == wantPort {
				return nil
			}
			continue
		}
		host, p, ok := splitListenAddress(trimmed)
		if !ok {
			continue
		}
		if strings.EqualFold(p, "ssh") {
			p = "22"
		}
		if p != "" && p != wantPort {
			continue
		}
		if host == "" || host == wildcardIPv4 || host == "::" || host == "*" {
			if host == wildcardIPv4 && !wantAddr.Is4() {
				continue
			}
			if host == "::" && !wantAddr.Is6() {
				continue
			}
			return nil
		}
		if parsed, pErr := netip.ParseAddr(host); pErr == nil && parsed == wantAddr {
			return nil
		}
	}
	return fmt.Errorf("%s listeners %v do not cover %s:%d", source, entries, addr, port)
}

// CheckEffectiveAccountAndAuth verifies resolved `sshd -T -C` output against
// proof and liveGroups (matching OpenSSH auth.c:allowed_user,
// groupaccess.c:ga_match, and match.c:match_user/match_host_and_ip):
//   - asserts usedns == no
//   - enforces DenyUsers -> AllowUsers -> DenyGroups -> AllowGroups
//   - checks PubkeyAuthentication, KeyAlgorithm (including -cert-v01@openssh.com),
//     AuthenticationMethods multiset satisfiability, AuthorizedKeysFile, and UsePAM.
func CheckEffectiveAccountAndAuth(raw string, proof MeshVPNListenerProof, liveGroups []string) error {
	values := ParseSSHDEffectiveOutput(raw)

	// Gap 1: UseDNS must be "no" so host=<clientAddr> matches OpenSSH Match Host semantics.
	if got := values[kwUseDNS]; len(got) == 0 || strings.ToLower(got[0]) != valNo {
		return fmt.Errorf("effective sshd usedns=%v must be no for numeric host proof", got)
	}

	// Build note (c): require candidate UsePAM == live value when recorded.
	if proof.LiveUsePAM != "" {
		wantPAM := strings.ToLower(strings.TrimSpace(proof.LiveUsePAM))
		got := values[kwUsePAM]
		if len(got) == 0 || strings.ToLower(got[0]) != wantPAM {
			return fmt.Errorf("effective sshd usepam=%v differs from live value %q", got, wantPAM)
		}
	}

	if proof.Account != "" {
		if err := checkAccessLists(values, proof.Account, proof.ClientAddr, liveGroups); err != nil {
			return err
		}
	}

	needsPubkey := proof.RequirePubkey || slices.ContainsFunc(proof.CompletedMethods, func(m string) bool {
		return strings.EqualFold(strings.TrimSpace(m), methodPublicKey)
	})
	if needsPubkey {
		if got := values[kwPubkeyAuth]; len(got) > 0 && strings.ToLower(got[0]) != valYes {
			return fmt.Errorf("effective sshd pubkeyauthentication=%v disables pubkey auth for proven account", got)
		}
		if strings.TrimSpace(proof.KeyAlgorithm) == "" {
			return fmt.Errorf("proven key algorithm is required for pubkey lockout verification")
		}
		if err := checkPubkeyAcceptedAlgorithms(values[kwPubkeyAlgs], proof.KeyAlgorithm); err != nil {
			return err
		}
		if strings.TrimSpace(proof.AuthorizedKeyFile) == "" {
			return fmt.Errorf("proven authorized_keys file path is required for pubkey lockout verification")
		}
		if err := checkAuthorizedKeysFile(values[kwAuthorizedKeys], proof.AuthorizedKeyFile, proof.Account, proof.HomeDir); err != nil {
			return err
		}
	}

	if err := checkAuthenticationMethods(values, proof.CompletedMethods); err != nil {
		return err
	}
	return nil
}

func checkAccessLists(values map[string][]string, account, clientAddr string, liveGroups []string) error {
	for _, pat := range collectTokens(values[kwDenyUsers]) {
		matched, err := matchUserPattern(pat, account, clientAddr)
		if err != nil {
			return fmt.Errorf("invalid denyusers pattern %q: %w", pat, err)
		}
		if matched {
			return fmt.Errorf("effective sshd denyusers pattern %q blocks proven account %q", pat, account)
		}
	}
	allowUsers := collectTokens(values[kwAllowUsers])
	if len(allowUsers) > 0 {
		allowed := false
		for _, pat := range allowUsers {
			matched, err := matchUserPattern(pat, account, clientAddr)
			if err != nil {
				return fmt.Errorf("invalid allowusers pattern %q: %w", pat, err)
			}
			if matched {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("effective sshd allowusers %v drops proven account %q", allowUsers, account)
		}
	}

	for _, pat := range collectTokens(values[kwDenyGroups]) {
		for _, g := range liveGroups {
			// OpenSSH groupaccess.c:ga_match uses */? wildcards only (leading ! is literal).
			if matchWildcard(pat, g) {
				return fmt.Errorf("effective sshd denygroups pattern %q blocks proven account %q (group %q)", pat, account, g)
			}
		}
	}
	allowGroups := collectTokens(values[kwAllowGroups])
	if len(allowGroups) > 0 {
		allowed := false
		for _, pat := range allowGroups {
			for _, g := range liveGroups {
				if matchWildcard(pat, g) {
					allowed = true
					break
				}
			}
			if allowed {
				break
			}
		}
		if !allowed {
			return fmt.Errorf("effective sshd allowgroups %v drops proven account %q (groups %v)", allowGroups, account, liveGroups)
		}
	}
	return nil
}

// matchUserPattern matches OpenSSH match.c:match_user: user part uses */?
// wildcards with literal '!'; negated '!' and CIDR apply ONLY to the host part
// of user@host patterns (invalid CIDR in host part fails closed).
func matchUserPattern(pattern, account, clientAddr string) (bool, error) {
	if userPat, hostPat, hasAt := strings.Cut(pattern, "@"); hasAt {
		if !matchWildcard(userPat, account) {
			return false, nil
		}
		return matchHostPatternList(hostPat, clientAddr)
	}
	return matchWildcard(pattern, account), nil
}

// matchHostPatternList matches OpenSSH match.c:match_host_and_ip / addr_match_list:
// comma-separated host/CIDR entries with optional leading '!' negation. Any
// negated match immediately rejects; any invalid CIDR syntax fails closed.
func matchHostPatternList(hostList, clientAddr string) (bool, error) {
	parsedClient, hasClientIP := parseClientIP(clientAddr)
	positiveMatch := false
	for _, rawEntry := range strings.Split(hostList, ",") {
		entry := strings.TrimSpace(rawEntry)
		if entry == "" {
			continue
		}
		negated := false
		if strings.HasPrefix(entry, "!") {
			negated = true
			entry = entry[1:]
		}
		var matched bool
		if strings.Contains(entry, "/") {
			pfx, err := netip.ParsePrefix(entry)
			if err != nil {
				return false, fmt.Errorf("invalid CIDR %q in host pattern", entry)
			}
			matched = hasClientIP && pfx.Contains(parsedClient)
		} else {
			matched = matchWildcard(entry, clientAddr)
		}
		if matched {
			if negated {
				return false, nil
			}
			positiveMatch = true
		}
	}
	return positiveMatch, nil
}

func parseClientIP(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// matchWildcard implements OpenSSH match.c:match_pattern (* and ? wildcards;
// leading '!' is treated as a literal character).
func matchWildcard(pattern, text string) bool {
	p, t := 0, 0
	starIdx, matchIdx := -1, 0
	for t < len(text) {
		switch {
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == text[t]):
			p++
			t++
		case p < len(pattern) && pattern[p] == '*':
			starIdx = p
			matchIdx = t
			p++
		case starIdx != -1:
			p = starIdx + 1
			matchIdx++
			t = matchIdx
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

func checkAuthenticationMethods(values map[string][]string, completed []string) error {
	chains := collectTokens(values[kwAuthMethods])
	if len(chains) == 0 {
		return nil
	}
	for _, ch := range chains {
		if strings.EqualFold(ch, valAny) {
			return nil
		}
	}
	completedCounts := make(map[string]int, len(completed))
	for _, m := range completed {
		completedCounts[strings.ToLower(strings.TrimSpace(m))]++
	}
	for _, ch := range chains {
		steps := strings.Split(ch, ",")
		needCounts := make(map[string]int, len(steps))
		possible := true
		for _, rawStep := range steps {
			m := strings.ToLower(strings.TrimSpace(rawStep))
			if m == "" {
				continue
			}
			if !isAuthMethodEnabled(values, m) {
				possible = false
				break
			}
			needCounts[m]++
		}
		if !possible {
			continue
		}
		satisfied := true
		for m, need := range needCounts {
			if completedCounts[m] < need {
				satisfied = false
				break
			}
		}
		if satisfied {
			return nil
		}
	}
	return fmt.Errorf("effective sshd authenticationmethods %v not satisfiable by proven completed methods %v", chains, completed)
}

func isAuthMethodEnabled(values map[string][]string, method string) bool {
	switch method {
	case methodPublicKey:
		got := values[kwPubkeyAuth]
		return len(got) == 0 || strings.ToLower(got[0]) == valYes
	case methodKbdInt:
		got := values[kwKbdInteractive]
		return len(got) > 0 && strings.ToLower(got[0]) == valYes
	case methodPassword:
		got := values[kwPasswordAuth]
		return len(got) > 0 && strings.ToLower(got[0]) == valYes
	default:
		return false
	}
}

func checkPubkeyAcceptedAlgorithms(lines []string, keyAlg string) error {
	want := strings.ToLower(strings.TrimSpace(keyAlg))
	var allowed []string
	for _, line := range lines {
		for _, item := range strings.Split(line, ",") {
			t := strings.ToLower(strings.TrimSpace(item))
			if t != "" {
				allowed = append(allowed, t)
			}
		}
	}
	if len(allowed) == 0 {
		return fmt.Errorf("effective sshd pubkeyacceptedalgorithms is missing or empty")
	}
	if slices.Contains(allowed, want) {
		return nil
	}
	return fmt.Errorf("effective sshd pubkeyacceptedalgorithms does not permit proven key algorithm %q", keyAlg)
}

func checkAuthorizedKeysFile(lines []string, provenFile, account, homeDir string) error {
	tokens := collectTokens(lines)
	if len(tokens) == 0 {
		// OpenSSH `sshd -T` emits the default `.ssh/authorized_keys .ssh/authorized_keys2`
		// when unset, and omits `authorizedkeysfile` completely when configured as `none`.
		return fmt.Errorf("effective sshd authorizedkeysfile is empty or none")
	}
	resolvedProven := expandAuthorizedKeysPath(provenFile, account, homeDir)
	for _, tok := range tokens {
		if strings.EqualFold(tok, valNone) {
			return fmt.Errorf("effective sshd authorizedkeysfile is none")
		}
		if expandAuthorizedKeysPath(tok, account, homeDir) == resolvedProven {
			return nil
		}
	}
	return fmt.Errorf("effective sshd authorizedkeysfile %v does not include proven key file %q", tokens, provenFile)
}

func expandAuthorizedKeysPath(raw, account, homeDir string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+1 < len(s) {
			switch s[i+1] {
			case '%':
				b.WriteByte('%')
				i++
				continue
			case 'u':
				if account != "" {
					b.WriteString(account)
					i++
					continue
				}
			case 'h':
				if homeDir != "" {
					b.WriteString(strings.TrimRight(homeDir, "/"))
					i++
					continue
				}
			}
		}
		b.WriteByte(s[i])
	}
	expanded := b.String()
	if homeDir != "" && !filepath.IsAbs(expanded) {
		expanded = filepath.Join(homeDir, expanded)
	}
	return filepath.Clean(expanded)
}

func validateConnSpecToken(label, val string) error {
	for i := 0; i < len(val); i++ {
		c := val[i]
		if c <= 0x20 || c == 0x7f || c == ',' || c == '=' || c == ':' {
			return fmt.Errorf("invalid character in %s %q", label, val)
		}
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func collectTokens(lines []string) []string {
	var out []string
	for _, line := range lines {
		out = append(out, strings.Fields(line)...)
	}
	return out
}

func stageCandidateFile(tmpDir, path, baseDir, canonDropIn string, postRevertDropIn []byte, depth int, nextIdx *int) (string, error) {
	if depth > maxIncludeDepth {
		return "", fmt.Errorf("sshd Include nesting exceeds %d", maxIncludeDepth)
	}
	var raw []byte
	if canonicalPath(path) == canonDropIn {
		if postRevertDropIn == nil {
			return "", nil
		}
		raw = postRevertDropIn
	} else {
		var err error
		raw, err = os.ReadFile(path) //nolint:gosec // configured sshd_config path
		if err != nil {
			return "", fmt.Errorf("read sshd config %s: %w", path, err)
		}
	}

	var out strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		fields, err := splitSSHDTokens(line)
		if err != nil {
			return "", fmt.Errorf("parse %s: %w", path, err)
		}
		if len(fields) > 0 && strings.ToLower(fields[0]) == kwInclude {
			for _, pattern := range fields[1:] {
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join(baseDir, pattern)
				}
				matches, err := filepath.Glob(pattern)
				if err != nil {
					return "", fmt.Errorf("invalid Include pattern %q: %w", pattern, err)
				}
				slices.Sort(matches)
				for _, inc := range matches {
					stagedInc, err := stageCandidateFile(tmpDir, inc, baseDir, canonDropIn, postRevertDropIn, depth+1, nextIdx)
					if err != nil {
						return "", err
					}
					if stagedInc != "" {
						out.WriteString(`Include "` + stagedInc + `"` + "\n")
					}
				}
			}
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}

	*nextIdx++
	dst := filepath.Join(tmpDir, fmt.Sprintf("cfg-%03d.conf", *nextIdx))
	if err := os.WriteFile(dst, []byte(out.String()), fs.FileMode(0o600)); err != nil {
		return "", fmt.Errorf("write staged sshd config: %w", err)
	}
	return dst, nil
}
