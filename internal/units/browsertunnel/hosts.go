package browsertunnel

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ErrInvalidAlias reports an alias outside the browser-tunnel protocol.
var ErrInvalidAlias = errors.New("host alias must contain 1 to 63 lowercase letters, digits or hyphens and start with a letter or digit")

const (
	ownedHeader = "# Managed by wskit browser-tunnel.\n"
	hostPrefix  = "Host "
	namePrefix  = "    HostName "
)

// HostAction is an operation on the managed SSH host list.
type HostAction string

// Host actions supported by the unit.
const (
	HostSet    HostAction = "set"
	HostUpdate HostAction = "update"
	HostRemove HostAction = "remove"
)

// HostChange describes one SSH alias and its tailnet DNS name.
type HostChange struct {
	Action   HostAction
	Alias    string
	HostName string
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

func validateHostChanges(changes []HostChange) error {
	seen := make(map[string]bool, len(changes))
	for i, ch := range changes {
		if err := ValidateAlias(ch.Alias); err != nil {
			return fmt.Errorf("host entry %d: %w", i+1, err)
		}
		if seen[ch.Alias] {
			return fmt.Errorf("%w: duplicate host alias", ErrConfig)
		}
		seen[ch.Alias] = true
		switch ch.Action {
		case HostSet, HostUpdate:
			if !validHostName(ch.HostName) {
				return fmt.Errorf("%w: host entry %d requires a tailnet DNS name", ErrConfig, i+1)
			}
		case HostRemove:
			if ch.HostName != "" {
				return fmt.Errorf("%w: host removal takes only an alias", ErrConfig)
			}
		default:
			return fmt.Errorf("%w: unknown host action", ErrConfig)
		}
	}
	return nil
}

// readHosts accepts only entries written by this unit. An existing foreign
// file at the owned path requires operator action before it can be managed.
func readHosts(data []byte) (map[string]string, error) {
	hosts := make(map[string]string)
	if data == nil {
		return hosts, nil
	}
	rest, ok := strings.CutPrefix(string(data), ownedHeader)
	if !ok {
		return nil, fmt.Errorf("%w: the SSH host file has no ownership marker", ErrConfig)
	}
	for rest != "" {
		hostLine, restOfEntry, found := strings.Cut(rest, "\n")
		nameLine, tail, ended := strings.Cut(restOfEntry, "\n")
		alias, hostDirective := strings.CutPrefix(hostLine, hostPrefix)
		name, nameDirective := strings.CutPrefix(nameLine, namePrefix)
		if !found || !ended || !hostDirective || !nameDirective || !validAlias(alias) || !validHostName(name) {
			return nil, fmt.Errorf("%w: the managed SSH host file contains an invalid entry", ErrConfig)
		}
		if _, duplicate := hosts[alias]; duplicate {
			return nil, fmt.Errorf("%w: the managed SSH host file contains a duplicate alias", ErrConfig)
		}
		hosts[alias] = name
		if tail == "" {
			break
		}
		rest, ok = strings.CutPrefix(tail, "\n")
		if !ok {
			return nil, fmt.Errorf("%w: missing separator between SSH entries", ErrConfig)
		}
	}
	return hosts, nil
}

func renderHosts(hosts map[string]string) []byte {
	if len(hosts) == 0 {
		return nil
	}
	var buf bytes.Buffer
	buf.WriteString(ownedHeader)
	for i, alias := range slices.Sorted(maps.Keys(hosts)) {
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(hostPrefix + alias + "\n" + namePrefix + hosts[alias] + "\n")
	}
	return buf.Bytes()
}

func (u *Unit) updateHosts(data []byte) ([]byte, error) {
	hosts, err := readHosts(data)
	if err != nil {
		return nil, err
	}
	for _, ch := range u.hosts {
		switch ch.Action {
		case HostRemove:
			delete(hosts, ch.Alias)
		case HostUpdate:
			if _, exists := hosts[ch.Alias]; !exists {
				return nil, fmt.Errorf("%w: the managed SSH alias to update is missing", ErrConfig)
			}
			hosts[ch.Alias] = ch.HostName
		case HostSet:
			hosts[ch.Alias] = ch.HostName
		}
	}
	return renderHosts(hosts), nil
}
