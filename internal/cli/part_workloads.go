package cli

import (
	"encoding/json"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/units/workloads"
)

// workloadsPart installs Podman and a browser on Ubuntu, as an administrator. On a
// Mac workloads is a part of an account, workloadsOnMacPart.
func workloadsPart() machinePart {
	p := workloadsWith(workloads.Machine{})
	return machinePart{id: p.id, keys: p.keys, root: p.connect()}
}

func workloadsWith(m workloads.Machine) managedPart {
	return managedPart{
		id: contract.UnitWorkloads, new: func() (*managed.Unit, error) { return workloads.New(m) },
		accounts: true, check: workloads.CheckOptions,
	}
}

// workloadsOfAccount says whether the commands of workloads are those of an account
// on this system.
func workloadsOfAccount(opts Options) bool {
	if opts.homebrew != nil {
		return opts.homebrew.osName == osMacOS
	}
	return partOS() == osMacOS
}

// workloadsOnMacPart starts Colima at the sign-in of the account.
func workloadsOnMacPart() ownAccountPart {
	return ownAccountPart{part: accountPart{
		id: contract.UnitWorkloads,
		open: func(opts Options, home string) (contract.Unit, error) {
			var at homebrewHost
			if opts.homebrew != nil {
				at = *opts.homebrew
			}
			return workloads.NewOnMac(home, at.host), nil
		},
		wholeFiles: []string{workloads.StartFilename},
		explain: contract.Explain{
			What: "On a Mac, writes ~/" + workloads.StartFilename + ". With it, Colima starts at the sign-in of this account and stops at the sign-out.",
			Why: "Coding agents run containers with the command docker. Colima runs them in a virtual machine of this account. " +
				"It starts no container by itself, and it leaves the person's choice of docker alone.",
			Options: []string{},
			Default: json.RawMessage(`{}`),
			ManualEquivalent: "Run `colima start --activate=false` after each sign-in. After the first start, run `docker context use colima` once, " +
				"also when this part is applied.",
			Sources: []contract.ExplainSource{},
		},
	}}
}
