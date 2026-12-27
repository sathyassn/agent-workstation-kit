package ssh

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// maxIncludeDepth is the limit of sshd.
const maxIncludeDepth = 16

var errUnreadable = errors.New("wskit cannot read the settings of the SSH server")

// directive is one line of the settings of sshd.
type directive struct {
	file, keyword string
	args          []string
	// when are the conditions of the Match lines above it. nil is a line outside of a
	// Match. A line below a Match, also below "Match all", counts before the others.
	when []string
}

// reading is what sshd reads, in its order. For most keywords the first value
// counts. AllowUsers, Port and ListenAddress add up.
type reading struct {
	lines []directive
	// at is where sshd reads the file of the kit, or -1 when it reads it only below a
	// Match or not at all. The lines of that file are not in lines.
	at int
}

type reader struct {
	host platform.HostReader
	// main is the first file, and own the file of the kit.
	main, own string
	// etc is the real path of /etc. On macOS /etc is a link.
	etc string
	out reading
}

func readSettings(host platform.HostReader, main, own string) (reading, error) {
	r := reader{host: host, main: main, own: own, etc: strings.TrimSuffix(path.Dir(path.Dir(main)), "/"), out: reading{at: -1}}
	if err := r.file(main, 0, nil); err != nil {
		return reading{}, err
	}
	return r.out, nil
}

// file reads one file. outer are the conditions under which it is read. A Match counts
// only up to the end of the file that it is in.
func (r *reader) file(name string, depth int, outer []string) error {
	if depth > maxIncludeDepth {
		return fmt.Errorf("%w: %s is included too deep", errUnreadable, name)
	}
	// sshd follows a link, and macOS has one of its own here: /etc/ssh/crypto.conf.
	text, err := r.host.TextOfSystem(name)
	if err != nil {
		return fmt.Errorf("%w: %w", errUnreadable, err)
	}
	when := outer
	for line := range strings.Lines(text) {
		words, err := splitWords(line)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", errUnreadable, name, err)
		}
		if len(words) == 0 {
			continue
		}
		keyword := strings.ToLower(words[0])
		switch keyword {
		case kwMatch:
			when = slices.Concat(outer, words[1:])
			if when == nil {
				return fmt.Errorf("%w: %s has a Match without a condition", errUnreadable, name)
			}
		case kwInclude:
			for _, pattern := range words[1:] {
				if err := r.include(pattern, depth, when); err != nil {
					return err
				}
			}
		default:
			r.out.lines = append(r.out.lines, directive{file: name, keyword: keyword, args: words[1:], when: when})
		}
	}
	return nil
}

func (r *reader) include(pattern string, depth int, when []string) error {
	if !strings.HasPrefix(pattern, "/") {
		pattern = path.Join(path.Dir(r.main), pattern)
	}
	if rest, ok := strings.CutPrefix(pattern, "/etc/"); ok {
		pattern = r.etc + "/" + rest
	}
	dir, last := path.Split(pattern)
	dir = strings.TrimSuffix(dir, "/")
	if strings.ContainsAny(dir, "*?[") {
		return fmt.Errorf("%w: Include %s has a pattern for a folder", errUnreadable, pattern)
	}
	names, err := r.host.Names(dir)
	if err != nil {
		return fmt.Errorf("%w: %w", errUnreadable, err)
	}
	ownDir, own := path.Split(r.own)
	if dir+"/" == ownDir && !slices.Contains(names, own) {
		names = append(names, own)
	}
	slices.Sort(names)
	for _, name := range names {
		ok, err := filepath.Match(last, name)
		if err != nil {
			return fmt.Errorf("%w: Include %s: %w", errUnreadable, pattern, err)
		}
		// A pattern does not find a hidden file.
		if !ok || (strings.HasPrefix(name, ".") && !strings.HasPrefix(last, ".")) {
			continue
		}
		file := dir + "/" + name
		if file == r.own {
			if r.out.at < 0 && when == nil {
				r.out.at = len(r.out.lines)
			}
			continue
		}
		if err := r.file(file, depth+1, when); err != nil {
			return err
		}
	}
	return nil
}

// splitWords splits a line as sshd does: quotes hold a word together, # begins a
// comment, and an = may stand after the keyword.
func splitWords(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	open, inWord := rune(0), false
	end := func() {
		if inWord {
			words = append(words, word.String())
			word.Reset()
			inWord = false
		}
	}
	for _, c := range strings.TrimSpace(line) {
		switch {
		case open != 0 && c == open:
			open = 0
		case open != 0:
			word.WriteRune(c)
		case c == '#' && !inWord:
			return words, nil
		case c == '"' || c == '\'':
			open, inWord = c, true
		case c == ' ' || c == '\t':
			end()
		case c == '=' && (len(words) == 0 || (len(words) == 1 && !inWord)):
			end()
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	if open != 0 {
		return nil, errors.New("a quote does not end")
	}
	end()
	return words, nil
}

const takeOut = "Take the line out first"

// conflicts compares the settings of others with those of c. blocked are those that make
// the lines of the kit wrong, that keep a named account out, or that wskit cannot judge.
// notes are those that a person should know.
func (r reading) conflicts(c config, groups groupsOf) (blocked, notes []string) {
	if r.at < 0 {
		blocked = append(blocked, "The SSH server does not read the folder of its extra settings, or only below a Match, so the settings of the kit would do nothing. "+
			"Add the line Include /etc/ssh/sshd_config.d/*.conf at the top of the file sshd_config first")
	}
	wanted := map[string]string{}
	for _, d := range c.directives() {
		wanted[d.keyword] = strings.Join(d.args, " ")
	}
	for i, d := range r.lines {
		value := strings.Join(d.args, " ")
		want, ours := wanted[canonicalKeyword(d.keyword)]
		what := d.file + " sets " + d.keyword + " " + d.shown()
		touched := slices.DeleteFunc(slices.Clone(c.users), func(name string) bool { return !d.touches(name, groups) })
		if d.when != nil {
			what += " below a Match"
		}
		switch d.keyword {
		case kwAllowUsers:
			// A list that names nobody whom the kit keeps out changes nothing.
			if d.when != nil || slices.ContainsFunc(d.args, func(name string) bool { return !slices.Contains(c.users, name) }) {
				blocked = append(blocked, what+". The SSH server adds these accounts to those of the kit. "+takeOut)
			}
			continue
		case kwPort:
			if !c.mac && value != want {
				blocked = append(blocked, what+", so the SSH server would listen on that port too. "+takeOut+", or name this port in "+string(KeyPort))
			}
			continue
		case kwListenAddress:
			switch {
			case c.mac:
			case c.listensElsewhere(value):
				blocked = append(blocked, what+", so the SSH server would listen where the options do not say so. "+takeOut)
			case c.address == "":
				notes = append(notes, what+", so the SSH server listens only on the addresses that are named so")
			}
			continue
		case kwDenyUsers, kwDenyGroups, kwAllowGroups:
			values := d.args
			if d.when == nil {
				values = r.all(d.keyword)
			}
			out := slices.DeleteFunc(touched, func(name string) bool { return !keepsOut(d.keyword, values, name, groups) })
			if len(out) > 0 {
				blocked = append(blocked, what+", which can keep out "+strings.Join(out, ", ")+". "+takeOut+", or take the name out of "+string(KeyAllowUsers))
			}
			continue
		case kwMethods:
			if value != want && (d.when != nil || i < r.at || value != valAny) {
				blocked = append(blocked, what+". The kit lets people in with a key and nothing else, so this line would count wrongly or be lost. "+takeOut)
			}
			continue
		}
		switch {
		case !ours && d.when != nil && !harmless(d.keyword) && len(touched) > 0:
			blocked = append(blocked, what+", and wskit cannot judge what that means for "+strings.Join(touched, ", ")+". "+takeOut)
		case !ours || strings.EqualFold(value, want):
		case d.when != nil:
			blocked = append(blocked, what+". That counts for some connections instead of the kit. "+takeOut)
		case i < r.at:
			blocked = append(blocked, what+", and the SSH server reads it before the kit, so it counts. "+takeOut)
		}
	}
	return blocked, notes
}

// all are the values of a setting that adds up, from every line outside of a Match.
func (r reading) all(keyword string) (values []string) {
	for _, d := range r.lines {
		if d.keyword == keyword && d.when == nil {
			values = append(values, d.args...)
		}
	}
	return values
}

// shown is the value of d without an address, so no preview has one.
func (d directive) shown() string {
	if d.keyword == kwListenAddress {
		return "(an address)"
	}
	args := slices.Clone(d.args)
	for i, arg := range args {
		if name, _, ok := strings.Cut(arg, "@"); ok {
			args[i] = name + "@(an address)"
		}
	}
	return strings.Join(args, " ")
}

// canonicalKeyword gives an earlier name its present one.
func canonicalKeyword(keyword string) string {
	switch keyword {
	case "challengeresponseauthentication", "skeyauthentication":
		return kwKbdInteractive
	case "pubkeyacceptedkeytypes":
		return kwAlgorithms
	}
	return keyword
}
