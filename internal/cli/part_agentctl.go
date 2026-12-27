package cli

import (
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentctl"
)

// agentctlPart lets people work in the account of the agents.
func agentctlPart() machinePart {
	p := managedPart{
		id: contract.UnitAgentctl, new: agentctl.New, keys: agentctl.Keys(), accounts: true, check: agentctl.CheckOptions,
	}
	return machinePart{id: p.id, keys: p.keys, root: p.connect()}
}
