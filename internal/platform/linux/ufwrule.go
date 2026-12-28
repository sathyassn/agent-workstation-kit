package linux

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Actions of a rule, and values of the policies of UFW.
const (
	UFWAllow  = "allow"
	UFWDeny   = "deny"
	UFWReject = "reject"
	// UFWLimit lets connections in until one address opens too many.
	UFWLimit = "limit"
)

const (
	// ufwComment marks the rules of the kit.
	ufwComment = "agent-workstation-kit"

	ufwRulePrefix = "ufw.rule:"
	ufwAny        = "any"
	// ufwAnywhere is how `ufw status` writes any address.
	ufwAnywhere = "Anywhere"
	// targetReject is the word for reject in `ufw status` and in iptables.
	targetReject = "REJECT"

	protoTCP = "tcp"
	protoUDP = "udp"

	wordRoute   = "route"
	wordComment = "comment"
	wordFrom    = "from"
	wordTo      = "to"
	wordPort    = "port"
	wordApp     = "app"
	wordProto   = "proto"
	wordIn      = "in"
	wordOut     = "out"
	wordOn      = "on"
)

// ErrUFWOutput reports text of UFW that the kit does not understand.
var ErrUFWOutput = errors.New("ufw gave text that the kit does not understand")

// UFWOpening lets one port in over one network interface, from every address
// there. It is the only kind of rule that the kit writes.
type UFWOpening struct {
	Interface string
	Port      uint16
	Protocol  string
}

// Key is the key of the rule in the provider UFW.
func (o UFWOpening) Key() contract.StateKey {
	return contract.StateKey(ufwRulePrefix + o.Interface + ":" + strconv.Itoa(int(o.Port)) + "/" + o.Protocol)
}

// IsUFWRuleKey reports whether key is the key of an opening.
func IsUFWRuleKey(key contract.StateKey) bool {
	_, err := parseOpening(key)
	return err == nil
}

// OpeningOf returns the opening of a key.
func OpeningOf(key contract.StateKey) (UFWOpening, error) { return parseOpening(key) }

func parseOpening(key contract.StateKey) (UFWOpening, error) {
	bad := fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	rest, ok := strings.CutPrefix(string(key), ufwRulePrefix)
	if !ok {
		return UFWOpening{}, bad
	}
	name, end, _ := strings.Cut(rest, ":")
	number, protocol, _ := strings.Cut(end, "/")
	port, err := strconv.ParseUint(number, 10, 16)
	o := UFWOpening{Interface: name, Port: uint16(port), Protocol: protocol}
	if err != nil || port == 0 || !ValidInterface(name) || (protocol != protoTCP && protocol != protoUDP) || o.Key() != key {
		return UFWOpening{}, bad
	}
	return o, nil
}

// words are the arguments of ufw after the action.
func (o UFWOpening) words() []string {
	return []string{wordIn, wordOn, o.Interface, wordTo, ufwAny, wordPort, strconv.Itoa(int(o.Port)), wordProto, o.Protocol}
}

// ValidInterface reports whether name can be a network interface of Linux and
// stands for itself on a command line of ufw. UFW gives "+" at the end a meaning of
// its own, and refuses "!".
func ValidInterface(name string) bool {
	if name == "" || len(name) > 15 || strings.HasPrefix(name, "-") || strings.HasPrefix(name, ".") {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("._-", r)
	})
}

// UFWRule is one rule as `ufw show added` lists it.
type UFWRule struct {
	Action string
	// ByKit says that the rule has the comment of the kit.
	ByKit bool
	// Route is a rule for what passes through the machine, and Out one for what
	// leaves it.
	Route, Out bool
	// InterfaceIn is empty for a rule that counts on every interface.
	InterfaceIn string
	// From and To are addresses, or empty for any. Do not print them.
	From, To string
	// FromPort, ToPort and Protocol are empty for any. A port can be a list or a
	// range.
	FromPort, ToPort, Protocol string
	// FromApp and ToApp are names of profiles, which stand for ports.
	FromApp, ToApp string

	words []string
}

// OfKit reports whether the rule is the kit's: an allow with the comment of the kit.
// The kit writes only allow rules, so another action with its comment is somebody
// else's. Plan, verify and undo all decide by it.
func (r UFWRule) OfKit() bool { return r.ByKit && r.Action == UFWAllow }

// parseUFWRules reads the output of `ufw show added`. The rules stand in the order
// in which UFW looks at them.
func parseUFWRules(out string) ([]UFWRule, error) {
	var rules []UFWRule
	known := false
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Added user rules"), line == "(None)":
			known = true
		case strings.HasPrefix(line, "ufw "):
			rule, err := parseUFWRule(strings.TrimPrefix(line, "ufw "))
			if err != nil {
				return nil, err
			}
			rules = append(rules, rule)
		}
	}
	if !known && len(rules) == 0 {
		return nil, fmt.Errorf("%w: it lists no rules and does not say that there are none", ErrUFWOutput)
	}
	return rules, nil
}

// splitUFW splits at spaces and keeps text between single quotes together, as ufw
// writes it.
func splitUFW(line string) ([]string, error) {
	var words []string
	for line = strings.TrimSpace(line); line != ""; line = strings.TrimSpace(line) {
		if rest, quoted := strings.CutPrefix(line, "'"); quoted {
			word, after, closed := strings.Cut(rest, "'")
			if !closed {
				return nil, fmt.Errorf("%w: a quote is open in a rule", ErrUFWOutput)
			}
			words, line = append(words, word), after
			continue
		}
		word, after, _ := strings.Cut(line, " ")
		words, line = append(words, word), after
	}
	return words, nil
}

func parseUFWRule(line string) (UFWRule, error) {
	// The errors do not repeat the rule, because it can hold an address.
	bad := func(why string) error { return fmt.Errorf("%w: a rule %s", ErrUFWOutput, why) }
	words, err := splitUFW(line)
	if err != nil {
		return UFWRule{}, err
	}
	var r UFWRule
	if n := len(words); n > 2 && words[n-2] == wordComment {
		r.ByKit = words[n-1] == ufwComment
		words = words[:n-2]
	}
	r.words = words
	if len(words) > 0 && words[0] == wordRoute {
		r.Route, words = true, words[1:]
	}
	if len(words) < 2 || !slices.Contains([]string{UFWAllow, UFWDeny, UFWReject, UFWLimit}, words[0]) {
		return UFWRule{}, bad("has no action")
	}
	r.Action = words[0]
	port, app := &r.ToPort, &r.ToApp
	next := func(i int) (string, error) {
		if i+1 >= len(words) {
			return "", bad("ends early")
		}
		return words[i+1], nil
	}
	for i := 1; i < len(words); i++ {
		word := words[i]
		switch word {
		case "log", "log-all":
			continue
		case wordIn, wordOut:
			r.Out = r.Out || (word == wordOut && !r.Route)
			if on, err := next(i); err != nil || on != wordOn {
				continue
			}
			name, err := next(i + 1)
			if err != nil {
				return UFWRule{}, err
			}
			if word == wordIn {
				r.InterfaceIn = name
			}
			i += 2
			continue
		case wordFrom, wordTo, wordPort, wordApp, wordProto:
		default:
			// The short form has only a port or a profile.
			if i != len(words)-1 || word == "" {
				return UFWRule{}, bad("has a word that is new")
			}
			if number, protocol, _ := strings.Cut(word, "/"); number[0] >= '0' && number[0] <= '9' {
				r.ToPort, r.Protocol = number, protocol
			} else {
				r.ToApp = word
			}
			continue
		}
		value, err := next(i)
		if err != nil {
			return UFWRule{}, err
		}
		i++
		switch word {
		case wordFrom:
			port, app = &r.FromPort, &r.FromApp
			r.From = anyIsEmpty(value)
		case wordTo:
			port, app = &r.ToPort, &r.ToApp
			r.To = anyIsEmpty(value)
		case wordPort:
			*port = value
		case wordApp:
			*app = value
		case wordProto:
			r.Protocol = value
		}
	}
	return r, nil
}

func anyIsEmpty(value string) string {
	if value == ufwAny {
		return ""
	}
	return value
}

// Text is the rule for a person, with the words of ufw. It names no address and
// leaves the comment out.
func (r UFWRule) Text() string {
	out := slices.Clone(r.words)
	for i := range out {
		if i > 0 && (r.words[i-1] == wordFrom || r.words[i-1] == wordTo) && out[i] != ufwAny {
			out[i] = "(an address)"
		} else if strings.Contains(out[i], " ") {
			out[i] = "'" + out[i] + "'"
		}
	}
	return strings.Join(out, " ")
}

// LetsIn reports whether the rule lets connections to this machine in.
func (r UFWRule) LetsIn() bool {
	return !r.Route && !r.Out && (r.Action == UFWAllow || r.Action == UFWLimit)
}

// Same reports whether the rule is about exactly what o opens, whatever its action
// is. UFW keeps only one rule of the same kind.
func (r UFWRule) Same(o UFWOpening) bool {
	return !r.Route && !r.Out && r.InterfaceIn == o.Interface && r.Protocol == o.Protocol &&
		r.ToPort == strconv.Itoa(int(o.Port)) && r.From+r.To+r.FromPort+r.FromApp+r.ToApp == ""
}

// AllowFirst is the command with which a person lets o in themselves, before every
// other rule.
func (o UFWOpening) AllowFirst() string {
	return "sudo ufw prepend " + UFWAllow + " " + strings.Join(o.words(), " ")
}

// KeptOut returns the rule of a person that keeps something of o out and that a rule of
// the kit would get ahead of. rules are those of others. It compares what the rules
// cover. A rule that the person put behind one that lets all of o in keeps nothing out.
//
// A limit lets connections in until one address opens too many, and then keeps that
// address out. An allow of the kit before it would take that limit away, so it counts
// as a rule that keeps something out.
func KeptOut(rules []UFWRule, o UFWOpening) (rule UFWRule, found bool) {
	for _, r := range rules {
		switch {
		case r.Action == UFWLimit && r.touches(o):
			return r, true
		case r.LetsIn() && r.covers(o):
			return r, false
		case !r.LetsIn() && r.touches(o):
			return r, true
		}
	}
	return UFWRule{}, false
}

// Opening returns what the rule opens, when it is of the kind that the kit writes.
func (r UFWRule) Opening() (o UFWOpening, ok bool) {
	o, err := parseOpening(contract.StateKey(ufwRulePrefix + r.InterfaceIn + ":" + r.ToPort + "/" + r.Protocol))
	return o, err == nil && r.Same(o) && r.LetsIn()
}

// OpensPort reports whether the rule names port and lets connections to it in, over
// some interface and from some address.
func (r UFWRule) OpensPort(port uint16) bool { return r.LetsIn() && hasPort(r.ToPort, port) }

// OpensEveryPort reports whether the rule lets connections in without a port, such as
// all from one address.
func (r UFWRule) OpensEveryPort() bool { return r.LetsIn() && r.ToPort+r.ToApp == "" }

// covers reports whether the rule counts for every connection that o opens.
func (r UFWRule) covers(o UFWOpening) bool {
	return r.touches(o) && r.From+r.To+r.FromPort+r.FromApp+r.ToApp == ""
}

// touches reports whether the rule can count for some connection that o opens. The
// kit does not look into profiles, so each of them can.
func (r UFWRule) touches(o UFWOpening) bool {
	return !r.Route && !r.Out && r.on(o.Interface) &&
		(r.Protocol == "" || r.Protocol == o.Protocol) && (r.ToPort == "" || hasPort(r.ToPort, o.Port))
}

// on reports whether the rule counts on the interface name. "eth+" is every name
// that begins with "eth".
func (r UFWRule) on(name string) bool {
	if begin, many := strings.CutSuffix(r.InterfaceIn, "+"); many {
		return strings.HasPrefix(name, begin)
	}
	return r.InterfaceIn == "" || r.InterfaceIn == name
}

// hasPort reads a port, a list "80,443" or a range "6000:6007".
func hasPort(list string, port uint16) bool {
	for part := range strings.SplitSeq(list, ",") {
		first, last, isRange := strings.Cut(part, ":")
		if !isRange {
			last = first
		}
		low, errLow := strconv.ParseUint(first, 10, 16)
		high, errHigh := strconv.ParseUint(last, 10, 16)
		if errLow == nil && errHigh == nil && uint64(port) >= low && uint64(port) <= high {
			return true
		}
	}
	return false
}

// FirstRule returns the rule that decides about o: the first one that lets all of
// it in, or an earlier one that can stop some of it. found is false when no rule is
// about it, so the policy decides.
func FirstRule(rules []UFWRule, o UFWOpening) (rule UFWRule, found bool) {
	for _, r := range rules {
		if (r.LetsIn() && r.covers(o)) || (!r.LetsIn() && r.touches(o)) {
			return r, true
		}
	}
	return UFWRule{}, false
}

// parseUFWStatus parses the table of `ufw status` into separate ordered IPv4 and
// IPv6 rule slices. ok is false if any rule row cannot be parsed.
func parseUFWStatus(status string) (v4, v6 []UFWRule, ok bool) {
	inTable := false
	for line := range strings.Lines(status) {
		trimmed := strings.TrimSpace(line)
		if !inTable {
			if strings.HasPrefix(trimmed, "--") {
				inTable = true
			}
			continue
		}
		if trimmed == "" {
			continue
		}
		rule, isV6, parsed := parseUFWStatusRow(trimmed)
		if !parsed {
			return nil, nil, false
		}
		if isV6 {
			v6 = append(v6, rule)
		} else {
			v4 = append(v4, rule)
		}
	}
	return v4, v6, true
}

func parseUFWStatusRow(line string) (r UFWRule, isV6, ok bool) {
	line, _, _ = strings.Cut(line, "#")
	words := strings.Fields(line)
	for len(words) > 0 && (words[len(words)-1] == "(log)" || words[len(words)-1] == "(log-all)") {
		words = words[:len(words)-1]
	}
	actionIdx := -1
	for i, w := range words {
		switch w {
		case "ALLOW", "DENY", targetReject, "LIMIT":
			actionIdx = i
		}
		if actionIdx >= 0 {
			break
		}
	}
	if actionIdx <= 0 || actionIdx >= len(words)-1 {
		return UFWRule{}, false, false
	}
	r.Action = strings.ToLower(words[actionIdx])
	next := actionIdx + 1
	if next < len(words) {
		switch words[next] {
		case "IN":
			next++
		case "OUT":
			r.Out = true
			next++
		case "FWD":
			r.Route = true
			next++
		}
	}
	if next >= len(words) {
		return UFWRule{}, false, false
	}
	toWords := slices.Clone(words[:actionIdx])
	fromWords := slices.Clone(words[next:])

	stripV6 := func(ws []string) ([]string, bool) {
		found := false
		out := make([]string, 0, len(ws))
		for _, w := range ws {
			if w == "(v6)" {
				found = true
				continue
			}
			if isIPv6Token(w) {
				found = true
			}
			out = append(out, w)
		}
		return out, found
	}
	toWords, v6To := stripV6(toWords)
	fromWords, v6From := stripV6(fromWords)
	isV6 = v6To || v6From

	if len(toWords) >= 2 && toWords[len(toWords)-2] == wordOn {
		if !r.Out && !r.Route {
			r.InterfaceIn = toWords[len(toWords)-1]
		}
		toWords = toWords[:len(toWords)-2]
	}
	if len(toWords) == 1 && toWords[0] == ufwAnywhere {
		toWords = nil
	}
	if len(toWords) > 0 && isIPToken(toWords[0]) {
		r.To = toWords[0]
		toWords = toWords[1:]
	}
	if len(toWords) == 1 && isPortSpecToken(toWords[0]) {
		r.ToPort, r.Protocol, _ = strings.Cut(toWords[0], "/")
	} else if len(toWords) > 0 {
		r.ToApp = strings.Join(toWords, " ")
	}

	if len(fromWords) == 0 {
		return UFWRule{}, false, false
	}
	if len(fromWords) == 1 && fromWords[0] == ufwAnywhere {
		// Unrestricted source scope.
	} else if fromWords[0] == ufwAnywhere {
		r.FromPort = strings.Join(fromWords[1:], " ")
	} else {
		r.From = fromWords[0]
		if len(fromWords) > 1 {
			r.FromPort = strings.Join(fromWords[1:], " ")
		}
	}

	r.words = statusRuleWords(r)
	return r, isV6, true
}

func isIPToken(s string) bool {
	if _, err := netip.ParseAddr(s); err == nil {
		return true
	}
	if _, err := netip.ParsePrefix(s); err == nil {
		return true
	}
	return false
}

func isIPv6Token(s string) bool {
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Is6()
	}
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Addr().Is6()
	}
	return false
}

func isPortSpecToken(s string) bool {
	if s == "" || s[0] < '0' || s[0] > '9' || strings.Contains(s, ".") {
		return false
	}
	ports, proto, hasProto := strings.Cut(s, "/")
	if hasProto && proto != protoTCP && proto != protoUDP {
		return false
	}
	for part := range strings.SplitSeq(ports, ",") {
		first, last, isRange := strings.Cut(part, ":")
		if !isRange {
			last = first
		}
		if _, err := strconv.ParseUint(first, 10, 16); err != nil {
			return false
		}
		if _, err := strconv.ParseUint(last, 10, 16); err != nil {
			return false
		}
	}
	return true
}

func statusRuleWords(r UFWRule) []string {
	var words []string
	if r.Route {
		words = append(words, wordRoute)
	}
	words = append(words, r.Action)
	if r.Out {
		words = append(words, wordOut)
	}
	if r.InterfaceIn != "" {
		words = append(words, wordIn, wordOn, r.InterfaceIn)
	}
	if r.From != "" {
		words = append(words, wordFrom, r.From)
	}
	if r.To != "" {
		words = append(words, wordTo, r.To)
	}
	switch {
	case r.ToPort != "" && r.InterfaceIn == "" && r.From == "" && r.To == "":
		spec := r.ToPort
		if r.Protocol != "" {
			spec += "/" + r.Protocol
		}
		words = append(words, spec)
	case r.ToPort != "":
		if r.To == "" {
			words = append(words, wordTo, ufwAny)
		}
		words = append(words, wordPort, r.ToPort)
		if r.Protocol != "" {
			words = append(words, wordProto, r.Protocol)
		}
	case r.ToApp != "":
		words = append(words, r.ToApp)
	}
	return words
}
