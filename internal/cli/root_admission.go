package cli

import (
	"errors"
	"os"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

const stagedExecutable = "/opt/agent-workstation-kit/bin/wskit"

var errNotStagedRoot = errors.New("root must run from the staged binary at " + stagedExecutable)

func checkStagedExecutable() error {
	return checkRootExecutable(os.Geteuid(), os.Executable, engine.CheckStagedBinary)
}

func checkRootExecutable(uid int, executable func() (string, error), trusted func(string) error) error {
	if uid != 0 {
		return nil
	}
	path, err := executable()
	if err != nil || path != stagedExecutable || trusted(path) != nil {
		return errNotStagedRoot
	}
	return nil
}

// RootSelection identifies the setup stage or unit requested by the user.
type RootSelection struct {
	Stage  contract.Stage
	Units  []contract.UnitID
	All    bool
	Config string
}

// RootStep is a resolved root unit and its staged preview.
type RootStep struct {
	Engine *engine.Engine
	Unit   engine.RootUnit
	Plan   contract.Plan
}

// RecordSudoFailure is called by the conductor when the privilege hand-over
// fails before the staged process starts. The caller supplies its own journal.
func RecordSudoFailure(journal *engine.Engine, unit contract.UnitID, digest contract.Digest) error {
	return rootStepError(journal.BlockRootStep(unit, digest, true))
}

func rootStepError(err error) error {
	if err == nil {
		return nil
	}
	switch engine.ExitCode(err) {
	case contract.ExitPersonMustAct:
		return NewError(ClassPersonMustAct, err)
	case contract.ExitRefused:
		return NewRefusal("root-plan-inputs", err)
	case contract.ExitRecoveryBlocks:
		return NewError(ClassRecovery, err)
	case contract.ExitCancelled:
		return NewError(ClassCancelled, err)
	default:
		return NewError(ClassFailed, err)
	}
}

func wireRootApply(cmd *cobra.Command, opts Options, flags *sharedFlags, selection func() RootSelection) {
	stub := cmd.RunE
	cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
		if !flags.apply || opts.ResolveRootStep == nil {
			return stub(cmd, args)
		}
		step, err := opts.ResolveRootStep(cmd.Context(), selection())
		if err != nil {
			return err
		}
		if step == nil {
			return stub(cmd, args)
		}
		if step.Engine == nil || step.Unit == nil {
			return NewError(ClassFailed, errors.New("root step is missing its engine or unit"))
		}
		return rootStepError(step.Engine.ApplyRoot(cmd.Context(), step.Unit, step.Plan, flags.approvePlan))
	})
}
