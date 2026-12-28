package cli

import (
	"os"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/units/ssh"
)

// sshPart sets who may come in over SSH, and turns the SSH server on.
func sshPart(g guard.Guard) machinePart {
	return machinePart{
		id: contract.UnitSSH, guarded: true, keys: ssh.Keys(),
		// sudo sets the name of the person who called it.
		root: newSSHPart(ssh.Options{Guard: g, Person: os.Getenv("SUDO_USER")}, planner.Selectors{}).connect(),
	}
}

func newSSHPart(o ssh.Options, sel planner.Selectors) managedPart {
	return managedPart{
		id: contract.UnitSSH, keys: ssh.Keys(), sel: sel, accounts: true, check: ssh.CheckOptions,
		settings: func(s planner.Settings) map[contract.ConfigKey]string { return ssh.RemoteAccess(s.RemoteAccess) },
		new:      func() (*managed.Unit, error) { return ssh.New(o) },
		// Without the firewall every network reaches the SSH server, and sshd does not
		// know that.
		needs: []contract.UnitID{contract.UnitFirewall},
	}
}
