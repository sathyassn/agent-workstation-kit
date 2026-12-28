package vpn

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// The options of the part.
const (
	// KeyProfile is the kind of connection on Ubuntu, one of the profiles below.
	KeyProfile contract.ConfigKey = "vpn.profile"
	// KeyHosts are the names of the hosts behind the VPN, with commas.
	KeyHosts contract.ConfigKey = "vpn.hosts"
	// KeySRV are DNS names whose SRV records list such hosts.
	KeySRV contract.ConfigKey = "vpn.srv"
)

// Profiles.
const (
	ProfileIKEv2 = "ipsec-ikev2"
	ProfileIKEv1 = "ipsec-ikev1-xauth-psk"
)

const (
	maxDestinations = 64
	maxHostLength   = 253
	digits          = "0123456789"

	macOS = "macos" // the word of the plan for platform.Darwin
)

// ErrInvalidConfig reports an option that the part does not accept.
var ErrInvalidConfig = errors.New("invalid option")

// hostLabel can begin with an underscore, as the names of SRV records do.
var hostLabel = regexp.MustCompile(`^_?[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Destination is one name behind the VPN.
type Destination struct {
	Name string `json:"name"`
	// SRV says that the name has a list of hosts instead of an address.
	SRV bool `json:"srv,omitempty"`
}

// config is the checked form of the options.
type config struct {
	profile      string
	destinations []Destination
}

// CheckOptions returns ErrInvalidConfig when an option is missing or not valid.
func CheckOptions(in contract.Inputs) error {
	_, err := parseConfig(in.Platform.OS, in.Config)
	return err
}

func parseConfig(goos string, in map[contract.ConfigKey]string) (config, error) {
	c := config{profile: strings.TrimSpace(in[KeyProfile])}
	if goos != platform.Darwin && goos != macOS && !slices.Contains([]string{ProfileIKEv2, ProfileIKEv1}, c.profile) {
		return config{}, fmt.Errorf("%w: %s: name %s or %s", ErrInvalidConfig, KeyProfile, ProfileIKEv2, ProfileIKEv1)
	}
	for _, list := range []struct {
		key contract.ConfigKey
		srv bool
	}{{KeyHosts, false}, {KeySRV, true}} {
		for name := range strings.SplitSeq(in[list.key], ",") {
			name = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
			if name == "" {
				continue
			}
			// The error does not repeat the value, because it can be an address.
			if err := checkName(name); err != nil {
				return config{}, fmt.Errorf("%w: %s: entry %s", err, list.key, strconv.Itoa(len(c.destinations)+1))
			}
			if d := (Destination{Name: name, SRV: list.srv}); !slices.Contains(c.destinations, d) {
				c.destinations = append(c.destinations, d)
			}
		}
	}
	if len(c.destinations) == 0 {
		return config{}, fmt.Errorf("%w: %s: name at least one host behind the VPN", ErrInvalidConfig, KeyHosts)
	}
	if len(c.destinations) > maxDestinations {
		return config{}, fmt.Errorf("%w: %s and %s name more than %d hosts", ErrInvalidConfig, KeyHosts, KeySRV, maxDestinations)
	}
	slices.SortFunc(c.destinations, compareDestinations)
	return c, nil
}

func compareDestinations(a, b Destination) int {
	if a.Name == b.Name && a.SRV != b.SRV {
		if b.SRV {
			return -1
		}
		return 1
	}
	return strings.Compare(a.Name, b.Name)
}

func checkName(name string) error {
	labels := strings.Split(name, ".")
	// No name ends with a number, so this is an address.
	if strings.ContainsAny(name, ":[]/") || strings.Trim(labels[len(labels)-1], digits) == "" {
		return fmt.Errorf("%w: only names of hosts are allowed, and this looks like an address", ErrInvalidConfig)
	}
	if len(name) > maxHostLength || slices.ContainsFunc(labels, func(l string) bool { return !hostLabel.MatchString(l) }) {
		return fmt.Errorf("%w: this is not the name of a host", ErrInvalidConfig)
	}
	return nil
}

// destinationFile is what the job and the check read. It holds names only.
type destinationFile struct {
	Destinations []Destination `json:"destinations"`
}

func encodeDestinations(all []Destination) ([]byte, error) {
	data, err := json.MarshalIndent(destinationFile{Destinations: all}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode the hosts behind the VPN: %w", err)
	}
	return append(data, '\n'), nil
}

func decodeDestinations(text string) ([]Destination, error) {
	var f destinationFile
	dec := json.NewDecoder(bytes.NewReader([]byte(text)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%w: the list of hosts behind the VPN cannot be read: %w", ErrInvalidConfig, err)
	}
	for _, d := range f.Destinations {
		if err := checkName(d.Name); err != nil {
			return nil, err
		}
	}
	if len(f.Destinations) == 0 || len(f.Destinations) > maxDestinations {
		return nil, fmt.Errorf("%w: the list of hosts behind the VPN has %d entries", ErrInvalidConfig, len(f.Destinations))
	}
	return f.Destinations, nil
}
