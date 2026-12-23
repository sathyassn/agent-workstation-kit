package workflows

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// nightOnly is the condition of every long job: it runs at night and by hand,
// not on a pull request or a push.
const nightOnly = "github.event_name == 'schedule' || github.event_name == 'workflow_dispatch'"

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

// TestLongJobsRunOnlyAtNight lists every job of the three workflows, so a new
// job must be placed here, and checks which ones a pull request or a push runs.
func TestLongJobsRunOnlyAtNight(t *testing.T) {
	const always = ""
	for filename, conditions := range map[string]map[string]string{
		"ci.yml": {
			"repository-validation": always,
			"secret-scan":           always,
			"linux-public-scan":     always,
			"macos-host-lock":       nightOnly,
			"macos-public-scan":     nightOnly,
		},
		"go.yml": {
			"go-short":        always,
			"go-check":        nightOnly,
			"fault-injection": nightOnly,
			"root-staging":    nightOnly,
		},
		"public-scan.yml": {
			"scan-linux": always,
			"scan-macos": nightOnly,
			"result":     "always()",
		},
	} {
		headers := jobHeader.FindAllStringSubmatch(workflowSection(t, filename, "jobs")+"\n", -1)
		if len(headers) != len(conditions) {
			t.Errorf("%s: found %d jobs, want %d", filename, len(headers), len(conditions))
		}
		for _, header := range headers {
			jobID := header[1]
			want, known := conditions[jobID]
			if !known {
				t.Errorf("%s: job %s is not placed in this test", filename, jobID)
				continue
			}
			j := parseJob(t, filename, jobID, jobBody(t, filename, jobID))
			if got := j.keys["if"]; got != want {
				t.Errorf("%s: job %s: if = %q, want %q", filename, jobID, got, want)
			}
			onMac := slices.Contains(j.os, "macos-latest") || strings.HasPrefix(j.keys["runs-on"], "macos-")
			if onMac && want != nightOnly {
				t.Errorf("%s: job %s uses a macOS runner on a pull request", filename, jobID)
			}
		}
	}

	// The required check keeps its name: the job ID, with no name of its own.
	lock := parseJob(t, "ci.yml", "macos-host-lock", jobBody(t, "ci.yml", "macos-host-lock"))
	if _, named := lock.keys["name"]; named || lock.keys["runs-on"] != "macos-latest" || lock.keys["needs"] != "" {
		t.Errorf("macos-host-lock must keep its name and its macOS runner, got %v", lock.keys)
	}
}
