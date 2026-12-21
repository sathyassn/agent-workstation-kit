package redact

import (
	"bytes"
	"io"
	"regexp"
	"strings"
)

const mask = "[REDACTED]"

// Bound the amount of unredacted output held in memory. A line that cannot
// be inspected in full ends the stream, since it could contain a PEM opener.
const maxLine = 64 * 1024

var (
	pemBoundary = regexp.MustCompile(`-----(BEGIN|END) ([A-Z0-9]+(?:[ -][A-Z0-9]+)*)-----`)
	auth        = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization["']?[ \t]*:[ \t]*).*`)
	address     = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s<>"` + "`" + `]+`)
	pair        = regexp.MustCompile(`(?i)(\b[a-z0-9_-]*(?:password|passwd|passphrase|secret|token|api[-_]?key|access[-_]?key|credential|client[-_]?secret|pwd)[a-z0-9_-]*["']?[ \t]*[:=][ \t]*)(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|"[^\r\n]*|'[^\r\n]*|\S+)`)
	flag        = regexp.MustCompile(`(?i)(--(?:password|passwd|passphrase|secret|token|api[-_]?key|access[-_]?key|client[-_]?secret)[ \t]+)(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|"[^\r\n]*|'[^\r\n]*|\S+)`)
	token       = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{16,}|sk-[A-Za-z0-9_-]{20,}|xox[baprs]-[A-Za-z0-9-]{10,}|tskey-(?:auth|api|client)-[A-Za-z0-9_-]{16,}|(?:AKIA|ASIA)[A-Z0-9]{16}|AIza[A-Za-z0-9_-]{35}|eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*)`)
)

type filter struct {
	pem    string
	inAuth bool
}

func (f *filter) line(line string) string {
	boundaries := pemBoundary.FindAllStringSubmatch(line, -1)
	if f.pem != "" || len(boundaries) > 0 {
		for _, b := range boundaries {
			switch {
			case b[1] == "BEGIN" && f.pem == "":
				f.pem = b[2]
			case b[1] == "END" && b[2] == f.pem:
				f.pem = ""
			}
		}
		return mask
	}
	if f.inAuth && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
		return mask
	}
	f.inAuth = auth.MatchString(line)
	line = auth.ReplaceAllString(line, "${1}"+mask)
	line = address.ReplaceAllStringFunc(line, url)
	line = pair.ReplaceAllString(line, "${1}"+mask)
	line = flag.ReplaceAllString(line, "${1}"+mask)
	return token.ReplaceAllString(line, mask)
}

func url(s string) string {
	start := strings.Index(s, "://") + 3
	beforeSlash, _, _ := strings.Cut(s[start:], "/")
	if at := strings.LastIndexByte(beforeSlash, '@'); at >= 0 {
		// A query or fragment delimiter before @ makes the URL ambiguous.
		// The text after @ could still be part of a query value.
		if strings.ContainsAny(beforeSlash[:at], "?#") {
			return s[:start] + mask
		}
		s = s[:start] + mask + s[start+at:]
	}
	base, query, found := strings.Cut(s, "?")
	if !found || strings.Contains(base, "#") {
		return s
	}
	query, fragment, hasFragment := strings.Cut(query, "#")
	var result strings.Builder
	result.WriteString(base)
	result.WriteByte('?')
	for {
		n := strings.IndexAny(query, "&;")
		field := query
		if n >= 0 {
			field = query[:n]
		}
		if key, _, ok := strings.Cut(field, "="); ok {
			result.WriteString(key)
			result.WriteByte('=')
		}
		if field != "" {
			result.WriteString(mask)
		}
		if n < 0 {
			break
		}
		result.WriteByte(query[n])
		query = query[n+1:]
	}
	if hasFragment {
		result.WriteByte('#')
		result.WriteString(fragment)
	}
	return result.String()
}

// String masks sensitive patterns in a complete message.
func String(s string) string {
	var out strings.Builder
	w := NewWriter(&out)
	_, _ = io.WriteString(w, s)
	_ = w.Close()
	return out.String()
}

// Line masks sensitive patterns and removes line breaks for event text.
func Line(s string) string {
	return strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(String(s))
}

// Writer passes only redacted output to its destination. It separates input
// into complete lines before inspecting them, including across Write calls.
// Both LF and CR end a line, while CRLF is kept as one line ending.
// Use one Writer per stream. Close flushes the last line without closing dst.
type Writer struct {
	dst     io.Writer
	filter  filter
	pending []byte
	afterCR bool
	stopped bool
	err     error
}

// NewWriter returns a redacting stream that writes to dst.
func NewWriter(dst io.Writer) *Writer { return &Writer{dst: dst} }

func (w *Writer) Write(p []byte) (int, error) {
	size := len(p)
	for len(p) > 0 && !w.stopped && w.err == nil {
		if w.afterCR {
			w.afterCR = false
			if p[0] == '\n' {
				w.write("\n")
				p = p[1:]
				continue
			}
		}
		idx := bytes.IndexAny(p, "\r\n")
		part := p
		if idx >= 0 {
			part = p[:idx]
		}
		if len(part) > maxLine-len(w.pending) {
			w.pending = nil
			w.stopped = true
			w.write(mask + "\n")
			break
		}
		w.pending = append(w.pending, part...)
		if idx < 0 {
			break
		}
		delim := p[idx]
		p = p[idx+1:]
		if delim == '\r' {
			w.flush("\r")
			w.afterCR = true
		} else {
			w.flush("\n")
		}
	}
	return size, w.err
}

// Close flushes pending redacted output without closing the destination.
func (w *Writer) Close() error {
	if len(w.pending) > 0 && w.err == nil {
		w.flush("")
	}
	w.stopped = true
	return w.err
}

func (w *Writer) flush(suffix string) {
	line := string(w.pending)
	w.pending = w.pending[:0]
	w.write(w.filter.line(line) + suffix)
}

func (w *Writer) write(s string) {
	if w.err != nil {
		return
	}
	n, err := io.WriteString(w.dst, s)
	if err == nil && n != len(s) {
		err = io.ErrShortWrite
	}
	w.err = err
}

var _ io.WriteCloser = (*Writer)(nil)
