package machineidentity

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// cloudInitMarker stands in an /etc/hosts that cloud-init writes at each start.
const cloudInitMarker = "manage_etc_hosts"

// Machine is where the part runs.
type Machine struct {
	// OS is OSLinux or OSMacOS.
	OS string
	// Names is the provider of the names.
	Names contract.StateProvider
	// Host reads /etc/hosts. The zero value is the real machine.
	Host platform.HostReader
	// Dir is the folder of the record. Empty is the folder for administrators.
	Dir string
}

// New returns the part for this machine.
func New() (*managed.Unit, error) {
	if runtime.GOOS == platform.Darwin {
		names, err := darwin.NewHostnameProvider()
		if err != nil {
			return nil, fmt.Errorf("names of the Mac: %w", err)
		}
		return NewOn(Machine{OS: OSMacOS, Names: names})
	}
	names, err := linux.NewHostnameProvider()
	if err != nil {
		return nil, fmt.Errorf("names of the machine: %w", err)
	}
	return NewOn(Machine{OS: OSLinux, Names: names})
}

// NewOn returns the part for m.
func NewOn(m Machine) (*managed.Unit, error) {
	o := managed.Options{
		Unit: contract.UnitMachineIdentity, DependsOn: []contract.UnitID{contract.UnitPackages},
		Providers: []contract.StateProvider{m.Names},
		Keys:      []contract.StateKey{platform.HostnameKeyStatic, platform.HostnameKeyPretty},
		Want:      m.want, Host: m.Host, Dir: m.Dir, BlockedFails: true,
	}
	if m.OS == OSMacOS {
		o.Keys = append(o.Keys, platform.HostnameKeyLocal)
	} else {
		o.Paths = []string{hostsPath}
	}
	u, err := managed.New(o)
	if err != nil {
		return nil, fmt.Errorf("machine-identity: %w", err)
	}
	return u, nil
}

func (m Machine) want(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	c, err := ParseConfig(m.OS, in.Config)
	if err != nil {
		return managed.Want{}, err
	}
	name := func(key contract.StateKey, value, label string) managed.Setting {
		return managed.Setting{Provider: m.Names, Key: key, Value: value, Label: label}
	}
	var w managed.Want
	if m.OS == OSMacOS {
		w.Settings = []managed.Setting{
			name(platform.HostnameKeyStatic, c.Hostname, "Host name"),
			name(platform.HostnameKeyPretty, c.PrettyName, "Computer name"),
			name(platform.HostnameKeyLocal, c.LocalName, "Name in the local network"),
		}
	} else {
		w.Settings = []managed.Setting{
			name(platform.HostnameKeyStatic, c.Hostname, "Host name"),
			name(platform.HostnameKeyPretty, c.PrettyName, "Pretty name"),
		}
		if err := m.wantHosts(&w, c.Hostname); err != nil {
			return managed.Want{}, err
		}
		if in.Config[ConfigKeyLocalName] != "" {
			w.Notes = append(w.Notes, "  "+string(ConfigKeyLocalName)+" is only for a Mac and changes nothing here.")
		}
	}
	changes := false
	for _, s := range w.Settings {
		now, err := m.Names.Read(ctx, s.Key)
		if errors.Is(err, platform.ErrStateNotSet) {
			changes = true
			continue
		}
		if err != nil {
			return managed.Want{}, fmt.Errorf("machine-identity: %w", err)
		}
		changes = changes || now.Value != s.Value
		if reason := cannotGoBack(s, now.Value); reason != "" {
			w.Blocked = append(w.Blocked, reason)
		}
	}
	if changes {
		w.Notes = append(w.Notes, "  Programs that run already show the old name until they start again.")
	}
	return w, nil
}

func (m Machine) wantHosts(w *managed.Want, hostname string) error {
	text, err := m.Host.Text(hostsPath)
	if err != nil {
		return fmt.Errorf("machine-identity: %w", err)
	}
	if ip := addressInTheWay(text, hostname); ip != "" {
		w.Blocked = append(w.Blocked, fmt.Sprintf(
			"%s gives the name %s to the address %s. Take the name out of that line, or choose another host name", hostsPath, hostname, ip))
	}
	if strings.Contains(text, cloudInitMarker) {
		w.Notes = append(w.Notes, "  cloud-init writes "+hostsPath+" again at each start, and the line of wskit is then gone. "+
			"To keep it, set manage_etc_hosts to false in the settings of cloud-init.")
	}
	w.Files = []managed.File{{Path: hostsPath, Block: hostsBlock(hostname)}}
	return nil
}

// cannotGoBack says why the undo could not bring back the name now. A name that was
// written in another way can have characters that the provider does not write.
func cannotGoBack(s managed.Setting, now string) string {
	check := platform.ValidateHostnameStatic
	switch s.Key {
	case platform.HostnameKeyPretty:
		check = platform.ValidateHostnamePretty
	case platform.HostnameKeyLocal:
		check = platform.ValidateHostnameLabel
	}
	if err := check(now); err != nil {
		return fmt.Sprintf("%s is %q now, and an undo could not bring it back: %v. Change this name by hand first", s.Label, now, err)
	}
	return ""
}
