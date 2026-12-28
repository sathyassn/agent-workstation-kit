package machineidentity

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/block"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Options of the part, in the table [machine] of the file for --config.
const (
	ConfigKeyHostname   contract.ConfigKey = "machine.hostname"
	ConfigKeyPrettyName contract.ConfigKey = "machine.pretty_name"
	ConfigKeyLocalName  contract.ConfigKey = "machine.bonjour_name"
)

// Names of the systems as contract.PlatformFacts has them.
const (
	OSLinux = "linux"
	OSMacOS = "macos"
)

const (
	hostsPath = "/etc/hosts"
	// blockID marks the lines of the kit in /etc/hosts.
	blockID contract.BlockID = "wskit-machine-identity"
	// maxLinuxName is the longest host name that the Linux kernel takes.
	maxLinuxName = 64
)

// Keys are the options of the part.
func Keys() []contract.ConfigKey {
	return []contract.ConfigKey{ConfigKeyHostname, ConfigKeyPrettyName, ConfigKeyLocalName}
}

// Config holds the names that the machine gets.
type Config struct {
	Hostname   string
	PrettyName string
	// LocalName is only for a Mac.
	LocalName string
}

// CheckOptions reports an option that is missing or not valid.
func CheckOptions(in contract.Inputs) error {
	_, err := ParseConfig(in.Platform.OS, in.Config)
	return err
}

// ParseConfig reads the names. machine.hostname is needed. The pretty name is the
// host name when it is not given, and the name in the local network its first
// part.
func ParseConfig(osName string, cfg map[contract.ConfigKey]string) (Config, error) {
	bad := func(key contract.ConfigKey, message string) (Config, error) {
		return Config{}, &ValidationError{Field: key, Message: message}
	}
	if osName != OSLinux && osName != OSMacOS {
		return bad(ConfigKeyHostname, fmt.Sprintf("unsupported system %q", osName))
	}
	c := Config{Hostname: strings.TrimSpace(cfg[ConfigKeyHostname])}
	if c.Hostname == "" {
		return bad(ConfigKeyHostname, "the machine needs a host name, such as lab-ws-01")
	}
	if err := platform.ValidateHostnameStatic(c.Hostname); err != nil {
		return bad(ConfigKeyHostname, err.Error())
	}
	if osName == OSLinux && len(c.Hostname) > maxLinuxName {
		return bad(ConfigKeyHostname, fmt.Sprintf("Ubuntu takes at most %d characters", maxLinuxName))
	}

	c.PrettyName = c.Hostname
	if text, ok := cfg[ConfigKeyPrettyName]; ok {
		c.PrettyName = strings.TrimSpace(text)
		if c.PrettyName == "" {
			return bad(ConfigKeyPrettyName, "it is empty; leave it out to use the host name")
		}
		if err := platform.ValidateHostnamePretty(c.PrettyName); err != nil {
			return bad(ConfigKeyPrettyName, err.Error())
		}
	}

	c.LocalName, _, _ = strings.Cut(c.Hostname, ".")
	if text, ok := cfg[ConfigKeyLocalName]; ok {
		c.LocalName = strings.TrimSpace(text)
		if err := platform.ValidateHostnameLabel(c.LocalName); err != nil {
			return bad(ConfigKeyLocalName, err.Error())
		}
	}
	return c, nil
}

// hostsBlock lets the machine find its own name without a network.
func hostsBlock(hostname string) *contract.ManagedBlock {
	return &contract.ManagedBlock{
		ID: blockID, Begin: "# BEGIN " + string(blockID), End: "# END " + string(blockID),
		Body: "127.0.1.1 " + hostname + "\n",
	}
}

// addressInTheWay returns an address of another machine that content of /etc/hosts
// gives to hostname, outside the block of the kit. Otherwise it is "".
func addressInTheWay(content, hostname string) string {
	lines := strings.Split(content, "\n")
	ours := block.MarkerLines(lines, blockID)
	for i, line := range lines {
		if len(ours) == 2 && i >= ours[0] && i <= ours[1] {
			continue
		}
		line, _, _ = strings.Cut(line, "#")
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if ip, err := netip.ParseAddr(fields[0]); err != nil || ip.IsLoopback() {
			continue
		}
		for _, name := range fields[1:] {
			if strings.EqualFold(name, hostname) {
				return fields[0]
			}
		}
	}
	return ""
}
