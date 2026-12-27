package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentplacement"
)

// apChoiceFile holds the options of the last apply. It is in the state folder.
const apChoiceFile = "agent-placement.json"

// placementChoice is what a person chose in the last apply. A later command
// without options works with it, so that status and verify look for what is there.
type placementChoice struct {
	SchemaVersion int `json:"schema_version"`
	// RunID is the apply that this belongs to. The choice counts only while that
	// run is the last apply and is not undone.
	RunID     contract.RunID    `json:"run_id"`
	Topology  contract.Topology `json:"topology"`
	ShellHook *bool             `json:"shell_hook,omitempty"`
	Launchers []string          `json:"launchers,omitempty"`
}

func (c placementChoice) config() planner.AgentPlacementConfig {
	return planner.AgentPlacementConfig{ShellHook: c.ShellHook, Launchers: c.Launchers}
}

// placementHome is the home folder of the account, without links.
func placementHome(opts Options) string {
	home := resolveAccountHome(opts)
	if opts.AgentPlacement != nil && opts.AgentPlacement.Home != "" {
		home = opts.AgentPlacement.Home
	}
	if home != "" {
		if resolved, err := filepath.EvalSymlinks(home); err == nil {
			home = resolved
		}
	}
	return home
}

// errChoiceLost reports that the part is in place and nothing says with which options.
var errChoiceLost = errors.New("wskit cannot tell with which options agent-placement was applied last")

// rememberedPlacement returns the options of the last apply, if that is not undone.
// An apply of an earlier version kept none, and a damaged file gives none. Then the
// journal can show that it was an account that only agents use, with the default for
// it: the block is in a startup file and there is no launcher. Everything else is
// errChoiceLost, because a guess could take out what the person asked for.
//
// A journal that cannot be read is no reason to stop here: the commands that need it
// say so.
func rememberedPlacement(ctx context.Context, opts Options, home string) (placementChoice, error) {
	journalDir, _, stateDir, err := resolveAgentPlacementStatePaths(opts, home)
	if err != nil {
		return placementChoice{Topology: contract.TopologySingle}, nil //nolint:nilerr // see above
	}
	wrapper := filepath.Join(home, ".local", "bin", agentplacement.WrapperName)
	last, found, err := latestAgentPlacementApplyReceipt(journalDir, wrapper)
	if err != nil || !found {
		return placementChoice{Topology: contract.TopologySingle}, nil //nolint:nilerr // see above
	}
	data, err := os.ReadFile(filepath.Join(stateDir, apChoiceFile)) //nolint:gosec // the state folder of this account
	if err == nil {
		var c placementChoice
		if json.Unmarshal(data, &c) == nil && c.RunID == last.RunID && c.Topology.Valid() {
			return c, nil
		}
	}
	active, err := activeAgentPlacementReceipts(journalDir, wrapper)
	if err == nil && agentplacement.HookInPlace(ctx, home) && !hasLauncher(active, home) {
		return placementChoice{RunID: last.RunID, Topology: contract.TopologySeparate}, nil
	}
	return placementChoice{}, NewError(ClassUsage, fmt.Errorf("%w. Nothing was changed. %s", errChoiceLost, giveChoiceAgain))
}

// giveChoiceAgain says what a person does after errChoiceLost.
const giveChoiceAgain = "Give them again: --topology separate for an account that only agents use, " +
	"--topology single for one that you use too, or --config FILE if you set launchers or the shell hook yourself. " +
	"The next apply with --" + flagApply + " remembers them"

// placementFileCheck is the name that the part gives to the check of one file.
const placementFileCheck = "agent-placement-file"

// notCompared is what no command can check without the options.
const notCompared = ". wskit did not check whether the hook is still in the startup files, so it does not report a deleted one. " +
	"It also did not look for shells outside the agent-work ceiling, which count too in an account that only agents use"

// notKnown says what a command could not find out about the part and did not check. It
// is empty when the options are known.
func (r resolvedAgentPlacement) notKnown() string {
	if r.lost == "" {
		return ""
	}
	return r.lost + notCompared
}

// readAgentPlacement is resolveAgentPlacement for a command that changes nothing.
// It does not stop at errChoiceLost: the result then says in lost what nobody knows,
// and the command reports the rest. The unit has the defaults in that case, so what it
// plans is no statement about this account.
func readAgentPlacement(ctx context.Context, opts Options, flags *sharedFlags, topologyFlag, planFile string) (resolvedAgentPlacement, error) {
	r, err := resolveAgentPlacement(ctx, opts, flags, topologyFlag, planFile)
	if !errors.Is(err, errChoiceLost) {
		return r, err
	}
	r, err = resolveAgentPlacement(ctx, opts, flags, contract.TopologySingle.String(), planFile)
	r.lost = errChoiceLost.Error() + ". " + giveChoiceAgain
	return r, err
}

// lastPlacement returns the last apply and the files that an undo left, both from the
// journal in dir.
func lastPlacement(opts Options, r resolvedAgentPlacement) (dir string, last *contract.Receipt, left []string, err error) {
	dir, hostLock, stateDir, err := resolveAgentPlacementStatePaths(opts, r.home)
	if err != nil {
		return "", nil, nil, err
	}
	if _, statErr := os.Lstat(dir); errors.Is(statErr, fs.ErrNotExist) {
		return dir, nil, nil, nil
	}
	if last, left, err = engine.LastApplied(dir, contract.UnitAgentPlacement); err != nil {
		return dir, nil, nil, inJournal(recoveryJournal{unit: contract.UnitAgentPlacement, dir: dir, hostLock: hostLock, stateDir: stateDir}, err)
	}
	return dir, last, left, nil
}

// placementStatus compares the files with the options or, when those are lost, with
// what the last apply left.
func placementStatus(ctx context.Context, opts Options, r resolvedAgentPlacement) (contract.Status, error) {
	if r.lost == "" {
		st, err := r.unit.Status(ctx)
		return st, mapAgentPlacementError(err)
	}
	_, last, left, err := lastPlacement(opts, r)
	if err != nil {
		return contract.Status{}, err
	}
	st, err := r.unit.StatusWithJournal(ctx, last, left)
	st.Applied = len(st.Drift) == 0
	return st, mapAgentPlacementError(err)
}

// placementPreview plans an apply and describes the plan. Without the options nobody
// knows what an apply would change, so the plan names no change and is blocked.
func placementPreview(ctx context.Context, opts Options, r resolvedAgentPlacement) (contract.Plan, string, error) {
	p, err := r.unit.Plan(ctx, contract.Inputs{Platform: contract.PlatformFacts{OS: r.osName}, Topology: r.topology})
	if err != nil {
		return p, "", mapAgentPlacementError(err)
	}
	if p.BlockedBy, err = foreignToPlacement(ctx, opts, r); err != nil {
		return p, "", err
	}
	if r.lost != "" {
		// A new plan, so that nothing of the guessed one is left in it.
		p = contract.Plan{Unit: p.Unit, BlockedBy: append(p.BlockedBy, r.lost)}
		return p, "Changes:\n  not known\n" + formatBlockers(p.BlockedBy), nil
	}
	return p, r.unit.PlanText() + "Changes:\n" + formatPlanChanges(p.Changes) + formatBlockers(p.BlockedBy), nil
}

// verifyPlacement checks what the options ask for. When those are lost, it checks what
// the last apply left, and a check of its own fails and names what is not known. No
// check then says that the files are right, because the hook was not looked for.
func verifyPlacement(ctx context.Context, opts Options, r resolvedAgentPlacement, p contract.Plan) (contract.Result, error) {
	if r.lost == "" {
		res, err := r.unit.Verify(ctx, p)
		return res, mapAgentPlacementError(err)
	}
	p.Changes = nil
	res, err := r.unit.Verify(ctx, p)
	if err != nil {
		return res, mapAgentPlacementError(err)
	}
	st, err := placementStatus(ctx, opts, r)
	if err != nil {
		return res, err
	}
	if res.Outcome == contract.OutcomeVerified {
		res.Outcome = contract.OutcomeDeferred
	}
	for _, path := range st.Drift {
		res.Outcome = contract.OutcomeStale
		res.Checks = append(res.Checks, contract.CheckResult{Name: placementFileCheck, Detail: path})
	}
	res.Checks = append(res.Checks, contract.CheckResult{Name: "agent-placement-options", Detail: r.notKnown()})
	return res, nil
}

// hasLauncher reports whether the receipts leave a launcher file in place.
func hasLauncher(active []contract.Receipt, home string) bool {
	order, folded := foldReceiptChanges(active)
	return slices.ContainsFunc(order, func(path string) bool {
		return folded[path].after != "" && filepath.Dir(path) != home && filepath.Base(path) != agentplacement.WrapperName
	})
}

// rememberPlacement keeps the options of the apply run. It runs while that apply has
// the lock of the account, so no other apply comes between.
func rememberPlacement(stateDir string, run contract.RunID, r resolvedAgentPlacement) error {
	c := placementChoice{
		SchemaVersion: apSchemaVersion, RunID: run, Topology: r.topology,
		ShellHook: r.config.ShellHook, Launchers: r.config.Launchers,
	}
	if err := writePlanFile(filepath.Join(stateDir, apChoiceFile), c, true); err != nil {
		return fmt.Errorf("keep the options of the apply: %w", err)
	}
	return nil
}
