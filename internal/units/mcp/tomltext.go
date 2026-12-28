package mcp

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// The edits of a TOML file work on its lines, for the same reason as those of JSON.

// tomlLine is one line of a TOML file.
type tomlLine struct {
	text string // as it stands in the file, with its line end
	// code is the line without its comment. It is empty when the line starts inside
	// a string or a list that an earlier line opened.
	code   string
	inside bool
	// table is the path of the table that a header opens.
	table toml.Key
}

func (l tomlLine) isHeader() bool { return l.table != nil }

// isBlank says that the line is no part of a setting: it is empty or a comment.
func (l tomlLine) isBlank() bool { return !l.inside && l.code == "" }

// tomlScan is where a reader stands between two lines.
type tomlScan struct {
	quote string // the quotes that end the open string
	depth int    // the open lists and inline tables
}

func tomlLines(data []byte) []tomlLine {
	var out []tomlLine
	var at tomlScan
	for _, text := range strings.SplitAfter(string(data), "\n") {
		if text == "" {
			continue // there is nothing after the last line end
		}
		l := tomlLine{text: text, inside: at.quote != "" || at.depth > 0}
		if comment := at.read(text); !l.inside {
			l.code = strings.TrimSpace(text[:comment])
			if strings.HasPrefix(l.code, "[") {
				l.table = keyOf(l.code)
			}
		}
		out = append(out, l)
	}
	return out
}

// keyOf is the path of the only key in a piece of TOML.
func keyOf(code string) toml.Key {
	var tree map[string]any
	meta, err := toml.Decode(code, &tree)
	if err != nil || len(meta.Keys()) == 0 {
		return toml.Key{}
	}
	return meta.Keys()[len(meta.Keys())-1]
}

// read goes over one line and returns where its comment starts.
func (s *tomlScan) read(text string) int {
	for i := 0; i < len(text); i++ {
		rest := text[i:]
		switch {
		case s.quote == "" && rest[0] == '#':
			return i
		case s.quote == "" && (strings.HasPrefix(rest, `"""`) || strings.HasPrefix(rest, `'''`)):
			s.quote = rest[:3]
			i += 2
		case s.quote == "" && (rest[0] == '"' || rest[0] == '\''):
			s.quote = rest[:1]
		case s.quote == "" && (rest[0] == '[' || rest[0] == '{'):
			s.depth++
		case s.quote == "" && (rest[0] == ']' || rest[0] == '}'):
			s.depth = max(0, s.depth-1)
		case s.quote == "":
		case s.quote[0] == '"' && rest[0] == '\\':
			i++ // the next character does not end the string
		case strings.HasPrefix(rest, s.quote):
			i += len(s.quote) - 1
			// Up to two quotes before the three that end a string belong to it.
			for n := 0; len(s.quote) == 3 && n < 2 && i+1 < len(text) && text[i+1] == s.quote[0]; n++ {
				i++
			}
			s.quote = ""
		}
	}
	if len(s.quote) == 1 {
		s.quote = "" // such a string ends with its line
	}
	return len(text)
}

func joinLines(lines []tomlLine) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.text)
	}
	return b.String()
}

// readTOML reads a whole file. An error names only the line, because what stands
// there can be a secret.
func readTOML(data []byte) (map[string]any, error) {
	tree := map[string]any{}
	if _, err := toml.Decode(string(data), &tree); err != nil {
		var at toml.ParseError
		if errors.As(err, &at) && at.Position.Line > 0 {
			return nil, fmt.Errorf("%w: line %d is not valid TOML", ErrBroken, at.Position.Line)
		}
		return nil, fmt.Errorf("%w: it is not valid TOML", ErrBroken)
	}
	return tree, nil
}

func below(table toml.Key, path []string) bool {
	return len(table) >= len(path) && slices.Equal([]string(table[:len(path)]), path)
}

// oneLine says that the file writes a group of tables as one value, name = { ... }.
// Nothing can be added to such a group further down. The reader in this program
// would take it all the same, and the one in Codex would refuse the whole file.
func oneLine(data []byte, name string) bool {
	for _, l := range tomlLines(data) {
		if l.isHeader() {
			return false
		}
		if key, _, ok := strings.Cut(l.code, "="); ok && slices.Equal([]string(keyOf(strings.TrimSpace(key)+" = 0")), []string{name}) {
			return true
		}
	}
	return false
}

// addTable appends a table with an empty line before it. A file whose last line has
// no line end has none afterwards either, so dropTable gives the same bytes back.
func addTable(data []byte, path []string, settings [][2]string) []byte {
	text := string(data)
	ended := text == "" || strings.HasSuffix(text, "\n")
	if !ended {
		text += "\n"
	}
	if text != "" {
		text += "\n"
	}
	text += "[" + strings.Join(path, ".") + "]\n"
	for _, s := range settings {
		text += s[0] + " = " + s[1] + "\n"
	}
	if !ended {
		text = strings.TrimSuffix(text, "\n")
	}
	return []byte(text)
}

// dropTable takes a table and the tables in it out, each with one empty line before
// it. Comments and empty lines after its last setting stay.
func dropTable(data []byte, path []string) []byte {
	lines := tomlLines(data)
	var kept []tomlLine
	for i := 0; i < len(lines); {
		if !lines[i].isHeader() || !below(lines[i].table, path) {
			kept = append(kept, lines[i])
			i++
			continue
		}
		if n := len(kept); n > 0 && strings.TrimSpace(kept[n-1].text) == "" && kept[n-1].isBlank() {
			kept = kept[:n-1]
		}
		end := i + 1
		for j := i + 1; j < len(lines) && !lines[j].isHeader(); j++ {
			if !lines[j].isBlank() {
				end = j + 1
			}
		}
		i = end
	}
	text := joinLines(kept)
	if len(data) > 0 && data[len(data)-1] != '\n' {
		text = strings.TrimSuffix(text, "\n")
	}
	return []byte(text)
}

// setInTable gives settings of one table new values, and takes out those without
// one. The others, and the tables below it, stay.
func setInTable(data []byte, path []string, settings [][2]string, without []string) []byte {
	lines := tomlLines(data)
	from := slices.IndexFunc(lines, func(l tomlLine) bool { return l.isHeader() && slices.Equal([]string(l.table), path) })
	if from < 0 {
		return data
	}
	out := slices.Clone(lines[:from+1])
	out[from].text = strings.TrimRight(out[from].text, "\r\n") + "\n"
	for _, s := range settings {
		out = append(out, tomlLine{text: s[0] + " = " + s[1] + "\n"})
		without = append(slices.Clone(without), s[0])
	}
	dropping, i := false, from+1
	for ; i < len(lines) && !lines[i].isHeader(); i++ {
		if name, _, ok := strings.Cut(lines[i].code, "="); ok && !lines[i].inside {
			key := keyOf(strings.TrimSpace(name) + " = 0")
			dropping = len(key) == 1 && slices.Contains(without, key[0])
		} else if !lines[i].inside {
			dropping = false
		}
		if !dropping {
			out = append(out, lines[i])
		}
	}
	return []byte(joinLines(append(out, lines[i:]...)))
}
