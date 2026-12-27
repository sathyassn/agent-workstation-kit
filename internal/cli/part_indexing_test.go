package cli

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing/searchprivacy"
)

const (
	searchHome     = "/Users/lab"
	searchProjects = searchHome + "/projects"
	searchOwn      = searchHome + "/private"
	searchUnit     = "indexing"
)

// searchLab is a made-up Mac with the list Search Privacy. searchOwn is in the
// list before the kit comes.
type searchLab struct {
	*partsLab
	search *platformtest.SearchRunner
	config string
}

func newSearchLab(t *testing.T) *searchLab {
	t.Helper()
	l := &searchLab{
		partsLab: newPartsLab(t),
		search:   platformtest.NewSearchRunner(platformtest.SearchState{Lists: map[string][]string{darwin.DataVolume: {searchOwn}}}),
		config:   filepath.Join(t.TempDir(), "config.toml"),
	}
	l.command = func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		res, err := l.search.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
		if spec.Output != nil {
			_, _ = spec.Output.Write([]byte(res.Stdout))
		}
		if spec.Stderr != nil {
			_, _ = spec.Stderr.Write([]byte(res.Stderr))
		}
		return contract.CommandResult{ExitCode: res.ExitCode}, err
	}
	options := searchprivacy.Options{
		Search: &darwin.SearchPrivacy{Runner: l.search}, Root: l.root,
		MountPoint: func(string) (string, error) { return darwin.DataVolume, nil },
	}
	sel := planner.Selectors{Platform: "macos-26"}
	l.parts.Parts[contract.UnitIndexing] = newIndexingPart(options, sel)
	for _, folder := range []string{searchProjects, searchOwn} {
		if err := os.MkdirAll(filepath.Join(l.root, folder), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeLabFile(t, l.config, "[indexing]\nproject_folders = ['"+searchProjects+"', '"+searchOwn+"']\n")
	l.want(t, contract.ExitDone, "applied and checked", "baseline", "apply", "--apply", "--approve-plan",
		l.preview(t, "baseline", "apply").ApprovalPhrase)
	return l
}

// person adds or removes the folder of the projects, as in System Settings.
func (l *searchLab) person(add bool) {
	l.search.Change(func(s *platformtest.SearchState) {
		list := slices.DeleteFunc(slices.Clone(s.Lists[darwin.DataVolume]), func(e string) bool { return e == searchProjects })
		if add {
			list = append(list, searchProjects)
		}
		s.Lists[darwin.DataVolume] = list
	})
}

// machine is the list Search Privacy and every file and folder with its mode.
// journey.machine reads the settings of a managed unit, and indexing is none.
func (l *searchLab) machine(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{"list": strings.Join(l.search.Lists()[darwin.DataVolume], "\n")}
	err := filepath.WalkDir(l.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(path, l.root)
		if d.IsDir() {
			out[name+"/"] = info.Mode().String()
			return nil
		}
		data, err := os.ReadFile(path) //nolint:gosec // below the test's own folder
		out[name] = info.Mode().String() + " " + string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// approved is the apply with the options of the file and the value of its preview.
func (l *searchLab) approved(t *testing.T) []string {
	t.Helper()
	return []string{searchUnit, "apply", "--apply", "--approve-plan", l.preview(t, searchUnit, "apply", "--config", l.config).ApprovalPhrase}
}

func TestIndexingFromPreviewToUndo(t *testing.T) {
	t.Parallel()
	lab := newSearchLab(t)
	before := lab.machine(t)
	add := searchprivacy.AddStep([]string{searchProjects})

	lab.want(t, contract.ExitDone, "indexing is not applied.", searchUnit, "status")
	lab.want(t, contract.ExitDone, "Not on this machine: no folder with projects is named", searchUnit, "apply")
	shown := lab.want(t, contract.ExitDone, "Approval value", searchUnit, "apply", "--config", lab.config)
	for _, text := range []string{searchProjects + " is in the search", searchOwn + " is in the list already\n", add} {
		if !strings.Contains(shown, text) {
			t.Errorf("the preview does not show %q:\n%s", text, shown)
		}
	}
	lab.want(t, contract.ExitPersonMustAct, "needs --approve-plan", searchUnit, "apply", "--apply")
	assertMachine(t, "after the preview", lab.machine(t), before)

	// The apply ends with the step of a person, and changes only the record.
	lab.want(t, contract.ExitPersonMustAct, "", lab.approved(t)...)
	lab.want(t, contract.ExitDriftFound, searchProjects+" is not in the list", searchUnit, "status")
	lab.want(t, contract.ExitFailed, add, searchUnit, "verify")
	lab.want(t, contract.ExitDone, add, searchUnit, "apply")

	// Nobody repeats the options.
	lab.person(true)
	lab.want(t, contract.ExitDone, "Nothing to change.", searchUnit, "apply")
	lab.want(t, contract.ExitDone, "indexing verified", searchUnit, "verify")
	lab.want(t, contract.ExitDone, "indexing is applied.", searchUnit, "status")
	applied := lab.machine(t)

	// The undo asks for each folder and waits for none, because the kit cannot know
	// whether a person wants to keep it out for another reason.
	shown = lab.want(t, contract.ExitDone, "Approval value", searchUnit, "revert")
	for _, text := range []string{
		searchProjects + " is in the list. Remove it there. If you want to keep it out of the search for another reason, leave it in the list.",
		searchOwn + " is in the list, and the search left it out before the first apply already. Leave it in the list",
	} {
		if !strings.Contains(shown, "About the undo: "+text) {
			t.Errorf("the preview of the undo does not show %q:\n%s", text, shown)
		}
	}
	assertMachine(t, "after the preview of the undo", lab.machine(t), applied)
	lab.want(t, contract.ExitDone, "indexing is undone.", searchUnit, "revert", "--apply", "--approve-plan",
		lab.preview(t, searchUnit, "revert").ApprovalPhrase)
	lab.person(false)
	assertMachine(t, "after the undo", lab.machine(t), before)
	lab.want(t, contract.ExitDone, "indexing is not applied.", searchUnit, "status")
}

// Only the folder above is for the person; the one inside it needs no entry.
func TestIndexingAsksForNoFolderThatIsCovered(t *testing.T) {
	t.Parallel()
	lab := newSearchLab(t)
	const inside, notes = searchProjects + "/one", searchOwn + "/notes"
	for _, folder := range []string{inside, notes} {
		if err := os.MkdirAll(filepath.Join(lab.root, folder), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeLabFile(t, lab.config, "[indexing]\nproject_folders = ['"+inside+"', '"+notes+"', '"+searchProjects+"']\n")
	shown := lab.want(t, contract.ExitDone, searchprivacy.AddStep([]string{searchProjects}), searchUnit, "apply", "--config", lab.config)
	for _, text := range []string{
		inside + " needs no entry of its own, because " + searchProjects + " covers it.",
		notes + " is left out by the entry " + searchOwn + ", so there is nothing to add",
	} {
		if !strings.Contains(shown, text) {
			t.Errorf("the preview does not show %q:\n%s", text, shown)
		}
	}
}

func TestIndexingCutOff(t *testing.T) {
	t.Parallel()
	const most = 10
	for changes := 1; changes < most; changes++ {
		lab := newSearchLab(t)
		before := lab.machine(t)
		if !lab.tryCutOff(t, changes, lab.approved(t)...) {
			if changes == 1 {
				t.Error("the apply changes nothing")
			}
			return
		}
		lab.want(t, contract.ExitDone, "was interrupted", searchUnit, "apply")
		lab.want(t, contract.ExitDone, "is closed", lab.approved(t)...)
		assertMachine(t, "after the cut", lab.machine(t), before)
		lab.person(true)
		lab.want(t, contract.ExitDone, "indexing is applied and checked", lab.approved(t)...)
	}
	t.Errorf("the apply has %d changes or more", most)
}

func TestIndexingRefusesWrongFoldersAndNeedsAnAdministrator(t *testing.T) {
	t.Parallel()
	lab := newSearchLab(t)
	writeLabFile(t, lab.config, "[indexing]\nproject_folders = ['"+searchHome+"']\n")
	lab.want(t, contract.ExitRefused, "holds more than projects", searchUnit, "apply", "--config", lab.config)
	lab.admin = false
	for _, verb := range []string{"apply", "revert", "verify"} {
		lab.want(t, contract.ExitPersonMustAct, "needs an administrator", searchUnit, verb)
	}

	part := newIndexingPart(searchprivacy.Options{}, planner.Selectors{Platform: "ubuntu-26.04"})
	if _, err := part.Inputs(t.Context(), ""); ExitCodeFor(err) != contract.ExitRefused {
		t.Errorf("indexing on Ubuntu = %v, want a refusal", err)
	}
	if MachineParts(nil)[contract.UnitIndexing].New == nil {
		t.Error("indexing is not connected")
	}
}

func TestIndexingExplain(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{searchUnit, "explain", "--json"},
		{"explain", searchUnit, "--json"},
		{"explain", string(searchprivacy.KeyFolders), "--json"},
	} {
		r := execute(t, args...)
		if r.err != nil {
			t.Fatalf("wskit %v: %v", args, r.err)
		}
		validateJSON(t, compileSchema(t, "explain"), []byte(r.stdout))
	}
	if r := execute(t, "explain", "indexing.keep_spotlight"); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Errorf("explain of an option that is gone = %v", r.err)
	}
}
