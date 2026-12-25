package workflows

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	// nightAndByHand is the condition of every long job: it does not run on a
	// pull request or a push.
	nightAndByHand = "github.event_name == 'schedule' || github.event_name == 'workflow_dispatch'"
	// byHand is the condition of every job that runs on macOS alone.
	byHand = "github.event_name == 'workflow_dispatch'"
	// macReport is the condition of the job that says what became of the Mac
	// jobs. It also runs when one of them failed or was cancelled.
	macReport    = "always() && (" + nightAndByHand + ")"
	macReportJob = "mac-checks"
)

var (
	runsOnLine = regexp.MustCompile(`^    runs-on: (?:ubuntu-24\.04|macos-latest|\$\{\{ matrix\.os \}\})$`)
	macCheck   = regexp.MustCompile(`(?m)^            (.+?) \| .+$`)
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

// TestLongJobsRunOnlyAtNight lists every job of the three workflows, so a new
// job must be placed here, and checks which ones a pull request, a push or the
// clock runs.
func TestLongJobsRunOnlyAtNight(t *testing.T) {
	const always = ""
	for filename, conditions := range map[string]map[string]string{
		"ci.yml": {
			"repository-validation": always,
			"secret-scan":           always,
			"linux-public-scan":     always,
			"macos-host-lock":       byHand,
			"macos-public-scan":     byHand,
			macReportJob:            macReport,
		},
		"go.yml": {
			"go-short":        always,
			"go-check":        nightAndByHand,
			"fault-injection": nightAndByHand,
			"root-staging":    nightAndByHand,
			macReportJob:      macReport,
		},
		"public-scan.yml": {
			"scan-linux": always,
			"scan-macos": byHand,
			"result":     "always()",
			macReportJob: macReport,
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
		}
	}

	// The required check keeps its name: the job ID, with no name of its own.
	lock := parseJob(t, "ci.yml", "macos-host-lock", jobBody(t, "ci.yml", "macos-host-lock"))
	if _, named := lock.keys["name"]; named || lock.keys["runs-on"] != "macos-latest" || lock.keys["needs"] != "" {
		t.Errorf("macos-host-lock must keep its name and its macOS runner, got %v", lock.keys)
	}
}

// TestMacJobsStartOnlyByHand reads every workflow. GitHub often has no free
// Mac, so a Mac job starts only by hand, and the job mac-checks of the same
// file names each one in the summary of a night run and a manual run. What that
// job says is tested in tests/test_report_mac_checks.py.
func TestMacJobsStartOnlyByHand(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.y*ml"))
	if err != nil {
		t.Fatal(err)
	}
	withMac := 0
	for _, path := range paths {
		filename := filepath.Base(path)
		jobs := workflowSection(t, filename, "jobs")
		for _, line := range strings.Split(jobs, "\n") {
			// A runner in another spelling, or a job from another file, could
			// be a Mac that this test does not see.
			if strings.Contains(line, "runs-on") && !runsOnLine.MatchString(line) {
				t.Errorf("%s: unsupported runner line %q", filename, line)
			}
			if strings.HasPrefix(line, "    uses:") {
				t.Errorf("%s: a job from another workflow file is not supported: %q", filename, line)
			}
		}
		if !strings.Contains(jobs, "macos-") {
			continue
		}
		withMac++
		// GitHub would show a Mac job that ran and failed as a success.
		if strings.Contains(jobs, "continue-on-error") {
			t.Errorf("%s: continue-on-error can hide a failed Mac job", filename)
		}

		var ids, names []string
		for _, header := range jobHeader.FindAllStringSubmatch(jobs, -1) {
			jobID := header[1]
			j := parseJob(t, filename, jobID, jobBody(t, filename, jobID))
			onMac := j.keys["runs-on"] == "macos-latest"
			if !onMac && !slices.Contains(j.os, "macos-latest") {
				continue
			}
			if j.keys["if"] != byHand && (onMac || !j.macByHand) {
				t.Errorf("%s: Mac job %s can start without a person: if = %q", filename, jobID, j.keys["if"])
			}
			name := jobID
			if named, ok := j.keys["name"]; ok {
				name = strings.ReplaceAll(named, "${{ matrix.os }}", "macos-latest")
			}
			ids = append(ids, jobID)
			names = append(names, name)
		}

		body := jobBody(t, filename, macReportJob)
		report := parseJob(t, filename, macReportJob, body)
		if report.keys["if"] != macReport || report.keys["runs-on"] != "ubuntu-24.04" {
			t.Errorf("%s: %s must run on Linux in every night run and manual run, got %v", filename, macReportJob, report.keys)
		}
		if want := "[" + strings.Join(ids, ", ") + "]"; report.keys["needs"] != want {
			t.Errorf("%s: %s needs %s, want every Mac job: %s", filename, macReportJob, report.keys["needs"], want)
		}
		if !strings.Contains(body, "\n          python3 -I -B tests/report_mac_checks.py \"$jobs\" | tee -a \"$GITHUB_STEP_SUMMARY\"") {
			t.Errorf("%s: %s does not write its report to the summary", filename, macReportJob)
		}
		var reported []string
		for _, line := range macCheck.FindAllStringSubmatch(body, -1) {
			reported = append(reported, line[1])
		}
		if !slices.Equal(reported, names) {
			t.Errorf("%s: %s reports %q, want every Mac job: %q", filename, macReportJob, reported, names)
		}
	}
	if withMac != 3 {
		t.Errorf("found %d workflows with a Mac job, want 3", withMac)
	}
}
