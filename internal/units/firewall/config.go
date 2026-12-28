package firewall

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// The options of the part.
const (
	// KeyMDNS says whether the machine answers when others look for devices: off,
	// on, or on-interfaces.
	KeyMDNS contract.ConfigKey = "firewall.mdns"
	// KeyMDNSInterfaces names the network interfaces for on-interfaces.
	KeyMDNSInterfaces contract.ConfigKey = "firewall.mdns_interfaces"
	// KeySSHPort is the port of the SSH server. The part ssh has the same option.
	KeySSHPort contract.ConfigKey = "ssh.port"
	// KeyRemoteAccess follows from the plan of the machine: "on" or "off".
	KeyRemoteAccess contract.ConfigKey = "network.remote_access"
)

const (
	mdnsOff        = "off"
	mdnsOn         = "on"
	mdnsInterfaces = "on-interfaces"

	defaultSSHPort = 22
	mdnsPort       = 5353
	protocolTCP    = "tcp"
	protocolUDP    = "udp"
)

// ErrInvalidConfig reports an option that the part does not accept.
var ErrInvalidConfig = errors.New("invalid option")

// Keys are the options that a person can set.
func Keys() []contract.ConfigKey {
	return []contract.ConfigKey{KeyMDNS, KeyMDNSInterfaces, KeySSHPort}
}

// CheckOptions reports an option that the part does not accept.
func CheckOptions(in contract.Inputs) error {
	_, err := parseConfig(in.Config)
	return err
}

// config is the checked form of the options.
type config struct {
	mdns         string
	interfaces   []string // for mdnsInterfaces, sorted
	sshPort      uint16
	remoteAccess bool
}

func parseConfig(in map[contract.ConfigKey]string) (config, error) {
	bad := func(key contract.ConfigKey, why string) error {
		return fmt.Errorf("%w: %s: %s", ErrInvalidConfig, key, why)
	}
	c := config{mdns: mdnsOff, sshPort: defaultSSHPort}
	switch text := strings.TrimSpace(in[KeyMDNS]); text {
	case "", mdnsOff:
	// TOML has true and false for on and off.
	case "false":
	case mdnsOn, "true":
		c.mdns = mdnsOn
	case mdnsInterfaces:
		c.mdns = mdnsInterfaces
	default:
		return config{}, bad(KeyMDNS, strconv.Quote(text)+" is not off, on or on-interfaces")
	}
	for name := range strings.SplitSeq(in[KeyMDNSInterfaces], ",") {
		name = strings.TrimSpace(name)
		switch {
		case name == "" || slices.Contains(c.interfaces, name):
		case !linux.ValidInterface(name):
			return config{}, bad(KeyMDNSInterfaces, strconv.Quote(name)+" is not the name of a network interface")
		default:
			c.interfaces = append(c.interfaces, name)
		}
	}
	slices.Sort(c.interfaces)
	switch {
	case c.mdns == mdnsInterfaces && len(c.interfaces) == 0:
		return config{}, bad(KeyMDNSInterfaces, "name at least one network interface for mdns = \"on-interfaces\"")
	case c.mdns != mdnsInterfaces && len(c.interfaces) > 0:
		return config{}, bad(KeyMDNSInterfaces, "it counts only with mdns = \"on-interfaces\"")
	}
	if text := strings.TrimSpace(in[KeySSHPort]); text != "" {
		port, err := strconv.ParseUint(text, 10, 16)
		if err != nil || port == 0 {
			return config{}, bad(KeySSHPort, strconv.Quote(text)+" is not a port")
		}
		c.sshPort = uint16(port)
	}
	var err error
	if c.remoteAccess, err = managed.TakesAccess(in, KeyRemoteAccess); err != nil {
		return config{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return c, nil
}
