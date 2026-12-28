package conductor

import (
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
)

const (
	nextSchemaVersion = 1
	stagedBinary      = "/opt/agent-workstation-kit/bin/wskit"
	program           = "wskit"
	targetMachine     = "target workstation"
	sudo              = "sudo"
	optionPlanFile    = "--plan-file"
	optionConfig      = "--config"
	optionUnit        = "--unit"
	optionApply       = "--apply"
)

// Progress is read-only evidence supplied by a caller. Gates are cleared
// independently of unit receipts.
type Progress struct {
	RunID contract.RunID
	Units map[contract.UnitID]contract.Outcome
	Gates map[planner.GateID]contract.Outcome
}

// Source identifies the exact preview inputs and whether they match the host.
type Source struct {
	PlanFile    string
	ConfigFile  string
	PreviewOnly bool
	// fromConfig says that the plan was made with a configuration file.
	fromConfig bool
}

// Next returns the first unfinished action, or a terminal outcome once all
// selected phases count as complete.
func Next(p planner.Plan, progress Progress, source Source) contract.Next {
	n := contract.Next{
		SchemaVersion: nextSchemaVersion, RunID: progress.RunID,
		PreviewArgv: []string{}, ApplyArgv: []string{}, BlockedBy: []string{},
	}
	if n.RunID == "" {
		// Preview has no executor run ID. Use a stable correlation value.
		n.RunID = contract.RunID(string(p.Digest)[:32])
	}
	units := make(map[contract.UnitID]planner.Unit, len(p.Units))
	for _, u := range p.Units {
		units[u.ID] = u
	}
	for _, phase := range p.Phases {
		if phase.Outcome != nil {
			continue
		}
		if phase.Gate != nil {
			if progress.Gates[*phase.Gate] != contract.OutcomeVerified {
				return gateAction(n, p.Accounts, phase, progress.RunID, p.PreviewOnly || source.PreviewOnly)
			}
			continue
		}
		for _, id := range phase.Units {
			u := units[id]
			outcome := progress.Units[id]
			if finished(outcome, *u.Stage) {
				continue
			}
			source.PreviewOnly = source.PreviewOnly || p.PreviewOnly
			_, source.fromConfig = p.InputDigests[planner.InputConfig]
			n = unitAction(n, p.Accounts, u, source)
			if outcome.Valid() {
				n.Outcome = &outcome
			}
			if outcome == contract.OutcomeFailed {
				n.PreviewArgv, n.ApplyArgv, n.Handover = []string{}, []string{}, nil
				n.BlockedBy = []string{"Read the failure record before retrying."}
			}
			return n
		}
	}
	done := contract.OutcomeVerified
	n.Outcome = &done
	return n
}

func finished(o contract.Outcome, stage contract.Stage) bool {
	return o == contract.OutcomeVerified || o == contract.OutcomeSkipped ||
		(o == contract.OutcomeDeferred && stage == contract.StageResources)
}

func gateAction(n contract.Next, accounts planner.Accounts, phase planner.Phase, runID contract.RunID, previewOnly bool) contract.Next {
	gate := string(*phase.Gate)
	account := accounts.ConductorBefore
	switch *phase.Gate {
	case planner.GateRecovery, planner.GateDisarm:
		account = accounts.Admin
		n.Root = true
	case planner.GateSession, planner.GateSignIns:
		account = accounts.Agent
	}
	n.Gate, n.Owner = &gate, &account
	command := contract.HandoverCommand{Argv: []string{}, Display: phase.Reason}
	if *phase.Gate == planner.GateDisarm && runID != "" && !previewOnly {
		command.Argv = []string{sudo, stagedBinary, contract.VerbDisarm.String(), "--run", string(runID), optionApply}
		command.Display = display(command.Argv)
	}
	n.Handover = &contract.Handover{
		SchemaVersion: nextSchemaVersion, Machine: targetMachine, Account: account,
		Step: phase.Reason, Command: command, Why: "The operator must clear this gate.",
		Verify: contract.HandoverVerify{Argv: []string{}}, Status: contract.HandoverOpen,
	}
	return n
}

func unitAction(n contract.Next, accounts planner.Accounts, u planner.Unit, source Source) contract.Next {
	owner := accounts.Owner(*u.Privilege)
	n.Stage, n.Unit, n.Owner = u.Stage, &u.ID, &owner
	n.Root = *u.Privilege == contract.PrivilegeRoot
	readOnly := u.ID == contract.UnitDoctor
	ownPlan := u.ID == contract.UnitAgentPlacement
	switch {
	case source.PreviewOnly:
		n.BlockedBy = []string{"Build a plan on the target before applying."}
	case source.PlanFile != "" && source.fromConfig && !readOnly && !ownPlan:
		// The plan does not hold the options, and the part would take its defaults.
		n.BlockedBy = []string{"This plan was made with a configuration file, and the plan does not hold the options of the parts. Run next with --config and that file."}
	}
	n.PreviewArgv = planCommand(u.ID, source)
	if n.Root {
		n.Handover = &contract.Handover{
			SchemaVersion: nextSchemaVersion, Machine: targetMachine, Account: accounts.Admin,
			Step:    "Read the preview of " + u.ID.String() + ". Then apply it with the approval value that it shows.",
			Command: contract.HandoverCommand{Argv: []string{}},
			Why:     "This unit requires the staged root executor and the operator's approval.",
			Verify:  contract.HandoverVerify{Argv: []string{}}, Status: contract.HandoverOpen,
		}
		if readOnly {
			n.Handover.Step = "Run the health check. It changes nothing."
			n.Handover.Why = "Only an administrator can check every part."
		}
		if len(n.BlockedBy) > 0 {
			n.Handover.Command.Display = n.BlockedBy[0]
			return n
		}
		argv := append([]string{sudo, stagedBinary}, unitCommand(u.ID, source)...)
		n.Handover.Command = contract.HandoverCommand{Argv: argv, Display: display(argv)}
		return n
	}
	if len(n.BlockedBy) == 0 {
		n.PreviewArgv = append([]string{program}, unitCommand(u.ID, source)...)
		n.ApplyArgv = append(slices.Clone(n.PreviewArgv), optionApply)
	}
	return n
}

// planCommand shows the plan. It works for every account and every machine.
func planCommand(id contract.UnitID, source Source) []string {
	if source.PlanFile != "" {
		return []string{program, contract.VerbPlan.String(), optionPlanFile, source.PlanFile}
	}
	argv := []string{program, contract.VerbPlan.String(), optionUnit, id.String()}
	if source.ConfigFile != "" {
		argv = append(argv, optionConfig, source.ConfigFile)
	}
	return argv
}

// unitCommand shows what one part would change, without the name of the program.
// Setup takes these options for each part.
func unitCommand(id contract.UnitID, source Source) []string {
	if id == contract.UnitDoctor { // it changes nothing, so setup does not take it
		return []string{id.String()}
	}
	argv := []string{contract.CmdSetup.String(), optionUnit, id.String()}
	switch {
	case source.ConfigFile != "":
		argv = append(argv, optionConfig, source.ConfigFile)
	case source.PlanFile != "" && id == contract.UnitAgentPlacement: // the only one that reads a plan
		argv = append(argv, optionPlanFile, source.PlanFile)
	}
	return argv
}

func display(argv []string) string {
	quoted := make([]string, 0, len(argv))
	for _, arg := range argv {
		// The display is copyable shell text; argv is the execution contract.
		if arg == "" || strings.ContainsFunc(arg, func(r rune) bool {
			safe := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' ||
				r >= '0' && r <= '9' || strings.ContainsRune("-_./", r)
			return !safe
		}) {
			arg = "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
		}
		quoted = append(quoted, arg)
	}
	return strings.Join(quoted, " ")
}

// Explain writes a short description for next when JSON output was not selected.
func Explain(n contract.Next) string {
	switch {
	case n.Handover != nil:
		if n.Handover.Step == n.Handover.Command.Display {
			return n.Handover.Step
		}
		return n.Handover.Step + "\n" + n.Handover.Command.Display
	case len(n.BlockedBy) > 0:
		return strings.Join(n.BlockedBy, "\n")
	case n.Unit != nil:
		return n.Unit.String() + " (account " + strconv.Quote(*n.Owner) + ")"
	default:
		return "No action remains."
	}
}
