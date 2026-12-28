package gitidentity

import (
	"fmt"
	"strings"
)

// Keys of a Git configuration file, as section.name in lower case.
const (
	gitUserName      = "user.name"
	gitUserEmail     = "user.email"
	gitInclude       = "include.path"
	gitIncludeIf     = "includeif."
	gitIncludeIfPath = ".path"
)

// setting is one key that a Git configuration file sets.
type setting struct {
	key   string
	value string
	line  int // counted from 1
}

// includes reports whether the setting makes Git read another file.
func (s setting) includes() bool {
	return s.key == gitInclude || (strings.HasPrefix(s.key, gitIncludeIf) && strings.HasSuffix(s.key, gitIncludeIfPath))
}

// parseGitConfig lists what a Git configuration file sets, in its order. It
// follows the rules of Git for sections, quotes, comments and lines that go on.
// What Git itself refuses is an error that names the line.
func parseGitConfig(text string) ([]setting, error) {
	s := &scanner{text: strings.ReplaceAll(strings.TrimPrefix(text, "\ufeff"), "\r\n", "\n"), line: 1}
	var out []setting
	section := ""
	for !s.done {
		line := s.line
		c := s.next()
		ok := true
		switch {
		case isSpace(c):
		case c == '#' || c == ';':
			s.skipLine()
		case c == '[':
			section, ok = s.header()
		case isLetter(c):
			var name, value string
			if name, value, ok = s.setting(c); ok {
				if section != "" { // Git also reads a name before the first section
					name = section + "." + name
				}
				out = append(out, setting{key: name, value: value, line: line})
			}
		default:
			ok = false
		}
		if !ok {
			return nil, fmt.Errorf("%w: line %d", ErrUnreadable, line)
		}
	}
	return out, nil
}

// scanner reads one character after the other. At the end of the text it returns
// a line break and sets done.
type scanner struct {
	text string
	at   int
	line int
	done bool
}

func (s *scanner) next() byte {
	if s.at >= len(s.text) {
		s.done = true
		return '\n'
	}
	c := s.text[s.at]
	s.at++
	if c == '\n' {
		s.line++
	}
	return c
}

// skipLine goes to the end of the line. The line break itself comes next.
func (s *scanner) skipLine() {
	if i := strings.IndexByte(s.text[s.at:], '\n'); i >= 0 {
		s.at += i
	} else {
		s.at = len(s.text)
	}
}

// header reads the rest of a section header, such as [user] or
// [includeIf "gitdir:~/work/"]. The section is in lower case, the text in quotes
// as it is.
func (s *scanner) header() (section string, ok bool) {
	var b strings.Builder
	for {
		c := s.next()
		switch {
		case c == ']':
			return b.String(), b.Len() > 0
		case c == '\n':
			return "", false
		case isSpace(c):
			sub, ok := s.subsection()
			return b.String() + "." + sub, ok
		case isLetter(c) || isDigit(c) || c == '-' || c == '.':
			b.WriteByte(lower(c))
		default:
			return "", false
		}
	}
}

func (s *scanner) subsection() (name string, ok bool) {
	c := s.next()
	for c != '\n' && isSpace(c) {
		c = s.next()
	}
	if c != '"' {
		return "", false
	}
	var b strings.Builder
	for {
		switch c = s.next(); c {
		case '\n':
			return "", false
		case '"':
			return b.String(), s.next() == ']'
		case '\\':
			if c = s.next(); c == '\n' {
				return "", false
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
}

// setting reads a name that begins with first, and its value. A name without a
// value has an empty one.
func (s *scanner) setting(first byte) (name, value string, ok bool) {
	b := []byte{lower(first)}
	c := s.next()
	for isLetter(c) || isDigit(c) || c == '-' {
		b = append(b, lower(c))
		c = s.next()
	}
	for c == ' ' || c == '\t' {
		c = s.next()
	}
	if c == '\n' {
		return string(b), "", true
	}
	if c != '=' {
		return "", "", false
	}
	value, ok = s.value()
	return string(b), value, ok
}

func (s *scanner) value() (value string, ok bool) {
	var b []byte
	quoted := false
	// end is the length without the spaces that follow it. Those count only when
	// more of the value comes after them.
	end := 0
	for {
		c := s.next()
		switch {
		case c == '\n':
			return string(b[:end]), !quoted
		case !quoted && isSpace(c):
			if len(b) > 0 {
				b = append(b, c)
			}
			continue
		case !quoted && (c == '#' || c == ';'):
			s.skipLine()
			return string(b[:end]), true
		case c == '"':
			quoted = !quoted
		case c == '\\':
			switch c = s.next(); c {
			case '\n':
				if s.done {
					return "", false
				}
				continue // the value goes on in the next line
			case 'n':
				b = append(b, '\n')
			case 't':
				b = append(b, '\t')
			case 'b':
				b = append(b, '\b')
			case '\\', '"':
				b = append(b, c)
			default:
				return "", false
			}
		default:
			b = append(b, c)
		}
		end = len(b)
	}
}

func isSpace(c byte) bool  { return strings.IndexByte(" \t\n\v\f\r", c) >= 0 }
func isDigit(c byte) bool  { return c >= '0' && c <= '9' }
func isLetter(c byte) bool { return lower(c) >= 'a' && lower(c) <= 'z' }

func lower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// quote writes a value so that Git reads back exactly the same.
func quote(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}
