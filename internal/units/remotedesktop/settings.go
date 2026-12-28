package remotedesktop

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// The options of the part.
const (
	// KeyPrivacy says whether the screen at the machine goes dark while somebody is
	// connected, and locks after that: on or off.
	KeyPrivacy contract.ConfigKey = "remote_desktop.privacy"
	// KeyRemoteAccess follows from the plan of the machine: "on" or "off".
	KeyRemoteAccess contract.ConfigKey = "network.remote_access"
)

const (
	valueOn  = "on"
	valueOff = "off"
)

// ErrInvalidConfig reports an option that the part does not accept.
var ErrInvalidConfig = errors.New("invalid option")

// Keys are the options that a person can set.
func Keys() []contract.ConfigKey { return []contract.ConfigKey{KeyPrivacy} }

// CheckOptions reports an option that the part does not accept.
func CheckOptions(in contract.Inputs) error {
	_, err := privacy(in.Config)
	return err
}

func privacy(in map[contract.ConfigKey]string) (bool, error) {
	switch text := strings.TrimSpace(in[KeyPrivacy]); text {
	// TOML has true and false for on and off.
	case "", valueOn, "true":
		return true, nil
	case valueOff, "false":
		return false, nil
	default:
		return false, fmt.Errorf("%w: %s: %s is not on or off", ErrInvalidConfig, KeyPrivacy, strconv.Quote(text))
	}
}

// line is one setting of NoMachine: a name, a space and a value.
type line struct{ name, value string }

// ofServer are the lines of server.cfg, and ofNode those of node.cfg. The names are from
// the maker's guide DT07X00336.
func ofServer(private bool) []line {
	return []line{
		{"EnableFirewallConfiguration", "0"}, {"EnableUPnP", "none"}, {"EnableLocalNetworkBroadcast", "0"},
		{"EnableLockScreen", oneOrZero(private)},
	}
}

func ofNode(private bool) []line { return []line{{"EnableScreenBlanking", oneOrZero(private)}} }

func oneOrZero(on bool) string {
	if on {
		return "1"
	}
	return "0"
}

// set gives each wanted name its value and keeps every other line, also the comments in
// which the maker shows the defaults. A name that is there twice stays once.
func set(text string, wanted ...line) string {
	var out []string
	done := map[string]bool{}
	for old := range strings.Lines(text) {
		old = strings.TrimSuffix(old, "\n")
		if words := strings.Fields(old); len(words) > 0 {
			if i := slices.IndexFunc(wanted, func(w line) bool { return w.name == words[0] }); i >= 0 {
				if done[words[0]] {
					continue
				}
				old, done[words[0]] = wanted[i].name+" "+wanted[i].value, true
			}
		}
		out = append(out, old)
	}
	for _, w := range wanted {
		if !done[w.name] {
			out = append(out, w.name+" "+w.value)
		}
	}
	return strings.Join(out, "\n") + "\n"
}
