package agentsettings

import (
	"slices"
	"strings"
)

// The edits of a TOML file work on its lines, because everything else in the
// file must stay as the person wrote it. This is the one place that reads the
// lines.

// tomlLine is one line of a TOML file.
type tomlLine struct {
	// text is the line as it stands in the file, with its line end.
	text string
	// code is the line without its comment. It is empty when the line starts
	// inside a string or a list that an earlier line opened. What looks like a
	// setting there is only text.
	code string
	// mark is the line when it is one of the two marks of wskit.
	mark string
}

func (l tomlLine) isHeader() bool { return strings.HasPrefix(l.code, "[") }

// tomlScan is where a reader stands between two lines.
type tomlScan struct {
	quote string // the quotes that end the open string
	depth int    // the open lists and inline tables
}

// tomlLines splits a file. The texts of all lines together are the file.
func tomlLines(raw []byte) []tomlLine {
	var out []tomlLine
	var at tomlScan
	for _, text := range strings.SplitAfter(string(raw), "\n") {
		if text == "" {
			continue // there is nothing after the last line end
		}
		l := tomlLine{text: text}
		inside := at.quote != "" || at.depth > 0
		comment := at.read(text)
		if !inside {
			l.code = strings.TrimSpace(text[:comment])
			if whole := strings.TrimSpace(text); whole == managedBegin || whole == managedEnd {
				l.mark = whole
			}
		}
		out = append(out, l)
	}
	return out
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

// joinTOML puts lines together again.
func joinTOML(parts ...[]tomlLine) []byte {
	var out strings.Builder
	for _, lines := range parts {
		for _, l := range lines {
			out.WriteString(l.text)
		}
	}
	return []byte(out.String())
}

// asLine is text as a whole line.
func asLine(text string) tomlLine { return tomlLine{text: strings.TrimRight(text, "\r\n") + "\n"} }

// endLine makes sure that something can follow the last line.
func endLine(lines []tomlLine) []tomlLine {
	if n := len(lines); n > 0 && !strings.HasSuffix(lines[n-1].text, "\n") {
		lines = slices.Clone(lines)
		lines[n-1].text += "\n"
	}
	return lines
}

// kitBlock finds the block of wskit: the numbers of the lines with its two marks.
func kitBlock(lines []tomlLine) (begin, end int, ok bool) {
	begin = slices.IndexFunc(lines, func(l tomlLine) bool { return l.mark == managedBegin })
	if begin < 0 {
		return 0, 0, false
	}
	end = slices.IndexFunc(lines[begin:], func(l tomlLine) bool { return l.mark == managedEnd })
	return begin, begin + end, end > 0
}

func blockLines(body string) []tomlLine {
	return []tomlLine{asLine(managedBegin), asLine(body), asLine(managedEnd)}
}

// dropBlockWith removes the block of wskit when only these lines are left in it.
func dropBlockWith(raw []byte, left ...string) []byte {
	lines := tomlLines(raw)
	begin, end, ok := kitBlock(lines)
	if !ok || end-begin-1 != len(left) {
		return raw
	}
	for i, want := range left {
		if strings.TrimSpace(lines[begin+1+i].text) != want {
			return raw
		}
	}
	return joinTOML(lines[:begin], lines[end+1:])
}

// topLevelLine returns the line that sets a key before the first table.
func topLevelLine(raw []byte, key string) string {
	for _, l := range tomlLines(raw) {
		if l.isHeader() {
			return ""
		}
		if matchesTOMLKey(l.code, key) {
			return l.text
		}
	}
	return ""
}

// removeTopLevelKeys removes the lines of these keys before the first table.
func removeTopLevelKeys(raw []byte, keys ...string) []byte {
	inTable := false
	return joinTOML(slices.DeleteFunc(tomlLines(raw), func(l tomlLine) bool {
		inTable = inTable || l.isHeader()
		return !inTable && matchesTOMLKey(l.code, keys...)
	}))
}

// insertTopLevel adds a line at the start, where no table can own it.
func insertTopLevel(raw []byte, line string) []byte {
	return joinTOML([]tomlLine{asLine(line)}, tomlLines(raw))
}

// removeTableKey removes the line of a key from one table.
func removeTableKey(raw []byte, header, key string) []byte {
	inTable := false
	return joinTOML(slices.DeleteFunc(tomlLines(raw), func(l tomlLine) bool {
		if l.isHeader() {
			inTable = l.code == header
		}
		return inTable && matchesTOMLKey(l.code, key)
	}))
}

func hasTOMLTable(raw []byte, header string) bool {
	return slices.ContainsFunc(tomlLines(raw), func(l tomlLine) bool { return l.code == header })
}

// tableKeyLine returns the number of the line that sets key in a table, and
// where the table ends. at is -1 without such a line.
func tableKeyLine(lines []tomlLine, header, key string) (at, end int) {
	inTable := false
	for i, l := range lines {
		switch {
		case l.isHeader() && inTable:
			return -1, i
		case l.isHeader():
			inTable = l.code == header
		case inTable && matchesTOMLKey(l.code, key):
			return i, i + 1
		}
	}
	return -1, len(lines)
}

func tomlTableHasKeyValue(raw []byte, header, key, want string) bool {
	lines := tomlLines(raw)
	at, _ := tableKeyLine(lines, header, key)
	if at < 0 {
		return false
	}
	_, value, _ := strings.Cut(lines[at].code, "=")
	return strings.TrimSpace(value) == want
}

func upsertKeyInTOMLTable(raw []byte, header, key, value string) []byte {
	lines := endLine(tomlLines(raw))
	line := asLine(key + " = " + value)
	at, end := tableKeyLine(lines, header, key)
	if at >= 0 {
		lines[at] = line
		return joinTOML(lines)
	}
	return joinTOML(lines[:end], []tomlLine{line}, lines[end:])
}

// upsertTopLevelManagedBlock writes the block of wskit with top-level keys. A
// new block goes before the first table, so that no table owns the keys.
func upsertTopLevelManagedBlock(raw []byte, body string) []byte {
	lines := tomlLines(raw)
	if begin, end, ok := kitBlock(lines); ok {
		return joinTOML(lines[:begin], blockLines(body), lines[end+1:])
	}
	table := slices.IndexFunc(lines, tomlLine.isHeader)
	if table < 0 {
		return joinTOML(endLine(lines), blockLines(body))
	}
	return joinTOML(lines[:table], blockLines(body), []tomlLine{asLine("")}, lines[table:])
}

// addToBlock puts lines at the start of the block of wskit, or into a new one.
func addToBlock(raw []byte, body string) []byte {
	lines := tomlLines(raw)
	if begin, _, ok := kitBlock(lines); ok {
		return joinTOML(lines[:begin+1], []tomlLine{asLine(body)}, lines[begin+1:])
	}
	return upsertTopLevelManagedBlock(raw, body)
}

// appendBlock writes a block with a table at the end. What stands in an earlier
// block stays, without the marks: wskit did not write it.
func appendBlock(raw []byte, body string) []byte {
	lines := tomlLines(raw)
	if begin, end, ok := kitBlock(lines); ok {
		lines = slices.Concat(lines[:begin], lines[begin+1:end], lines[end+1:])
	}
	return joinTOML(endLine(lines), blockLines(body))
}

// keepForeignLines moves lines that wskit did not write out of its block. Codex
// can add a setting there, because it writes after the last top-level key. A mark
// inside the block is no line of a person: outside, it would start another block.
func keepForeignLines(raw []byte) []byte {
	lines := tomlLines(raw)
	begin, end, ok := kitBlock(lines)
	if !ok {
		return raw
	}
	var own, foreign []tomlLine
	for _, l := range lines[begin+1 : end] {
		if matchesTOMLKey(l.code, codexApprovalKey, codexPermsKey) || l.code == codexReviewerLine() {
			own = append(own, l)
		} else if l.mark == "" {
			foreign = append(foreign, l)
		}
	}
	if strings.TrimSpace(string(joinTOML(foreign))) == "" {
		return raw
	}
	return joinTOML(lines[:begin], foreign, lines[begin:begin+1], own, lines[end:])
}

func matchesTOMLKey(code string, keys ...string) bool {
	for _, k := range keys {
		if rest, ok := strings.CutPrefix(code, k); ok && strings.HasPrefix(strings.TrimSpace(rest), "=") {
			return true
		}
	}
	return false
}
