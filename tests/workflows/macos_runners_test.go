package workflows

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// jobBody returns the lines of one job, without blank and comment lines.
func jobBody(t *testing.T, filename, jobID string) string {
	t.Helper()
	jobs := workflowSection(t, filename, "jobs")
	headers := jobHeader.FindAllStringSubmatchIndex(jobs, -1)
	for i, header := range headers {
		if jobs[header[2]:header[3]] != jobID {
			continue
		}
		end := len(jobs)
		if i+1 < len(headers) {
			end = headers[i+1][0]
		}
		return jobs[header[1]:end]
	}
	t.Fatalf("%s: no job %q", filename, jobID)
	return ""
}

// TestConcurrencyKeepsMainRuns checks every workflow with a macOS job: one
// group per pull request, and one group per run for everything else, so
// nothing cancels or replaces a push to main.
func TestConcurrencyKeepsMainRuns(t *testing.T) {
	want := func(event, cancel string) string {
		return "  group: ${{ github.event_name == '" + event + "' && " +
			"format('{0}-pr-{1}', github.workflow, github.event.pull_request.number) || " +
			"format('{0}-run-{1}', github.workflow, github.run_id) }}\n" +
			"  cancel-in-progress: ${{ github.event_name " + cancel + " }}"
	}
	expected := map[string]string{
		"ci.yml":          want("pull_request", "!= 'push'"),
		"go.yml":          want("pull_request", "!= 'push'"),
		"public-scan.yml": want("pull_request_target", "== 'pull_request_target'"),
	}
	paths, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.y*ml"))
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, path := range paths {
		data, err := os.ReadFile(path) //nolint:gosec // workflow path from the repository
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "macos-") {
			continue
		}
		filename := filepath.Base(path)
		wanted, ok := expected[filename]
		if !ok {
			t.Errorf("%s uses a macOS runner but has no expected concurrency group", filename)
			continue
		}
		checked++
		if got := workflowSection(t, filename, "concurrency"); got != wanted {
			t.Errorf("%s: concurrency =\n%s\nwant\n%s", filename, got, wanted)
		}
	}
	if checked != len(expected) {
		t.Errorf("checked %d workflows, want %d", checked, len(expected))
	}
}

// TestOptionalMacOSJobsFollowScope checks which jobs may drop macOS on a pull
// request, and that a skipped or failed macos-scope still runs them in full.
func TestOptionalMacOSJobsFollowScope(t *testing.T) {
	for jobID, scope := range map[string]string{
		"go-check":        "",
		"fault-injection": "fault_injection",
		"root-staging":    "root_staging",
	} {
		j := parseJob(t, "go.yml", jobID, jobBody(t, "go.yml", jobID))
		if j.scope != scope {
			t.Errorf("%s: scope = %q, want %q", jobID, j.scope, scope)
		}
		needs, condition := "", ""
		if scope != "" {
			needs, condition = "macos-scope", "${{ !cancelled() }}"
		}
		if j.keys["needs"] != needs || j.keys["if"] != condition {
			t.Errorf("%s: needs = %q, if = %q, want %q and %q", jobID, j.keys["needs"], j.keys["if"], needs, condition)
		}
	}

	body := jobBody(t, "go.yml", "macos-scope")
	j := parseJob(t, "go.yml", "macos-scope", body)
	if got := j.keys["if"]; got != "github.event_name == 'pull_request'" {
		t.Errorf("macos-scope: if = %q, want pull requests only", got)
	}
	for _, output := range []string{"fault_injection", "root_staging"} {
		line := "      " + output + ": ${{ steps.scope.outputs." + output + " }}\n"
		if !strings.Contains(body, line) {
			t.Errorf("macos-scope: missing output line %q", line)
		}
	}

	// The required macOS check never depends on the scope.
	lock := parseJob(t, "ci.yml", "macos-host-lock", jobBody(t, "ci.yml", "macos-host-lock"))
	if lock.keys["runs-on"] != "macos-latest" || lock.keys["if"] != "" || lock.keys["needs"] != "" {
		t.Errorf("macos-host-lock must run on macOS for every event, got %v", lock.keys)
	}
}

// scopeScript returns the script of the macos-scope step.
func scopeScript(t *testing.T) string {
	t.Helper()
	_, script, ok := strings.Cut(jobBody(t, "go.yml", "macos-scope"), "        run: |\n")
	if !ok {
		t.Fatal("macos-scope has no run block")
	}
	return script
}

// TestMacOSScopeScript runs the workflow's own script on a merge commit, as a
// pull request run sees it.
func TestMacOSScopeScript(t *testing.T) {
	script := scopeScript(t)
	const both = "fault_injection=true\nroot_staging=true\n"
	const neither = "fault_injection=false\nroot_staging=false\n"
	for name, tc := range map[string]struct {
		changed string
		noBase  bool
		want    string
	}{
		"docs only":           {changed: "docs/guide.md", want: neither},
		"another unit":        {changed: "internal/units/vpn/unit.go", want: neither},
		"engine":              {changed: "internal/engine/engine.go", want: both},
		"platform":            {changed: "internal/platform/darwin/job.go", want: both},
		"dependencies":        {changed: "go.sum", want: both},
		"this workflow":       {changed: ".github/workflows/go.yml", want: both},
		"lint configuration":  {changed: ".golangci.yml", want: "fault_injection=true\nroot_staging=false\n"},
		"root admission":      {changed: "internal/cli/root_admission.go", want: "fault_injection=false\nroot_staging=true\n"},
		"event schema":        {changed: "schema/json/event.schema.json", want: "fault_injection=true\nroot_staging=false\n"},
		"version":             {changed: "internal/version/version.go", want: "fault_injection=false\nroot_staging=true\n"},
		"git error keeps all": {changed: "docs/guide.md", noBase: true, want: both},
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			output := filepath.Join(t.TempDir(), "output")
			run := func(command string, args ...string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), command, args...) //nolint:gosec // fixed test commands
				cmd.Dir = repo
				cmd.Env = []string{
					"PATH=" + os.Getenv("PATH"), "HOME=" + repo, "GITHUB_OUTPUT=" + output,
					"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
					"GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
					"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid",
				}
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s %q: %v\n%s", command, args, err, out)
				}
				t.Logf("%s: %s", command, out)
			}
			commit := func(path string) {
				t.Helper()
				full := filepath.Join(repo, path)
				if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte(path+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				run("git", "add", "--", path)
				run("git", "commit", "--quiet", "--message", "change "+path)
			}
			run("git", "init", "--quiet", "--initial-branch=base")
			commit("README.md")
			if !tc.noBase {
				run("git", "checkout", "--quiet", "-b", "change")
				commit(tc.changed)
				run("git", "checkout", "--quiet", "base")
				// A change that only the base has must not count.
				commit("internal/engine/base_only.go")
				run("git", "merge", "--quiet", "--no-ff", "--no-edit", "change")
			}
			run("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
			got, err := os.ReadFile(output) //nolint:gosec // path in the test's own folder
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("outputs =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}
