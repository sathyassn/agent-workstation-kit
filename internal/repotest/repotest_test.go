package repotest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	testAddress = "github.com/acme/widgets"
	testScript  = "test.sh"
)

func testFacts(context.Context) (platform.MachineFacts, error) {
	return platform.MachineFacts{System: "macos-27.2", Arch: "arm64", Cores: 10, MemoryBytes: 32 << 30}, nil
}

func testEnviron() []string {
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Lab", "GIT_AUTHOR_EMAIL=lab", "GIT_COMMITTER_NAME=Lab", "GIT_COMMITTER_EMAIL=lab",
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // test helper invoking git
	cmd.Dir = dir
	cmd.Env = testEnviron()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}

// newRepository returns a repository with one commit that holds script as
// test.sh, and a tester that keeps its results beside it.
func newRepository(t *testing.T, script string) (string, Tester) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	folder, results := filepath.Join(base, "widgets"), filepath.Join(base, "results")
	for _, dir := range []string{folder, results} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, folder, "init", "--quiet", "--initial-branch=main")
	gitIn(t, folder, "remote", "add", "origin", "https://"+testAddress+".git")
	writeFile(t, filepath.Join(folder, testScript), "#!/bin/sh\n"+script+"\n", 0o700)
	writeFile(t, filepath.Join(folder, ".gitignore"), "build/\n", 0o600)
	commitAll(t, folder)
	return folder, Tester{
		ResultsDir: results,
		Environ:    testEnviron(),
		Commands:   platform.OSCommandRunner{},
		Facts:      testFacts,
		Now:        time.Now,
	}
}

func commitAll(t *testing.T, folder string) {
	t.Helper()
	gitIn(t, folder, "add", "--all")
	gitIn(t, folder, "commit", "--quiet", "--message", "change")
}

func testProfile() Profile {
	return Profile{Commands: map[string]string{testAddress: "./" + testScript}}
}

func runTest(ctx context.Context, t *testing.T, tester Tester, folder string, limit time.Duration, stdout, stderr io.Writer) Record {
	t.Helper()
	plan, err := tester.Prepare(ctx, folder, testProfile(), limit)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	record, err := tester.Run(ctx, plan, stdout, stderr)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return record
}

func readRecord(t *testing.T, tester Tester, id string) Record {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(tester.ResultsDir, id, recordFile)) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestPassedRunIsKeptWithItsFacts(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, `echo "in $PWD"; echo warning >&2; mkdir -p build; echo x > build/cache`)
	var stdout, stderr bytes.Buffer
	record := runTest(t.Context(), t, tester, folder, 0, &stdout, &stderr)
	if !record.Passed() || record.ExitCode == nil || *record.ExitCode != 0 {
		t.Fatalf("record = %+v, want a passed test that counts", record)
	}
	if want := "in " + folder + "\n"; stdout.String() != want || stderr.String() != "warning\n" {
		t.Errorf("shown output = %q, %q; want %q and the warning", stdout.String(), stderr.String(), want)
	}
	kept := readRecord(t, tester, record.ID)
	machine, _ := testFacts(t.Context())
	if kept.Repository != testAddress || kept.Folder != folder || !kept.Clean || !kept.Counts || kept.Outcome != OutcomePassed ||
		kept.Commit != gitIn(t, folder, "rev-parse", "HEAD") || kept.Tree != gitIn(t, folder, "rev-parse", "HEAD^{tree}") ||
		!slices.Equal(kept.Command, []string{"./" + testScript}) || kept.CommandSource != SourceProfile ||
		kept.StartedAt.IsZero() || kept.LengthSeconds <= 0 || kept.Machine != machine || kept.TimeLimitSeconds != 0 {
		t.Errorf("kept record = %+v", kept)
	}
	output, err := os.ReadFile(kept.Output) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"in " + folder + "\n", "warning\n"} {
		if !strings.Contains(string(output), line) {
			t.Errorf("saved output %q lacks %q", output, line)
		}
	}
	for path, want := range map[string]os.FileMode{
		filepath.Dir(kept.Output): 0o700, kept.Output: 0o600, filepath.Join(filepath.Dir(kept.Output), recordFile): 0o600,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("mode of %s = %v, want %v", path, info.Mode().Perm(), want)
		}
	}
}

func TestResultThatDoesNotCount(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		script string
		before func(t *testing.T, folder string)
		reason string
	}{
		{name: "new file before", script: "true", reason: "not in the commit: \"new.txt\"", before: func(t *testing.T, folder string) {
			writeFile(t, filepath.Join(folder, "new.txt"), "x", 0o600)
		}},
		{name: "changed file before", script: "true", reason: "not in the commit: \".gitignore\"", before: func(t *testing.T, folder string) {
			writeFile(t, filepath.Join(folder, ".gitignore"), "build/\nout/\n", 0o600)
		}},
		{name: "change hidden from git", script: "true", reason: "assume-unchanged", before: func(t *testing.T, folder string) {
			gitIn(t, folder, "update-index", "--assume-unchanged", ".gitignore")
			writeFile(t, filepath.Join(folder, ".gitignore"), "build/\nout/\n", 0o600)
		}},
		{name: "status configured to stay quiet", script: "true", reason: "\"new.txt\"", before: func(t *testing.T, folder string) {
			gitIn(t, folder, "config", "status.showUntrackedFiles", "no")
			writeFile(t, filepath.Join(folder, "new.txt"), "x", 0o600)
		}},
		{name: "test writes a file", script: "echo x > report.txt", reason: "files changed during the run: \"report.txt\""},
		{name: "test changes a file", script: "echo out/ >> .gitignore", reason: "files changed during the run: \".gitignore\""},
		{name: "commit during the run", script: "git commit --quiet --allow-empty --message more", reason: "the commit changed during the run"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			folder, tester := newRepository(t, tc.script)
			if tc.before != nil {
				tc.before(t, folder)
			}
			record := runTest(t.Context(), t, tester, folder, 0, nil, nil)
			if record.Outcome != OutcomePassed {
				t.Fatalf("outcome = %s (%v), want a passed test", record.Outcome, record.Notes)
			}
			if record.Clean != (tc.before == nil) {
				t.Errorf("clean before the run = %t", record.Clean)
			}
			if record.Counts || record.Passed() || len(record.Reasons) != 1 || !strings.Contains(record.Reasons[0], tc.reason) {
				t.Errorf("counts = %t, reasons = %q; want one with %q", record.Counts, record.Reasons, tc.reason)
			}
		})
	}
}

func TestFailedRunKeepsItsExitCode(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, "exit 7")
	record := runTest(t.Context(), t, tester, folder, 0, nil, nil)
	if record.Outcome != OutcomeFailed || !record.Counts || record.Passed() || record.ExitCode == nil || *record.ExitCode != 7 {
		t.Fatalf("record = %+v, want a failure with exit code 7 that counts", record)
	}
}

// The part that stops programs for their memory is asked about a test that did
// not pass, and only about that.
func TestStopForMemoryIsNotAFailure(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		script, why string
		err         error
		want        Outcome
		asked       int
		notes       int
	}{
		"stopped":   {script: "exit 7", why: "stopped by the hold", want: OutcomeNoMemory, asked: 1, notes: 2},
		"failed":    {script: "exit 7", want: OutcomeFailed, asked: 1},
		"not known": {script: "exit 7", err: errors.New("no answer"), want: OutcomeFailed, asked: 1, notes: 1},
		"passed":    {script: "exit 0", why: "stopped by the hold", want: OutcomePassed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			folder, tester := newRepository(t, tc.script)
			asked := 0
			tester.StoppedForMemory = func(pid int, since time.Time, outcome Outcome) (string, error) {
				asked++
				if pid <= 1 || since.IsZero() || outcome != OutcomeFailed {
					t.Errorf("asked about process %d since %s with %s", pid, since, outcome)
				}
				return tc.why, tc.err
			}
			record := runTest(t.Context(), t, tester, folder, 0, nil, nil)
			if record.Outcome != tc.want || asked != tc.asked || len(record.Notes) != tc.notes || (tc.want == OutcomeNoMemory && record.Counts) {
				t.Fatalf("asked %d times, record = %+v, want %+v", asked, record, tc)
			}
		})
	}
}

func TestCommandThatCannotStart(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, "true")
	profile := Profile{Commands: map[string]string{testAddress: "wskit-no-such-program"}}
	plan, err := tester.Prepare(t.Context(), folder, profile, 0)
	if err != nil {
		t.Fatal(err)
	}
	record, err := tester.Run(t.Context(), plan, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if record.Outcome != OutcomeNotStarted || record.ExitCode != nil || record.Passed() || len(record.Notes) != 1 {
		t.Fatalf("record = %+v, want a command that did not start", record)
	}
}

// TestTimeLimitEndsTheTestAndItsProcesses uses a test that starts another
// process, as a test runner does.
func TestTimeLimitEndsTheTestAndItsProcesses(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, "sleep 60 & mkdir -p build; echo $! > build/pid; wait")
	// Long enough for a busy machine to start the two processes.
	record := runTest(t.Context(), t, tester, folder, 5*time.Second, nil, nil)
	if record.Outcome != OutcomeTimedOut || record.Passed() || record.TimeLimitSeconds != 5 {
		t.Fatalf("record = %+v, want the time limit reached", record)
	}
	data, err := os.ReadFile(filepath.Join(folder, "build", "pid")) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("a process of the test outlived the time limit")
		}
	}
}

func TestInterruptedRunIsKeptAndCanBeRepeated(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, "if [ -e build/second ]; then exit 0; fi; mkdir -p build; echo x > build/second; echo ready; sleep 60")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	record := runTest(ctx, t, tester, folder, 0, writerFunc(func([]byte) { cancel() }), nil)
	if record.Outcome != OutcomeInterrupted || record.Passed() {
		t.Fatalf("record = %+v, want an interrupted run", record)
	}
	if kept := readRecord(t, tester, record.ID); kept.Outcome != OutcomeInterrupted {
		t.Errorf("kept outcome = %s", kept.Outcome)
	}
	if again := runTest(t.Context(), t, tester, folder, 0, nil, nil); !again.Passed() || again.ID == record.ID {
		t.Errorf("second run = %+v, want its own passed record", again)
	}
}

// TestKilledRunLeavesATrace looks at the record while the test runs: that is
// what stays when wskit is killed.
func TestKilledRunLeavesATrace(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, "echo ready")
	var during []Record
	record := runTest(t.Context(), t, tester, folder, 0, writerFunc(func([]byte) {
		during, _, _ = Results(tester.ResultsDir, "", 1)
	}), nil)
	if len(during) != 1 || during[0].ID != record.ID || during[0].Outcome != OutcomeStarted || during[0].Passed() {
		t.Fatalf("records during the run = %+v, want one that says it has started", during)
	}
}

type writerFunc func([]byte)

func (f writerFunc) Write(p []byte) (int, error) { f(p); return len(p), nil }

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// TestClosedTerminalDoesNotBreakTheTest: the output is still saved when
// nobody reads it any more.
func TestClosedTerminalDoesNotBreakTheTest(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, "echo one; echo two")
	record := runTest(t.Context(), t, tester, folder, 0, brokenWriter{}, brokenWriter{})
	output, err := os.ReadFile(record.Output) //nolint:gosec // test temp dir
	if err != nil || !record.Passed() || string(output) != "one\ntwo\n" {
		t.Fatalf("record = %+v, output = %q, %v", record, output, err)
	}
}

func TestOutputThatCannotBeSaved(t *testing.T) {
	t.Parallel()
	saved := &savedOutput{file: brokenWriter{}}
	var shown bytes.Buffer
	if n, err := saved.showingOn(&shown).Write([]byte("text")); n != 4 || err != nil || shown.String() != "text" {
		t.Fatalf("write = %d, %v, shown %q; the test must not notice", n, err, shown.String())
	}
	if err := saved.failure(nil); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("failure = %v, want the write error", err)
	}
}

func TestWhoNamesTheCommand(t *testing.T) {
	t.Parallel()
	codeflow := []string{"codeflow", "test", "--mode", "full"}
	const target = `{"targets":[{"name":"unit"}]}`
	cases := []struct {
		name    string
		config  string
		profile Profile
		command []string
		source  Source
	}{
		{name: "profile first", config: target, profile: testProfile(), command: []string{"./" + testScript}, source: SourceProfile},
		{name: "then CodeFlow", config: target, command: codeflow, source: SourceCodeFlow},
		{name: "profile names another repository", config: target, command: codeflow, source: SourceCodeFlow,
			profile: Profile{Commands: map[string]string{"github.com/acme/other": "make test"}}},
		{name: "nobody"},
		{name: "CodeFlow without targets", config: `{"targets":[]}`},
		{name: "CodeFlow with its targets off", config: `{"targets":[{"name":"unit","enabled":false}]}`},
		{name: "CodeFlow file is not JSON", config: "targets"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			folder, tester := newRepository(t, "true")
			// Files that a guess could be based on.
			writeFile(t, filepath.Join(folder, "Makefile"), "test:\n\ttrue\n", 0o600)
			writeFile(t, filepath.Join(folder, "go.mod"), "module widgets\n", 0o600)
			if tc.config != "" {
				writeFile(t, filepath.Join(folder, ".codeflow", "test-config.json"), tc.config, 0o600)
			}
			commitAll(t, folder)
			plan, err := tester.Prepare(t.Context(), folder, tc.profile, 0)
			if tc.command == nil {
				if !errors.Is(err, ErrNoCommand) {
					t.Fatalf("plan = %+v, %v; want no command", plan, err)
				}
				if tc.config == "" && !strings.Contains(err.Error(), `"github.com/acme/widgets" = "make test"`) {
					t.Errorf("message %q has no example", err)
				}
				return
			}
			if err != nil || !slices.Equal(plan.Command, tc.command) || plan.CommandSource != tc.source {
				t.Fatalf("plan = %+v, %v; want %v from %s", plan, err, tc.command, tc.source)
			}
		})
	}
}

func TestTimeLimitComesFromTheCallerOrTheProfile(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, "true")
	for _, tc := range []struct {
		profile string
		caller  time.Duration
		want    int64
	}{{"", 0, 0}, {"90m", 0, 5400}, {"90m", time.Minute, 60}, {"", time.Minute, 60}} {
		profile := testProfile()
		if tc.profile != "" {
			profile.TimeLimits = map[string]string{testAddress: tc.profile}
		}
		plan, err := tester.Prepare(t.Context(), folder, profile, tc.caller)
		if err != nil || plan.TimeLimitSeconds != tc.want {
			t.Errorf("profile %q, caller %v: limit = %d s, %v; want %d s", tc.profile, tc.caller, plan.TimeLimitSeconds, err, tc.want)
		}
	}
}

func TestFoldersThatAreRefused(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, "true")
	inner := filepath.Join(folder, "build")
	writeFile(t, filepath.Join(inner, "x"), "x", 0o600)
	plain := t.TempDir()
	inside := tester
	inside.ResultsDir = filepath.Join(inner, "results")
	for _, tc := range []struct {
		name   string
		tester Tester
		folder string
	}{
		{"missing", tester, filepath.Join(plain, "none")},
		{"a file", tester, filepath.Join(folder, testScript)},
		{"no repository", tester, plain},
		{"inside a repository", tester, inner},
		{"results inside the repository", inside, folder},
	} {
		if plan, err := tc.tester.Prepare(t.Context(), tc.folder, testProfile(), 0); !errors.Is(err, ErrFolder) {
			t.Errorf("%s: plan = %+v, %v; want it refused", tc.name, plan, err)
		}
	}
}

// TestPrepareChangesNothing covers the preview: no file of the repository,
// not even git's index, and no results folder.
func TestPrepareChangesNothing(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, "true")
	// A new time stamp makes git status want to write the index.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(folder, testScript), later, later); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(folder, ".git", "index")
	before, err := os.ReadFile(index) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	plan, err := tester.Prepare(t.Context(), folder, testProfile(), 0)
	if err != nil || !plan.Clean || len(plan.Warnings()) != 0 {
		t.Fatalf("plan = %+v, %v; want a clean folder", plan, err)
	}
	after, err := os.ReadFile(index) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("the preview wrote git's index (%v)", err)
	}
	if entries, err := os.ReadDir(tester.ResultsDir); err != nil || len(entries) != 0 {
		t.Errorf("the preview wrote results: %v, %v", entries, err)
	}
}

// TestCallersGitVariablesAreIgnored: a git hook sets GIT_DIR, which would
// describe another repository than the one that is tested.
func TestCallersGitVariablesAreIgnored(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, `echo "dir=$GIT_DIR"`)
	other, _ := newRepository(t, "exit 1")
	tester.Environ = append(tester.Environ, "GIT_DIR="+filepath.Join(other, ".git"), "GIT_WORK_TREE="+other)
	var stdout bytes.Buffer
	record := runTest(t.Context(), t, tester, folder, 0, &stdout, nil)
	if !record.Passed() || record.Folder != folder || stdout.String() != "dir=\n" {
		t.Fatalf("record = %+v, output %q", record, stdout.String())
	}
}

func TestAddress(t *testing.T) {
	t.Parallel()
	for remote, want := range map[string]string{
		"https://github.com/acme/widgets.git":              testAddress,
		"https://GitHub.com/acme/widgets/":                 testAddress,
		"https://someone:hidden@example.com/acme/widgets":  "example.com/acme/widgets",
		"ssh://git@github.com:2222/acme/widgets.git":       testAddress,
		"git@github.com:acme/widgets.git":                  testAddress,
		"github.com:acme/widgets":                          testAddress,
		"https://gitlab.com/acme/lab/tools.git?key=hidden": "gitlab.com/acme/lab/tools",
		"/srv/git/widgets.git":                             "",
		"../widgets":                                       "",
		"file:///srv/git/widgets.git":                      "",
		"":                                                 "",
	} {
		if got := address(remote); got != want {
			t.Errorf("address(%q) = %q, want %q", remote, got, want)
		}
	}
}

func TestResultsAreNewestFirst(t *testing.T) {
	t.Parallel()
	folder, tester := newRepository(t, "true")
	start := time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC)
	var ids []string
	for i := range 3 {
		tester.Now = func() time.Time { return start.Add(time.Duration(i) * time.Minute) }
		ids = append(ids, runTest(t.Context(), t, tester, folder, 0, nil, nil).ID)
	}
	broken := filepath.Join(tester.ResultsDir, "20261223T130000Z-broken", recordFile)
	writeFile(t, broken, "{", 0o600)

	records, unreadable, err := Results(tester.ResultsDir, "", 2)
	if err != nil || len(records) != 2 || records[0].ID != ids[2] || records[1].ID != ids[1] {
		t.Fatalf("results = %+v, %v; want the last two runs", records, err)
	}
	if !slices.Equal(unreadable, []string{broken}) {
		t.Errorf("unreadable = %q, want the broken record", unreadable)
	}
	if records, _, err := Results(tester.ResultsDir, folder, 10); err != nil || len(records) != 3 {
		t.Errorf("results of the folder = %d, %v; want 3", len(records), err)
	}
	if records, _, err := Results(tester.ResultsDir, filepath.Join(folder, "other"), 10); err != nil || len(records) != 0 {
		t.Errorf("results of another folder = %d, %v; want none", len(records), err)
	}
	if records, _, err := Results(filepath.Join(tester.ResultsDir, "none"), "", 10); err != nil || len(records) != 0 {
		t.Errorf("results of a missing folder = %d, %v; want none", len(records), err)
	}
}
