package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

const (
	cmdRestorePoints = "restore-points"
	flagJournal      = "journal"
	flagDrift        = "drift"
	defaultJournal   = "journal"
	stateDirName     = "agent-workstation-kit"
	xdgStateHomeEnv  = "XDG_STATE_HOME"
	homeEnv          = "HOME"
)

// RevertSelection carries the parsed CLI arguments for a revert request.
type RevertSelection struct {
	Target      engine.PointID
	JournalDir  string
	DriftPolicy engine.DriftPolicy
	Apply       bool
	ApprovePlan string
}

// RevertTarget supplies the live Engine, Resolver and RevertOptions used by
// `wskit revert --to`.
type RevertTarget struct {
	Engine   *engine.Engine
	Resolver engine.Resolver
	Options  engine.RevertOptions
}

// ResumeSelection carries the parsed CLI arguments for a resume request.
type ResumeSelection struct {
	RestoreOnly bool
	JournalDir  string
}

// ResumeTarget supplies the live Engine, Resolver and ResumeOptions used by
// `wskit resume`.
type ResumeTarget struct {
	Engine   *engine.Engine
	Resolver engine.Resolver
	Options  engine.ResumeOptions
}

func newRestorePointsCommand(opts Options, f *sharedFlags) *cobra.Command {
	var journalDir string
	cmd := &cobra.Command{
		Use:   cmdRestorePoints,
		Short: "List recorded restore points",
		Args:  cobra.NoArgs,
	}
	cmd.Flags().StringVar(&journalDir, flagJournal, "", "read restore points from this journal directory")
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		if f.apply {
			return NewRefusal("restore-points-is-read-only", errors.New("restore-points does not accept --apply"))
		}
		var exp engine.RestorePointsExport
		var err error
		if opts.ResolveRestorePoints != nil {
			exp, err = opts.ResolveRestorePoints(cmd.Context(), journalDir)
		} else {
			dir := journalDir
			if dir == "" {
				dir, err = defaultJournalDir(opts)
				if err != nil {
					return err
				}
			}
			absDir, aerr := filepath.Abs(dir)
			if aerr != nil {
				return fmt.Errorf("resolve journal path: %w", aerr)
			}
			exp, err = engine.ReadRestorePointsDir(absDir)
		}
		if err != nil {
			return engineCLIError(err)
		}
		out := configRenderer(cmd, f.json)
		if err := out.WriteResult(exp, formatRestorePoints(exp)); err != nil {
			return fmt.Errorf("write restore points: %w", err)
		}
		return nil
	})
	return cmd
}

func newRevertCommand(opts Options, f *sharedFlags) *cobra.Command {
	var to, journalDir, drift string
	cmd := &cobra.Command{
		Use:   contract.VerbRevert.String(),
		Short: "Revert to a restore point or to the baseline",
		Args:  cobra.NoArgs,
	}
	cmd.Flags().StringVar(&to, flagTo, "", "the restore point or baseline to revert to")
	cmd.Flags().StringVar(&journalDir, flagJournal, "", "use this journal directory")
	cmd.Flags().StringVar(&drift, flagDrift, string(engine.DriftStop), "how to handle drifted targets: stop, keep or overwrite")
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		if strings.TrimSpace(to) == "" {
			return NewError(ClassUsage, fmt.Errorf("%w: --%s requires a restore point ID, baseline or stable", ErrUsage, flagTo))
		}
		target := engine.PointID(to)
		if err := target.Validate(); err != nil {
			return NewRefusal("invalid-point", err)
		}
		policy := engine.DriftPolicy(drift)
		if !policy.Valid() {
			return NewError(ClassUsage, fmt.Errorf("%w: invalid --%s value %q (want stop, keep or overwrite)", ErrUsage, flagDrift, drift))
		}

		if opts.ResolveRevert != nil {
			resolved, err := opts.ResolveRevert(cmd.Context(), RevertSelection{
				Target:      target,
				JournalDir:  journalDir,
				DriftPolicy: policy,
				Apply:       f.apply,
				ApprovePlan: f.approvePlan,
			})
			if err != nil {
				return engineCLIError(err)
			}
			if resolved == nil || resolved.Engine == nil {
				return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented)}
			}
			revOpts := resolved.Options
			if cmd.Flags().Changed(flagDrift) || revOpts.DriftPolicy == "" {
				revOpts.DriftPolicy = policy
			}
			if cmd.Flags().Changed(flagApprovePlan) || (f.approvePlan != "" && revOpts.ApprovePlan == "") {
				revOpts.ApprovePlan = f.approvePlan
			}
			out := configRenderer(cmd, f.json)
			if !f.apply {
				plan, err := resolved.Engine.PlanRevert(cmd.Context(), target, revOpts)
				if err != nil {
					return engineCLIError(err)
				}
				if err := out.WriteResult(plan, plan.Format()); err != nil {
					return fmt.Errorf("write revert preview: %w", err)
				}
				return nil
			}
			res, err := resolved.Engine.RevertTo(cmd.Context(), target, resolved.Resolver, revOpts)
			if err != nil {
				return engineCLIError(err)
			}
			if err := out.WriteResult(res, res.Format()); err != nil {
				return fmt.Errorf("write revert result: %w", err)
			}
			return nil
		}

		if !f.apply && journalDir != "" {
			absDir, err := filepath.Abs(journalDir)
			if err != nil {
				return fmt.Errorf("resolve journal path: %w", err)
			}
			plan, err := engine.PlanRevertFromJournal(absDir, "", target, engine.RevertOptions{DriftPolicy: policy})
			if err != nil {
				return engineCLIError(err)
			}
			out := configRenderer(cmd, f.json)
			if err := out.WriteResult(plan, plan.Format()); err != nil {
				return fmt.Errorf("write revert preview: %w", err)
			}
			return nil
		}

		return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented)}
	})
	return cmd
}

func newResumeCommand(opts Options, f *sharedFlags) *cobra.Command {
	var restoreOnly bool
	var journalDir string
	cmd := &cobra.Command{
		Use:   contract.VerbResume.String(),
		Short: "Resume an interrupted run",
		Args:  cobra.NoArgs,
	}
	cmd.Flags().BoolVar(&restoreOnly, flagRestore, false, "finish restoring the interrupted step without reapplying it")
	cmd.Flags().StringVar(&journalDir, flagJournal, "", "use this journal directory")
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		if opts.ResolveResume == nil {
			return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented)}
		}
		target, err := opts.ResolveResume(cmd.Context(), ResumeSelection{
			RestoreOnly: restoreOnly,
			JournalDir:  journalDir,
		})
		if err != nil {
			return engineCLIError(err)
		}
		if target == nil || target.Engine == nil {
			return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented)}
		}
		resOpts := target.Options
		resOpts.RestoreOnly = resOpts.RestoreOnly || restoreOnly
		res, err := target.Engine.Resume(cmd.Context(), target.Resolver, resOpts)
		if err != nil {
			return engineCLIError(err)
		}
		out := configRenderer(cmd, f.json)
		text := fmt.Sprintf("Resume: %s", res.Action)
		if res.RunID != "" {
			text += fmt.Sprintf(" (run %s", res.RunID)
			if res.Target != "" {
				text += fmt.Sprintf(", target %s", res.Target)
			}
			text += ")"
		}
		text += "\n"
		if err := out.WriteResult(res, text); err != nil {
			return fmt.Errorf("write resume result: %w", err)
		}
		return nil
	})
	return cmd
}

func defaultJournalDir(opts Options) (string, error) {
	if base := strings.TrimSpace(opts.Getenv(xdgStateHomeEnv)); base != "" {
		return filepath.Join(base, stateDirName, defaultJournal), nil
	}
	home := strings.TrimSpace(opts.Getenv(homeEnv))
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory for default journal: %w", err)
		}
	}
	return filepath.Join(home, ".local", "state", stateDirName, defaultJournal), nil
}

func formatRestorePoints(exp engine.RestorePointsExport) string {
	if len(exp.Points) == 0 {
		return "No restore points recorded.\n"
	}
	var b strings.Builder
	b.WriteString("Restore points:\n")
	for _, p := range exp.Points {
		var tags []string
		if p.Stable {
			tags = append(tags, "stable")
		}
		if exp.Stable != "" && exp.Stable == p.ID {
			tags = append(tags, "latest-stable")
		}
		if p.BaselineLabel != "" {
			tags = append(tags, string(p.BaselineLabel))
		}
		tagStr := ""
		if len(tags) > 0 {
			tagStr = " [" + strings.Join(tags, ", ") + "]"
		}
		stageStr := string(p.Stage)
		if stageStr == "" {
			stageStr = "-"
		}
		line := fmt.Sprintf("  %-28s stage=%-14s units=%-2d debs=%-2d time=%s version=%s%s\n",
			p.ID, stageStr, len(p.Units), len(p.KeptDebs), p.Time.UTC().Format(time.RFC3339), p.KitVersion, tagStr)
		b.WriteString(line)
	}
	return b.String()
}

func engineCLIError(err error) error {
	if err == nil {
		return nil
	}
	var cliErr *Error
	if errors.As(err, &cliErr) {
		return err
	}
	switch engine.ExitCode(err) {
	case contract.ExitDone:
		return nil
	case contract.ExitRefused:
		return NewRefusal("engine-policy", err)
	case contract.ExitPersonMustAct:
		return NewError(ClassPersonMustAct, err)
	case contract.ExitRecoveryBlocks:
		return NewError(ClassRecovery, err)
	case contract.ExitNotStagedRoot:
		return NewError(ClassNotStagedRoot, err)
	case contract.ExitDriftFound:
		return NewError(ClassDrift, err)
	case contract.ExitCancelled:
		return NewError(ClassCancelled, err)
	default:
		return NewError(ClassFailed, err)
	}
}
