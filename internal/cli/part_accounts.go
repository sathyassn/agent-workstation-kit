package cli

import (
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
)

// accountsPart makes the account of the agents and those of the people.
func accountsPart() machinePart {
	p := managedPart{
		id: contract.UnitAccounts, new: accounts.New, keys: accounts.Keys(), accounts: true, check: accounts.CheckOptions,
	}
	return machinePart{id: p.id, keys: p.keys, root: p.connect()}
}
