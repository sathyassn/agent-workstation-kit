package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// The edits of a JSON file work on its text, because everything else in the file
// must stay as the program or the person wrote it.

const (
	jsonSpace = " \t\r\n"
	twoSpaces = "  "
)

// member is one name with its value in a JSON object, with their places in the text.
type member struct {
	name                       string
	keyStart, valStart, valEnd int
}

// object is a JSON object in a text. open and end are the places of its braces.
type object struct {
	open, end int
	members   []member
}

func (o object) find(name string) (int, bool) {
	for i, m := range o.members {
		if m.name == name {
			return i, true
		}
	}
	return 0, false
}

func skip(data []byte, at int, chars string) int {
	for at < len(data) && strings.IndexByte(chars, data[at]) >= 0 {
		at++
	}
	return at
}

// scanObject reads the object that starts at or after at. A name that is there
// twice is an error, because an edit would change only one of the two.
func scanObject(data []byte, at int) (object, error) {
	at = skip(data, at, jsonSpace)
	o := object{open: at}
	dec := json.NewDecoder(bytes.NewReader(data[at:]))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return o, fmt.Errorf("%w: it does not hold a JSON object", ErrBroken)
	}
	pos := at + int(dec.InputOffset())
	for dec.More() {
		m := member{keyStart: skip(data, pos, jsonSpace+",")}
		tok, err := dec.Token()
		name, ok := tok.(string)
		if err != nil || !ok {
			return o, brokenAt(data, at+int(dec.InputOffset()))
		}
		m.name = name
		if _, twice := o.find(name); twice {
			return o, fmt.Errorf("%w: a name is there twice, line %d", ErrBroken, lineAt(data, m.keyStart))
		}
		m.valStart = skip(data, at+int(dec.InputOffset()), jsonSpace+":")
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return o, brokenAt(data, m.valStart)
		}
		pos = at + int(dec.InputOffset())
		m.valEnd = pos
		o.members = append(o.members, m)
	}
	if _, err := dec.Token(); err != nil {
		return o, brokenAt(data, pos)
	}
	o.end = at + int(dec.InputOffset()) - 1
	return o, nil
}

func lineAt(data []byte, at int) int { return bytes.Count(data[:min(at, len(data))], []byte("\n")) + 1 }

// brokenAt names only the line. What stands there can be a secret.
func brokenAt(data []byte, at int) error {
	return fmt.Errorf("%w: line %d is not valid JSON", ErrBroken, lineAt(data, at))
}

// readJSON reads a whole file. Numbers keep their text.
func readJSON(data []byte) (map[string]any, error) {
	root, err := scanObject(data, 0)
	if err != nil {
		return nil, err
	}
	if rest := skip(data, root.end+1, jsonSpace); rest < len(data) {
		return nil, brokenAt(data, rest)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var tree map[string]any
	if err := dec.Decode(&tree); err != nil && err != io.EOF {
		return nil, brokenAt(data, int(dec.InputOffset()))
	}
	return tree, nil
}

// layout says how an object is written: each member on a line of its own with
// indent before it, or all on one line.
type layout struct {
	lines               bool
	indent, outer, step string
}

// layoutOf reads the layout of o from the space before its last member. An empty
// object gets the one of the text around it.
func layoutOf(data []byte, o object, around layout) layout {
	if len(o.members) == 0 {
		return layout{lines: around.lines, indent: around.indent + around.step, outer: around.indent, step: around.step}
	}
	key := o.members[len(o.members)-1].keyStart
	start := len(bytes.TrimRight(data[:key], jsonSpace))
	space := string(data[start:key])
	at := strings.LastIndexByte(space, '\n')
	l := layout{lines: at >= 0, step: around.step, outer: around.indent}
	if l.lines {
		l.indent = space[at+1:]
		if step, ok := strings.CutPrefix(l.indent, around.indent); ok && step != "" {
			l.step = step
		}
	}
	return l
}

// insideRoot is the layout inside the object of a whole file.
func insideRoot(data []byte, root object) layout {
	return layoutOf(data, root, layout{lines: true, step: twoSpaces})
}

// write renders a value as it stands inside an object with this layout.
func (l layout) write(value []byte) []byte {
	var b bytes.Buffer
	if !l.lines || json.Indent(&b, value, l.indent, l.step) != nil {
		return value
	}
	return b.Bytes()
}

func splice(data []byte, from, to int, with string) []byte {
	out := make([]byte, 0, len(data)+len(with))
	out = append(out, data[:from]...)
	out = append(out, with...)
	return append(out, data[to:]...)
}

// putMember sets a member of o. A new one goes to the end, so that taking it out
// again gives the text from before.
func putMember(data []byte, o object, l layout, name string, value []byte) []byte {
	if i, ok := o.find(name); ok {
		return splice(data, o.members[i].valStart, o.members[i].valEnd, string(l.write(value)))
	}
	colon := ":"
	if l.lines {
		colon = ": "
	}
	text := string(encodeJSON(name)) + colon + string(l.write(value))
	if n := len(o.members); n > 0 {
		last := o.members[n-1]
		start := len(bytes.TrimRight(data[:last.keyStart], jsonSpace))
		return splice(data, last.valEnd, last.valEnd, ","+string(data[start:last.keyStart])+text)
	}
	if l.lines {
		text = "\n" + l.indent + text + "\n" + l.outer
	}
	return splice(data, o.open+1, o.end, text)
}

// dropMember takes a member out of o.
func dropMember(data []byte, o object, name string) []byte {
	i, ok := o.find(name)
	switch {
	case !ok:
		return data
	case len(o.members) == 1:
		return splice(data, o.open+1, o.end, "")
	case i == 0:
		return splice(data, o.members[0].keyStart, o.members[1].keyStart, "")
	}
	return splice(data, o.members[i-1].valEnd, o.members[i].valEnd, "")
}
