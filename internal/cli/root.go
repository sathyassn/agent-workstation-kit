package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"charm.land/fang/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/ui"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
	"github.com/sathyassn/agent-workstation-kit/internal/units/catalog"
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
	"github.com/sathyassn/agent-workstation-kit/internal/version"
)

// Names declared once for the whole tree. Verbs, stages and non-unit
// commands come from contract; these are the CLI's own words.
const (
	programName = "wskit"

	flagJSON        = "json"
	flagPlain       = "plain"
	flagVerbose     = "verbose"
	flagQuiet       = "quiet"
	flagApply       = "apply"
	flagApprovePlan = "approve-plan"
	flagConfig      = "config"
	flagStage       = "stage"
	flagTo          = "to"
	flagAll         = "all"
	flagUnit        = "unit"
	flagRestore     = "restore-only"
	flagRun         = "run"
	flagPlatform    = "platform"
	flagFormFactor  = "form-factor"
	flagPlanFile    = "plan-file"

	cmdVersion    = "version"
	cmdCompletion = "completion"
	cmdConfigGet  = "get"
	cmdConfigSet  = "set"
	cmdConfigVal  = "validate"

	groupWorkflow = "workflow"
	groupConfig   = "config"
	groupUnits    = "units"
)

// Shell is a shell the completion command generates a script for.
type Shell string

// Shells with generated completion (ADR 0005 section 2b).
const (
	ShellBash Shell = "bash"
	ShellZsh  Shell = "zsh"
	ShellFish Shell = "fish"
)

// AllShells returns every Shell in a stable order.
func AllShells() []Shell { return []Shell{ShellBash, ShellZsh, ShellFish} }

// Options configures one CLI run. Zero values use the process's own streams,
// environment and build version.
type Options struct {
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	Getenv  func(string) string
	Version string
	// ResolveRootStep loads the staged preview and unit for a root apply.
	// A nil result leaves the request to the command's normal implementation.
	ResolveRootStep func(context.Context, RootSelection) (*RootStep, error)
	// ResolveRestorePoints loads restore points for `wskit restore-points`.
	// When nil, the command reads directly from --journal or the default state folder.
	ResolveRestorePoints func(ctx context.Context, journalDir string) (engine.RestorePointsExport, error)
	// ResolveRevert loads the engine, resolver and options for `wskit revert --to`.
	ResolveRevert func(context.Context, RevertSelection) (*RevertTarget, error)
	// ResolveResume loads the engine, resolver and options for `wskit resume`.
	ResolveResume func(context.Context, ResumeSelection) (*ResumeTarget, error)
	// ResolveUnmanage loads the engine, resolver and options for `wskit unmanage UNIT`.
	ResolveUnmanage func(context.Context, UnmanageSelection) (*UnmanageTarget, error)
	// ResolveAdopt loads the engine, resolver and options for `wskit adopt UNIT`.
	ResolveAdopt func(context.Context, AdoptSelection) (*AdoptTarget, error)
	// ResolveRootRevertStep loads the staged revert preview and unit for an
	// approved root revert (SPC-001 lines 177-198, 326-340, 520).
	ResolveRootRevertStep func(context.Context, RootSelection) (*RootRevertStep, error)
	// OpenRootEngine opens the root-scope engine used to stage and execute
	// approved root indexing reverts from the CLI (H15).
	OpenRootEngine func(context.Context, *indexing.Unit) (*engine.Engine, error)
	// IndexingOptions configures the indexing unit used by `wskit indexing` commands.
	IndexingOptions indexing.Options
	// CrashCheck configures the Linux /var/crash doctor check. Zero values
	// inspect /var/crash on runtime.GOOS.
	CrashCheck doctor.CrashCheckOptions
	// AgentSettingsProvider overrides the GNOME notification provider used by
	// wskit agent-settings. Nil uses linux.NewGSettingsProvider wired to Getenv.
	AgentSettingsProvider agentsettings.NotificationProvider
	// AgentSettingsOS overrides runtime.GOOS for wskit agent-settings. Empty
	// uses runtime.GOOS.
	AgentSettingsOS string
	// AgentSettingsGeteuid overrides os.Geteuid for wskit agent-settings. Nil
	// uses os.Geteuid.
	AgentSettingsGeteuid func() int
	// AgentSettingsEngine overrides the user-scope engine constructor for
	// wskit agent-settings apply. Nil constructs a real Linux user engine.
	AgentSettingsEngine func(agentsettings.NotificationProvider) (*engine.Engine, error)
	// AgentPlacement overrides runtime hooks for the agent-placement unit in
	// tests. Nil uses real OS defaults.
	AgentPlacement  *AgentPlacementHooks
	checkExecutable func() error
}

func (o Options) withDefaults() Options {
	if o.Stdin == nil {
		o.Stdin = os.Stdin
	}
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Version == "" {
		o.Version = version.String()
	}
	if o.checkExecutable == nil {
		o.checkExecutable = checkStagedExecutable
	}
	return o
}

// sharedFlags holds the flags every command shares, declared once on the
// root (ADR 0005 section 2b, "CLI conventions").
type sharedFlags struct {
	json        bool
	plain       bool
	verbose     bool
	quiet       bool
	apply       bool
	approvePlan string
	config      string
	stage       stageValue
	platform    string
	formFactor  string
}

// outputFlagsFor reads --json and --plain from args the way cobra parses
// them, because the front end (fang styling or none) is chosen before the
// command runs. It parses args against a copy of the command's flags in
// which every value is a plain string, so a value is consumed as cobra
// consumes it (`--config --json` does not select JSON) but never fails
// validation: `--unit bogus --json` still selects JSON. Unknown flags are
// skipped, so a typo does not hide --json; the real run reports every parse
// error.
func outputFlagsFor(opts Options, args []string) outputFlags {
	// Shell completion passes a command line as data after its transport
	// command. Flags in that data do not control the completion's output.
	if len(args) > 0 && (args[0] == cobra.ShellCompRequestCmd || args[0] == cobra.ShellCompNoDescRequestCmd) {
		return outputFlags{plain: true}
	}
	probe := NewRootCommand(opts)
	c, rest, err := probe.Find(args)
	if err != nil {
		c, rest = probe, args
	}
	c.InitDefaultHelpFlag()
	fs := pflag.NewFlagSet(programName, pflag.ContinueOnError)
	fs.ParseErrorsAllowlist.UnknownFlags = true
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	// c.Flags() holds the local flags; the inherited ones are added by
	// InheritedFlags, which cobra fills from the parents.
	mirror := func(f *pflag.Flag) {
		if fs.Lookup(f.Name) != nil {
			return
		}
		m := fs.VarPF(&probeValue{}, f.Name, f.Shorthand, "")
		m.NoOptDefVal = f.NoOptDefVal
	}
	c.LocalFlags().VisitAll(mirror)
	c.InheritedFlags().VisitAll(mirror)

	// pflag stops on malformed long flags even with unknown flags allowed.
	// Substitute an ignored flag with a value attached so the probe keeps
	// reading and never consumes the next argument. Cobra gets the original.
	probeArgs := slices.Clone(rest)
	for i, arg := range probeArgs {
		if strings.HasPrefix(arg, "---") || strings.HasPrefix(arg, "--=") {
			probeArgs[i] = "--_invalid="
		}
	}
	_ = fs.Parse(probeArgs) // the real run reports parse errors
	return outputFlags{json: probeBool(fs, flagJSON), plain: probeBool(fs, flagPlain)}
}

// probeValue is a flag value that accepts any string, for outputFlagsFor.
type probeValue struct{ s string }

func (v *probeValue) String() string     { return v.s }
func (v *probeValue) Set(s string) error { v.s = s; return nil }
func (*probeValue) Type() string         { return "string" }

// probeBool reports whether the boolean flag name was set to true.
func probeBool(fs *pflag.FlagSet, name string) bool {
	f := fs.Lookup(name)
	if f == nil || !f.Changed {
		return false
	}
	on, err := strconv.ParseBool(f.Value.String())
	return err == nil && on
}

// Execute runs the CLI with args (without the program name) and returns the
// error that decides the exit code; map it with ExitCodeFor. It writes the
// error itself in the selected output mode and never exits.
func Execute(ctx context.Context, args []string, opts Options) error {
	opts = opts.withDefaults()
	root := NewRootCommand(opts)
	root.SetArgs(args)
	root.Long += exitStatusHelp()

	profile := resolveOutputProfile(outputFlagsFor(opts, args), opts.Getenv, isTerminal(opts.Stdout), isTerminal(opts.Stderr))
	if err := opts.checkExecutable(); err != nil {
		refusal := NewError(ClassNotStagedRoot, err)
		refusalProfile := profile
		if refusalProfile.Mode == ModeTUI {
			refusalProfile.Mode = ModePlain
		}
		if werr := writeError(refusalProfile, opts, refusal); werr != nil {
			return errors.Join(refusal, werr)
		}
		return refusal
	}
	useFang := profile.Mode == ModeTUI && profile.Accessibility.Colour
	if useFang {
		// fang styles help and errors and prints the error itself. Signals
		// stay with the caller, so they reach the engine's one cancel path.
		return classify(fang.Execute(ctx, root,
			fang.WithoutVersion(), fang.WithoutCompletions(), fang.WithoutManpage(),
			fang.WithErrorHandler(func(w io.Writer, styles fang.Styles, err error) {
				if !isAlreadyReported(err) {
					fang.DefaultErrorHandler(w, styles, err)
				}
			})))
	}

	var helpErr error
	if profile.Mode == ModeJSON {
		// Cobra's help callback cannot return an error. Capture the refusal
		// here so help follows the same result path as command errors.
		root.SetHelpFunc(func(cmd *cobra.Command, _ []string) {
			helpErr = noJSONForm("help for " + cmd.CommandPath())
		})
		root.SetHelpCommand(&cobra.Command{
			Use: "help",
			RunE: func(cmd *cobra.Command, _ []string) error {
				return noJSONForm(cmd.CommandPath())
			},
		})
		prevPreRun := root.PersistentPreRunE
		root.PersistentPreRunE = func(cmd *cobra.Command, cmdArgs []string) error {
			if cmd.Name() == cobra.ShellCompRequestCmd {
				return noJSONForm(cmd.CommandPath())
			}
			if prevPreRun != nil {
				return prevPreRun(cmd, cmdArgs)
			}
			return nil
		}
	}
	err := classify(root.ExecuteContext(ctx))
	if err == nil {
		err = helpErr
	}
	if err == nil || isAlreadyReported(err) {
		return err
	}
	if werr := writeError(profile, opts, err); werr != nil {
		return errors.Join(err, werr)
	}
	return err
}

// writeError reports err through internal/ui: versioned JSON on standard
// output in JSON mode, or one plain line on standard error otherwise.
func writeError(profile ui.Profile, opts Options, err error) error {
	feOpts := ui.Options{
		Profile:     profile,
		Stdout:      opts.Stdout,
		Stderr:      opts.Stderr,
		ProgramName: programName,
	}
	fe, ferr := ui.New(feOpts)
	if ferr != nil {
		return fmt.Errorf("create ui frontend: %w", ferr)
	}
	if werr := fe.RenderError(ToCLIError(err)); werr != nil {
		return fmt.Errorf("write error: %w", werr)
	}
	return nil
}

func exitStatusHelp() string {
	var help strings.Builder
	help.WriteString("\n\nExit status:\n")
	for _, code := range contract.AllExitCodes() {
		_, _ = fmt.Fprintf(&help, "  %3d  %s\n", code, code.Description()) //nolint:forbidigo // format CLI help
	}
	return strings.TrimSuffix(help.String(), "\n")
}

// NewRootCommand builds the whole command tree: SPC-001's command matrix,
// one command per catalog unit with the unit verbs, version and completion.
func NewRootCommand(opts Options) *cobra.Command {
	opts = opts.withDefaults()
	flags := &sharedFlags{}
	root := newGroupCommand(programName, "Set up and maintain AI agent workstations")
	root.Long = "wskit plans, applies, verifies and reverts the setup of Ubuntu and macOS " +
		"workstations for AI coding agents. Changes are previewed unless --apply is given."
	root.SilenceErrors = true
	root.SilenceUsage = true
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetIn(opts.Stdin)
	root.SetOut(opts.Stdout)
	root.SetErr(opts.Stderr)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &Error{Class: ClassUsage, Err: fmt.Errorf("%w: %w", ErrUsage, err)}
	})

	addSharedFlags(root, flags)
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		return checkPreviewSelectors(root, cmd, flags)
	}
	root.AddGroup(
		&cobra.Group{ID: groupWorkflow, Title: "Commands:"},
		&cobra.Group{ID: groupConfig, Title: "Configuration commands:"},
		&cobra.Group{ID: groupUnits, Title: "Unit commands (wskit UNIT VERB):"},
	)
	for _, c := range matrixCommands(opts, flags) {
		if c.GroupID == "" {
			c.GroupID = groupWorkflow
		}
		root.AddCommand(c)
	}
	// ADR 0005: setup [--all | --stage S | --unit U]. Marked once setup has
	// a parent, because --stage is inherited from the root.
	findChild(root, contract.CmdSetup.String()).MarkFlagsMutuallyExclusive(flagAll, flagStage, flagUnit)
	addUnitCommands(root, opts, flags)
	root.AddCommand(newVersionCommand(opts.Version, flags), newCompletionCommand(flags))
	return root
}

func addSharedFlags(root *cobra.Command, f *sharedFlags) {
	pf := root.PersistentFlags()
	pf.BoolVar(&f.json, flagJSON, false, "write the result as versioned JSON on standard output and events as JSON lines on standard error")
	pf.BoolVar(&f.plain, flagPlain, false, "write plain lines with no styling and no prompts (also WSKIT_PLAIN=1)")
	pf.BoolVar(&f.verbose, flagVerbose, false, "show more detail")
	pf.BoolVar(&f.quiet, flagQuiet, false, "show only results and errors")
	pf.BoolVar(&f.apply, flagApply, false, "make the changes; without it, commands only preview")
	pf.StringVar(&f.approvePlan, flagApprovePlan, "", "approve a root plan with the first 12 characters of its digest")
	pf.StringVar(&f.config, flagConfig, "", "read configuration from this file")
	pf.Var(&f.stage, flagStage, "select one setup stage by its ID")
	pf.StringVar(&f.platform, flagPlatform, "", "preview a platform as OS-VERSION or OS-VERSION/ARCH")
	pf.StringVar(&f.formFactor, flagFormFactor, "", "preview a portable or fixed workstation")
	root.MarkFlagsMutuallyExclusive(flagVerbose, flagQuiet)
	// Registration fails only for a missing flag, which the line above rules out.
	_ = root.RegisterFlagCompletionFunc(flagStage, completeStages)
}

// matrixCommands returns the top-level commands of SPC-001's command matrix.
func matrixCommands(opts Options, flags *sharedFlags) []*cobra.Command {
	// Per-command flags from SPC-001 and ADR 0005 section 2b. They are
	// declared now so the tree is complete; each command reads them when it
	// is built.
	plan := newPlanCommand(opts, flags)

	setup := newStubCommand(contract.CmdSetup.String(), "Run setup by stage (previews unless --apply is given)")
	all := setup.Flags().Bool(flagAll, false, "run every stage in order")
	units := addUnitFlag(setup)
	planFile := setup.Flags().String(flagPlanFile, "", "use an exported setup plan")
	setupStub := setup.RunE
	setup.RunE = runE(func(cmd *cobra.Command, args []string) error {
		if !*all && flags.stage.stage == "" && len(units.units) == 1 && units.units[0] == contract.UnitAgentPlacement {
			return runAgentPlacementApply(cmd, opts, flags, "", *planFile)
		}
		return setupStub(cmd, args)
	})
	wireRootApply(setup, opts, flags, func() RootSelection {
		return RootSelection{Stage: flags.stage.stage, Units: units.units, All: *all, Config: flags.config}
	})

	resume := newResumeCommand(opts, flags)
	restorePoints := newRestorePointsCommand(opts, flags)
	revert := newRevertCommand(opts, flags)

	disarm := newStubCommand(contract.VerbDisarm.String(), "Disarm an armed dead-man timer")
	disarm.Flags().String(flagRun, "", "the run ID whose timer to disarm")

	config := newConfigCommand(opts, flags)
	interview := newStubCommand(contract.CmdInterview.String(), "Answer questions to write a configuration")
	interview.GroupID = groupConfig
	migrate := newStubCommand(contract.CmdMigrate.String(), "Migrate configuration to the current schema")
	migrate.GroupID = groupConfig

	return []*cobra.Command{
		plan,
		newExplainCommand(flags),
		newStubCommand(contract.VerbStatus.String(), "Show the recorded status of every unit"),
		newNextCommand(opts, flags),
		newDoctorCommand(opts, flags),
		setup,
		restorePoints,
		resume,
		revert,
		disarm,
		newAdoptCommand(opts, flags),
		newUnmanageCommand(opts, flags),
		config,
		interview,
		migrate,
	}
}

// unitVerbs returns the verbs every unit command offers, in display order.
func unitVerbs() []contract.Verb {
	return []contract.Verb{
		contract.VerbPlan, contract.VerbApply, contract.VerbVerify,
		contract.VerbRevert, contract.VerbStatus, contract.VerbExplain,
	}
}

// addUnitCommands adds `wskit UNIT VERB` for every catalog unit. A unit whose
// ID is also a top-level command (doctor) gets its verbs on that command.
func addUnitCommands(root *cobra.Command, opts Options, flags *sharedFlags) {
	for _, entry := range catalog.Entries() {
		name := entry.ID.String()
		unit := findChild(root, name)
		if unit == nil {
			unit = newGroupCommand(name, fmt.Sprintf("The %s unit (%s)", name, entry.Domain))
			unit.GroupID = groupUnits
			root.AddCommand(unit)
		}
		if entry.ID == contract.UnitAgentSettings {
			wireAgentSettingsUnit(unit, opts, flags)
			continue
		}
		if entry.ID == contract.UnitAgentPlacement {
			wireAgentPlacementUnit(unit, opts, flags)
			continue
		}
		for _, v := range unitVerbs() {
			cmd := newStubCommand(v.String(), fmt.Sprintf("%s the %s unit", v, name))
			if entry.ID == contract.UnitDoctor && v == contract.VerbVerify {
				cmd.Short = "Check for " + doctorScope
				cmd.Args = cobra.NoArgs
				cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
					return runDoctorCheck(cmd, opts, flags)
				})
			}
			if v == contract.VerbApply {
				wireRootApply(cmd, opts, flags, func() RootSelection {
					return RootSelection{Units: []contract.UnitID{entry.ID}, Config: flags.config}
				})
			}
			if v == contract.VerbRevert {
				wireRootRevert(cmd, opts, flags, func() RootSelection {
					return RootSelection{Units: []contract.UnitID{entry.ID}, Config: flags.config, ApprovePlan: flags.approvePlan}
				})
			}
			unit.AddCommand(cmd)
		}
		if entry.ID == contract.UnitIndexing {
			wireIndexingUnitCommands(unit, opts, flags)
		}
	}
}

func findChild(parent *cobra.Command, name string) *cobra.Command {
	for _, c := range parent.Commands() {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

func newVersionCommand(ver string, flags *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   cmdVersion,
		Short: "Print the wskit version",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if err := refuseJSON(flags, cmd); err != nil {
				return err
			}
			if _, err := io.WriteString(cmd.OutOrStdout(), ver+"\n"); err != nil {
				return fmt.Errorf("write version: %w", err)
			}
			return nil
		}),
	}
}

// refuseJSON refuses --json for a command whose output has no JSON schema
// yet, so standard output stays JSON in JSON mode.
func refuseJSON(flags *sharedFlags, cmd *cobra.Command) error {
	if !flags.json {
		return nil
	}
	return noJSONForm(cmd.CommandPath())
}

func noJSONForm(subject string) error {
	return &Error{Class: ClassUsage, Err: fmt.Errorf("%w: %s has no JSON form yet", ErrUsage, subject)}
}

func newCompletionCommand(flags *sharedFlags) *cobra.Command {
	completion := newGroupCommand(cmdCompletion, "Print a shell completion script")
	for _, sh := range AllShells() {
		completion.AddCommand(&cobra.Command{
			Use:   string(sh),
			Short: fmt.Sprintf("Print the %s completion script", sh),
			Args:  cobra.NoArgs,
			RunE: runE(func(cmd *cobra.Command, _ []string) error {
				if err := refuseJSON(flags, cmd); err != nil {
					return err
				}
				return writeCompletion(cmd.Root(), sh, cmd.OutOrStdout())
			}),
		})
	}
	return completion
}

// writeCompletion prints sh's completion script.
func writeCompletion(root *cobra.Command, sh Shell, w io.Writer) error {
	var err error
	switch sh {
	case ShellBash:
		err = root.GenBashCompletionV2(w, true)
	case ShellZsh:
		err = root.GenZshCompletion(w)
	case ShellFish:
		err = root.GenFishCompletion(w, true)
	default:
		err = fmt.Errorf("unknown shell %q", sh)
	}
	if err != nil {
		return fmt.Errorf("generate %s completion: %w", sh, err)
	}
	return nil
}

// newGroupCommand returns a command that holds subcommands: alone it prints
// its help, and an unknown subcommand is a usage error rather than help.
func newGroupCommand(use, short string) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if err := cmd.Help(); err != nil {
				return fmt.Errorf("write help: %w", err)
			}
			return nil
		}),
	}
}

// newStubCommand returns a command that is in the tree but not built yet; it
// refuses with exit code 2.
func newStubCommand(use, short string) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented)}
		}),
	}
}

// runE gives every error a command returns a class, so only cobra's own
// parse errors reach classify untyped.
func runE(fn func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		err := fn(cmd, args)
		if err == nil {
			return nil
		}
		var e *Error
		if errors.As(err, &e) || errors.Is(err, context.Canceled) {
			return err
		}
		return &Error{Class: ClassFailed, Err: err}
	}
}
