package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/repotest"
)

const repositoryTestLine = `antidote_ref = "v1.9.10"`

type repositoryTestFixture struct {
	folder  string // the repository
	state   string // XDG_STATE_HOME
	profile string // a machine profile that names ./test.sh for it
	environ []string
	uid     int
}

func newRepositoryTestFixture(t *testing.T, script string) *repositoryTestFixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fx := &repositoryTestFixture{
		folder:  filepath.Join(base, "widgets"),
		state:   filepath.Join(base, "state"),
		profile: filepath.Join(base, "machine.toml"),
		environ: []string{
			"PATH=" + os.Getenv("PATH"), "HOME=" + base, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Lab", "GIT_AUTHOR_EMAIL=lab", "GIT_COMMITTER_NAME=Lab", "GIT_COMMITTER_EMAIL=lab",
		},
		uid: 501,
	}
	if err := os.Mkdir(fx.folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.folder, "test.sh"), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil { //nolint:gosec // the test runs this file
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "--quiet", "--initial-branch=main"},
		{"remote", "add", "origin", "https://github.com/acme/widgets.git"},
		{"add", "--all"},
		{"commit", "--quiet", "--message", "first"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // fixed git commands
		cmd.Dir, cmd.Env = fx.folder, fx.environ
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	ready, err := os.ReadFile(filepath.Join("..", "..", "testdata", "profiles", "valid", "ready", "work-linux-ready.toml")) //nolint:gosec // repo fixture
	if err != nil {
		t.Fatal(err)
	}
	profile := strings.Replace(string(ready), repositoryTestLine, repositoryTestLine+
		"\nrepository_tests = { \"github.com/acme/widgets\" = \"./test.sh\" }"+
		"\nrepository_test_time_limits = { \"github.com/acme/widgets\" = \"90m\" }", 1)
	if profile == string(ready) {
		t.Fatal("the ready profile has no line to add the test after")
	}
	if err := os.WriteFile(fx.profile, []byte(profile), 0o600); err != nil { //nolint:gosec // the test's own file
		t.Fatal(err)
	}
	return fx
}

func (fx *repositoryTestFixture) run(t *testing.T, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	err := Execute(t.Context(), append([]string{cmdRepositoryTest}, args...), Options{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut, Version: testVersion,
		accountHome: filepath.Dir(fx.folder),
		Getenv: func(name string) string {
			switch name {
			case "XDG_STATE_HOME":
				return fx.state
			case homeEnv:
				return filepath.Dir(fx.folder)
			}
			return ""
		},
		RepositoryTest: &RepositoryTestHooks{
			Environ: func() []string { return fx.environ },
			Geteuid: func() int { return fx.uid },
			Facts: func(context.Context) (platform.MachineFacts, error) {
				return platform.MachineFacts{System: "macos-27.2", Arch: "arm64", Cores: 10, MemoryBytes: 32 << 30}, nil
			},
		},
	})
	return result{err: err, stdout: out.String(), stderr: errOut.String()}
}

func (fx *repositoryTestFixture) records(t *testing.T) []repotest.Record {
	t.Helper()
	r := fx.run(t, "results", "--json")
	var got repositoryTestResults
	if err := json.Unmarshal([]byte(r.stdout), &got); r.err != nil || err != nil {
		t.Fatalf("results: %v, %v (%s)", r.err, err, r.stdout)
	}
	return got.Results
}

// TestRepositoryTestPreviewRunsNothing: exit status 0 is only for a passed
// test, so the preview ends with 2.
func TestRepositoryTestPreviewRunsNothing(t *testing.T) {
	t.Parallel()
	fx := newRepositoryTestFixture(t, "echo ran > ../ran")
	r := fx.run(t, "run", fx.folder, "--config", fx.profile)
	if ExitCodeFor(r.err) != contract.ExitRefused || r.stderr != "" {
		t.Fatalf("exit = %d, stderr = %q (%v)", ExitCodeFor(r.err), r.stderr, r.err)
	}
	for _, want := range []string{"github.com/acme/widgets", fx.folder, "./test.sh", "the machine profile", "1h30m0s", "Nothing was run"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("preview lacks %q:\n%s", want, r.stdout)
		}
	}
	for _, path := range []string{filepath.Join(filepath.Dir(fx.folder), "ran"), fx.state} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("the preview created %s (%v)", path, err)
		}
	}

	r = fx.run(t, "run", fx.folder, "--config", fx.profile, "--time-limit", "5m", "--json")
	var got repositoryTestRunResult
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("preview is not one JSON object: %v (%s)", err, r.stdout)
	}
	if ExitCodeFor(r.err) != contract.ExitRefused || got.Applied || got.Record != nil || got.Plan == nil || got.Plan.TimeLimitSeconds != 300 {
		t.Errorf("JSON preview = %+v (%v), want a plan with the caller's limit", got, r.err)
	}
}

func TestRepositoryTestRunKeepsTheResult(t *testing.T) {
	t.Parallel()
	fx := newRepositoryTestFixture(t, "echo all good; echo careful >&2")
	r := fx.run(t, "run", fx.folder, "--config", fx.profile, "--apply")
	if r.err != nil {
		t.Fatalf("run: %v\n%s%s", r.err, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, "\nall good\n") || r.stderr != "careful\n" || !strings.Contains(r.stdout, "\nPASS github.com/acme/widgets at commit ") {
		t.Errorf("stdout:\n%s\nstderr:\n%s", r.stdout, r.stderr)
	}

	// In JSON mode the output is only saved.
	r = fx.run(t, "run", fx.folder, "--config", fx.profile, "--apply", "--json")
	var got repositoryTestRunResult
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || r.err != nil || r.stderr != "" {
		t.Fatalf("JSON run: %v, %v, stderr %q (%s)", r.err, err, r.stderr, r.stdout)
	}
	if !got.Applied || got.Plan != nil || got.Record == nil || !got.Record.Passed() {
		t.Fatalf("JSON run = %+v, want a passed record", got)
	}
	output, err := os.ReadFile(got.Record.Output) //nolint:gosec // test temp dir
	if err != nil || !strings.Contains(string(output), "all good\n") {
		t.Errorf("saved output = %q, %v", output, err)
	}
	if want := filepath.Join(fx.state, "agent-workstation-kit", "repository-tests"); filepath.Dir(filepath.Dir(got.Record.Output)) != want {
		t.Errorf("the result is in %s, want it below %s", got.Record.Output, want)
	}

	records := fx.records(t)
	if len(records) != 2 {
		t.Fatalf("kept %d results, want 2", len(records))
	}
	list := fx.run(t, "results", fx.folder, "--last", "1")
	if list.err != nil || strings.Count(list.stdout, "PASS ") != 1 || !strings.Contains(list.stdout, "10 cores, 32 GiB memory") {
		t.Errorf("results = %v\n%s", list.err, list.stdout)
	}
}

func TestRepositoryTestThatIsNotAPass(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, script, label, detail string
	}{
		{name: "failed", script: "exit 3", label: "FAIL ", detail: "exit code 3"},
		{name: "changed a file", script: "echo x > new.txt", label: "DOES NOT COUNT ", detail: "files changed during the run: \"new.txt\""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newRepositoryTestFixture(t, tc.script)
			r := fx.run(t, "run", fx.folder, "--config", fx.profile, "--apply")
			if ExitCodeFor(r.err) != contract.ExitFailed || r.stderr != "" {
				t.Fatalf("exit = %d, stderr = %q", ExitCodeFor(r.err), r.stderr)
			}
			list := fx.run(t, "results")
			for _, text := range []string{r.stdout, list.stdout} {
				if !strings.Contains(text, tc.label+"github.com/acme/widgets") || !strings.Contains(text, tc.detail) {
					t.Errorf("output lacks %q or %q:\n%s", tc.label, tc.detail, text)
				}
			}
			if list.err != nil {
				t.Errorf("showing the results failed: %v", list.err)
			}
		})
	}
}

// A test that the memory hold or the runaway watch stopped did not fail by
// itself. Here the test writes the line that they would write; $$ is its own
// process.
func TestRepositoryTestStoppedForLackOfMemory(t *testing.T) {
	t.Parallel()
	const (
		label = "STOPPED FOR LACK OF MEMORY "
		watch = `log="$HOME/Library/Logs/agent-workstation-kit"; mkdir -p "$log"
printf '{"schema":"agent-runaway-watchdog/1","timestamp":"%%s","mode":"enforce","dimension":"%s","pid":1234567,"parents":[1234566,%%s,10],` +
			`"comm":"clang","signals":["SIGTERM"],"reason":"%s (x)","metrics":{"rss_mib":2048}}\n' "$(date -u +%%Y-%%m-%%dT%%H:%%M:%%SZ)" $$ > "$log/kills.jsonl"
exit 2`
		hold = `log="$HOME/state/agent-workstation-kit/heavy-jobs"; mkdir -p "$log"
printf '{"time":"%s","event":"stopping","name":"make","reason":"memory pressure critical","runner_pid":%s,"ran_for":"1m"}\n' ` +
			`"$(date -u +%Y-%m-%dT%H:%M:%SZ)" $$ > "$log/stopped-jobs.log"
exit 79`
	)
	for name, tc := range map[string]struct{ script, label, detail string }{
		"by the watch":  {fmt.Sprintf(watch, "memory", "macos_memory_pressure_critical"), label, "the runaway watch stopped clang (process 1234567): The Mac was critically short of memory"},
		"for swapping":  {fmt.Sprintf(watch, "swap", "macos_swap_rapid_rise"), label, "GiB of memory to disk"},
		"by the hold":   {hold, label, "the heavy-job runner stopped make, because memory was critically short"},
		"for its disk":  {fmt.Sprintf(watch, "disk", "disk_write_60s_exceeded"), "FAIL ", "exit code 2"},
		"passed anyway": {strings.Replace(fmt.Sprintf(watch, "memory", "macos_memory_pressure_critical"), "exit 2", "exit 0", 1), "PASS ", "exit code 0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := newRepositoryTestFixture(t, tc.script)
			want := contract.ExitFailed
			if tc.label == "PASS " {
				want = contract.ExitDone
			}
			r := fx.run(t, "run", fx.folder, "--config", fx.profile, "--apply")
			if ExitCodeFor(r.err) != want || !strings.Contains(r.stdout, tc.label+"github.com/acme/widgets") || !strings.Contains(r.stdout, tc.detail) {
				t.Fatalf("exit %d, want %d with %q and %q:\n%s%s", ExitCodeFor(r.err), want, tc.label, tc.detail, r.stdout, r.stderr)
			}
			kept := fx.records(t)
			if len(kept) != 1 || (kept[0].Outcome == repotest.OutcomeNoMemory) != (tc.label == label) || (tc.label == label && kept[0].Counts) {
				t.Fatalf("kept: %+v", kept)
			}
		})
	}
}

func TestRepositoryTestRefusals(t *testing.T) {
	t.Parallel()
	fx := newRepositoryTestFixture(t, "true")
	root := *fx
	root.uid = 0
	broken := filepath.Join(filepath.Dir(fx.folder), "broken.toml")
	if err := os.WriteFile(broken, []byte("purpose = \"developer\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		fx   *repositoryTestFixture
		args []string
		want string
	}{
		{"no command", fx, []string{"run", fx.folder, "--apply"}, "[tooling.repository_tests]"},
		{"root", &root, []string{"run", fx.folder, "--config", fx.profile, "--apply"}, "not as root"},
		{"not a repository", fx, []string{"run", filepath.Dir(fx.folder), "--config", fx.profile, "--apply"}, "not a git repository"},
		{"not a machine profile", fx, []string{"run", fx.folder, "--config", broken, "--apply"}, "purpose"},
		{"limit without a unit", fx, []string{"run", fx.folder, "--config", fx.profile, "--time-limit", "90", "--apply"}, "for example 90m"},
		{"results with apply", fx, []string{"results", "--apply"}, "does not accept --apply"},
		{"no results wanted", fx, []string{"results", "--last", "0"}, "--last"},
	} {
		r := tc.fx.run(t, tc.args...)
		if ExitCodeFor(r.err) != contract.ExitRefused || !strings.Contains(r.stderr, tc.want) {
			t.Errorf("%s: exit = %d, stderr = %q; want a refusal with %q", tc.name, ExitCodeFor(r.err), r.stderr, tc.want)
		}
	}
	if records := fx.records(t); len(records) != 0 {
		t.Errorf("refused runs left %d results", len(records))
	}
}
