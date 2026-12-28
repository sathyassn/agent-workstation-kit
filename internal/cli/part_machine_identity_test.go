package cli

import (
	"path/filepath"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/machineidentity"
)

// identityJourney is a machine with some names before the kit.
func identityJourney(mac bool, before platformtest.HostnameState) journey {
	return journey{
		part: func(l *partsLab) managedPart {
			tools := platformtest.NewHostnameRunner(before)
			l.command = toolsOf(tools)
			on := machineidentity.Machine{
				OS: machineidentity.OSLinux, Names: &linux.HostnameProvider{Runner: tools},
				Host: labHost(l), Dir: "/var/lib/agent-workstation-kit/parts/machine-identity",
			}
			sel := planner.Selectors{Platform: "ubuntu-26.04", FormFactor: contract.FormFactorFixed}
			if mac {
				on.OS, on.Names = machineidentity.OSMacOS, &darwin.HostnameProvider{Runner: tools}
				sel.Platform = "macos-26"
			}
			return managedPart{
				id: contract.UnitMachineIdentity, keys: machineidentity.Keys(), check: machineidentity.CheckOptions, sel: sel,
				new: func() (*managed.Unit, error) { return machineidentity.NewOn(on) },
			}
		},
		before: map[string]string{"/etc/hosts": "127.0.0.1 localhost\n127.0.1.1 earlier\n"},
		config: "[machine]\nhostname = 'lab-ws-01'\npretty_name = 'Lab Workstation'\n",
	}
}

func TestMachineIdentityOnUbuntu(t *testing.T) {
	t.Parallel()
	j := identityJourney(false, platformtest.HostnameState{Static: "earlier", Transient: "earlier"})
	j.after = map[string]string{
		"/etc/hosts": "127.0.0.1 localhost\n127.0.1.1 earlier\n# BEGIN wskit-machine-identity\n127.0.1.1 lab-ws-01\n# END wskit-machine-identity\n",
	}
	j.undoSays = []string{"/etc/hosts", "Host name: now lab-ws-01, becomes earlier", "Pretty name: now Lab Workstation, becomes no value"}
	j.run(t)
	j.runCutOff(t)
}

func TestMachineIdentityOnAMac(t *testing.T) {
	t.Parallel()
	// A new Mac has no host name.
	j := identityJourney(true, platformtest.HostnameState{Pretty: "Somebody's Mac", LocalHostName: "Somebodys-Mac"})
	j.after = map[string]string{"/etc/hosts": j.before["/etc/hosts"]}
	j.undoSays = []string{
		"Host name: now lab-ws-01, becomes no value", "Computer name: now Lab Workstation, becomes Somebody's Mac",
		"Name in the local network: now lab-ws-01, becomes Somebodys-Mac",
	}
	j.run(t)
	j.runCutOff(t)
}

func TestMachineIdentityNeedsAName(t *testing.T) {
	t.Parallel()
	lab, id := identityJourney(false, platformtest.HostnameState{Static: "earlier"}).lab(t)
	lab.want(t, contract.ExitRefused, "machine.hostname: the machine needs a host name", id.String(), "apply")
	lab.want(t, contract.ExitRefused, "name it with --config", id.String(), "plan")
	file := filepath.Join(t.TempDir(), "config.toml")
	writeLabFile(t, file, "[machine]\nhostname = 'two words'\n")
	lab.want(t, contract.ExitRefused, "machine.hostname: ", id.String(), "apply", "--config", file)
}
