package browsertunnel

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ErrInvalidAlias reports an alias outside the browser-tunnel protocol.
var ErrInvalidAlias = errors.New("the name of a workstation must have 1 to 63 lowercase letters, digits or hyphens and start with a letter or digit")

const (
	hostsHeader = "# Written by wskit browser-tunnel.\n"
	hostPrefix  = "Host "
	namePrefix  = "    HostName "
	userPrefix  = "    User "
)

var accountPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// Workstation is one entry for SSH. An empty User leaves the account to the
// person's own SSH settings.
type Workstation struct {
	Alias    string
	User     string
	HostName string
}

// Address is where SSH connects to.
func (w Workstation) Address() string {
	if w.User == "" {
		return w.HostName
	}
	return w.User + "@" + w.HostName
}

// ValidateAlias enforces the protocol before aliases reach an SSH config.
func ValidateAlias(alias string) error {
	if !validAlias(alias) {
		return ErrInvalidAlias
	}
	return nil
}

func validAlias(alias string) bool {
	if len(alias) == 0 || len(alias) > 63 || !letterOrDigit(alias[0]) {
		return false
	}
	for i := 1; i < len(alias); i++ {
		if !letterOrDigit(alias[i]) && alias[i] != '-' {
			return false
		}
	}
	return true
}

func letterOrDigit(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

// validHostName accepts DNS labels and requires a letter in the final one.
// That excludes raw, abbreviated and decimal IPv4 forms as well as IPv6.
func validHostName(name string) bool {
	if len(name) > 253 {
		return false
	}
	labels := strings.Split(name, ".")
	for _, label := range labels {
		if !validAlias(label) || label[len(label)-1] == '-' {
			return false
		}
	}
	tld := labels[len(labels)-1]
	return strings.ContainsAny(tld, "abcdefghijklmnopqrstuvwxyz") && !looksHexAddress(tld)
}

func looksHexAddress(label string) bool {
	hex, ok := strings.CutPrefix(label, "0x")
	return ok && hex != "" && strings.Trim(hex, "0123456789abcdef") == ""
}

func (w Workstation) validate() error {
	if err := ValidateAlias(w.Alias); err != nil {
		return err
	}
	if w.User != "" && !accountPattern.MatchString(w.User) {
		return fmt.Errorf("%s: the account must have lowercase letters, digits, _ or -", w.Alias)
	}
	if !validHostName(w.HostName) {
		return fmt.Errorf("%s: the address must be a DNS name and not a number", w.Alias)
	}
	return nil
}

// ParseWorkstations reads NAME=ADDRESS or NAME=ACCOUNT@ADDRESS, with commas
// between the entries. The result is in the order of the names.
func ParseWorkstations(text string) ([]Workstation, error) {
	if text == "" {
		return nil, nil
	}
	var out []Workstation
	for _, item := range strings.Split(text, ",") {
		alias, address, ok := strings.Cut(item, "=")
		if !ok {
			return nil, fmt.Errorf("each entry has the form NAME=ACCOUNT@ADDRESS or NAME=ADDRESS")
		}
		w := Workstation{Alias: alias, HostName: address}
		if user, name, has := strings.Cut(address, "@"); has {
			if user == "" {
				return nil, fmt.Errorf("%s: there is no account in front of the @", alias)
			}
			w.User, w.HostName = user, name
		}
		if err := w.validate(); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(out, func(o Workstation) bool { return o.Alias == w.Alias }) {
			return nil, fmt.Errorf("%s is there twice", w.Alias)
		}
		out = append(out, w)
	}
	slices.SortFunc(out, func(a, b Workstation) int { return strings.Compare(a.Alias, b.Alias) })
	return out, nil
}

func renderHosts(hosts []Workstation) []byte {
	var buf bytes.Buffer
	buf.WriteString(hostsHeader)
	for _, w := range hosts {
		buf.WriteString("\n" + hostPrefix + w.Alias + "\n" + namePrefix + w.HostName + "\n")
		if w.User != "" {
			buf.WriteString(userPrefix + w.User + "\n")
		}
	}
	return buf.Bytes()
}

// readHosts reads back what renderHosts wrote, and nothing else.
func readHosts(data []byte) ([]Workstation, bool) {
	var hosts []Workstation
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSuffix(line, "\n")
		if alias, ok := strings.CutPrefix(line, hostPrefix); ok {
			hosts = append(hosts, Workstation{Alias: alias})
			continue
		}
		if len(hosts) == 0 {
			continue
		}
		last := &hosts[len(hosts)-1]
		if name, ok := strings.CutPrefix(line, namePrefix); ok {
			last.HostName = name
		} else if user, ok := strings.CutPrefix(line, userPrefix); ok {
			last.User = user
		}
	}
	for _, w := range hosts {
		if w.validate() != nil {
			return nil, false
		}
	}
	return hosts, len(hosts) > 0 && bytes.Equal(renderHosts(hosts), data)
}

// ownEntry returns the line, counted from 1, in which config has an entry of the
// person for alias, or 0. SSH takes the first value that it finds, so that entry
// would win.
func ownEntry(config, alias string) int {
	for i, line := range strings.Split(config, "\n") {
		words := strings.Fields(strings.Replace(line, "=", " ", 1))
		if len(words) == 0 || !strings.EqualFold(words[0], "Host") {
			continue
		}
		for _, name := range words[1:] {
			if strings.Trim(name, `"`) == alias {
				return i + 1
			}
		}
	}
	return 0
}
