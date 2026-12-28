package cli

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/catalog"
	"github.com/sathyassn/agent-workstation-kit/internal/units/doctor"
	"github.com/sathyassn/agent-workstation-kit/internal/units/power"
)

// doctorLab are options for doctor on a made-up machine with nothing on it.
func doctorLab(t *testing.T, goos string) Options {
	t.Helper()
	release := "ubuntu-26.04"
	if goos == platform.Darwin {
		release = "macos-26"
	}
	home := t.TempDir()
	return Options{
		CrashCheck: doctor.CrashCheckOptions{OS: goos, Dir: t.TempDir()},
		SystemSupport: doctor.SupportOptions{
			Release: func(context.Context) (string, error) { return release, nil },
			Now:     func() time.Time { return time.Date(2027, time.January, 4, 0, 0, 0, 0, time.UTC) },
		},
		Getenv: func(key string) string {
			if key == homeEnv {
				return home
			}
			return ""
		},
		accountHome:     home,
		AgentPlacement:  &AgentPlacementHooks{Home: home},
		AgentSettingsOS: goos,
		geteuid:         func() int { return 501 },
	}
}

func doctorAnswer(t *testing.T, opts Options) (doctorDocument, string, contract.ExitCode) {
	t.Helper()
	r := executeWithOpts(t, opts, "doctor", "--json")
	var doc doctorDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("wskit doctor --json = %q, %v (%v)", r.stdout, err, r.err)
	}
	plain := executeWithOpts(t, opts, "doctor")
	if ExitCodeFor(plain.err) != ExitCodeFor(r.err) {
		t.Errorf("the text ends with %v and the JSON with %v", plain.err, r.err)
	}
	return doc, plain.stdout, ExitCodeFor(r.err)
}

func stateOf(t *testing.T, doc doctorDocument, id contract.UnitID) health.State {
	t.Helper()
	for _, p := range doc.Parts {
		if p.Unit == id {
			return p.State
		}
	}
	t.Fatalf("doctor does not name %s", id)
	return ""
}

func TestDoctorNamesEveryPartOfTheCatalog(t *testing.T) {
	t.Parallel()
	for _, goos := range []string{platform.Linux, platform.Darwin} {
		doc, _, code := doctorAnswer(t, doctorLab(t, goos))
		if code != contract.ExitDone || len(doc.Parts) != len(catalog.Entries())-1 {
			t.Errorf("%s: a new machine = %d with %d parts: %+v", goos, code, len(doc.Parts), doc.Health)
		}
		if goos == platform.Linux && stateOf(t, doc, contract.UnitPower) != health.NotAvailable {
			t.Errorf("power on Ubuntu = %s", stateOf(t, doc, contract.UnitPower))
		}
		if got := stateOf(t, doc, contract.UnitShell); got != health.NotApplied {
			t.Errorf("%s: shell on a new machine = %s", goos, got)
		}
	}
}

// The same machine gives the person and the administrator their own answers, and
// doctor changes nothing for either.
func TestDoctorAsksTheConnectedParts(t *testing.T) {
	t.Parallel()
	lab := newSearchLab(t)
	opts := doctorLab(t, platform.Darwin)
	opts.MachineParts = lab.parts.Parts
	lab.want(t, contract.ExitPersonMustAct, "", lab.approved(t)...)
	before, lists := lab.machine(t), lab.search.Lists()

	doc, text, code := doctorAnswer(t, opts)
	if code != contract.ExitPersonMustAct || stateOf(t, doc, contract.UnitBaseline) != health.InPlace ||
		stateOf(t, doc, contract.UnitIndexing) != health.WaitsForPerson || !strings.Contains(text, "System Settings") {
		t.Errorf("with an open step doctor = %d:\n%s", code, text)
	}
	lab.person(true)
	if doc, text, code = doctorAnswer(t, opts); code != contract.ExitDone || stateOf(t, doc, contract.UnitIndexing) != health.InPlace {
		t.Errorf("after the step doctor = %d:\n%s", code, text)
	}

	// In the middle of the undo the folder is out of the list again. Then the undo
	// comes before the step that would add it.
	applied := lab.machine(t)
	phrase := lab.preview(t, searchUnit, "revert").ApprovalPhrase
	lab.person(false)
	_, text, _ = doctorAnswer(t, opts)
	undo, add := strings.Index(text, "If you began the undo of this part, finish that first"), strings.Index(text, "Click +, and add")
	next := strings.Index(text, "Next: Finish an undo that you began: `"+rootCommand(contract.UnitIndexing, contract.VerbRevert)+"`")
	if undo < 0 || add < undo || next < 0 {
		t.Errorf("in the middle of the undo doctor says:\n%s", text)
	}
	lab.want(t, contract.ExitDone, "indexing is undone.", searchUnit, "revert", "--apply", "--approve-plan", phrase)
	if doc, text, code = doctorAnswer(t, opts); code != contract.ExitDone || stateOf(t, doc, contract.UnitIndexing) != health.NotApplied {
		t.Errorf("after the undo doctor = %d:\n%s", code, text)
	}
	lab.want(t, contract.ExitPersonMustAct, "", lab.approved(t)...)
	lab.person(true)
	assertMachine(t, "after another apply", lab.machine(t), applied)

	lab.search.Change(func(s *platformtest.SearchState) { s.NotRoot = true })
	doc, text, code = doctorAnswer(t, opts)
	if code != contract.ExitPersonMustAct || stateOf(t, doc, contract.UnitIndexing) != health.NeedsAdministrator ||
		!strings.Contains(text, "Only the administrator account can check these parts: indexing.\n  Next: Check as administrator: `sudo "+stagedExecutable+" doctor`") {
		t.Errorf("without an administrator doctor = %d:\n%s", code, text)
	}
	lab.search.Change(func(s *platformtest.SearchState) { s.NotRoot, s.Lists = false, lists })

	opts.geteuid = func() int { return 0 }
	if doc, text, _ = doctorAnswer(t, opts); stateOf(t, doc, contract.UnitShell) != health.NeedsOtherAccount ||
		!strings.Contains(text, "Only the account of the part can check these parts:") {
		t.Errorf("as administrator doctor says:\n%s", text)
	}

	if err := os.WriteFile(filepath.Join(lab.root, labReceiptPath), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, text, code = doctorAnswer(t, opts)
	if code != contract.ExitDriftFound || stateOf(t, doc, contract.UnitBaseline) != health.Changed ||
		!strings.Contains(text, rootCommand(contract.UnitBaseline, contract.VerbStatus)) {
		t.Errorf("with a changed baseline doctor = %d:\n%s", code, text)
	}
	after := lab.machine(t)
	delete(before, labReceiptPath)
	delete(after, labReceiptPath)
	if !maps.Equal(after, before) {
		t.Errorf("doctor changed the machine: %v, before %v", after, before)
	}
}

// The parts of an account call themselves not applied when something differs, so
// doctor must tell a change by somebody from a part that is not there.
func TestDoctorTellsAChangeFromAPartThatIsNotThere(t *testing.T) {
	h := newRecoveryHome(t)
	lab := doctorLab(t, platform.Linux)
	is := func(id contract.UnitID, want health.State) {
		t.Helper()
		opts := h.options(platform.ProcessIdentity{})
		opts.CrashCheck, opts.SystemSupport, opts.geteuid = lab.CrashCheck, lab.SystemSupport, lab.geteuid
		h.unchanged(t, func() {
			if doc, text, _ := doctorAnswer(t, opts); stateOf(t, doc, id) != want {
				t.Errorf("%s is %s, want %s:\n%s", id, stateOf(t, doc, id), want, text)
			}
		})
	}
	for _, part := range []struct {
		id    contract.UnitID
		apply []string
		file  string
	}{
		{contract.UnitShell, applyShell, ".zshrc"},
		{contract.UnitAgentPlacement, []string{"agent-placement", "apply", "--apply"}, wrapperFile},
	} {
		is(part.id, health.NotApplied)
		h.ok(t, part.apply...)
		is(part.id, health.InPlace)
		kept := h.read(t, part.file)
		h.write(t, part.file, "# written by a person\n")
		is(part.id, health.Changed)
		h.write(t, part.file, kept)
		is(part.id, health.InPlace)
	}
}

func TestDoctorAsksPower(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	runner := platformtest.NewPowerRunner(platformtest.PowerState{Sleep: "0", Restart: "1"})
	unit := power.New(power.Options{Provider: &darwin.PowerProvider{Runner: runner}, Root: root})
	record := filepath.Join(root, power.DefaultStateDir, power.RecordFilename)
	ask := func() health.Report {
		return health.Ask(t.Context(), machineHealth(contract.UnitPower, RootPart{New: func() (engine.RootUnit, error) { return unit, nil }}))
	}
	if got := ask(); got.State != health.NotApplied {
		t.Errorf("power before the apply = %+v", got)
	}
	d, err := unit.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	writeLabFile(t, record, `{"version":1,"values":{"`+string(d.OwnedStateKeys[0])+`":{"earlier":"10","set":"0"}}}`)
	if got := ask(); got.State != health.InPlace {
		t.Errorf("power = %+v, want in place", got)
	}
	if err := os.Chmod(filepath.Dir(record), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(record), 0o700) }) //nolint:gosec // the test folder must be removable again
	if got := ask(); os.Geteuid() != 0 && got.State != health.NeedsAdministrator {
		t.Errorf("power without an administrator = %+v", got)
	}

	broken := machineHealth(contract.UnitPower, RootPart{New: func() (engine.RootUnit, error) { return nil, errors.New("no tool") }})
	if got := health.Ask(t.Context(), broken); got.State != health.Unknown || got.Unit != contract.UnitPower {
		t.Errorf("a part that cannot be set up = %+v", got)
	}
	if len(runner.Writes()) != 0 {
		t.Errorf("the check changed the power settings: %v", runner.Writes())
	}
}
