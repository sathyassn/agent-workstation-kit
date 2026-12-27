package browsertunnel

import (
	"regexp"
	"strconv"
	"strings"
)

// maxDetail bounds what a message repeats from the log of ssh.
const maxDetail = 200

// ParseForwardReadyLog checks the local ssh -E debug log for the exact SPC-002
// readiness line anchored to `^debug1: Local connections to ` with a strictly
// loopback HOST (127.0.0.1, localhost, [::1], or ::1). The workstation can write into
// this log too, so the line alone proves nothing: Client also reads the sockets of ssh.
func ParseForwardReadyLog(logData []byte, port int) bool {
	pat := regexp.MustCompile(`(?m)^debug1: Local connections to (127\.0\.0\.1|localhost|\[::1\]|::1):` + strconv.Itoa(port) + ` forwarded to remote address\b`)
	return pat.Match(logData)
}

// lastWords is the last thing that ssh said which is not a debug line, in ASCII. The
// workstation can write into this log, so the text is only shown and decides nothing.
func lastWords(logData []byte) string {
	lines := splitLines(string(logData))
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "debug") || strings.HasPrefix(line, "Authenticated to ") || strings.HasPrefix(line, "Transferred: ") || strings.HasPrefix(line, "Bytes per second: ") {
			continue
		}
		text := strconv.QuoteToASCII(line)
		text = text[1 : len(text)-1]
		return text[:min(len(text), maxDetail)]
	}
	return ""
}

func splitLines(text string) []string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

func cutSpace(line string) (key, value string, ok bool) { return strings.Cut(line, " ") }
