package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

const stagedExecutable = "/opt/agent-workstation-kit/bin/wskit"

// errNotStagedRoot is the sentinel for every root refusal; the exit code and
// the error class key on it. Each refusal wraps one of the causes below.
var errNotStagedRoot = errors.New("root must run from the staged binary at " + stagedExecutable)

// The three causes of a root refusal, so a person sees which one applied.
var (
	errExecutableUnknown   = errors.New("cannot find the running executable")
	errExecutableElsewhere = errors.New("running from another path")
	errStagedCheckRefused  = errors.New("staged binary check refused")
)

func checkStagedExecutable() error {
	return checkRootExecutable(os.Geteuid(), os.Executable, engine.CheckStagedBinary)
}

func checkRootExecutable(uid int, executable func() (string, error), trusted func(string) error) error {
	if uid != 0 {
		return nil
	}
	path, err := executable()
	if err != nil {
		return fmt.Errorf("%w: %w: %w", errNotStagedRoot, errExecutableUnknown, err)
	}
	if path != stagedExecutable {
		return fmt.Errorf("%w: %w: %q", errNotStagedRoot, errExecutableElsewhere, path)
	}
	if err := trusted(path); err != nil {
		return fmt.Errorf("%w: %w: %w", errNotStagedRoot, errStagedCheckRefused, err)
	}
	return nil
}

// RootSelection identifies the setup stage or unit requested by the user.
type RootSelection struct {
	Stage       contract.Stage
	Units       []contract.UnitID
	Verb        contract.Verb
	All         bool
	Config      string
	ApprovePlan string
	JSON        bool
}

// RootStep is a resolved root unit and its staged preview.
type RootStep struct {
	Engine     *engine.Engine
	Unit       engine.RootUnit
	Plan       contract.Plan
	AfterApply func(context.Context) error
}

// DefaultRootStepResolver returns the shipped root-step resolver for root-scoped
// CLI units. Selections for units not yet wired to the root-approval path return
// (nil, nil) so the command falls through to its own implementation.
func DefaultRootStepResolver(opts Options) func(context.Context, RootSelection) (*RootStep, error) {
	resolvedOpts := opts.withDefaults()
	return func(ctx context.Context, sel RootSelection) (*RootStep, error) {
		if len(sel.Units) == 1 && sel.Units[0] == contract.UnitRemoteDesktop && !sel.All && sel.Stage == "" {
			return resolveRemoteDesktopRootStep(ctx, resolvedOpts, sel)
		}
		return nil, nil
	}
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
		sel := selection()
		if sel.ApprovePlan == "" {
			sel.ApprovePlan = flags.approvePlan
		}
		if !sel.JSON {
			sel.JSON = flags.json
		}
		step, err := opts.ResolveRootStep(cmd.Context(), sel)
		if err != nil {
			return err
		}
		if step == nil {
			return stub(cmd, args)
		}
		if step.Engine == nil || step.Unit == nil {
			return NewError(ClassFailed, errors.New("root step is missing its engine or unit"))
		}
		if err := step.Engine.ApplyRoot(cmd.Context(), step.Unit, step.Plan, flags.approvePlan); err != nil {
			return rootStepError(err)
		}
		if step.AfterApply != nil {
			return step.AfterApply(cmd.Context())
		}
		return nil
	})
}
