package redact

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Replacement is the canonical placeholder written in place of redacted secrets.
const Replacement = "[REDACTED]"

var (
	// Known provider token and key shapes (anywhere in a string).
	knownTokenPatterns = []*regexp.Regexp{
		regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[^\s]*`),
		regexp.MustCompile(`(?i)\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9_]{8,}`),
		regexp.MustCompile(`(?i)\bgithub_pat_[A-Za-z0-9_]{8,}`),
		regexp.MustCompile(`(?i)\b(?:glpat|glptt|glcbt|gldt|glrt)-[A-Za-z0-9_=-]{8,}`),
		regexp.MustCompile(`(?i)\batatt[A-Za-z0-9_=-]{8,}`),
		regexp.MustCompile(`\bsk-(?:ant-)?[A-Za-z0-9_-]{12,}`),
		regexp.MustCompile(`\bxai-[A-Za-z0-9_-]{12,}`),
		regexp.MustCompile(`\bpypi-[A-Za-z0-9_-]{12,}`),
		regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
		regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`),
		regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`),
		regexp.MustCompile(`\btskey-[a-z]+-[A-Za-z0-9-]{10,}\b`),
	}

	// Authorization / Bearer / Basic headers and credentials.
	authSchemePattern = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+([A-Za-z0-9._~+/=-]{6,})`)

	// URL userinfo credentials: scheme://user:pass@host
	urlCredPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^\s/@:]+:[^\s/@]+)(@)`)

	// Environment or key=value assignments whose key names a secret.
	secretAssignPattern = regexp.MustCompile(
		`(?i)(^|[\s,'";(])([A-Za-z0-9_.-]*(?:token|secret|password|passwd|api[_-]?key|apikey|auth[_-]?header|authorization|cookie|private[_-]?key|credential|access[_-]?key)[A-Za-z0-9_.-]*)(=)('[^']*'|"[^"]*"|[^\s'",;)]+)`,
	)

	// CLI flags that take a secret or credential value as the next argument or
	// via =value (including curl -u/--user/--proxy-user and -H/--header).
	secretFlagPattern = regexp.MustCompile(
		`(?i)(^|\s)(--?(?:token|secret|password|passwd|api-key|apikey|auth-token|access-token|bearer|oauth2-bearer|private-key|client-secret|user|proxy-user|header|cookie)|-[uUHb])(?:\s+|=)('[^']*'|"[^"]*"|[^\s'"]+)`,
	)

	// Attached short-flag credentials such as curl -uuser:pass or -Uuser:pass.
	attachedUserFlagPattern = regexp.MustCompile(
		`(^|\s)(-[uU])([^\s'"]+:[^\s'"]+)`,
	)

	envAssignToken   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	safeAttachResume = regexp.MustCompile(`^agentctl attach [a-zA-Z0-9][a-zA-Z0-9_.-]{0,63} [a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
)

// Text redacts recognised credentials, tokens, URL passwords, Authorization
// headers, and secret key/flag arguments from s while preserving ordinary
// command names and non-secret flags.
func Text(s string) string {
	out := s
	for _, re := range knownTokenPatterns {
		out = re.ReplaceAllString(out, Replacement)
	}
	out = authSchemePattern.ReplaceAllString(out, "$1 "+Replacement)
	out = urlCredPattern.ReplaceAllString(out, "$1"+Replacement+"$3")
	out = secretAssignPattern.ReplaceAllString(out, "$1$2$3"+Replacement)
	out = secretFlagPattern.ReplaceAllString(out, "$1$2 "+Replacement)
	out = attachedUserFlagPattern.ReplaceAllString(out, "$1$2"+Replacement)
	return out
}

// Line redacts secrets from s and collapses newlines, tabs, and control
// characters so the result is a safe single-line string suitable for logs and
// contract.Event.Text.
func Line(s string) string {
	redacted := Text(s)
	trimmed := strings.TrimSpace(redacted)
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, trimmed)
}

// CommandSummary converts a raw command string into a privacy-safe summary
// containing only the executable basename (and, for well-known developer tools,
// one bare safe subcommand word such as "go test" or "cargo build"). Leading
// KEY=VALUE environment assignments and all flags, headers, URLs, credentials,
// and positional arguments are dropped so arbitrary secrets (such as
// `curl --user name:VALUE`) can never reach logs or events.
func CommandSummary(raw string) string {
	return CommandSummaryArgv(splitShellTokens(raw))
}

// CommandSummaryArgv converts an argv slice into a privacy-safe command summary
// while preserving argument boundaries (so spaces inside argv[0] are never
// re-split). Leading KEY=VALUE environment assignments and all flags, headers,
// URLs, credentials, and positional arguments are dropped.
func CommandSummaryArgv(tokens []string) string {
	summary, _ := CommandSummaryArgvCount(tokens)
	return summary
}

// CommandSummaryArgvCount returns the privacy-safe command summary together
// with the count of omitted trailing arguments for preview rendering.
func CommandSummaryArgvCount(tokens []string) (string, int) {
	idx := 0
	for idx < len(tokens) && envAssignToken.MatchString(tokens[idx]) {
		idx++
	}
	if idx >= len(tokens) {
		return "", len(tokens)
	}
	prog := cleanCommandToken(tokens[idx])
	if prog == "" {
		return "", len(tokens)
	}
	omitted := len(tokens) - (idx + 1)
	if idx+1 < len(tokens) {
		sub := tokens[idx+1]
		if isKnownSafeSubcommand(prog, sub) {
			return Line(prog + " " + sub), omitted - 1
		}
	}
	return Line(prog), omitted
}

// ResumePreviewSummary renders a preview-safe representation of a resume
// command. Structured `agentctl attach <target> <session>` commands are
// redacted with Line before quoting so identifiers matching token patterns are
// never echoed; arbitrary explicit resume commands are reduced to their
// privacy-safe command summary with all raw arguments omitted (TSK-045 H7).
func ResumePreviewSummary(resume string) string {
	trimmed := strings.TrimSpace(resume)
	if safeAttachResume.MatchString(trimmed) {
		return strconv.Quote(Line(trimmed))
	}
	summary := CommandSummary(trimmed)
	if summary == "" {
		return "configured(arguments omitted)"
	}
	return "configured(summary=" + strconv.Quote(summary) + ", arguments omitted)"
}

func cleanCommandToken(tok string) string {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return ""
	}
	tok = path.Base(strings.ReplaceAll(tok, "\\", "/"))
	if tok == "." || tok == "/" || tok == "" {
		return ""
	}
	return Line(tok)
}

func isKnownSafeSubcommand(prog, sub string) bool {
	if strings.HasPrefix(sub, "-") || strings.ContainsAny(sub, ":=@/") {
		return false
	}
	var allowed string
	switch strings.ToLower(prog) {
	case "go":
		allowed = "build test vet run install generate mod list fmt tool doc env version clean"
	case "cargo":
		allowed = "build test check clippy run fmt doc bench clean fetch update tree"
	case "npm", "pnpm", "yarn":
		allowed = "install ci test build run lint check pack publish audit list outdated"
	case "git":
		allowed = "status diff log fetch pull push clone checkout switch branch commit merge rebase show rev-parse ls-files"
	case "xcodebuild":
		allowed = "build test clean analyze archive build-for-testing test-without-building" //nolint:misspell // xcodebuild CLI subcommand spelling
	case "dotnet":
		allowed = "build test run restore publish pack clean format"
	case "mvn", "gradle":
		allowed = "compile test build check verify package install clean assemble"
	case "wskit":
		allowed = "plan apply verify revert doctor next config resource-limits version"
	case "agentctl":
		allowed = "attach list status shell start stop"
	case "docker", "podman":
		allowed = "build run exec ps images pull push compose inspect logs stop rm"
	case "kubectl":
		allowed = "get describe apply delete logs exec rollout top wait"
	default:
		return false
	}
	return slices.Contains(strings.Fields(allowed), sub)
}

func splitShellTokens(s string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	inToken := false
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case unicode.IsSpace(r):
			if inToken {
				out = append(out, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteRune(r)
			inToken = true
		}
	}
	if inToken {
		out = append(out, cur.String())
	}
	return out
}
