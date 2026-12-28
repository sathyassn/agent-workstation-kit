package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/ui"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits/heavyjob"
)

const (
	cmdHeavyRun  = "run"
	cmdHeavyJobs = "jobs"
	flagJobName  = "name"
	flagJobWait  = "wait"

	heavyJobStateDir      = "heavy-jobs"
	heavyJobSchemaVersion = 1
	macOSName             = "darwin"
	signalBuffer          = 8

	heavyJobLinuxNote = "On Linux the agent-work memory group holds the limit: a heavy job starts at once and is not counted."
)

// HeavyJobHooks replaces the host-bound parts of the heavy-job commands in
// tests. A nil pointer on Options uses the real host.
type HeavyJobHooks struct {
	OS        string
	Pressure  heavyjob.PressureSource
	Processes heavyjob.ProcessTable
	MemoryKiB uint64
	Cores     int
	Poll      time.Duration
	Grace     time.Duration
	// Replace stands in for replacing this process with the job.
	Replace func(path string, argv, env []string) error
}

func heavyJobHost(opts Options) HeavyJobHooks {
	if opts.HeavyJob != nil {
		return *opts.HeavyJob
	}
	h := HeavyJobHooks{OS: runtime.GOOS, Cores: runtime.NumCPU(), Replace: syscall.Exec}
	h.Pressure, h.Processes, h.MemoryKiB = heavyJobPlatform()
	return h
}

// wireHeavyJobCommands adds the heavy-job runner to the resource-limits unit
// (EPC-010 AC-12).
func wireHeavyJobCommands(unit *cobra.Command, opts Options, flags *sharedFlags) {
	unit.AddCommand(newHeavyRunCommand(opts, flags), newHeavyJobsCommand(opts, flags))
}

func newHeavyRunCommand(opts Options, flags *sharedFlags) *cobra.Command {
	var name string
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   cmdHeavyRun + " [flags] -- COMMAND [ARG...]",
		Short: "Run a heavy job, such as a full test, when memory allows it",
		Long: "On macOS the job waits while memory is short or while too many heavy jobs run. " +
			"When memory is critically short, the newest heavy job is stopped with its children, first politely and then by force. " +
			"The output and the exit status of the job pass through unchanged. " +
			fmt.Sprintf("Exit status %d means that the job found no room within its wait limit and never started. ", heavyjob.ExitNotStarted) +
			fmt.Sprintf("Exit status %d means that it was stopped because memory was critically short. ", heavyjob.ExitStopped) +
			fmt.Sprintf("Exit status %d means that it was cancelled while it waited. ", heavyjob.ExitCancelled) +
			"The job cannot read from the terminal. " + heavyJobLinuxNote,
		Args: heavyJobArgs,
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			if err := refuseJSON(flags, cmd); err != nil {
				return err
			}
			if wait < 0 {
				return NewError(ClassUsage, fmt.Errorf("%w: --%s must not be negative", ErrUsage, flagJobWait))
			}
			return runHeavyJob(cmd.Context(), opts, flags, heavyjob.Request{Argv: args, Name: name, Wait: wait})
		}),
	}
	cmd.Flags().StringVar(&name, flagJobName, "", "name shown to other callers and in the log (default: the program's name)")
	cmd.Flags().DurationVar(&wait, flagJobWait, heavyjob.DefaultWait, "how long the job may wait for room, such as 45m; 0 means not at all")
	return cmd
}

// heavyJobArgs demands "--" in front of the job, so an option of the job is
// never read as an option of wskit.
func heavyJobArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 || cmd.ArgsLenAtDash() != 0 {
		return fmt.Errorf("put the job after \"--\": %s -- COMMAND [ARG...]", cmd.CommandPath())
	}
	return nil
}

func runHeavyJob(ctx context.Context, opts Options, flags *sharedFlags, req heavyjob.Request) error {
	say := func(text string) { _, _ = io.WriteString(opts.Stderr, programName+": "+text+"\n") }
	host := heavyJobHost(opts)
	req.Env = os.Environ()

	// Linux has a memory group for agent work. A job inside another heavy
	// job already has its place. Either way this process becomes the job, so
	// its output, signals and exit status are the job's own.
	if host.OS != macOSName || opts.Getenv(heavyjob.EnvInside) != "" {
		path, err := exec.LookPath(req.Argv[0])
		if err == nil {
			err = host.Replace(path, req.Argv, req.Env)
		}
		if err != nil {
			say(fmt.Sprintf("%s did not start: %v", filepath.Base(req.Argv[0]), err))
			return jobExit(heavyjob.LaunchExitCode(err))
		}
		return nil
	}

	limit, err := heavyJobLimit(opts, flags, host)
	if err != nil {
		return err
	}
	stateDir, err := heavyJobDir(opts)
	if err != nil {
		return err
	}
	if flags.verbose {
		say(fmt.Sprintf("at most %d heavy jobs run at the same time: %s", limit.Jobs, limit.Reason))
	}
	req.Limit, req.LimitReason = limit.Jobs, limit.Reason
	req.Env = append(req.Env, heavyjob.EnvInside+"=1")
	req.Stdin, req.Stdout, req.Stderr = opts.Stdin, opts.Stdout, opts.Stderr
	if f, ok := opts.Stdin.(*os.File); ok && ui.IsTerminal(f) {
		// The job runs in its own process group, and a background group that
		// reads the terminal is suspended. An empty input ends it instead.
		req.Stdin = nil
	}

	signals := make(chan os.Signal, signalBuffer)
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
		if !signal.Ignored(sig) { // keep what nohup set
			signal.Notify(signals, sig)
		}
	}
	defer signal.Stop(signals)

	runner := heavyjob.Runner{
		StateDir:  stateDir,
		Pressure:  host.Pressure,
		Processes: host.Processes,
		Poll:      host.Poll,
		Grace:     host.Grace,
		Notify: func(n heavyjob.Notice) {
			if !n.Progress || !flags.quiet {
				say(n.Text)
			}
		},
	}
	res, err := runner.Run(ctx, req, signals)
	if err != nil {
		return fmt.Errorf("the job did not start: %w", err)
	}
	return jobExit(res.ExitCode)
}

// jobExit turns the job's exit status into the command's own.
func jobExit(code int) error {
	if code == 0 {
		return nil
	}
	return &jobExitError{code: code}
}

func heavyJobDir(opts Options) (string, error) {
	base := planStateDir(opts)
	if base == "" {
		return "", errors.New("no folder for the state of heavy jobs: set HOME or XDG_STATE_HOME to an absolute path")
	}
	return filepath.Join(base, heavyJobStateDir), nil
}

// heavyJobLimit reads the profile values from the usual configuration layers
// (--config and WSKIT_* variables) and derives the limit.
func heavyJobLimit(opts Options, flags *sharedFlags, host HeavyJobHooks) (resourcelimits.HeavyJobLimit, error) {
	resolved, err := resolveConfigLayers(opts, flags, &configFlags{})
	if err != nil {
		return resourcelimits.HeavyJobLimit{}, mapSchemaError(err)
	}
	var cfg resourcelimits.HeavyJobConfig
	var issues []schema.Issue
	read := func(key schema.Key) any {
		value, ok := resolved.Get(key)
		if !ok || value.Value == nil {
			return nil
		}
		if found := schema.ValidateFieldValue(key, value.Value); len(found) > 0 {
			issues = append(issues, found...)
			return nil
		}
		return value.Value
	}
	readInt := func(key schema.Key) *int {
		if v, ok := read(key).(int64); ok {
			n := int(v)
			return &n
		}
		return nil
	}
	cfg.Jobs = readInt(schema.KeyResourcesHeavyJobs)
	cfg.ReserveCores = readInt(schema.KeyResourcesReserveCores)
	cfg.MemoryReservePercent = readInt(schema.KeyResourcesOSMemoryReservePercent)
	switch v := read(schema.KeyResourcesReserveFixedGiB).(type) {
	case float64:
		cfg.ReserveFixedGiB = &v
	case int64:
		f := float64(v)
		cfg.ReserveFixedGiB = &f
	}
	if len(issues) > 0 {
		return resourcelimits.HeavyJobLimit{}, mapSchemaError(&schema.ValidationError{Issues: issues})
	}
	return resourcelimits.ComputeHeavyJobLimit(host.MemoryKiB, host.Cores, cfg), nil
}

// heavyJobsDocument is the JSON form of the jobs command.
type heavyJobsDocument struct {
	SchemaVersion int                        `json:"schema_version"`
	Counted       bool                       `json:"counted"`
	Note          string                     `json:"note,omitempty"`
	Pressure      heavyjob.Level             `json:"pressure,omitempty"`
	Limit         int                        `json:"limit,omitempty"`
	LimitSource   resourcelimits.ValueSource `json:"limit_source,omitempty"`
	LimitReason   string                     `json:"limit_reason,omitempty"`
	Running       []heavyjob.Entry           `json:"running"`
	Waiting       []heavyjob.Entry           `json:"waiting"`
	Log           string                     `json:"log,omitempty"`
}

func newHeavyJobsCommand(opts Options, flags *sharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   cmdHeavyJobs,
		Short: "Show the heavy jobs of this account, their limit and its reason",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			if flags.apply {
				return NewRefusal(apReadOnlyRule, errors.New("resource-limits jobs does not accept --apply"))
			}
			doc, err := heavyJobsReport(cmd.Context(), opts, flags)
			if err != nil {
				return err
			}
			if err := configRenderer(cmd, flags.json).WriteResult(doc, formatHeavyJobs(doc)); err != nil {
				return fmt.Errorf("write heavy jobs: %w", err)
			}
			return nil
		}),
	}
}

func heavyJobsReport(ctx context.Context, opts Options, flags *sharedFlags) (heavyJobsDocument, error) {
	doc := heavyJobsDocument{
		SchemaVersion: heavyJobSchemaVersion,
		Running:       []heavyjob.Entry{},
		Waiting:       []heavyjob.Entry{},
	}
	host := heavyJobHost(opts)
	if host.OS != macOSName {
		doc.Note = heavyJobLinuxNote
		return doc, nil
	}
	limit, err := heavyJobLimit(opts, flags, host)
	if err != nil {
		return doc, err
	}
	dir, err := heavyJobDir(opts)
	if err != nil {
		return doc, err
	}
	snap, err := heavyjob.ReadSnapshot(ctx, dir)
	if err != nil {
		return doc, fmt.Errorf("read the heavy jobs: %w", err)
	}
	doc.Counted = true
	doc.Limit, doc.LimitSource, doc.LimitReason = limit.Jobs, limit.Source, limit.Reason
	doc.Running = append(doc.Running, snap.Running...)
	doc.Waiting = append(doc.Waiting, snap.Waiting...)
	doc.Log = snap.LogPath
	if doc.Pressure, err = host.Pressure.Level(ctx); err != nil {
		doc.Pressure = heavyjob.LevelUnknown
		doc.Note = fmt.Sprintf("The memory pressure cannot be read here (%v).", err)
	}
	return doc, nil
}

func formatHeavyJobs(doc heavyJobsDocument) string {
	if !doc.Counted {
		return doc.Note
	}
	lines := []string{
		fmt.Sprintf("Memory pressure: %s", doc.Pressure),
		fmt.Sprintf("Limit: %d at the same time (%s)", doc.Limit, doc.LimitSource),
		"Reason: " + doc.LimitReason,
	}
	list := func(title string, jobs []heavyjob.Entry) {
		lines = append(lines, fmt.Sprintf("%s: %d", title, len(jobs)))
		for _, j := range jobs {
			since := j.Since. // on one line, the public scan takes the call for a host name
						Local().Format(time.DateTime)
			lines = append(lines, fmt.Sprintf("  %s, %s since %s, runner process %d", j.Name, j.State, since, j.RunnerPID))
		}
	}
	list("Running", doc.Running)
	list("Waiting", doc.Waiting)
	lines = append(lines, "Log of stopped jobs: "+doc.Log)
	if doc.Note != "" {
		lines = append(lines, doc.Note)
	}
	return strings.Join(lines, "\n")
}
