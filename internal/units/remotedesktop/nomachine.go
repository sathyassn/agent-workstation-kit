package remotedesktop

import (
	"fmt"
	"slices"
	"strings"
)

// NoMachine configuration directives managed by this unit.
const (
	DirectiveCreateDisplay              = "CreateDisplay"
	DirectiveEnableScreenBlanking       = "EnableScreenBlanking"
	DirectiveEnableScreenBlankingEffect = "EnableScreenBlankingEffect"
	DirectiveEnableLockScreen           = "EnableLockScreen"

	nmBoolTrue  = "1"
	nmBoolFalse = "0"

	pamKeyringModule = "pam_gnome_keyring.so"
	pamAutoStartFlag = "auto_start"
)

// Directive is one NoMachine key-value entry in server.cfg or node.cfg.
type Directive struct {
	Key   string
	Value string
}

// ApplyDirectives updates content so every directive in directives is set to
// its exact value without leaving duplicate active occurrences of the same
// key. Unrelated lines and comments remain intact.
//
// Matching rules per key:
//   - If one or more active (uncommented) lines set the key, the first active
//     line is replaced in place and any later duplicate active lines for that
//     key are commented out so NoMachine sees one unambiguous setting.
//   - Otherwise, if a commented template line (`#Key ...` or `# Key ...`) sets
//     the key, the first commented line is uncommented and updated in place.
//   - Otherwise, the key-value line is appended cleanly at the end of the file.
func ApplyDirectives(content string, directives []Directive) string {
	hadTrailingNewline := strings.HasSuffix(content, "\n")
	var lines []string
	if content != "" {
		trimmed := strings.TrimSuffix(content, "\n")
		lines = strings.Split(trimmed, "\n")
	}

	for _, d := range directives {
		rendered := d.Key + " " + d.Value
		activeIdx := -1
		commentIdx := -1

		for i, line := range lines {
			k, active, ok := parseDirectiveLine(line)
			if !ok || k != d.Key {
				continue
			}
			if active {
				if activeIdx == -1 {
					activeIdx = i
				} else {
					lines[i] = "# " + strings.TrimSpace(line) + " (superseded by wskit remote-desktop)"
				}
			} else if commentIdx == -1 {
				commentIdx = i
			}
		}

		switch {
		case activeIdx >= 0:
			lines[activeIdx] = rendered
		case commentIdx >= 0:
			lines[commentIdx] = rendered
		default:
			lines = append(lines, rendered)
		}
	}

	if len(lines) == 0 {
		return ""
	}
	out := strings.Join(lines, "\n")
	if hadTrailingNewline || content == "" || len(directives) > 0 {
		out += "\n"
	}
	return out
}

// ParseDirectives extracts all active (uncommented) directives from a
// NoMachine server.cfg or node.cfg file, preserving every occurrence in order
// so verification can detect duplicate or conflicting active keys.
func ParseDirectives(content string) map[string][]string {
	out := make(map[string][]string)
	for _, line := range strings.Split(content, "\n") {
		key, val, active, ok := parseDirectiveKeyValue(line)
		if !ok || !active {
			continue
		}
		out[key] = append(out[key], val)
	}
	return out
}

func parseDirectiveLine(line string) (key string, active bool, ok bool) {
	k, _, act, parsed := parseDirectiveKeyValue(line)
	return k, act, parsed
}

func parseDirectiveKeyValue(line string) (key, value string, active, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", "", false, false
	}
	active = true
	body := trimmed
	if strings.HasPrefix(body, "#") {
		active = false
		body = strings.TrimSpace(strings.TrimPrefix(body, "#"))
		if body == "" || strings.HasPrefix(body, "#") {
			return "", "", false, false
		}
	}
	fields := splitDirective(body)
	if len(fields) < 2 {
		return "", "", false, false
	}
	key = fields[0]
	if !isDirectiveKey(key) {
		return "", "", false, false
	}
	value = fields[1]
	return key, value, active, true
}

func splitDirective(s string) []string {
	idx := strings.IndexAny(s, " \t")
	if idx < 0 {
		return []string{s}
	}
	key := s[:idx]
	rest := strings.TrimSpace(s[idx+1:])
	if rest == "" {
		return []string{key}
	}
	return []string{key, rest}
}

func isDirectiveKey(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

func nmBool(v bool) string {
	if v {
		return nmBoolTrue
	}
	return nmBoolFalse
}

// ServerDirectives returns the exact NoMachine server.cfg directives for s.
func ServerDirectives(s Settings) []Directive {
	createDisplay := nmBool(s.Mode == ModeVirtual)
	lockScreen := nmBool(s.LockOnDisconnect)
	return []Directive{
		{Key: DirectiveCreateDisplay, Value: createDisplay},
		{Key: DirectiveEnableLockScreen, Value: lockScreen},
	}
}

// NodeDirectives returns the exact NoMachine node.cfg directives for s.
func NodeDirectives(s Settings) []Directive {
	return []Directive{
		{Key: DirectiveEnableScreenBlanking, Value: nmBool(s.ScreenBlanking)},
		{Key: DirectiveEnableScreenBlankingEffect, Value: nmBool(s.ScreenBlankingEffect)},
	}
}

// VerifyDirectives checks that every wanted directive appears exactly once in
// content with the exact expected value. To avoid disclosing host paths or
// account names that may appear in local files, diagnostics report only the
// directive name and mismatch without echoing raw host values.
func VerifyDirectives(content string, want []Directive) []string {
	parsed := ParseDirectives(content)
	var issues []string
	for _, d := range want {
		vals, ok := parsed[d.Key]
		if !ok || len(vals) == 0 {
			issues = append(issues, fmt.Sprintf("missing %s (expected %s)", d.Key, d.Value))
			continue
		}
		if len(vals) > 1 {
			issues = append(issues, fmt.Sprintf("duplicate active %s (%d entries)", d.Key, len(vals)))
			continue
		}
		if vals[0] != d.Value {
			issues = append(issues, fmt.Sprintf("%s does not match expected value %s", d.Key, d.Value))
		}
	}
	return issues
}

// HasPAMKeyringAutoStart reports whether a Linux PAM file (such as
// /etc/pam.d/nx) contains an active session line that invokes
// pam_gnome_keyring.so with auto_start, which can start a second
// gnome-keyring-daemon on remote login.
func HasPAMKeyringAutoStart(content string) bool {
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.Index(line, "#"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		moduleType := strings.TrimPrefix(fields[0], "-")
		if moduleType != "session" {
			continue
		}
		if slices.Contains(fields[2:], pamKeyringModule) && slices.Contains(fields[2:], pamAutoStartFlag) {
			return true
		}
	}
	return false
}
