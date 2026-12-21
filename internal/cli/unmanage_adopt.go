package cli

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

const (
	flagReason = "reason"
)

// UnmanageSelection carries the parsed CLI arguments for `wskit unmanage UNIT`.
type UnmanageSelection struct {
	Unit        contract.UnitID
	JournalDir  string
	Reason      string
	Apply       bool
	ApprovePlan string
}

// UnmanageTarget supplies the live Engine, Resolver and UnmanageOptions used
// by `wskit unmanage UNIT`.
type UnmanageTarget struct {
	Engine   *engine.Engine
	Resolver engine.Resolver
	Options  engine.UnmanageOptions
}

// AdoptSelection carries the parsed CLI arguments for `wskit adopt UNIT`.
type AdoptSelection struct {
	Unit        contract.UnitID
	JournalDir  string
	ConfigPath  string
	FleetConfig bool
	Apply       bool
	ApprovePlan string
}

// AdoptTarget supplies the live Engine, Resolver and AdoptOptions used by
// `wskit adopt UNIT`.
type AdoptTarget struct {
	Engine   *engine.Engine
	Resolver engine.Resolver
	Options  engine.AdoptOptions
}

func newUnmanageCommand(opts Options, f *sharedFlags) *cobra.Command {
	var journalDir, reason string
	cmd := &cobra.Command{
		Use:               contract.VerbUnmanage.String() + " UNIT",
		Short:             "Stop managing a unit and keep its files",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeUnits,
	}
	cmd.Flags().StringVar(&journalDir, flagJournal, "", "use this journal directory")
	cmd.Flags().StringVar(&reason, flagReason, "", "reason for removing active management of this unit")
	cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
		var unitID contract.UnitID
		if err := unitID.UnmarshalText([]byte(args[0])); err != nil {
			return NewError(ClassUsage, fmt.Errorf("%w: %w", ErrUsage, err))
		}

		if opts.ResolveUnmanage != nil {
			resolved, err := opts.ResolveUnmanage(cmd.Context(), UnmanageSelection{
				Unit:        unitID,
				JournalDir:  journalDir,
				Reason:      reason,
				Apply:       f.apply,
				ApprovePlan: f.approvePlan,
			})
			if err != nil {
				return engineCLIError(err)
			}
			if resolved == nil || resolved.Engine == nil {
				return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented)}
			}
			uOpts := resolved.Options
			if cmd.Flags().Changed(flagReason) || (reason != "" && uOpts.Reason == "") {
				uOpts.Reason = reason
			}
			if cmd.Flags().Changed(flagApprovePlan) || (f.approvePlan != "" && uOpts.ApprovePlan == "") {
				uOpts.ApprovePlan = f.approvePlan
			}
			out := configRenderer(cmd, f.json)
			if !f.apply {
				plan, err := resolved.Engine.PlanUnmanage(cmd.Context(), unitID, resolved.Resolver, uOpts)
				if err != nil {
					return engineCLIError(err)
				}
				if err := out.WriteResult(plan, plan.Format()); err != nil {
					return fmt.Errorf("write unmanage preview: %w", err)
				}
				return nil
			}
			res, err := resolved.Engine.Unmanage(cmd.Context(), unitID, resolved.Resolver, uOpts)
			if err != nil {
				return engineCLIError(err)
			}
			if err := out.WriteResult(res, res.Format()); err != nil {
				return fmt.Errorf("write unmanage result: %w", err)
			}
			return nil
		}

		if !f.apply && journalDir != "" {
			absDir, err := filepath.Abs(journalDir)
			if err != nil {
				return fmt.Errorf("resolve journal path: %w", err)
			}
			plan, err := engine.PlanUnmanageFromJournal(absDir, "", unitID, engine.UnmanageOptions{Reason: reason})
			if err != nil {
				return engineCLIError(err)
			}
			out := configRenderer(cmd, f.json)
			if err := out.WriteResult(plan, plan.Format()); err != nil {
				return fmt.Errorf("write unmanage preview: %w", err)
			}
			return nil
		}

		return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented)}
	})
	return cmd
}

func newAdoptCommand(opts Options, f *sharedFlags) *cobra.Command {
	var journalDir, fleetConfig string
	cmd := &cobra.Command{
		Use:               contract.VerbAdopt.String() + " UNIT",
		Short:             "Adopt existing machine state into a unit",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeUnits,
	}
	cmd.Flags().StringVar(&journalDir, flagJournal, "", "use this journal directory")
	cmd.Flags().StringVar(&fleetConfig, flagFleetConfig, "", "fleet configuration file (triggers draft-and-stop)")
	cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
		var unitID contract.UnitID
		if err := unitID.UnmarshalText([]byte(args[0])); err != nil {
			return NewError(ClassUsage, fmt.Errorf("%w: %w", ErrUsage, err))
		}

		cfgPath := f.config
		isFleet := fleetConfig != ""
		if fleetConfig != "" && cfgPath == "" {
			cfgPath = fleetConfig
		}
		if cfgPath != "" && engine.IsFleetConfigPath(cfgPath) {
			isFleet = true
		}

		if opts.ResolveAdopt != nil {
			resolved, err := opts.ResolveAdopt(cmd.Context(), AdoptSelection{
				Unit:        unitID,
				JournalDir:  journalDir,
				ConfigPath:  cfgPath,
				FleetConfig: isFleet,
				Apply:       f.apply,
				ApprovePlan: f.approvePlan,
			})
			if err != nil {
				return engineCLIError(err)
			}
			if resolved == nil || resolved.Engine == nil {
				return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented)}
			}
			aOpts := resolved.Options
			if cfgPath != "" && aOpts.ConfigPath == "" {
				aOpts.ConfigPath = cfgPath
			}
			if isFleet {
				aOpts.FleetConfig = true
			}
			if cmd.Flags().Changed(flagApprovePlan) || (f.approvePlan != "" && aOpts.ApprovePlan == "") {
				aOpts.ApprovePlan = f.approvePlan
			}
			out := configRenderer(cmd, f.json)
			if !f.apply {
				plan, err := resolved.Engine.PlanAdopt(cmd.Context(), unitID, resolved.Resolver, aOpts)
				if err != nil {
					return engineCLIError(err)
				}
				if err := out.WriteResult(plan, plan.Format()); err != nil {
					return fmt.Errorf("write adopt preview: %w", err)
				}
				return nil
			}
			res, err := resolved.Engine.Adopt(cmd.Context(), unitID, resolved.Resolver, aOpts)
			if errors.Is(err, engine.ErrAdoptDrafted) {
				if werr := out.WriteResult(res, res.Format()); werr != nil {
					return fmt.Errorf("write adopt draft: %w", werr)
				}
				return NewError(ClassPersonMustAct, fmt.Errorf("%w: %w", errNextReported, err))
			}
			if err != nil {
				return engineCLIError(err)
			}
			if err := out.WriteResult(res, res.Format()); err != nil {
				return fmt.Errorf("write adopt result: %w", err)
			}
			return nil
		}

		return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented)}
	})
	return cmd
}
