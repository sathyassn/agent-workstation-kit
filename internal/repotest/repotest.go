// Package repotest runs a repository's own full test and keeps the result.
// It never chooses a test command: the machine profile or the repository's
// CodeFlow test configuration names it.
package repotest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
)

// Source says who named the test command.
type Source string

// Sources in the order in which they are asked.
const (
	SourceProfile  Source = "machine-profile"
	SourceCodeFlow Source = "codeflow-test-configuration"
)

// Outcome is how a run ended.
type Outcome string

// Outcomes of a run. A record keeps OutcomeStarted when wskit itself was
// killed before the test ended.
const (
	OutcomeStarted     Outcome = "started"
	OutcomePassed      Outcome = "passed"
	OutcomeFailed      Outcome = "failed"
	OutcomeTimedOut    Outcome = "timed-out"
	OutcomeInterrupted Outcome = "interrupted"
	OutcomeNotStarted  Outcome = "not-started"
	// OutcomeNoMemory: the memory hold or the runaway watch stopped the test, or
	// a program of it, because of its memory. It says nothing about the commit.
	OutcomeNoMemory Outcome = "stopped-for-lack-of-memory"
)

// Sentinel errors. They are never reassigned.
var (
	// ErrNoCommand reports that nobody named a test command.
	ErrNoCommand = errors.New("no test command")
	// ErrFolder reports a folder the test cannot run in.
	ErrFolder = errors.New("cannot use this folder")
)

const (
	codeFlowConfig = ".codeflow/test-config.json"
	// killAfter is the time a test gets to clean up after SIGTERM. It is
	// also how long the run waits for output that a left-over process still
	// holds open after the test command has ended.
	killAfter = 10 * time.Second
)

// Profile is what the machine profile says about repository tests. Both maps
// are keyed by repository address.
type Profile struct {
	Commands   map[string]string
	TimeLimits map[string]string
}

// Plan is what a run would do.
type Plan struct {
	// Repository is the address of the origin remote, such as
	// github.com/acme/widgets, or empty when there is none.
	Repository string `json:"repository"`
	Folder     string `json:"folder"`
	Commit     string `json:"commit"`
	Tree       string `json:"tree"`
	// Clean says that the folder held exactly the commit before the run.
	Clean            bool     `json:"clean"`
	Command          []string `json:"command"`
	CommandSource    Source   `json:"command_source"`
	TimeLimitSeconds int64    `json:"time_limit_seconds,omitempty"`

	before state
}

// Tester runs repository tests for one account.
type Tester struct {
	// ResultsDir is the private folder that keeps one folder per run.
	ResultsDir string
	Environ    []string
	Commands   platform.CommandRunner
	Facts      func(context.Context) (platform.MachineFacts, error)
	Now        func() time.Time
	// StoppedForMemory says, in words, that the memory hold or the runaway
	// watch stopped the test that began at since, or a program of it. It returns
	// "" when neither did. pid is the process of the test command, and outcome
	// is OutcomeFailed or OutcomeInterrupted. Nil asks nobody.
	StoppedForMemory func(pid int, since time.Time, outcome Outcome) (string, error)
}

// Prepare finds the repository, its state and its test command. It changes
// nothing. A limit above zero wins over the profile's.
func (t Tester) Prepare(ctx context.Context, folder string, profile Profile, limit time.Duration) (Plan, error) {
	folder, err := t.repositoryFolder(ctx, folder)
	if err != nil {
		return Plan{}, err
	}
	if rel, err := filepath.Rel(folder, t.ResultsDir); err == nil && filepath.IsLocal(rel) {
		return Plan{}, fmt.Errorf("%w: the results folder %s is inside the repository %s; set XDG_STATE_HOME to a folder outside it", ErrFolder, t.ResultsDir, folder)
	}
	before, err := t.inspect(ctx, folder)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{
		Repository: t.repositoryAddress(ctx, folder),
		Folder:     folder,
		Commit:     before.commit,
		Tree:       before.tree,
		Clean:      before.clean(),
		before:     before,
	}
	if plan.Command, plan.CommandSource, err = testCommand(plan, profile); err != nil {
		return Plan{}, err
	}
	if raw, ok := profile.TimeLimits[plan.Repository]; ok && limit <= 0 {
		if limit, err = schema.ParseRepositoryTestTimeLimit(raw); err != nil {
			return Plan{}, fmt.Errorf("time limit in the machine profile: %w", err)
		}
	}
	plan.TimeLimitSeconds = int64(limit / time.Second)
	return plan, nil
}

// Warnings says why the result of p would not count even if the test passes.
func (p Plan) Warnings() []string { return p.before.problems() }

// testCommand asks the machine profile, then the repository's CodeFlow test
// configuration. It has no third choice.
func testCommand(p Plan, profile Profile) ([]string, Source, error) {
	if command, ok := profile.Commands[p.Repository]; ok && p.Repository != "" {
		return strings.Fields(command), SourceProfile, nil
	}
	path := filepath.Join(p.Folder, filepath.FromSlash(codeFlowConfig))
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if p.Repository == "" {
			return nil, "", fmt.Errorf("%w for %s: it has no %s, and a machine profile cannot name it, because it has no origin remote with a host name",
				ErrNoCommand, p.Folder, codeFlowConfig)
		}
		return nil, "", fmt.Errorf("%w for %s: no machine profile given with --config names one, and the repository has no %s. The kit does not guess. "+
			"To name it, add a line with the real command to the table [tooling.repository_tests] of the machine profile, for example: %q = \"make test\"",
			ErrNoCommand, p.Repository, codeFlowConfig, p.Repository)
	}
	if err != nil {
		return nil, "", fmt.Errorf("read the CodeFlow test configuration: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("%w: %s is not a regular file", ErrNoCommand, path)
	}
	data, err := os.ReadFile(path) //nolint:gosec // a fixed name in the repository the caller chose
	if err != nil {
		return nil, "", fmt.Errorf("read the CodeFlow test configuration: %w", err)
	}
	var config struct {
		Targets []struct {
			Enabled *bool `json:"enabled"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, "", fmt.Errorf("%w: %s is not valid JSON: %w", ErrNoCommand, path, err)
	}
	for _, target := range config.Targets {
		if target.Enabled == nil || *target.Enabled {
			return []string{"codeflow", "test", "--mode", "full"}, SourceCodeFlow, nil
		}
	}
	return nil, "", fmt.Errorf("%w: %s has no enabled target", ErrNoCommand, path)
}

// Run runs the test of plan, shows its output on stdout and stderr, saves it,
// and keeps a record. It returns an error only when there is no usable
// record; a failed test is a result.
func (t Tester) Run(ctx context.Context, plan Plan, stdout, stderr io.Writer) (Record, error) {
	facts, err := t.Facts(ctx)
	if err != nil {
		return Record{}, fmt.Errorf("read machine facts: %w", err)
	}
	record, output, err := t.startRecord(plan, facts)
	if err != nil {
		return Record{}, err
	}
	defer func() { _ = output.Close() }()

	runCtx := ctx
	if plan.TimeLimitSeconds > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, time.Duration(plan.TimeLimitSeconds)*time.Second)
		defer cancel()
	}
	saved := &savedOutput{file: output}
	started, testPID := false, 0
	// The command starts at once, also while memory is short. It is not put
	// behind `wskit resource-limits run`: that runner starts its job in a process
	// group of its own, so a time limit that ends the runner by force would leave
	// a test behind. The profile can name that runner as part of the command.
	result, runErr := t.Commands.Run(runCtx, platform.ExecSpec{
		Argv:      plan.Command,
		Env:       t.environment(plan.Folder),
		Dir:       plan.Folder,
		Stdout:    saved.showingOn(stdout),
		Stderr:    saved.showingOn(stderr),
		OnStart:   func(pid int) { started, testPID = true, pid },
		KillAfter: killAfter,
		Group:     true,
		NoCapture: true,
	})
	record.LengthSeconds = result.Duration.Round(time.Millisecond).Seconds()
	leftOver := errors.Is(runErr, exec.ErrWaitDelay)
	if started && (runErr == nil || leftOver) {
		record.ExitCode = &result.ExitCode
	}
	switch {
	case ctx.Err() != nil:
		record.Outcome = OutcomeInterrupted
	case runCtx.Err() != nil:
		record.Outcome = OutcomeTimedOut
	case !started:
		record.Outcome = OutcomeNotStarted
		record.Notes = append(record.Notes, runErr.Error())
	case record.ExitCode != nil && *record.ExitCode == 0:
		record.Outcome = OutcomePassed
	default:
		record.Outcome = OutcomeFailed
	}
	if leftOver {
		record.Notes = append(record.Notes, "a process that the test started is still running; its later output is not saved")
	}
	t.askAboutMemory(&record, testPID)
	if record.Outcome == OutcomePassed || record.Outcome == OutcomeFailed {
		// The test has ended, so a cancel now must not lose its result.
		record.Reasons = append(record.Reasons, t.reasonsNotToCount(context.WithoutCancel(ctx), plan)...)
		if err := saved.failure(output); err != nil {
			record.Reasons = append(record.Reasons, "the output could not be saved completely: "+err.Error())
		}
		record.Counts = len(record.Reasons) == 0
	}
	if err := t.write(record); err != nil {
		return record, err
	}
	return record, nil
}

// askAboutMemory changes the outcome of a test that did not fail by itself but
// was stopped because of its memory.
func (t Tester) askAboutMemory(record *Record, pid int) {
	if t.StoppedForMemory == nil || pid <= 0 || (record.Outcome != OutcomeFailed && record.Outcome != OutcomeInterrupted) {
		return
	}
	why, err := t.StoppedForMemory(pid, record.StartedAt, record.Outcome)
	switch {
	case err != nil:
		record.Notes = append(record.Notes, "it is not known whether the test was stopped for lack of memory: "+err.Error())
	case why != "":
		record.Outcome = OutcomeNoMemory
		record.Notes = append(record.Notes, why, "this says nothing about the commit; run the test again when more memory is free")
	}
}

// reasonsNotToCount compares the folder with its state before the run.
func (t Tester) reasonsNotToCount(ctx context.Context, plan Plan) []string {
	reasons := plan.before.problems()
	after, err := t.inspect(ctx, plan.Folder)
	if err != nil {
		return append(reasons, "the folder could not be checked after the run: "+err.Error())
	}
	if after.commit != plan.before.commit {
		reasons = append(reasons, fmt.Sprintf("the commit changed during the run, from %s to %s", plan.before.commit, after.commit))
	}
	if changed := after.changedSince(plan.before); len(changed) > 0 {
		reasons = append(reasons, "files changed during the run: "+nameSome(changed))
	}
	return reasons
}

// environment is the caller's, without the variables that would point git at
// another repository than the one in folder.
func (t Tester) environment(folder string) []string {
	env := slices.DeleteFunc(slices.Clone(t.Environ), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_PREFIX",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE":
			return true
		}
		return false
	})
	return append(env, "PWD="+folder)
}

// savedOutput writes both output streams of a test to one file, in the order
// they arrive, and shows each on its own stream.
type savedOutput struct {
	mu   sync.Mutex
	file io.Writer
	err  error
}

func (s *savedOutput) showingOn(stream io.Writer) io.Writer {
	return &shownStream{saved: s, stream: stream}
}

// failure returns the first error in saving the output to file.
func (s *savedOutput) failure(file *os.File) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync output: %w", err)
	}
	return nil
}

type shownStream struct {
	saved  *savedOutput
	stream io.Writer
}

// Write never fails: an error here would close the pipe and break the test
// that writes to it. A stream nobody reads any more is dropped; an error in
// saving is kept for the record.
func (w *shownStream) Write(p []byte) (int, error) {
	w.saved.mu.Lock()
	defer w.saved.mu.Unlock()
	if w.saved.err == nil {
		_, w.saved.err = w.saved.file.Write(p)
	}
	if w.stream != nil {
		if _, err := w.stream.Write(p); err != nil {
			w.stream = nil
		}
	}
	return len(p), nil
}
