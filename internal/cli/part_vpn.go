package cli

import (
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/units/vpn"
)

// vpnPart sends the traffic to named hosts through the office VPN.
func vpnPart(g guard.Guard) machinePart {
	return machinePart{
		id: contract.UnitVPN, guarded: true, keys: vpn.Keys(),
		root: newVPNPart(vpn.Options{Guard: g}, planner.Selectors{}).connect(),
	}
}

func newVPNPart(o vpn.Options, sel planner.Selectors) managedPart {
	return managedPart{
		id: contract.UnitVPN, keys: vpn.Keys(), sel: sel, check: vpn.CheckOptions,
		new: func() (*managed.Unit, error) { return vpn.New(o) },
	}
}
