package firewall

import (
	"slices"
	"strconv"
	"strings"
)

// assignment is one NAME=value line of a section.
type assignment struct{ name, value string }

// avahiFile changes up to three lines of the file of Avahi and keeps every other one.
// Avahi then answers only on the interfaces names, never on private, which can be
// empty, and does not announce the machine as a workstation. An interface that a person
// keeps out stays out, because deny-interfaces counts before allow-interfaces.
func avahiFile(existing string, names []string, private string) string {
	server := []assignment{{"allow-interfaces", strings.Join(names, ",")}}
	deny := strings.FieldsFunc(valueIn(existing, "server", "deny-interfaces"), func(r rune) bool { return r == ',' || r == ' ' })
	if private != "" && !slices.Contains(deny, private) {
		server = append(server, assignment{"deny-interfaces", strings.Join(append(deny, private), ",")})
	}
	return setIn(setIn(existing, "server", server...), "publish", assignment{"publish-workstation", "no"})
}

// namedTwice names the lines that give one of the values of avahiFile a second time. No
// one can tell which of them the person means. It is empty when there are none.
func namedTwice(text string) string {
	lines := map[string][]string{}
	now, number := "", 0
	for line := range strings.Lines(text) {
		number++
		if s := sectionOf(line); s != "" {
			now = s
		} else if a, ok := assigned(line); ok {
			lines[now+" "+a.name] = append(lines[now+" "+a.name], strconv.Itoa(number))
		}
	}
	for _, name := range []string{"server allow-interfaces", "server deny-interfaces", "publish publish-workstation"} {
		if at := lines[name]; len(at) > 1 {
			_, name, _ = strings.Cut(name, " ")
			return "names " + name + " more than once, in the lines " + strings.Join(at, ", ")
		}
	}
	return ""
}

// sectionOf returns the name in "[name]", or "" for another line.
func sectionOf(line string) string {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
		return strings.TrimSpace(line[1 : len(line)-1])
	}
	return ""
}

func assigned(line string) (a assignment, ok bool) {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
		return assignment{}, false
	}
	name, value, ok := strings.Cut(line, "=")
	return assignment{strings.TrimSpace(name), strings.TrimSpace(value)}, ok
}

func valueIn(text, section, name string) string {
	now, value := "", ""
	for line := range strings.Lines(text) {
		if s := sectionOf(line); s != "" {
			now = s
		} else if a, ok := assigned(line); ok && now == section && a.name == name {
			value = a.value
		}
	}
	return value
}

// setIn gives names in one section their values. A name that is not there comes at the
// end of the section, and a section that is not there at the end of the file. Every other
// line stays, and a file without a last line end stays without one. namedTwice has seen
// that no name stands there twice.
func setIn(text, section string, wanted ...assignment) string {
	var out []string
	now, end := "", -1 // end is where a new line of the section goes
	done := map[string]bool{}
	for line := range strings.Lines(text) {
		line = strings.TrimSuffix(line, "\n")
		if s := sectionOf(line); s != "" {
			now = s
		} else if a, ok := assigned(line); ok && now == section {
			if i := slices.IndexFunc(wanted, func(w assignment) bool { return w.name == a.name }); i >= 0 {
				line, done[a.name] = a.name+"="+wanted[i].value, true
			}
		}
		out = append(out, line)
		if now == section && strings.TrimSpace(line) != "" {
			end = len(out)
		}
	}
	if end < 0 {
		out = append(out, "["+section+"]")
		end = len(out)
	}
	var more []string
	for _, w := range wanted {
		if !done[w.name] {
			more = append(more, w.name+"="+w.value)
		}
	}
	last := "\n"
	if text != "" && !strings.HasSuffix(text, "\n") {
		last = ""
	}
	return strings.Join(slices.Insert(out, end, more...), "\n") + last
}
