package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/repotest"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits/heavyjob"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runawaywatch"
)

const (
	cmdRepositoryTest        = "repository-test"
	cmdRepositoryTestRun     = "run"
	cmdRepositoryTestResults = "results"
	flagTimeLimit            = "time-limit"
	flagLast                 = "last"

	repositoryTestJSONVersion = 1
	repositoryTestResultsDir  = "repository-tests"
	repositoryTestListLength  = 10

	// The watch ends a program by force after 3 seconds and then writes its line.
	watchLogWait = 5 * time.Second
	watchLogPoll = 500 * time.Millisecond
)

// RepositoryTestHooks replaces what `wskit repository-test` reads from the
// machine. Nil fields use the real machine.
type RepositoryTestHooks struct {
	Environ  func() []string
	Geteuid  func() int
	Facts    func(context.Context) (platform.MachineFacts, error)
	Now      func() time.Time
	Commands platform.CommandRunner
}

// repositoryTestRunResult is the JSON result of `repository-test run`: the
// plan of a preview, or the record of a run.
type repositoryTestRunResult struct {
	SchemaVersion int              `json:"schema_version"`
	Applied       bool             `json:"applied"`
	Plan          *repotest.Plan   `json:"plan,omitempty"`
	Record        *repotest.Record `json:"record,omitempty"`
}

type repositoryTestResults struct {
	SchemaVersion int               `json:"schema_version"`
	Results       []repotest.Record `json:"results"`
	Unreadable    []string          `json:"unreadable"`
}

func newRepositoryTestCommand(opts Options, f *sharedFlags) *cobra.Command {
	group := newGroupCommand(cmdRepositoryTest, "Run a repository's own full test and show the kept results")
	group.AddCommand(newRepositoryTestRunCommand(opts, f), newRepositoryTestResultsCommand(opts, f))
	return group
}

func newRepositoryTestRunCommand(opts Options, f *sharedFlags) *cobra.Command {
	var timeLimit string
	cmd := &cobra.Command{
		Use:   cmdRepositoryTestRun + " FOLDER",
		Short: "Run the full test of the repository in FOLDER and keep the result",
		Long: "Runs the test command that the machine profile names for the repository in FOLDER. If it names none and the repository has a " +
			"CodeFlow test configuration, the command is codeflow test --mode full. Without --apply it shows the command and runs nothing. " +
			"Exit status 0 always means that the test passed on a clean, unchanged commit, so a preview ends with 2.",
		Args: cobra.ExactArgs(1),
	}
	cmd.Flags().StringVar(&timeLimit, flagTimeLimit, "", "stop the test after this time, for example 90m (default: the profile's limit, or none)")
	cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
		return runRepositoryTest(cmd, opts, f, args[0], timeLimit)
	})
	return cmd
}

func newRepositoryTestResultsCommand(opts Options, f *sharedFlags) *cobra.Command {
	var last int
	cmd := &cobra.Command{
		Use:   cmdRepositoryTestResults + " [FOLDER]",
		Short: "Show the last kept test results, newest first",
		Args:  cobra.MaximumNArgs(1),
	}
	cmd.Flags().IntVar(&last, flagLast, repositoryTestListLength, "show at most this many results")
	cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
		if f.apply {
			return NewRefusal("repository-test-results-is-read-only", errors.New("repository-test results does not accept --apply"))
		}
		if last < 1 {
			return NewError(ClassUsage, fmt.Errorf("%w: --%s must be 1 or more", ErrUsage, flagLast))
		}
		folder := ""
		if len(args) == 1 {
			var err error
			if folder, err = realFolder(args[0]); err != nil {
				return err
			}
		}
		return showRepositoryTestResults(cmd, opts, f, folder, last)
	})
	return cmd
}

func runRepositoryTest(cmd *cobra.Command, opts Options, f *sharedFlags, folder, timeLimit string) error {
	hooks := opts.RepositoryTest.withDefaults()
	if hooks.Geteuid() == 0 {
		return NewRefusal("repository-test-not-as-root", errors.New("a repository's test runs the repository's own code; run it as the account that works on it, not as root"))
	}
	var limit time.Duration
	if timeLimit != "" {
		var err error
		if limit, err = schema.ParseRepositoryTestTimeLimit(timeLimit); err != nil {
			return NewError(ClassUsage, fmt.Errorf("%w: --%s: %w", ErrUsage, flagTimeLimit, err))
		}
	}
	profile, err := readRepositoryTestProfile(f.config)
	if err != nil {
		return err
	}
	results, err := repositoryTestDir(opts)
	if err != nil {
		return err
	}
	tester := repotest.Tester{
		ResultsDir: results,
		Environ:    hooks.Environ(),
		Commands:   hooks.Commands,
		Facts:      hooks.Facts,
		Now:        hooks.Now,

		StoppedForMemory: stoppedForMemory(opts),
	}

	// The test runs in its own process group, so an interrupt reaches only
	// this process, which then stops the test and keeps the record.
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // nohup ignores it for a long run
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), signals...)
	defer stop()
	plan, err := tester.Prepare(ctx, folder, profile, limit)
	if err != nil {
		return repositoryTestError(err)
	}
	out := configRenderer(cmd, f.json)
	if !f.apply {
		text := formatRepositoryTestPlan(plan, results) + "\nNothing was run. Add --apply to run the test."
		if err := out.WriteResult(repositoryTestRunResult{SchemaVersion: repositoryTestJSONVersion, Plan: &plan}, text); err != nil {
			return fmt.Errorf("write the test plan: %w", err)
		}
		return NewError(ClassUsage, errResultReported)
	}

	if err := createStateDir(results); err != nil {
		return err
	}
	var stdout, stderr io.Writer
	if !f.json && !f.quiet {
		stdout, stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
		if err := out.WriteResult(nil, formatRepositoryTestPlan(plan, results)); err != nil {
			return fmt.Errorf("write the test plan: %w", err)
		}
	}
	record, err := tester.Run(ctx, plan, stdout, stderr)
	if err != nil {
		return fmt.Errorf("keep the test result: %w", err)
	}
	result := repositoryTestRunResult{SchemaVersion: repositoryTestJSONVersion, Applied: true, Record: &record}
	if err := out.WriteResult(result, formatRepositoryTestRecord(record)); err != nil {
		return fmt.Errorf("write the test result: %w", err)
	}
	switch {
	case record.Passed():
		return nil
	case record.Outcome == repotest.OutcomeInterrupted:
		return NewError(ClassCancelled, errResultReported)
	default:
		return NewError(ClassFailed, errResultReported)
	}
}

// stoppedForMemory asks the logs of the two parts that stop programs for their
// memory: the heavy-job runner and the runaway watch. Both exist on a Mac only;
// elsewhere there is no log and so no answer.
func stoppedForMemory(opts Options) func(int, time.Time, repotest.Outcome) (string, error) {
	return func(pid int, since time.Time, outcome repotest.Outcome) (string, error) {
		dir, err := heavyJobDir(opts)
		if err != nil {
			return "", err
		}
		// The test command can be the runner, and this command can be its job.
		why, err := heavyjob.MemoryStop(dir, []int{pid, os.Getppid()}, since)
		if err != nil {
			return "", fmt.Errorf("ask the heavy-job runner: %w", err)
		}
		home := opts.Getenv(homeEnv)
		if why != "" || outcome != repotest.OutcomeFailed || !filepath.IsAbs(home) {
			return why, nil
		}
		// The watch writes its line only after the program has ended, and a test
		// can end before that. So a failed test waits a moment for a watch that runs.
		for deadline := time.Now().Add(watchLogWait); ; time.Sleep(watchLogPoll) {
			why, err := runawaywatch.MemoryStop(home, pid, since)
			if err != nil {
				return "", fmt.Errorf("ask the runaway watch: %w", err)
			}
			if why != "" || !runawaywatch.Running(home, time.Now()) || time.Now().After(deadline) {
				return why, nil
			}
		}
	}
}

func showRepositoryTestResults(cmd *cobra.Command, opts Options, f *sharedFlags, folder string, last int) error {
	dir, err := repositoryTestDir(opts)
	if err != nil {
		return err
	}
	records, unreadable, err := repotest.Results(dir, folder, last)
	if err != nil {
		return fmt.Errorf("read the test results: %w", err)
	}
	result := repositoryTestResults{
		SchemaVersion: repositoryTestJSONVersion,
		Results:       append([]repotest.Record{}, records...),
		Unreadable:    append([]string{}, unreadable...),
	}
	blocks := make([]string, 0, len(records))
	for _, record := range records {
		blocks = append(blocks, formatRepositoryTestRecord(record))
	}
	if len(blocks) == 0 {
		blocks = append(blocks, "No kept test results in "+dir)
	}
	out := configRenderer(cmd, f.json)
	for _, path := range unreadable {
		if err := out.WriteDiagnostic("WARN cannot read the record " + path); err != nil {
			return fmt.Errorf("write a warning: %w", err)
		}
	}
	if err := out.WriteResult(result, strings.Join(blocks, "\n")); err != nil {
		return fmt.Errorf("write the test results: %w", err)
	}
	return nil
}

func (h *RepositoryTestHooks) withDefaults() RepositoryTestHooks {
	var out RepositoryTestHooks
	if h != nil {
		out = *h
	}
	if out.Environ == nil {
		out.Environ = os.Environ
	}
	if out.Geteuid == nil {
		out.Geteuid = os.Geteuid
	}
	if out.Facts == nil {
		out.Facts = platform.ReadMachineFacts
	}
	if out.Now == nil {
		out.Now = time.Now
	}
	if out.Commands == nil {
		out.Commands = platform.OSCommandRunner{}
	}
	return out
}

// repositoryTestDir returns the folder of the kept results. It may not exist.
func repositoryTestDir(opts Options) (string, error) {
	state := planStateDir(opts)
	if state == "" {
		return "", NewError(ClassUsage, fmt.Errorf("%w: HOME or XDG_STATE_HOME must be an absolute path, because the results are kept there", ErrUsage))
	}
	return resolveStateDir(filepath.Join(state, repositoryTestResultsDir))
}

func readRepositoryTestProfile(path string) (repotest.Profile, error) {
	if path == "" {
		return repotest.Profile{}, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // the caller selects the machine profile
	if err != nil {
		return repotest.Profile{}, fmt.Errorf("read the machine profile: %w", err)
	}
	profile, err := schema.DecodeProfile(data, false)
	if err != nil {
		return repotest.Profile{}, mapSchemaError(err)
	}
	return repotest.Profile{
		Commands:   profile.Tooling.RepositoryTests,
		TimeLimits: profile.Tooling.RepositoryTestTimeLimits,
	}, nil
}

func repositoryTestError(err error) error {
	switch {
	case errors.Is(err, repotest.ErrNoCommand):
		return NewRefusal("repository-test-needs-a-command", err)
	case errors.Is(err, repotest.ErrFolder):
		return NewRefusal("repository-test-folder", err)
	default:
		return fmt.Errorf("prepare the test: %w", err)
	}
}

// realFolder resolves links the way a record names its folder. A folder that
// is gone can still have results.
func realFolder(folder string) (string, error) {
	folder, err := filepath.Abs(folder)
	if err != nil {
		return "", fmt.Errorf("resolve folder: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(folder); err == nil {
		return resolved, nil
	}
	return folder, nil
}

func formatRepositoryTestPlan(p repotest.Plan, results string) string {
	namedBy := "the machine profile"
	if p.CommandSource == repotest.SourceCodeFlow {
		namedBy = "the repository's CodeFlow test configuration"
	}
	limit := "no limit"
	if p.TimeLimitSeconds > 0 {
		limit = (time.Duration(p.TimeLimitSeconds) * time.Second).String()
	}
	lines := []string{
		"Repository " + repositoryTestSubject(p),
		"Folder     " + p.Folder,
		"Commit     " + p.Commit + ", tree " + p.Tree,
		"Command    " + strings.Join(p.Command, " "),
		"Named by   " + namedBy,
		"Time       " + limit,
		"Results    " + results,
	}
	for _, warning := range p.Warnings() {
		lines = append(lines, "WARN The result will not count: "+warning)
	}
	return strings.Join(lines, "\n")
}

func formatRepositoryTestRecord(r repotest.Record) string {
	exit := "no exit code"
	if r.ExitCode != nil {
		exit = fmt.Sprintf("exit code %d", *r.ExitCode)
	}
	length := time.Duration(r.LengthSeconds * float64(time.Second)).Round(time.Second)
	lines := []string{
		fmt.Sprintf("%s %s at commit %s", repositoryTestLabel(r), repositoryTestSubject(r.Plan), r.Commit),
		fmt.Sprintf("  started %s, took %s, %s", r.StartedAt.Format(time.RFC3339), length, exit),
		"  command: " + strings.Join(r.Command, " "),
		fmt.Sprintf("  machine: %s %s, %d cores, %.0f GiB memory", r.Machine.System, r.Machine.Arch, r.Machine.Cores, float64(r.Machine.MemoryBytes)/(1<<30)),
		"  output:  " + r.Output,
	}
	for _, reason := range r.Reasons {
		lines = append(lines, "  does not count: "+reason)
	}
	for _, note := range r.Notes {
		lines = append(lines, "  note: "+note)
	}
	return strings.Join(lines, "\n")
}

func repositoryTestLabel(r repotest.Record) string {
	switch r.Outcome {
	case repotest.OutcomePassed:
		if r.Counts {
			return statusLabelPass
		}
		return "DOES NOT COUNT"
	case repotest.OutcomeFailed:
		return statusLabelFail
	case repotest.OutcomeTimedOut:
		return "TIME LIMIT REACHED"
	case repotest.OutcomeInterrupted:
		return "INTERRUPTED"
	case repotest.OutcomeNotStarted:
		return "COULD NOT START"
	case repotest.OutcomeNoMemory:
		return "STOPPED FOR LACK OF MEMORY"
	case repotest.OutcomeStarted:
		return "NOT FINISHED"
	default:
		return "UNKNOWN RESULT"
	}
}

func repositoryTestSubject(p repotest.Plan) string {
	if p.Repository == "" {
		return p.Folder
	}
	return p.Repository
}
