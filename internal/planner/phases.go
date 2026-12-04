package planner

import (
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func phases(g *graph, plan Plan) []Phase {
	var phases []Phase
	skipped := contract.OutcomeSkipped
	gate := func(id GateID, needed bool, reason string) {
		phase := Phase{Gate: &id, Units: []contract.UnitID{}, Reason: reason}
		if !needed {
			phase.Outcome, phase.Reason = &skipped, "No selected work needs this gate."
		}
		phases = append(phases, phase)
	}
	stage := func(id contract.Stage, units []contract.UnitID) {
		phase := Phase{Stage: &id, Units: units}
		if len(units) == 0 {
			phase.Units, phase.Outcome, phase.Reason = []contract.UnitID{}, &skipped, "No selected units run in this stage."
		}
		phases = append(phases, phase)
	}
	byStage := make(map[contract.Stage][]contract.UnitID)
	var afterDisarm []contract.UnitID
	consoleRecovery := false
	remoteGroup := g.selected[contract.UnitFirewall] || g.selected[contract.UnitSSH]
	disarm := remoteGroup && plan.Settings.RemoteAccess
	for _, id := range g.order {
		m := g.meta[id]
		// The install and access gate come before mesh configuration, which
		// must precede its conditional dependants in the remote stage.
		if disarm && m.Stage == contract.StageRemote && g.waits[id] {
			afterDisarm = append(afterDisarm, id)
		} else {
			byStage[m.Stage] = append(byStage[m.Stage], id)
		}
		if id != contract.UnitDoctor && (m.Privilege == contract.PrivilegeRoot ||
			m.Privilege == contract.PrivilegePackageOwner) {
			consoleRecovery = true
		}
	}
	encryptionRequired := plan.Settings.DiskEncryption == EncryptionRequired
	recoveryReason := "Confirm that console recovery has been tested."
	switch {
	case encryptionRequired && consoleRecovery:
		recoveryReason = "Confirm that console recovery has been tested and verify disk encryption."
	case encryptionRequired:
		recoveryReason = "Verify disk encryption."
	}
	gate(GateRecovery, consoleRecovery || encryptionRequired, recoveryReason)
	stage(contract.StageBaseline, byStage[contract.StageBaseline])
	stage(contract.StagePackagesUser, byStage[contract.StagePackagesUser])
	stage(contract.StagePackages, byStage[contract.StagePackages])
	stage(contract.StageIdentity, byStage[contract.StageIdentity])
	access := g.selected[contract.UnitMeshVPN] || g.selected[contract.UnitRemoteDesktop] ||
		(plan.Settings.RemoteAccess && remoteGroup)
	gate(GateAccess, access, "Complete credential and remote-access readiness checks.")
	stage(contract.StageServices, byStage[contract.StageServices])
	stage(contract.StageRemote, byStage[contract.StageRemote])
	gate(GateDisarm, disarm, "Verify the remote proof in a second session and disarm the timer.")
	if len(afterDisarm) != 0 {
		stage(contract.StageRemote, afterDisarm)
	}
	session := (plan.Topology == contract.TopologySeparate &&
		(len(byStage[contract.StageAgent]) != 0 || g.selected[contract.UnitAuditAgent])) ||
		(plan.Target.OS == platform.Darwin && g.selected[contract.UnitWorkloads])
	gate(GateSession, session, "Open the agent session and complete the required local sign-ins and privacy prompts.")
	stage(contract.StageAgent, byStage[contract.StageAgent])
	gate(GateSignIns, g.selected[contract.UnitTools] || g.selected[contract.UnitMCP],
		"Complete provider sign-ins in the agent session.")
	stage(contract.StageResources, byStage[contract.StageResources])
	stage(contract.StageAudit, byStage[contract.StageAudit])
	stage(contract.StageAuditAgent, byStage[contract.StageAuditAgent])
	return phases
}
