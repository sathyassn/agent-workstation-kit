package cli

import (
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/units/power"
)

// machinePart is one administrator part and its connection to the shared path.
// It stands in its own file part_NAME.go. While root.New is nil the part is not
// connected, and wskit says that it is not offered.
type machinePart struct {
	id contract.UnitID
	// guarded says that the part can shut a person out. It is not offered without
	// the safety timer.
	guarded bool
	root    RootPart
	// keys are the options that the part takes from --config.
	keys []contract.ConfigKey
}

// machineParts lists the administrator parts except the baseline, which
// cmd/wskit adds. g is the safety timer, or nil.
func machineParts(g guard.Guard) []machinePart {
	return []machinePart{
		accountsPart(),
		agentctlPart(),
		doctorPart(),
		firewallPart(g),
		indexingPart(),
		machineIdentityPart(),
		meshVPNPart(g),
		packagesPart(),
		{id: contract.UnitPower, root: NewPowerPart(power.Options{})},
		remoteDesktopPart(g),
		resourceLimitsPart(),
		snapshotsPart(),
		sshPart(g),
		vpnPart(g),
		workloadsPart(),
	}
}

// MachineParts are the connected parts for RootParts.Parts.
func MachineParts(g guard.Guard) map[contract.UnitID]RootPart {
	parts := map[contract.UnitID]RootPart{}
	for _, part := range machineParts(g) {
		if part.root.New != nil && (!part.guarded || g != nil) {
			parts[part.id] = part.root
		}
	}
	return parts
}

// ownAccountPart is one account part in its own file part_NAME.go. While
// part.open is nil the part is not connected and its commands do nothing.
type ownAccountPart struct {
	part accountPart
	// keys are the options that the part takes from --config.
	keys []contract.ConfigKey
}

func ownAccountParts() []ownAccountPart {
	return []ownAccountPart{
		auditAgentPart(),
		browserTunnelPart(),
		mcpPart(),
		packagesUserPart(),
		toolsPart(),
		workloadsOnMacPart(), // on Ubuntu the commands are those of workloadsPart
	}
}

// connectedAccountParts are the ones of ownAccountParts that work.
func connectedAccountParts() []accountPart {
	var parts []accountPart
	for _, own := range ownAccountParts() {
		if own.part.open != nil {
			parts = append(parts, own.part)
		}
	}
	return parts
}

// partKeys are the options of all parts. A configuration file may name them in
// every command, also in one that does not use them.
func partKeys() []contract.ConfigKey {
	var keys []contract.ConfigKey
	for _, part := range machineParts(nil) {
		keys = append(keys, part.keys...)
	}
	for _, own := range ownAccountParts() {
		keys = append(keys, own.keys...)
	}
	return keys
}
