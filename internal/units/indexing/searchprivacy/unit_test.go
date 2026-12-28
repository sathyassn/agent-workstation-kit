package searchprivacy_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin/darwintest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing/searchprivacy"
)

var _ engine.RootRevertUnit = (*searchprivacy.Unit)(nil)

const (
	testCommit = "test-fleet-commit"
	data       = darwin.DataVolume
	disk       = "/Volumes/Work"
	home       = "/Users/lab"
	projects   = home + "/projects"
	own        = home + "/private"
	diskCode   = disk + "/code"

	keepSentence = "If you want to keep it out of the search for another reason, leave it in the list."
)

// bench is a made-up Mac with a root engine. No test touches the real Mac.
type bench struct {
	base, root, export string
	runner             *platformtest.SearchRunner
	table              *platformtest.ProcessTable
	// disks are the connected disks besides the startup disk.
	disks []string
	// said are the texts that the engine showed to the person.
	said []string
}

// Deliver receives the events of the engine.
func (b *bench) Deliver(ev contract.Event) {
	if ev.Kind == contract.EventHandover || ev.Kind == contract.EventWarning {
		b.said = append(b.said, ev.Text)
	}
}

func newBench(t *testing.T, state platformtest.SearchState) *bench {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	b := &bench{
		base: base, root: filepath.Join(base, "root"),
		runner: platformtest.NewSearchRunner(state),
		table:  platformtest.NewProcessTable("boot-search"),
		export: enginetest.SeedPublicBaselineReceipt(t, base),
		disks:  []string{disk},
	}
	if err := os.MkdirAll(b.root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, folder := range []string{projects, own, diskCode} {
		if err := os.MkdirAll(filepath.Join(b.root, folder), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	return b
}

func (b *bench) unit() *searchprivacy.Unit {
	return searchprivacy.New(searchprivacy.Options{
		Search: &darwin.SearchPrivacy{Runner: b.runner},
		Root:   b.root,
		MountPoint: func(name string) (string, error) {
			for _, volume := range b.disks {
				if strings.HasPrefix(name, filepath.Join(b.root, volume)) {
					return volume, nil
				}
			}
			return data, nil
		},
	})
}

// open returns a unit and an engine as one new process would have them.
func (b *bench) open(t *testing.T) (*searchprivacy.Unit, *engine.Engine) {
	t.Helper()
	cont := platformtest.NewContainment(b.table)
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		darwintest.CheckJobFile(t, spec)
		res, err := b.runner.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil && res.Stdout != "" {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil && res.Stderr != "" {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode}, err
	})
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir: filepath.Join(b.base, "journal"), HostLock: filepath.Join(b.base, "host.lock"),
		Root: b.root, PublicExportDir: b.export, Scope: contract.ScopeRoot,
		Containment: cont,
		Inspector:   b.table.Inspector(b.table.Spawn()),
		Sink:        b,
	})
	if err != nil {
		t.Fatalf("NewRootEngine: %v", err)
	}
	return b.unit(), eng
}

func (b *bench) stage(t *testing.T, folders ...string) contract.Plan {
	t.Helper()
	u, eng := b.open(t)
	plan, err := eng.StageRootPlan(t.Context(), u, inputs(folders...), testCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	return plan
}

func (b *bench) applyPlan(t *testing.T, plan contract.Plan) error {
	t.Helper()
	u, eng := b.open(t)
	return eng.ApplyRootWithDrift(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest), engine.DriftReapply)
}

// apply stages in one process and applies in the next, as a person does. It
// ends as a hand-over exactly when the plan leaves a step to a person.
func (b *bench) apply(t *testing.T, folders ...string) {
	t.Helper()
	plan := b.stage(t, folders...)
	waits := plan.Outcome != nil && *plan.Outcome == contract.OutcomeDeferred
	if err := b.applyPlan(t, plan); waits != errors.Is(err, engine.ErrHandoverPending) || (!waits && err != nil) {
		t.Fatalf("apply = %v, and the plan leaves a step to a person: %t", err, waits)
	}
}

func (b *bench) stageUndo(t *testing.T) (contract.Plan, error) {
	t.Helper()
	u, eng := b.open(t)
	receipt, ok, err := eng.LatestVerifiedReceipt(contract.UnitIndexing)
	if err != nil || !ok {
		t.Fatalf("LatestVerifiedReceipt = (%t, %v)", ok, err)
	}
	return eng.StageRootRevert(t.Context(), u, receipt, testCommit)
}

func (b *bench) undoPlan(t *testing.T, plan contract.Plan) error {
	t.Helper()
	u, eng := b.open(t)
	return eng.RevertRoot(t.Context(), u, plan, engine.ApprovalPhrase(plan.Digest))
}

func (b *bench) undo(t *testing.T) error {
	t.Helper()
	plan, err := b.stageUndo(t)
	if err != nil {
		return err
	}
	return b.undoPlan(t, plan)
}

func (b *bench) record(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(b.root, searchprivacy.DefaultStateDir, searchprivacy.RecordFilename))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read the record: %v", err)
	}
	return string(raw)
}

// person adds or removes entries as a person does in System Settings.
func (b *bench) personAdds(volume, entry string) {
	b.runner.Change(func(s *platformtest.SearchState) { s.Lists[volume] = append(s.Lists[volume], entry) })
}

func (b *bench) personRemoves(entry string) {
	b.runner.Change(func(s *platformtest.SearchState) {
		s.Lists[data] = slices.DeleteFunc(slices.Clone(s.Lists[data]), func(e string) bool { return e == entry })
	})
}

func inputs(folders ...string) contract.Inputs {
	return contract.Inputs{
		Platform: contract.PlatformFacts{OS: searchprivacy.OSMacOS, Arch: "arm64", OSVersion: "27"},
		Config:   map[contract.ConfigKey]string{searchprivacy.KeyFolders: strings.Join(folders, ",")},
	}
}

func withOwnEntry() platformtest.SearchState {
	return platformtest.SearchState{Lists: map[string][]string{data: {own}}}
}

func drift(t *testing.T, b *bench) []string {
	t.Helper()
	st, err := b.unit().Status(t.Context())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	return st.Drift
}

func TestApplyAddVerifySecondApplyAndUndo(t *testing.T) {
	t.Parallel()
	b := newBench(t, withOwnEntry())
	before := b.runner.Lists()

	b.apply(t, projects)
	if !reflect.DeepEqual(b.runner.Lists(), before) {
		t.Fatal("apply changed the list")
	}
	if got := drift(t, b); len(got) != 1 {
		t.Fatalf("status before the person acts = %v, want the folder", got)
	}
	if res, _, err := b.unit().Check(t.Context(), inputs(projects)); err != nil || res.Outcome != contract.OutcomeFailed {
		t.Fatalf("verify before the person acts = (%+v, %v), want failed", res, err)
	}

	b.personAdds(data, projects)
	if res, _, err := b.unit().Check(t.Context(), inputs(projects)); err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("verify = (%+v, %v), want verified", res, err)
	}
	if got := drift(t, b); len(got) != 0 {
		t.Fatalf("status = %v, want nothing", got)
	}

	record := b.record(t)
	again := b.stage(t, projects)
	if again.Outcome != nil {
		t.Fatalf("the second plan ends as %s, want no outcome", *again.Outcome)
	}
	for _, ch := range again.Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("the second plan changes %+v", ch)
		}
	}
	if err := b.applyPlan(t, again); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if b.record(t) != record {
		t.Fatal("the second apply changed the record")
	}

	// The undo asks for the folder in the preview and again at the step.
	undo, err := b.stageUndo(t)
	if err != nil || len(undo.CannotUndo) != 1 || !strings.Contains(undo.CannotUndo[0], projects) || !strings.Contains(undo.CannotUndo[0], keepSentence) {
		t.Fatalf("preview of the undo = (%q, %v), want only %s named", undo.CannotUndo, err, projects)
	}
	b.said = nil
	if err := b.undoPlan(t, undo); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if len(b.said) != 1 || !strings.Contains(b.said[0], undo.CannotUndo[0]) {
		t.Fatalf("the undo says %q, want the question of the preview", b.said)
	}
	b.personRemoves(projects)
	if !reflect.DeepEqual(b.runner.Lists(), before) {
		t.Fatalf("the list after the undo = %v, before %v", b.runner.Lists(), before)
	}
	if b.record(t) != "" {
		t.Fatal("the record is still there after the undo")
	}
	if _, err := b.unit().PreviewUndo(t.Context()); !errors.Is(err, searchprivacy.ErrNothingToUndo) {
		t.Fatalf("PreviewUndo after the undo = %v", err)
	}
	b.apply(t, projects)
}

func TestUndoBeforeThePersonActed(t *testing.T) {
	t.Parallel()
	b := newBench(t, withOwnEntry())
	b.apply(t, projects)
	if err := b.undo(t); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if b.record(t) != "" {
		t.Fatal("the record is still there")
	}
}

func TestPersonAddsBetweenPreviewAndApply(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{Lists: map[string][]string{data: {own}}})
	// One folder was left out before; the other is what the preview asks for.
	plan := b.stage(t, projects, own)
	b.personAdds(data, projects)
	if err := b.applyPlan(t, plan); err != nil {
		t.Fatalf("apply: %v", err)
	}
	undo, err := b.unit().PreviewUndo(t.Context())
	if err != nil || !slices.Equal(undo.Remove, []string{projects}) || !slices.Equal(undo.LeftOutBefore, []string{own}) {
		t.Fatalf("PreviewUndo = (%+v, %v)", undo, err)
	}
}

func TestApplyStopsWhenAnOwnEntryWentAwayAfterThePreview(t *testing.T) {
	t.Parallel()
	b := newBench(t, withOwnEntry())
	plan := b.stage(t, own)
	b.personRemoves(own)
	if err := b.applyPlan(t, plan); !errors.Is(err, searchprivacy.ErrPlanDrifted) {
		t.Fatalf("apply = %v, want ErrPlanDrifted", err)
	}
	if b.record(t) != "" {
		t.Fatal("a refused apply left a record")
	}
}

func TestOwnEntriesStayWithThePerson(t *testing.T) {
	t.Parallel()
	for name, entry := range map[string]string{
		"the folder itself":   projects,
		"a folder above":      "/Users/lab",
		"the long name":       data + projects,
		"relative to volume":  strings.TrimPrefix(projects, "/"),
		"the whole disk":      "/",
		"the disk by its own": data,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBench(t, platformtest.SearchState{Lists: map[string][]string{data: {entry}}})
			a, err := b.unit().Assess(t.Context(), inputs(projects))
			if err != nil || len(a.ToAdd()) != 0 || a.Folders[0].By != entry {
				t.Fatalf("Assess = (%+v, %v), want left out by %s", a, err, entry)
			}
			b.apply(t, projects)
			undo, err := b.unit().PreviewUndo(t.Context())
			if err != nil || len(undo.Remove) != 0 {
				t.Fatalf("PreviewUndo = (%+v, %v), want the entry to stay", undo, err)
			}
			if err := b.undo(t); err != nil {
				t.Fatalf("undo: %v", err)
			}
		})
	}
}

// Whose entry it is, the kit cannot know here: it asked for the folder after the
// person took out the one above it. So the undo names the folder and asks.
func TestUndoNamesAFolderThatTookThePlaceOfTheOneAbove(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{Lists: map[string][]string{data: {home}}})
	b.apply(t, projects)
	b.personRemoves(home)
	b.apply(t, projects)
	b.personAdds(data, projects)
	plan, err := b.stageUndo(t)
	if err != nil || len(plan.CannotUndo) != 1 || !strings.Contains(plan.CannotUndo[0], projects) ||
		!strings.Contains(plan.CannotUndo[0], "unless you added it because the kit asked for it") {
		t.Fatalf("preview of the undo = (%q, %v), want the folder named", plan.CannotUndo, err)
	}
}

// Another disk can stand at the same place, with an entry of its owner.
func TestUndoWithAnotherDiskAtTheSamePlace(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	b.apply(t, diskCode)
	b.personAdds(disk, diskCode)
	b.runner.Change(func(s *platformtest.SearchState) { s.Lists[disk] = []string{"/code", "/films"} })
	lists := b.runner.Lists()
	plan, err := b.stageUndo(t)
	if err != nil || len(plan.CannotUndo) != 1 || !strings.Contains(plan.CannotUndo[0], diskCode) || !strings.Contains(plan.CannotUndo[0], keepSentence) {
		t.Fatalf("preview of the undo = (%q, %v)", plan.CannotUndo, err)
	}
	if err := b.undoPlan(t, plan); err != nil {
		t.Fatalf("the undo waits for an entry that can belong to somebody else: %v", err)
	}
	if !reflect.DeepEqual(b.runner.Lists(), lists) || b.record(t) != "" {
		t.Errorf("after the undo: lists %v, record %q", b.runner.Lists(), b.record(t))
	}
}

func TestAnEntryForANeighbourDoesNotCount(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{Lists: map[string][]string{data: {projects + "-old", projects + "/one"}}})
	a, err := b.unit().Assess(t.Context(), inputs(projects))
	if err != nil || !slices.Equal(a.ToAdd(), []string{projects}) {
		t.Fatalf("Assess = (%+v, %v), want the folder still to add", a, err)
	}
}

func TestFolderAboveAddedLaterIsNotForTheUndo(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	b.apply(t, projects)
	b.personAdds(data, "/Users/lab")
	if got := drift(t, b); len(got) != 0 {
		t.Fatalf("status = %v, want left out by the folder above", got)
	}
	if plan, err := b.stageUndo(t); err != nil || len(plan.CannotUndo) != 0 {
		t.Fatalf("undo = (%q, %v), want no question about an entry that the kit never named", plan.CannotUndo, err)
	}
}

// An entry of a second disk means a folder on that disk, whatever its name is.
func TestEntryOfASecondDiskMeansItsOwnFolders(t *testing.T) {
	t.Parallel()
	for entry, leftOut := range map[string]bool{
		"/Volumes": false, "/Users": false, diskCode + "-old": false,
		"/": true, disk: true, disk + "/": true, "/code": true, "code": true, diskCode: true,
	} {
		b := newBench(t, platformtest.SearchState{Lists: map[string][]string{disk: {entry}}})
		a, err := b.unit().Assess(t.Context(), inputs(diskCode))
		if err != nil || (len(a.ToAdd()) == 0) != leftOut {
			t.Errorf("Assess with the entry %q = (%+v, %v), want left out: %t", entry, a, err, leftOut)
		}
	}
}

// The path of a disk stands in the answer of macOS and is not its state.
func TestDiskWithTheNameOfAState(t *testing.T) {
	t.Parallel()
	const named = "/Volumes/Indexing disabled"
	b := newBench(t, platformtest.SearchState{})
	b.disks = []string{named}
	if err := os.MkdirAll(filepath.Join(b.root, named, "code"), 0o700); err != nil {
		t.Fatal(err)
	}
	a, err := b.unit().Assess(t.Context(), inputs(named+"/code"))
	if err != nil || !slices.Equal(a.ToAdd(), []string{named + "/code"}) {
		t.Errorf("Assess = (%+v, %v), want the folder still to add", a, err)
	}
}

func TestLinkThatLeadsSomewhereElseLater(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	link, second := own+"/link", home+"/second"
	if err := os.MkdirAll(filepath.Join(b.root, second), 0o700); err != nil {
		t.Fatal(err)
	}
	retarget := func(folder string) {
		t.Helper()
		_ = os.Remove(filepath.Join(b.root, link))
		if err := os.Symlink(filepath.Join(b.root, folder), filepath.Join(b.root, link)); err != nil {
			t.Fatal(err)
		}
	}
	retarget(projects)
	plan := b.stage(t, link)
	retarget(second)
	if err := b.applyPlan(t, plan); !errors.Is(err, searchprivacy.ErrPlanDrifted) {
		t.Fatalf("apply with another folder than in the preview = %v", err)
	}
	retarget(projects)
	b.apply(t, link)
	b.personAdds(data, projects)
	if got := drift(t, b); len(got) != 0 {
		t.Fatalf("status = %q, want nothing", got)
	}

	// Even with both folders in the list it is another folder than the approved one.
	b.personAdds(data, second)
	retarget(second)
	if got := drift(t, b); len(got) != 1 || !strings.Contains(got[0], link+" led to "+projects) || !strings.Contains(got[0], second) {
		t.Errorf("status = %q, want the change of the link", got)
	}
	res, err := b.unit().VerifyCurrent(t.Context())
	if err != nil || res.Outcome != contract.OutcomeFailed {
		t.Errorf("VerifyCurrent = (%+v, %v), want failed", res, err)
	}
	if step, err := b.unit().PersonStep(t.Context()); step != "" || err != nil {
		t.Errorf("PersonStep = (%q, %v), want the change to come first", step, err)
	}
	undo, err := b.unit().PreviewUndo(t.Context())
	if err != nil || !slices.Equal(undo.Remove, []string{projects}) {
		t.Errorf("PreviewUndo = (%+v, %v), want the recorded folder", undo, err)
	}
	b.apply(t, link)
	if got := drift(t, b); len(got) != 0 {
		t.Errorf("status after another apply = %q, want nothing", got)
	}
	retarget(home)
	if got := drift(t, b); len(got) != 1 || !strings.Contains(got[0], "cannot be left out now") {
		t.Errorf("status with a link to a whole home folder = %q", got)
	}
}

// The apply checks the list and not the search, and says so.
func TestApplyWhileTheSearchStillFindsFiles(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{Lists: map[string][]string{data: {projects}}})
	b.runner.Change(func(s *platformtest.SearchState) { s.Files = map[string]int{filepath.Join(b.root, projects): 3} })
	b.apply(t, projects)
	if len(b.said) != 1 || b.said[0] != searchprivacy.OnlyListChecked {
		t.Errorf("the apply says %q, want what it did not check", b.said)
	}
	res, err := b.unit().VerifyCurrent(t.Context())
	if err != nil || res.Outcome != contract.OutcomeDeferred {
		t.Errorf("VerifyCurrent = (%+v, %v), want deferred", res, err)
	}
}

func TestSecondVolume(t *testing.T) {
	t.Parallel()
	for name, entry := range map[string]string{"full path": diskCode, "from the volume": "/code"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBench(t, withOwnEntry())
			b.apply(t, projects, diskCode)
			b.personAdds(disk, entry)
			b.personAdds(data, projects)
			if got := drift(t, b); len(got) != 0 {
				t.Fatalf("status = %v", got)
			}
			undo, err := b.unit().PreviewUndo(t.Context())
			if err != nil || !slices.Equal(undo.Remove, []string{projects, diskCode}) {
				t.Fatalf("PreviewUndo = (%+v, %v)", undo, err)
			}

			// Without the disk nobody can read its list. The undo says so and
			// does not wait for the disk.
			b.personRemoves(projects)
			b.disks = nil
			if err := os.RemoveAll(filepath.Join(b.root, disk)); err != nil {
				t.Fatal(err)
			}
			plan, err := b.stageUndo(t)
			if err != nil || len(plan.CannotUndo) != 1 || !strings.Contains(plan.CannotUndo[0], diskCode) {
				t.Fatalf("undo without the disk = (%+v, %v)", plan, err)
			}
			if err := b.undoPlan(t, plan); err != nil {
				t.Fatalf("undo: %v", err)
			}
		})
	}
}

func TestUndoStopsWhenAnEntryComesAfterThePreview(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	b.apply(t, projects)
	plan, err := b.stageUndo(t)
	if err != nil {
		t.Fatalf("StageRootRevert: %v", err)
	}
	b.personAdds(data, projects)
	if err := b.undoPlan(t, plan); !errors.Is(err, searchprivacy.ErrPlanDrifted) || !strings.Contains(err.Error(), "wskit indexing revert") {
		t.Fatalf("undo = %v, want ErrPlanDrifted and the command of the preview", err)
	}
	if b.record(t) == "" {
		t.Fatal("a refused undo removed the record")
	}
	// The other way round the approval still holds: the person did what it asks.
	if plan, err = b.stageUndo(t); err != nil {
		t.Fatalf("StageRootRevert: %v", err)
	}
	b.personRemoves(projects)
	if err := b.undoPlan(t, plan); err != nil {
		t.Fatalf("undo after the person removed the folder: %v", err)
	}
}

// An entry can also come while the approved undo runs. Nobody approved a question
// about it, so the undo does not name it.
func TestUndoNamesOnlyWhatThePreviewNamed(t *testing.T) {
	t.Parallel()
	const read = "/usr/bin/mdutil -P "
	reads := func(b *bench) (n int) {
		for _, call := range b.runner.Calls() {
			if strings.HasPrefix(call, read) {
				n++
			}
		}
		return n
	}
	// The first machine counts the reads. The second gets the entry directly before
	// the last one, after every check of the approval.
	last := 0
	for _, entryComes := range []bool{false, true} {
		b := newBench(t, platformtest.SearchState{})
		b.apply(t, projects, own)
		b.personAdds(data, own)
		plan, err := b.stageUndo(t)
		if err != nil {
			t.Fatalf("StageRootRevert: %v", err)
		}
		before, calls := reads(b), 0
		b.runner.Change(func(s *platformtest.SearchState) {
			s.DieWhen = func() bool {
				// Each reading asks for the state and then for the list.
				if calls++; entryComes && calls == 2*last {
					s.Lists[data] = append(s.Lists[data], projects)
				}
				return false
			}
		})
		b.said = nil
		if err := b.undoPlan(t, plan); err != nil {
			t.Fatalf("undo: %v", err)
		}
		last = reads(b) - before
		said := strings.Join(b.said, "\n")
		if !strings.Contains(said, own+" is in the list") || strings.Contains(said, projects) {
			t.Errorf("with a new entry: %t: the undo says %q, want only %s named", entryComes, said, own)
		}
		if strings.Contains(said, `The list changed after the preview`) != entryComes || strings.Contains(said, "sudo "+read+"'"+data+"'") != entryComes {
			t.Errorf("with a new entry: %t: the undo says %q", entryComes, said)
		}
	}
}

func TestUndoShellQuotesVolumeWithMetacharacters(t *testing.T) {
	t.Parallel()
	const (
		trickyDisk = "/Volumes/Work's $(id) `uname`"
		trickyDir  = trickyDisk + "/code"
		ownDir     = trickyDisk + "/own"
		read       = "/usr/bin/mdutil -P "
	)
	setup := func(t *testing.T) *bench {
		t.Helper()
		b := newBench(t, platformtest.SearchState{})
		b.disks = []string{trickyDisk}
		for _, dir := range []string{trickyDir, ownDir} {
			if err := os.MkdirAll(filepath.Join(b.root, dir), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return b
	}
	reads := func(b *bench) (n int) {
		for _, call := range b.runner.Calls() {
			if strings.HasPrefix(call, read) {
				n++
			}
		}
		return n
	}
	last := 0
	for _, entryComes := range []bool{false, true} {
		b := setup(t)
		b.apply(t, trickyDir, ownDir)
		b.personAdds(trickyDisk, ownDir)
		plan, err := b.stageUndo(t)
		if err != nil {
			t.Fatalf("StageRootRevert: %v", err)
		}
		before, calls := reads(b), 0
		b.runner.Change(func(s *platformtest.SearchState) {
			s.DieWhen = func() bool {
				if calls++; entryComes && calls == 2*last {
					s.Lists[trickyDisk] = append(s.Lists[trickyDisk], trickyDir)
				}
				return false
			}
		})
		b.said = nil
		if err := b.undoPlan(t, plan); err != nil {
			t.Fatalf("undo: %v", err)
		}
		last = reads(b) - before
		if !entryComes {
			continue
		}
		said := strings.Join(b.said, "\n")
		want := "sudo /usr/bin/mdutil -P '/Volumes/Work'\\''s $(id) `uname`'"
		if !strings.Contains(said, want) {
			t.Errorf("undo warning = %q, want shell-quoted %q", said, want)
		}
		if strings.Contains(said, `"`+trickyDisk+`"`) {
			t.Errorf("undo warning double-quoted shell metacharacters: %q", said)
		}
	}
}

func TestDeletedFolderIsStillNamedByTheUndo(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	b.apply(t, projects)
	b.personAdds(data, projects)
	if err := os.RemoveAll(filepath.Join(b.root, projects)); err != nil {
		t.Fatal(err)
	}
	if got := drift(t, b); len(got) != 0 {
		t.Fatalf("status = %v, want nothing for a folder that is gone", got)
	}
	if undo, err := b.unit().PreviewUndo(t.Context()); err != nil || !slices.Equal(undo.Remove, []string{projects}) {
		t.Fatalf("PreviewUndo = (%+v, %v), want the entry named", undo, err)
	}
}

func TestFolderThatIsNoLongerNamed(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	b.apply(t, projects, own)
	b.personAdds(data, projects)
	b.personAdds(data, own)
	b.apply(t, projects)
	undo, err := b.unit().PreviewUndo(t.Context())
	if err != nil || !slices.Equal(undo.Remove, []string{own, projects}) {
		t.Fatalf("PreviewUndo = (%+v, %v), want both", undo, err)
	}
	b.personRemoves(own)
	b.apply(t, projects)
	if strings.Contains(b.record(t), own) {
		t.Fatalf("the record still names a folder that is back in the search: %s", b.record(t))
	}
}

func TestSkips(t *testing.T) {
	t.Parallel()
	linux := inputs(projects)
	linux.Platform.OS = "linux"
	for name, tc := range map[string]struct {
		in    contract.Inputs
		state platformtest.SearchState
		want  string
	}{
		"linux":      {in: linux, want: "only for macOS"},
		"no folder":  {in: contract.Inputs{Platform: inputs().Platform}, want: "no folder"},
		"not there":  {in: inputs(home + "/later"), want: "does not exist yet"},
		"search off": {in: inputs(projects), state: platformtest.SearchState{Off: map[string]bool{data: true}}, want: "search of macOS is off"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBench(t, tc.state)
			plan, err := b.unit().Plan(t.Context(), tc.in)
			if err != nil || plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped {
				t.Fatalf("Plan = (%+v, %v), want skipped", plan, err)
			}
			if !strings.Contains(strings.Join(plan.BlockedBy, " "), tc.want) {
				t.Errorf("reason = %q, want %q", plan.BlockedBy, tc.want)
			}
			res, reason, err := b.unit().Check(t.Context(), tc.in)
			if err != nil || res.Outcome != contract.OutcomeSkipped || !strings.Contains(reason, tc.want) {
				t.Errorf("VerifyCurrent = (%+v, %q, %v)", res, reason, err)
			}
		})
	}
}

func TestRefusedFolders(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	if err := os.WriteFile(filepath.Join(b.root, own, "note"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(b.root, "Users/lab"), filepath.Join(b.root, own, "home")); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{"/", "/Users", home, home + "/", "projects", " " + projects, home + "/a\nb", projects + "\n", projects + "\r", "\t" + projects, data, data + home, own + "/note", own + "/home"} {
		if _, err := b.unit().Plan(t.Context(), inputs(folder)); !errors.Is(err, searchprivacy.ErrInvalidConfig) {
			t.Errorf("Plan(%q) = %v, want ErrInvalidConfig", folder, err)
		}
	}
}

func TestFolderNameThatEndsWithABlank(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	const folder = projects + " "
	if err := os.MkdirAll(filepath.Join(b.root, folder), 0o700); err != nil {
		t.Fatal(err)
	}
	a, err := b.unit().Assess(t.Context(), inputs(folder))
	if err != nil || !slices.Equal(a.ToAdd(), []string{folder}) {
		t.Errorf("Assess = (%+v, %v), want the folder with the blank", a, err)
	}
	if step := searchprivacy.AddStep([]string{folder}); !strings.Contains(step, `"`+folder+`"`) {
		t.Errorf("the step does not show the blank: %s", step)
	}
}

// Nobody names a folder twice, also not one that does not exist yet.
func TestTheRecordRemembersTheNamedFolders(t *testing.T) {
	t.Parallel()
	b := newBench(t, withOwnEntry())
	verify := func(want contract.Outcome) {
		t.Helper()
		if res, err := b.unit().VerifyCurrent(t.Context()); err != nil || res.Outcome != want {
			t.Fatalf("VerifyCurrent = (%+v, %v), want %s", res, err, want)
		}
	}
	step := func(want string) {
		t.Helper()
		if got, err := b.unit().PersonStep(t.Context()); err != nil || got != want {
			t.Fatalf("PersonStep = (%q, %v), want %q", got, err, want)
		}
	}
	if _, found, err := b.unit().Remembered(); found || err != nil {
		t.Fatalf("Remembered before the apply = (%t, %v)", found, err)
	}
	verify(contract.OutcomeFailed)
	step("")

	later := home + "/later"
	b.apply(t, projects, later, own)
	want := strings.Join([]string{later, own, projects}, ",")
	if folders, found, err := b.unit().Remembered(); folders != want || !found || err != nil {
		t.Fatalf("Remembered = (%q, %t, %v), want %q", folders, found, err, want)
	}
	step(searchprivacy.UndoFirst + " " + searchprivacy.AddStep([]string{projects}))
	verify(contract.OutcomeFailed)
	b.personAdds(data, projects)
	step("")
	verify(contract.OutcomeVerified)

	if err := os.MkdirAll(filepath.Join(b.root, later), 0o700); err != nil {
		t.Fatal(err)
	}
	// The record needs the folder before a person adds it, so that the undo knows it.
	step("")
	verify(contract.OutcomeFailed)
	if got := drift(t, b); len(got) != 1 || !strings.Contains(got[0], later+" did not exist at the last apply") {
		t.Errorf("status = %q, want the new folder", got)
	}
	b.apply(t, projects, later, own)
	step(searchprivacy.UndoFirst + " " + searchprivacy.AddStep([]string{later}))
	b.runner.Change(func(s *platformtest.SearchState) { s.Off = map[string]bool{data: true} })
	step("")
	verify(contract.OutcomeVerified)
}

func TestSearchThatIsOnAgain(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{Off: map[string]bool{disk: true}})
	b.apply(t, projects, diskCode)
	b.personAdds(data, projects)
	if got := drift(t, b); len(got) != 0 {
		t.Fatalf("status = %q, want nothing", got)
	}
	b.runner.Change(func(s *platformtest.SearchState) { s.Off = nil })
	if got := drift(t, b); len(got) != 1 || !strings.Contains(got[0], "is on again for "+diskCode) {
		t.Errorf("status = %q, want the disk named", got)
	}
}

func TestLinkAndNestedFolders(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	if err := os.MkdirAll(filepath.Join(b.root, projects, "one"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(b.root, projects), filepath.Join(b.root, own, "link")); err != nil {
		t.Fatal(err)
	}
	a, err := b.unit().Assess(t.Context(), inputs(own+"/link", projects+"/one", projects))
	if err != nil || !slices.Equal(a.ToAdd(), []string{projects}) {
		t.Fatalf("Assess = (%+v, %v), want one real folder", a, err)
	}
	if len(a.Notes) != 1 || !strings.Contains(a.Notes[0], projects+"/one needs no entry") {
		t.Errorf("notes = %q, want the folder that needs no entry", a.Notes)
	}

	// The same folder in other letters, as most Macs allow it.
	other := home + "/PROJECTS"
	if _, err := os.Stat(filepath.Join(b.root, other)); err != nil {
		t.Skip("this disk tells capital letters apart")
	}
	if a, err = b.unit().Assess(t.Context(), inputs(other+"/one", projects)); err != nil || !slices.Equal(a.ToAdd(), []string{projects}) {
		t.Errorf("Assess = (%+v, %v), want only the folder above", a, err)
	}
}

// A folder in the name of a link is not above the folder that the link leads to.
func TestLinkInsideAnotherNamedFolder(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	if err := os.Symlink(filepath.Join(b.root, diskCode), filepath.Join(b.root, projects, "code")); err != nil {
		t.Fatal(err)
	}
	a, err := b.unit().Assess(t.Context(), inputs(projects, projects+"/code"))
	if err != nil || !slices.Equal(a.ToAdd(), []string{projects, diskCode}) {
		t.Errorf("Assess = (%+v, %v), want both folders", a, err)
	}
}

func TestWithoutAdministrator(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{NotRoot: true})
	a, err := b.unit().Assess(t.Context(), inputs(projects))
	if err != nil || a.Folders[0].State != searchprivacy.StateNotKnown {
		t.Fatalf("Assess = (%+v, %v), want not known", a, err)
	}
	if _, err := b.unit().Plan(t.Context(), inputs(projects)); !errors.Is(err, searchprivacy.ErrNeedsAdministrator) {
		t.Errorf("Plan = %v, want ErrNeedsAdministrator", err)
	}
	res, _, err := b.unit().Check(t.Context(), inputs(projects))
	if err != nil || res.Outcome != contract.OutcomeDeferred {
		t.Errorf("VerifyCurrent = (%+v, %v), want deferred", res, err)
	}
	// The search itself can answer without an administrator.
	b.runner.Change(func(s *platformtest.SearchState) { s.Files = map[string]int{filepath.Join(b.root, projects): 12} })
	res, _, err = b.unit().Check(t.Context(), inputs(projects))
	if err != nil || res.Outcome != contract.OutcomeFailed {
		t.Errorf("VerifyCurrent with found files = (%+v, %v), want failed", res, err)
	}
}

func TestFolderOfAnotherAccount(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("the administrator can read every folder")
	}
	b := newBench(t, platformtest.SearchState{})
	closed := filepath.Join(b.root, home)
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) }) //nolint:gosec // the test folder must be removable again
	if _, err := b.unit().Assess(t.Context(), inputs(projects)); !errors.Is(err, searchprivacy.ErrNeedsAdministrator) {
		t.Errorf("Assess = %v, want ErrNeedsAdministrator", err)
	}
}

func TestVerifyWaitsWhileTheSearchForgets(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{Lists: map[string][]string{data: {projects}}})
	b.runner.Change(func(s *platformtest.SearchState) { s.Files = map[string]int{filepath.Join(b.root, projects): 3} })
	res, _, err := b.unit().Check(t.Context(), inputs(projects))
	if err != nil || res.Outcome != contract.OutcomeDeferred {
		t.Fatalf("VerifyCurrent = (%+v, %v), want deferred", res, err)
	}
	b.runner.Change(func(s *platformtest.SearchState) { s.NoAnswer = true })
	res, _, err = b.unit().Check(t.Context(), inputs(projects))
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("VerifyCurrent without an answer of the search = (%+v, %v), want the list to count", res, err)
	}
}

// A list that the kit does not understand must never look like an empty one: the
// undo would drop the record of a folder that is still left out.
func TestListThatCannotBeRead(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(*platformtest.SearchState){
		"another format":   func(s *platformtest.SearchState) { s.Garbled = true },
		"another list key": func(s *platformtest.SearchState) { s.ListKey = "LeftOut" },
		"cut off":          func(s *platformtest.SearchState) { s.CutOff = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBench(t, platformtest.SearchState{})
			b.apply(t, projects)
			b.personAdds(data, projects)
			record := b.record(t)
			undo, err := b.stageUndo(t)
			if err != nil {
				t.Fatalf("StageRootRevert: %v", err)
			}
			b.runner.Change(spoil)
			_, planErr := b.unit().Plan(t.Context(), inputs(projects))
			_, otherErr := b.unit().Plan(t.Context(), inputs(own))
			_, statusErr := b.unit().Status(t.Context())
			_, previewErr := b.stageUndo(t)
			for what, err := range map[string]error{
				"apply": planErr, "apply of another folder": otherErr, "status": statusErr,
				"preview of the undo": previewErr, "undo": b.undoPlan(t, undo),
			} {
				if !errors.Is(err, darwin.ErrSearchListUnreadable) {
					t.Errorf("%s = %v, want ErrSearchListUnreadable", what, err)
				}
			}
			res, err := b.unit().VerifyCurrent(t.Context())
			if err != nil || res.Outcome != contract.OutcomeFailed || !strings.Contains(res.Checks[0].Detail, "cannot be read") {
				t.Errorf("VerifyCurrent = (%+v, %v), want failed with the reason", res, err)
			}
			if b.record(t) != record {
				t.Error("the record changed")
			}
		})
	}
}

func TestApplyThatCannotCheckTheListLeavesNoRecord(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	plan := b.stage(t, projects)
	name := filepath.Join(b.root, searchprivacy.DefaultStateDir, searchprivacy.RecordFilename)
	b.runner.Change(func(s *platformtest.SearchState) {
		s.DieWhen = func() bool {
			_, err := os.Lstat(name)
			return err == nil
		}
	})
	if err := b.applyPlan(t, plan); err == nil || errors.Is(err, engine.ErrHandoverPending) {
		t.Fatalf("apply = %v, want a failure", err)
	}
	if b.record(t) != "" {
		t.Fatal("the failed apply left its record")
	}
	b.runner.Change(func(s *platformtest.SearchState) { s.DieWhen = nil })
	b.apply(t, projects)
}

func TestVerifyDoesNotHandOverAListThatCannotBeRead(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	plan := b.stage(t, projects)
	b.runner.Change(func(s *platformtest.SearchState) { s.Garbled = true })
	res, err := b.unit().Verify(t.Context(), plan)
	if err != nil || res.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify = (%+v, %v), want failed", res, err)
	}
}

func TestDamagedRecordStopsEverything(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	b.apply(t, projects)
	name := filepath.Join(b.root, searchprivacy.DefaultStateDir, searchprivacy.RecordFilename)
	const folder = `"folders":[{"path":"` + projects + `","volume":"` + data + `"}]`
	for _, text := range []string{
		"{", `{"version":2,"folders":[]}`, `{"version":1,"more":1}`, `{"version":1,` + folder + `}`,
		`{"version":1,"named":[{"path":"/"}],` + folder + `}`, `{"version":1,"named":[{"path":"/srv/one,/srv/two"}],` + folder + `}`,
		`{"version":1,"named":[{"path":"/srv/one","folder":"/"}],` + folder + `}`,
		`{"version":1,"named":[{"path":"/srv/one"}],"folders":[{"path":"/","volume":"/"}]}`,
	} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		u := b.unit()
		_, planErr := u.Plan(t.Context(), inputs(projects))
		_, undoErr := u.PreviewUndo(t.Context())
		_, statusErr := u.Status(t.Context())
		for what, err := range map[string]error{"plan": planErr, "undo": undoErr, "status": statusErr} {
			if !errors.Is(err, searchprivacy.ErrRecordInvalid) {
				t.Errorf("%s with the record %q = %v, want ErrRecordInvalid", what, text, err)
			}
		}
	}
}

func TestOnlyReadingCommands(t *testing.T) {
	t.Parallel()
	b := newBench(t, withOwnEntry())
	b.apply(t, projects)
	if _, _, err := b.unit().Check(t.Context(), inputs(projects)); err != nil {
		t.Fatal(err)
	}
	if err := b.undo(t); err != nil {
		t.Fatal(err)
	}
	for _, call := range b.runner.Calls() {
		if !strings.HasPrefix(call, "/usr/bin/mdutil -P ") && !strings.HasPrefix(call, "/usr/bin/mdutil -s ") && !strings.HasPrefix(call, "/usr/bin/mdfind -count ") {
			t.Errorf("the unit ran %q", call)
		}
	}
}

func TestCancelled(t *testing.T) {
	t.Parallel()
	b := newBench(t, platformtest.SearchState{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	u := b.unit()
	if _, err := u.Plan(ctx, inputs(projects)); !errors.Is(err, context.Canceled) {
		t.Errorf("Plan = %v", err)
	}
	if _, _, err := u.Check(ctx, inputs(projects)); !errors.Is(err, context.Canceled) {
		t.Errorf("Check = %v", err)
	}
	if _, err := u.Status(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Status = %v", err)
	}
}

func TestNestedMountFolderKeepsOwnEntry(t *testing.T) {
	t.Parallel()
	nestedMount := projects + "/external"
	nestedRepo := nestedMount + "/repo"
	sameVolChild := projects + "/sub"

	b := newBench(t, platformtest.SearchState{
		Lists: map[string][]string{
			data:        {projects},
			nestedMount: {},
		},
	})
	b.disks = append(b.disks, nestedMount)
	for _, dir := range []string{nestedRepo, sameVolChild} {
		if err := os.MkdirAll(filepath.Join(b.root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	u := b.unit()
	a, err := u.Assess(t.Context(), inputs(projects, nestedRepo, sameVolChild))
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	wantFolders := []searchprivacy.FolderState{
		{Path: projects, State: searchprivacy.StateLeftOut, By: projects},
		{Path: nestedRepo, State: searchprivacy.StateInSearch},
	}
	if !reflect.DeepEqual(a.Folders, wantFolders) {
		t.Fatalf("Folders = %+v, want %+v", a.Folders, wantFolders)
	}
	notes := strings.Join(a.Notes, "\n")
	if strings.Contains(notes, nestedRepo) && strings.Contains(notes, "covers it") {
		t.Fatalf("nested mount got false covers-it note:\n%s", notes)
	}
	if !strings.Contains(notes, sameVolChild+" needs no entry of its own, because "+projects+" covers it.") {
		t.Fatalf("same-volume child lost covers-it note:\n%s", notes)
	}
	res, _, err := u.Check(t.Context(), inputs(projects, nestedRepo))
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res.Outcome != contract.OutcomeFailed {
		t.Fatalf("Check outcome = %q, want failed (checks: %+v)", res.Outcome, res.Checks)
	}
	// A folder equal to the nested mount point itself must not inherit the parent volume's exclusion.
	atMount, err := u.Assess(t.Context(), inputs(projects, nestedMount))
	if err != nil {
		t.Fatalf("Assess at mount point: %v", err)
	}
	wantAtMount := []searchprivacy.FolderState{
		{Path: projects, State: searchprivacy.StateLeftOut, By: projects},
		{Path: nestedMount, State: searchprivacy.StateInSearch},
	}
	if !reflect.DeepEqual(atMount.Folders, wantAtMount) {
		t.Fatalf("Folders at mount = %+v, want %+v", atMount.Folders, wantAtMount)
	}
}
