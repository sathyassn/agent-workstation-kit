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

func newRestorePointsCommand(opts Options, f *sharedFlags) *cobra.Command {
	var journalDir string
	cmd := &cobra.Command{
		Use:   cmdRestorePoints,
		Short: "List recorded restore points",
		Long: "restore-points lists the points that an administrator recorded for this machine. " +
			"Where there are none, it lists those in the journal of this account. It changes no part. " +
			"When an administrator runs it, it first writes the list for every account again if a command was cut off before that.\n\n" +
			"`" + programName + " " + cmdRestorePoints + " " + cmdMarkStable + "` records a new one. A person runs that as administrator.",
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(newMarkStableCommand(opts, f))
	cmd.Flags().StringVar(&journalDir, flagJournal, "", "read restore points from this journal directory")
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		if f.apply {
			return NewRefusal("restore-points-is-read-only", errors.New("restore-points does not accept --apply"))
		}
		var exp engine.RestorePointsExport
		var found bool
		var err error
		if journalDir == "" && opts.PublicDir != "" {
			if opts.StablePoint != nil && opts.effectiveUID() == 0 {
				if err := publishPoints(cmd.Context(), opts.StablePoint); err != nil {
					return err
				}
			}
			exp, found, err = engine.ReadRestorePointsExport(opts.PublicDir)
		}
		switch {
		case found || err != nil:
		case opts.ResolveRestorePoints != nil:
			exp, err = opts.ResolveRestorePoints(cmd.Context(), journalDir)
		default:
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

// rootPartUndo says how an administrator undoes a change.
const rootPartUndo = "Every part for administrators has its own undo, for example `wskit baseline revert`."

func newRevertCommand(opts Options, f *sharedFlags) *cobra.Command {
	var to, drift string
	sel := recoverySelection{opts: opts, flags: f}
	cmd := &cobra.Command{
		Use:   contract.VerbRevert.String(),
		Short: "Undo this account's changes, back to the baseline (--to stable only lists steps)",
		Long: "revert --to baseline puts every file and setting that wskit changed under this account back as it was before the first change.\n\n" +
			"It works only while everything is exactly as wskit left it: content, permissions, owner, ACL and extended attributes. " +
			"If anything differs, it changes nothing and names what differs (exit 6). " +
			"One exception: from a .zshrc that you edited since, it takes only the unchanged block of the shell part out and keeps every other line.\n\n" + recoveryRules +
			"If a file changes during the command, the command stops there. It says what is back and what is not, and can run again later.\n\n" +
			wayBackHelp + "\n\n" +
			"Not available in this version: keeping or overwriting your own edits (--drift keep, --drift overwrite), other restore points, " +
			"and running as root with --to baseline. " + rootPartUndo,
		Args: cobra.NoArgs,
	}
	cmd.Flags().StringVar(&to, flagTo, "", "baseline, or stable, which only lists the way back")
	cmd.Flags().StringVar(&sel.journal, flagJournal, "", "use this journal directory")
	cmd.Flags().StringVar(&drift, flagDrift, string(engine.DriftStop), "what to do when a file differs: stop")
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		policy := engine.DriftPolicy(drift)
		switch {
		case strings.TrimSpace(to) == "":
			return NewError(ClassUsage, fmt.Errorf("%w: --%s needs a value; this version knows %s and %s", ErrUsage, flagTo, engine.PointBaseline, engine.PointStable))
		case engine.PointID(to).Validate() != nil:
			return NewRefusal("invalid-point", engine.PointID(to).Validate())
		case engine.PointID(to) == engine.PointStable:
			return listWayBack(cmd, opts, f)
		case !policy.Valid():
			return NewError(ClassUsage, fmt.Errorf("%w: invalid --%s value %q (want stop)", ErrUsage, flagDrift, drift))
		case engine.PointID(to) != engine.PointBaseline:
			return notAvailable(cmd, "--"+flagTo+" "+to, "Use --"+flagTo+" "+string(engine.PointBaseline)+", or --"+flagTo+" "+string(engine.PointStable)+", which only lists the way back.")
		case policy != engine.DriftStop:
			return notAvailable(cmd, "--"+flagDrift+" "+drift, "A revert changes nothing when a file differs. "+
				"To remove only the kit's own lines and files, use `wskit agent-placement revert`.")
		case opts.effectiveUID() == 0:
			return notAvailable(cmd, "as root", rootPartUndo)
		}
		return runRecovery(cmd, sel, undoCommand)
	})
	return cmd
}

// resumeHelp is the help of resume and of its flag --restore-only.
func resumeHelp() (short, long, restoreOnly string) {
	if !PutBackOffered {
		return "Name the saved copies of an interrupted run (does not put them back)",
			"This version does not put files back after an interrupted run. resume changes nothing and exits with status 2, with and without --restore-only.\n\n" +
				"If a run of this account was interrupted, resume names each file and setting that is not as it was before the run, " +
				"its saved copy, the folder of the saved copies, and the steps with which you put them back by hand. " +
				"Until you have done these steps, a new apply or undo of this part, and of every other part that writes files, stops with exit status 4.\n\n" +
				"If the run is still at work, or its journal is damaged, resume says so and exits with status 4.\n\n" +
				"Not available in this version: putting an interrupted run back, continuing it, and running as root.",
			"makes no difference in this version, which does not put files back"
	}
	return "Put an interrupted run back (with --restore-only)",
		"resume --restore-only finds a run of this account that was interrupted, puts its files and settings back as they were before it, and closes the run.\n\n" +
			"It changes only what the journal proves to be the run's own finished work. " +
			"Everything else stays as it is and is named, with its saved copy and the command that puts it back (exit 6): " +
			"a file that changed since, and the one file the run was working on when it was cut off. " +
			"If the journal is damaged or does not fit together, it changes nothing and the run stays open (exit 4).\n\n" + recoveryRules +
			"Not available in this version: continuing an interrupted run (resume without --restore-only), and running as root.",
		"put the interrupted run back; this version cannot continue it"
}

func newResumeCommand(opts Options, f *sharedFlags) *cobra.Command {
	var restoreOnly bool
	sel := recoverySelection{opts: opts, flags: f}
	short, long, restoreHelp := resumeHelp()
	cmd := &cobra.Command{Use: contract.VerbResume.String(), Short: short, Long: long, Args: cobra.NoArgs}
	cmd.Flags().BoolVar(&restoreOnly, flagRestore, false, restoreHelp)
	cmd.Flags().StringVar(&sel.journal, flagJournal, "", "use this journal directory")
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		if opts.effectiveUID() == 0 {
			return notAvailable(cmd, "as root", "The interrupted run stays recorded, and nothing was changed. "+
				"For a part for administrators, this names the command that goes on: "+rootCommand(contract.UnitBaseline, contract.VerbRevert))
		}
		if !PutBackOffered {
			return withoutPutBack(cmd, sel)
		}
		if !restoreOnly {
			return notAvailable(cmd, "without --"+flagRestore, "To put an interrupted run back, use `wskit resume --restore-only`. Then run the original command again.")
		}
		return runRecovery(cmd, sel, putBackCommand)
	})
	return cmd
}

func defaultJournalDir(opts Options) (string, error) {
	// Without HOME only the system names the account's folder; XDG_STATE_HOME
	// alone does not. The system is asked once, and its answer is passed on, so
	// a second answer can never differ from the first.
	accountHome, homeErr := systemAccountHome(opts)
	if homeErr != nil {
		if strings.TrimSpace(opts.Getenv(homeEnv)) == "" {
			return "", fmt.Errorf("the state folder of this account cannot be found: HOME is not set: %w", homeErr)
		}
		accountHome = ""
	}
	if dir := planStateDirOf(opts, accountHome); dir != "" {
		return filepath.Join(dir, defaultJournal), nil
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
