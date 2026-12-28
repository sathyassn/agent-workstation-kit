package cli

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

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

// RootPurpose says what a command needs from a resolver.
type RootPurpose string

// Purposes. The zero value asks for the approved plan of a change.
const (
	RootApproved RootPurpose = ""
	// RootPreview shows the change and saves its plan for the approval.
	RootPreview RootPurpose = "preview"
	// RootPlan shows the change and saves nothing.
	RootPlan RootPurpose = "plan"
	// RootVerify checks the part on this machine.
	RootVerify RootPurpose = "verify"
	// RootStatus says whether the part is applied.
	RootStatus RootPurpose = "status"
)

// RootSelection identifies the setup stage or unit requested by the user.
type RootSelection struct {
	Stage       contract.Stage
	Units       []contract.UnitID
	All         bool
	Config      string
	ApprovePlan string
	Purpose     RootPurpose
}

// RootReport is the finished answer of a command: a document for --json, the
// same as text, and the error that decides the exit code after both.
type RootReport struct {
	Document any
	Text     string
	Err      error
}

// RootStep is a resolved root unit and its staged preview.
type RootStep struct {
	Engine *engine.Engine
	Unit   engine.RootUnit
	Plan   contract.Plan
	// Drift is as in RootPart.
	Drift engine.DriftChoice
	// Report answers every purpose except RootApproved. For RootApproved it is
	// written after the change succeeded.
	Report *RootReport
}

// RootRevertStep is a resolved root unit and its staged revert preview.
type RootRevertStep struct {
	Engine *engine.Engine
	Unit   engine.RootRevertUnit
	Plan   contract.Plan
	// Report is as in RootStep.
	Report *RootReport
}

func writeRootReport(cmd *cobra.Command, flags *sharedFlags, r *RootReport) error {
	if r == nil {
		return nil
	}
	if err := configRenderer(cmd, flags.json).WriteResult(r.Document, strings.TrimSuffix(r.Text, "\n")); err != nil {
		return fmt.Errorf("write result: %w", err)
	}
	return r.Err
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
	var cliErr *Error
	if errors.As(err, &cliErr) {
		return err // the engine returned a refusal of this package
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
	case contract.ExitDriftFound:
		return NewError(ClassDrift, err)
	default:
		return NewError(ClassFailed, err)
	}
}

func wireRootApply(cmd *cobra.Command, opts Options, flags *sharedFlags, selection func() RootSelection) {
	stub := cmd.RunE
	cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
		if opts.ResolveRootStep == nil {
			return stub(cmd, args)
		}
		if f := cmd.Flags().Lookup(flagPlanFile); f != nil && f.Changed {
			return stub(cmd, args) // an administrator part does not read a plan file
		}
		sel := selection()
		sel.ApprovePlan = flags.approvePlan
		if !flags.apply {
			sel.Purpose = RootPreview
		}
		step, err := opts.ResolveRootStep(cmd.Context(), sel)
		if err != nil {
			return err
		}
		if step == nil || (!flags.apply && step.Report == nil) {
			return stub(cmd, args)
		}
		if !flags.apply {
			return writeRootReport(cmd, flags, step.Report)
		}
		if step.Engine == nil || step.Unit == nil {
			return NewError(ClassFailed, errors.New("root step is missing its engine or unit"))
		}
		if err := step.Engine.ApplyRootWithDrift(cmd.Context(), step.Unit, step.Plan, flags.approvePlan, step.Drift); err != nil {
			return changeError(cmd.Context(), step.Engine, step.Unit.ID(), contract.VerbApply, step.Report, err)
		}
		return writeRootReport(cmd, flags, step.Report)
	})
}

// wireRootRead connects plan, verify and status of an administrator part. They
// change nothing. Every other verb, and a part that opts does not know, keeps
// what cmd does already.
func wireRootRead(cmd *cobra.Command, verb contract.Verb, unit contract.UnitID, opts Options, flags *sharedFlags) {
	var purpose RootPurpose
	switch verb {
	case contract.VerbPlan:
		purpose = RootPlan
	case contract.VerbVerify:
		purpose = RootVerify
	case contract.VerbStatus:
		purpose = RootStatus
	default:
		return
	}
	stub := cmd.RunE
	cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
		if opts.ResolveRootStep == nil {
			return stub(cmd, args)
		}
		step, err := opts.ResolveRootStep(cmd.Context(), RootSelection{
			Units: []contract.UnitID{unit}, Config: flags.config, Purpose: purpose,
		})
		if err != nil {
			return err
		}
		if step == nil || step.Report == nil {
			return stub(cmd, args)
		}
		if flags.apply {
			return NewRefusal(apReadOnlyRule, fmt.Errorf("%s changes nothing and does not accept --apply", cmd.CommandPath()))
		}
		return writeRootReport(cmd, flags, step.Report)
	})
}

func wireRootRevert(cmd *cobra.Command, opts Options, flags *sharedFlags, selection func() RootSelection) {
	stub := cmd.RunE
	cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
		if opts.ResolveRootRevertStep == nil {
			return stub(cmd, args)
		}
		sel := selection()
		if !flags.apply {
			sel.Purpose = RootPreview
		}
		step, err := opts.ResolveRootRevertStep(cmd.Context(), sel)
		if err != nil {
			return err
		}
		if step == nil || (!flags.apply && step.Report == nil) {
			return stub(cmd, args)
		}
		if !flags.apply {
			return writeRootReport(cmd, flags, step.Report)
		}
		if step.Engine == nil || step.Unit == nil {
			return NewError(ClassFailed, errors.New("root revert step is missing its engine or unit"))
		}
		if len(sel.Units) > 0 && !slices.Contains(sel.Units, step.Unit.ID()) {
			return NewError(ClassFailed, fmt.Errorf("root revert step unit %s does not match requested %v", step.Unit.ID(), sel.Units))
		}
		if err := step.Engine.RevertRoot(cmd.Context(), step.Unit, step.Plan, flags.approvePlan); err != nil {
			return changeError(cmd.Context(), step.Engine, step.Unit.ID(), contract.VerbRevert, step.Report, err)
		}
		return writeRootReport(cmd, flags, step.Report)
	})
}
