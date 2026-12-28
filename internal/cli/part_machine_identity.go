package cli

import (
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/machineidentity"
)

// machineIdentityPart gives the machine its names.
func machineIdentityPart() machinePart {
	p := managedPart{
		id: contract.UnitMachineIdentity, new: machineidentity.New,
		keys: machineidentity.Keys(), check: machineidentity.CheckOptions,
	}
	return machinePart{id: p.id, keys: p.keys, root: p.connect()}
}
