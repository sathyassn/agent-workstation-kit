package ui

import "strings"

const (
	ansiESC = '\x1b'
	ansiBEL = '\x07'
)

// StripANSI removes ANSI escape sequences (CSI, OSC, and 2-byte ESC sequences)
// so plain output never carries terminal colour or cursor controls.
func StripANSI(s string) string {
	if !strings.ContainsRune(s, ansiESC) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != ansiESC {
			b.WriteByte(s[i])
			i++
			continue
		}
		i = skipEscapeSequence(s, i)
	}
	return b.String()
}

// skipEscapeSequence advances past one ESC sequence starting at s[i] == 0x1b.
func skipEscapeSequence(s string, i int) int {
	if i+1 >= len(s) {
		return len(s)
	}
	switch s[i+1] {
	case '[': // CSI: ESC [ params intermediates final(0x40..0x7E)
		j := i + 2
		for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
			j++
		}
		if j < len(s) {
			return j + 1
		}
		return len(s)
	case ']': // OSC: ESC ] ... (BEL or ST = ESC \)
		j := i + 2
		for j < len(s) {
			if s[j] == ansiBEL {
				return j + 1
			}
			if s[j] == ansiESC && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return len(s)
	default: // 2-byte ESC sequence
		return i + 2
	}
}

// SingleLine collapses carriage returns and newlines into single spaces and
// trims trailing whitespace, preventing in-place carriage-return animations
// and multiline injection in single-line logs or events.
func SingleLine(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\r' || c == '\n' {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteByte(c)
		lastSpace = c == ' '
	}
	return strings.TrimRight(b.String(), " ")
}

// sanitizePlain removes ANSI control sequences and flattens line breaks for
// plain single-line fields.
func sanitizePlain(s string) string {
	return SingleLine(StripANSI(s))
}

// sanitizeLines is sanitizePlain for a text whose line breaks matter, such as a
// list of commands to copy. Each line after the first is indented, so that no
// text can look like a message of its own.
func sanitizeLines(s string) string {
	const indent = "  "
	var lines []string
	for line := range strings.Lines(StripANSI(s)) {
		line = SingleLine(line)
		if strings.TrimSpace(line) == "" {
			continue
		}
		if len(lines) > 0 && !strings.HasPrefix(line, indent) {
			line = indent + line
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
