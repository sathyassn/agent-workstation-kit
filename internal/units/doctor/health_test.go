package doctor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing/searchprivacy"
)

const administrator, otherAccount = "sudo wskit doctor", "wskit doctor"

var healthOptions = doctor.HealthOptions{
	Command:       func(id contract.UnitID, v contract.Verb) string { return "wskit " + id.String() + " " + v.String() },
	Administrator: administrator, OtherAccount: otherAccount,
}

// fake is a part with fixed answers.
type fake struct {
	id     contract.UnitID
	status contract.Status
	err    error
	checks []contract.CheckResult
	step   string
	wait   string
}

func (f fake) ID() contract.UnitID                             { return f.id }
func (f fake) Status(context.Context) (contract.Status, error) { return f.status, f.err }
func (f fake) PersonStep(context.Context) (string, error)      { return f.step, nil }
func (f fake) WaitsForCheck(context.Context) (string, error)   { return f.wait, nil }
func (f fake) VerifyCurrent(context.Context) (contract.Result, error) {
	return contract.Result{Checks: f.checks}, nil
}

func readParts(t *testing.T, parts ...health.Part) doctor.Health {
	t.Helper()
	h, err := doctor.ReadHealth(t.Context(), nil, parts, healthOptions)
	if err != nil {
		t.Fatalf("ReadHealth: %v", err)
	}
	return h
}

func TestEveryStateHasAnOutcomeAndAWayToGoOn(t *testing.T) {
	t.Parallel()
	const id = contract.UnitShell
	applied := contract.Status{Applied: true}
	command := func(verbs ...string) []string {
		out := []string{}
		for _, v := range verbs {
			out = append(out, "wskit shell "+v)
		}
		return out
	}
	seen := map[health.State]bool{}
	for name, tc := range map[string]struct {
		part     health.Part
		state    health.State
		outcome  doctor.HealthOutcome
		exit     contract.ExitCode
		commands []string
	}{
		"in place":    {fake{id: id, status: applied}, health.InPlace, doctor.HealthOK, contract.ExitDone, command()},
		"not applied": {fake{id: id}, health.NotApplied, doctor.HealthOK, contract.ExitDone, command("plan")},
		"missing":     {health.Missing(id, "only for a Mac"), health.NotAvailable, doctor.HealthOK, contract.ExitDone, command()},
		"open step":   {fake{id: id, status: applied, step: "Add it."}, health.WaitsForPerson, doctor.HealthPersonNeeded, contract.ExitPersonMustAct, command("revert", "verify")},
		"after an undo": {
			fake{id: id, status: applied, wait: "Check it first."},
			health.WaitsForCheck, doctor.HealthPersonNeeded, contract.ExitPersonMustAct, command("verify"),
		},
		"changed": {
			fake{id: id, status: contract.Status{Applied: true, Drift: []string{"line 3 is different"}}},
			health.Changed, doctor.HealthDrifted, contract.ExitDriftFound, command("status", "apply", "revert"),
		},
		"failing": {
			fake{id: id, status: applied, checks: []contract.CheckResult{{Name: "service", Detail: "is off"}}},
			health.Failing, doctor.HealthProblem, contract.ExitFailed, command("verify", "apply"),
		},
		"administrator": {fake{id: id, err: managed.ErrNeedsAdministrator}, health.NeedsAdministrator, doctor.HealthPersonNeeded, contract.ExitPersonMustAct, []string{administrator}},
		"other account": {fake{id: id, err: health.ErrNeedsOtherAccount}, health.NeedsOtherAccount, doctor.HealthPersonNeeded, contract.ExitPersonMustAct, []string{otherAccount}},
		"broken":        {fake{id: id, err: errors.New("the record is damaged")}, health.Unknown, doctor.HealthProblem, contract.ExitFailed, command("status")},
	} {
		h := readParts(t, tc.part)
		got := h.Parts[0]
		seen[got.State] = true
		if got.State != tc.state || h.Outcome != tc.outcome || h.Outcome.ExitCode() != tc.exit {
			t.Errorf("%s: state %s, outcome %s, exit %d; want %s, %s, %d", name, got.State, h.Outcome, h.Outcome.ExitCode(), tc.state, tc.outcome, tc.exit)
		}
		if !slices.Equal(got.Commands, tc.commands) {
			t.Errorf("%s: commands = %q, want %q", name, got.Commands, tc.commands)
		}
		for _, c := range tc.commands {
			if !strings.Contains(got.Next, "`"+c+"`") {
				t.Errorf("%s: the next step %q does not name %s", name, got.Next, c)
			}
		}
		if !strings.Contains(h.Text(), id.String()) {
			t.Errorf("%s: the text does not name the part:\n%s", name, h.Text())
		}
	}
	for _, state := range health.AllStates() {
		if !seen[state] {
			t.Errorf("no case for the state %s", state)
		}
	}
}

func TestHealthEndsWhenThePersonStopsIt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := doctor.ReadHealth(ctx, nil, []health.Part{fake{id: contract.UnitShell}}, healthOptions); !errors.Is(err, context.Canceled) {
		t.Errorf("ReadHealth = %v, want context.Canceled", err)
	}
}

func TestHealthNamesOnlyCommandsThatExist(t *testing.T) {
	t.Parallel()
	opts := doctor.HealthOptions{Command: func(id contract.UnitID, v contract.Verb) string {
		if v != contract.VerbRevert {
			return ""
		}
		return "wskit " + id.String() + " revert"
	}}
	changed := fake{id: contract.UnitShell, status: contract.Status{Applied: true, Drift: []string{"a"}}}
	h, err := doctor.ReadHealth(t.Context(), nil, []health.Part{changed}, opts)
	if err != nil || h.Parts[0].Next != "Take the part back: `wskit shell revert`. To keep the change, do nothing." {
		t.Errorf("next = %+v, %v", h.Parts, err)
	}
}

func TestHealthMasksSecretsAndKeepsLines(t *testing.T) {
	t.Parallel()
	// Made up, and in two parts, so that no scanner takes it for a real one.
	const secret, phrase = "glpat-" + "abcdefghij0123456789", "correct horse"
	const escape, folder = "\x1b]0;title\a\u009b31m\u202e", "/srv/two  blanks"
	checks := []doctor.Check{{Name: "x", Read: func(context.Context) (doctor.CheckHealth, error) {
		return doctor.CheckHealth{}, errors.New("line 2: password = '" + phrase + "'" + escape)
	}}}
	h, err := doctor.ReadHealth(t.Context(), checks, []health.Part{
		fake{id: contract.UnitShell, status: contract.Status{Applied: true, Drift: []string{"export A=" + secret + "\nNOT APPLIED  baseline"}}},
		fake{id: contract.UnitMCP, err: errors.New("cannot parse " + secret + escape + `"password": "` + phrase + `"`)},
		fake{id: contract.UnitIndexing, status: contract.Status{Applied: true}, step: "Add " + folder + "."},
	}, healthOptions)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	for form, text := range map[string]string{"JSON": string(raw), "text": h.Text()} {
		if strings.Contains(text, secret) || strings.Contains(text, phrase) {
			t.Errorf("the %s form shows a secret: %s", form, text)
		}
		if strings.ContainsAny(text, "\x1b\a\u009b\u202e") || strings.Contains(text, `\u00`) {
			t.Errorf("the %s form has a control character: %q", form, text)
		}
		if !strings.Contains(text, folder) {
			t.Errorf("the %s form changes the name of a folder: %s", form, text)
		}
	}
	if strings.Contains(h.Text(), "\nNOT APPLIED") {
		t.Errorf("a difference made its own line:\n%s", h.Text())
	}
}

func TestHealthTextAndJSON(t *testing.T) {
	t.Parallel()
	checks := []doctor.Check{doctor.SystemSupportCheck(supportAt("ubuntu-24.04", 2029, time.March, 1))}
	h, err := doctor.ReadHealth(t.Context(), checks, []health.Part{
		fake{id: contract.UnitBaseline, status: contract.Status{Applied: true}},
		fake{id: contract.UnitShell, status: contract.Status{Applied: true, Drift: []string{"the block has another text"}}},
		fake{id: contract.UnitWorkspace},
		health.Missing(contract.UnitPower, "only for a Mac"),
	}, healthOptions)
	if err != nil {
		t.Fatal(err)
	}
	const want = "Health of this machine: 1 part was changed, 1 hint.\n" +
		"\nHINT  doctor.system_support\n  the vendor support of ubuntu-24.04 ends in 2029-05, in 61 days\n  Next: Plan the move to a newer release.\n" +
		"\nCHANGED  shell\n  - the block has another text\n  Next: See the difference: `wskit shell status`; or set it again: `wskit shell apply`; or take the part back: `wskit shell revert`. To keep the change, do nothing.\n" +
		"\nIN PLACE  baseline\nNOT APPLIED  workspace\nNOT AVAILABLE HERE  power\n"
	if got := h.Text(); got != want {
		t.Errorf("Text =\n%s\nwant\n%s", got, want)
	}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		SchemaVersion int    `json:"schema_version"`
		Outcome       string `json:"outcome"`
		Parts         []struct {
			Unit, State string
			Findings    []string
			Commands    []string
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != 3 || doc.Outcome != "drifted" || len(doc.Parts) != 4 || doc.Parts[1].State != "changed" ||
		doc.Parts[0].Findings == nil || doc.Parts[3].Commands == nil {
		t.Errorf("JSON = %s", raw)
	}
}

// A person without administrator rights must see which parts nobody checked.
func TestHealthNamesThePartsOnlyTheAdministratorCanCheck(t *testing.T) {
	t.Parallel()
	h := readParts(t,
		fake{id: contract.UnitBaseline, err: fmt.Errorf("status: %w", fs.ErrPermission)},
		fake{id: contract.UnitShell, status: contract.Status{Applied: true}},
		fake{id: contract.UnitPower, err: managed.ErrNeedsAdministrator},
		fake{id: contract.UnitWorkspace, err: health.ErrNeedsOtherAccount},
	)
	const want = "Health of this machine: 3 parts could not be checked from this account.\n" +
		"\nOnly the administrator account can check these parts: baseline, power.\n" +
		"  Next: Check as administrator: `sudo wskit doctor`.\n" +
		"\nOnly the account of the part can check these parts: workspace.\n" +
		"  Next: Check as that account: `wskit doctor`.\n" +
		"\nIN PLACE  shell\n"
	if got := h.Text(); got != want {
		t.Errorf("Text =\n%s\nwant\n%s", got, want)
	}
	if h.Outcome.ExitCode() != contract.ExitPersonMustAct {
		t.Errorf("exit code = %d, want %d", h.Outcome.ExitCode(), contract.ExitPersonMustAct)
	}
}

func TestHealthHeadline(t *testing.T) {
	t.Parallel()
	if got := readParts(t).Text(); !strings.HasPrefix(got, "The kit has not set a part") {
		t.Errorf("text without a part = %q", got)
	}
	h := readParts(t, fake{id: contract.UnitShell, status: contract.Status{Applied: true}})
	if got := h.Text(); !strings.HasPrefix(got, "This machine is as the kit left it.") {
		t.Errorf("text with one good part = %q", got)
	}
}

// The end of support that comes near asks for nothing now, so the words, the
// JSON and the exit code all say that the machine is good.
func TestAHintIsNoProblem(t *testing.T) {
	t.Parallel()
	checks := []doctor.Check{doctor.SystemSupportCheck(supportAt("ubuntu-24.04", 2029, time.March, 1))}
	h, err := doctor.ReadHealth(t.Context(), checks, []health.Part{fake{id: contract.UnitShell, status: contract.Status{Applied: true}}}, healthOptions)
	if err != nil {
		t.Fatal(err)
	}
	if h.Outcome != doctor.HealthOK || h.Outcome.ExitCode() != contract.ExitDone {
		t.Errorf("outcome = %s", h.Outcome)
	}
	if got := h.Text(); !strings.HasPrefix(got, "Health of this machine: good, 1 hint.\n") || strings.Contains(got, "attention") {
		t.Errorf("text = %q", got)
	}
	want := []string{"doctor.system_support: the vendor support of ubuntu-24.04 ends in 2029-05, in 61 days. Plan the move to a newer release."}
	if !slices.Equal(h.Hints, want) {
		t.Errorf("hints = %q, want %q", h.Hints, want)
	}
}

func supportAt(release string, year int, month time.Month, day int) doctor.SupportOptions {
	return doctor.SupportOptions{
		Release: func(context.Context) (string, error) { return release, nil },
		Now:     func() time.Time { return time.Date(year, month, day, 0, 0, 0, 0, time.UTC) },
	}
}

func TestSystemSupport(t *testing.T) {
	t.Parallel()
	const u = "ubuntu-24.04" // its support ends in May 2029
	for name, tc := range map[string]struct {
		opts  doctor.SupportOptions
		state doctor.CheckState
	}{
		"91 days before":        {supportAt(u, 2029, time.January, 30), doctor.CheckOK},
		"90 days before":        {supportAt(u, 2029, time.January, 31), doctor.CheckWarns},
		"first day of the end":  {supportAt(u, 2029, time.May, 1), doctor.CheckWarns},
		"last day of the end":   {supportAt(u, 2029, time.May, 31), doctor.CheckWarns},
		"after the end":         {supportAt(u, 2029, time.June, 1), doctor.CheckFails},
		"Apple names no date":   {supportAt("macos-27", 2029, time.June, 1), doctor.CheckOK},
		"system not in the kit": {supportAt("ubuntu-22.04", 2027, time.January, 1), doctor.CheckFails},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, err := doctor.ReadHealth(t.Context(), []doctor.Check{doctor.SystemSupportCheck(tc.opts)}, nil, doctor.HealthOptions{})
			if err != nil || h.Checks[0].State != tc.state {
				t.Errorf("check = (%+v, %v), want %s", h.Checks, err, tc.state)
			}
			if needsStep := tc.state != doctor.CheckOK; needsStep != (h.Checks[0].Next != "") {
				t.Errorf("next = %q for the state %s", h.Checks[0].Next, tc.state)
			}
		})
	}
}

func TestChecksThatCannotBeRead(t *testing.T) {
	t.Parallel()
	broken := supportAt("ubuntu-24.04", 2027, time.January, 1)
	broken.Registry = []byte("schema_version = 9")
	badDate := supportAt("ubuntu-24.04", 2027, time.January, 1)
	badDate.Registry = []byte("schema_version = 1\n[[platform]]\nid = \"ubuntu-24.04\"\nos = \"linux\"\narchitectures = [\"amd64\"]\nsupport_ends = \"soon\"\nevidence = \"none\"\n")
	noRelease := doctor.SupportOptions{Release: func(context.Context) (string, error) { return "", errors.New("no answer") }}
	file := filepath.Join(t.TempDir(), "crash")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := doctor.ReadHealth(t.Context(), []doctor.Check{
		doctor.SystemSupportCheck(broken), doctor.SystemSupportCheck(badDate), doctor.SystemSupportCheck(noRelease),
		doctor.CrashReportsCheck(doctor.CrashCheckOptions{OS: "linux", Dir: file}),
	}, nil, doctor.HealthOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range h.Checks {
		if c.State != doctor.CheckNotKnown || c.Name == "" {
			t.Errorf("check = %+v, want not known", c)
		}
	}
	if h.Outcome != doctor.HealthProblem {
		t.Errorf("outcome = %s", h.Outcome)
	}

	h, err = doctor.ReadHealth(t.Context(), []doctor.Check{{Name: "x", Read: func(context.Context) (doctor.CheckHealth, error) {
		return doctor.CheckHealth{}, fs.ErrPermission
	}}}, nil, doctor.HealthOptions{})
	if err != nil || h.Checks[0].State != doctor.CheckNotReadable || h.Outcome != doctor.HealthPersonNeeded {
		t.Errorf("check without permission = (%+v, %v)", h, err)
	}
}

func TestCrashReportsInTheHealthCheck(t *testing.T) {
	t.Parallel()
	full := t.TempDir()
	if err := os.WriteFile(filepath.Join(full, "app.crash"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		opts  doctor.CrashCheckOptions
		state doctor.CheckState
	}{
		"none":         {doctor.CrashCheckOptions{OS: "linux", Dir: t.TempDir()}, doctor.CheckOK},
		"one":          {doctor.CrashCheckOptions{OS: "linux", Dir: full}, doctor.CheckFails},
		"not on a Mac": {doctor.CrashCheckOptions{OS: "darwin"}, doctor.CheckSkipped},
	} {
		h, err := doctor.ReadHealth(t.Context(), []doctor.Check{doctor.CrashReportsCheck(tc.opts)}, nil, doctor.HealthOptions{})
		if err != nil || h.Checks[0].State != tc.state {
			t.Errorf("%s: check = (%+v, %v), want %s", name, h.Checks, err, tc.state)
		}
	}
}

// TestHealthOfARealPartChangesNothing asks a finished part on a made-up Mac and
// compares every file and the list of the search before and after.
func TestHealthOfARealPartChangesNothing(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const disk, projects = "/Volumes/Work", "/Volumes/Work/code"
	for name, text := range map[string]string{
		projects + "/main.go": "package main\n",
		searchprivacy.DefaultStateDir + "/" + searchprivacy.RecordFilename: `{"version":1,"named":[{"path":"` + projects +
			`","folder":"` + projects + `"}],"folders":[{"path":"` + projects + `","volume":"` + disk + `","left_out_before":false}]}`,
	} {
		full := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	search := platformtest.NewSearchRunner(platformtest.SearchState{Lists: map[string][]string{disk: {projects}}})
	part := searchprivacy.New(searchprivacy.Options{
		Search: &darwin.SearchPrivacy{Runner: search}, Root: root,
		MountPoint: func(string) (string, error) { return disk, nil },
	})
	before, lists := tree(t, root), search.Lists()
	if h := readParts(t, part); h.Parts[0].State != health.InPlace {
		t.Errorf("part = %+v, want in place", h.Parts)
	}
	search.Change(func(s *platformtest.SearchState) { s.Lists[disk] = nil })
	if h := readParts(t, part); h.Parts[0].State != health.WaitsForPerson || !strings.Contains(h.Text(), searchprivacy.AddStep([]string{projects})) {
		t.Errorf("part with an open step = %+v", h.Parts)
	}
	search.Change(func(s *platformtest.SearchState) { s.Lists = lists })
	if after := tree(t, root); !reflect.DeepEqual(after, before) || !reflect.DeepEqual(search.Lists(), lists) {
		t.Errorf("the health check changed something: before %v, after %v", before, after)
	}
}

// The step must lead to the real folder, also when its name has a sign that nobody
// sees, such as the joiner inside an emoji.
func TestHealthNamesAFolderAsIndexingDoes(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const disk = "/Volumes/Work"
	for name, want := range map[string]string{
		"/dev\u200der":  `"/Volumes/Work/dev\u200der"`,
		"/soft\u00adly": `"/Volumes/Work/soft\u00adly"`,
		"/größe & 開発":   "/Volumes/Work/größe & 開発",
		"/end ":         `"/Volumes/Work/end "`,
	} {
		folder := disk + name
		record := filepath.Join(root, searchprivacy.DefaultStateDir, searchprivacy.RecordFilename)
		for _, dir := range []string{filepath.Join(root, folder), filepath.Dir(record)} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		text := `{"version":1,"named":[{"path":"` + folder + `","folder":"` + folder + `"}],"folders":[{"path":"` + folder + `","volume":"` + disk + `","left_out_before":false}]}`
		if err := os.WriteFile(record, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		part := searchprivacy.New(searchprivacy.Options{
			Search: &darwin.SearchPrivacy{Runner: platformtest.NewSearchRunner(platformtest.SearchState{})}, Root: root,
			MountPoint: func(string) (string, error) { return disk, nil },
		})
		step := searchprivacy.AddStep([]string{folder})
		if h := readParts(t, part); !strings.Contains(h.Text(), step) || !strings.Contains(step, "add: "+want+". ") {
			t.Errorf("doctor says\n%s\nindexing says %s, want %s named", h.Text(), step, want)
		}
		// Another part can name such a folder as it is.
		h := readParts(t, fake{id: contract.UnitShell, status: contract.Status{Applied: true, Drift: []string{folder}}})
		if got := h.Parts[0].Findings[0]; got != strings.Trim(want, `"`) && got != folder[:len(folder)-1] {
			t.Errorf("finding = %q, want the name without a lost sign", got)
		}
	}
}

// tree returns every file below root with its mode, its time and its bytes.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var data []byte
		if info.Mode().IsRegular() {
			if data, err = os.ReadFile(name); err != nil { //nolint:gosec // a file of this test
				return err
			}
		}
		out[name] = fmt.Sprint(info.Mode(), info.ModTime().UnixNano(), string(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
