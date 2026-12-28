package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/packages"
	"github.com/sathyassn/agent-workstation-kit/internal/units/packagesuser"
)

const brewRecord = packagesuser.RecordFilename

var (
	applyPackagesUser  = []string{"packages-user", "apply", "--apply"}
	revertPackagesUser = []string{"packages-user", "revert"}
)

// brewHome is an account that owns a made-up Homebrew.
type brewHome struct {
	*recoveryHome
	brew *platformtest.Brew
	all  []string
}

func newBrewHome(t *testing.T, installed ...string) *brewHome {
	t.Helper()
	list, err := packages.ReadList()
	if err != nil {
		t.Fatal(err)
	}
	h := &brewHome{recoveryHome: newRecoveryHome(t), all: slices.Clone(list.MacOS.Formulae)}
	for _, name := range list.MacOS.Casks {
		h.all = append(h.all, "cask/"+name)
	}
	slices.Sort(h.all)
	programs, err := packagesuser.Programs()
	if err != nil {
		t.Fatal(err)
	}
	apps := map[string]string{}
	for _, p := range programs {
		if p.Cask && p.App != "" {
			apps[p.Name] = p.App
		}
	}
	h.brew = &platformtest.Brew{Root: t.TempDir(), Offers: h.all, Apps: apps}
	if err := h.brew.Setup(installed...); err != nil {
		t.Fatal(err)
	}
	h.homebrew = &homebrewHost{osName: osMacOS, host: platform.HostReader{Root: h.brew.Root}}
	h.onRun = h.brew.Change
	h.public = enginetest.SeedPublicBaselineReceipt(t, t.TempDir())
	return h
}

func (h *brewHome) installed(t *testing.T) []string {
	t.Helper()
	got, err := h.brew.Installed()
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPackagesUserWholeCircle(t *testing.T) {
	h := newBrewHome(t, "git", "other")
	h.unchanged(t, func() {
		for _, args := range [][]string{{"packages-user", "plan"}, {"packages-user", "apply"}} {
			out := h.ok(t, args...)
			says(t, out, "create "+h.path(brewRecord), "set brew:install git-lfs", "ghostty",
				"An undo does not take back: the programs that wskit installed with Homebrew: git-lfs")
			if strings.Contains(out, "install git ") {
				t.Errorf("the preview installs a program that is there:\n%s", out)
			}
		}
		says(t, h.ok(t, "packages-user", "status"), "not in place", "no changes recorded")
		says(t, h.ok(t, revertPackagesUser...), "Nothing to undo")
		h.fails(t, contract.ExitFailed, nil, "packages-user", "verify")
	})
	if changes := h.brew.Changes(); len(changes) != 0 {
		t.Fatalf("a command without --apply started %q", changes)
	}
	says(t, h.ok(t, applyPackagesUser...), "Applied packages-user", "wskit packages-user revert")
	all := append(slices.Clone(h.all), "other")
	slices.Sort(all)
	if got := h.installed(t); !slices.Equal(got, all) {
		t.Fatalf("installed = %q, want %q", got, all)
	}
	record := h.read(t, brewRecord)
	if !strings.Contains(record, "\ngit-lfs\n") || !strings.Contains(record, "\ncask ghostty\n") || strings.Contains(record, "\ngit\n") {
		t.Errorf("the record does not name exactly what the kit installed:\n%s", record)
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, "packages-user", "verify"), "packages-user: verified")
		says(t, h.ok(t, "packages-user", "status"), "packages-user: in place", "can take the changes back")
	})
	runs := len(h.brew.Changes())
	says(t, h.ok(t, applyPackagesUser...), "no file changes needed")
	if got := len(h.brew.Changes()); runs != 2 || got != runs || h.read(t, brewRecord) != record {
		t.Fatalf("a second apply: %d runs of brew, then %d", runs, got)
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, revertPackagesUser...), "Undo all changes of packages-user", "remove    "+h.path(brewRecord),
			"These stay: the programs that wskit installed with Homebrew: git-lfs", "`brew uninstall NAME` removes one")
	})
	h.ok(t, h.approved(t, revertPackagesUser)...)
	if got := h.installed(t); h.read(t, brewRecord) != "(absent)" || !slices.Equal(got, all) || len(h.brew.Changes()) != runs {
		t.Fatalf("after the undo: record %q, installed %q", h.read(t, brewRecord), got)
	}
	// Applied again, the kit counts everything as there before.
	h.ok(t, applyPackagesUser...)
	if got := h.read(t, brewRecord); strings.Contains(got, "\ngit-lfs") || len(h.brew.Changes()) != runs {
		t.Fatalf("a new apply claims programs that were there:\n%s", got)
	}
}

func TestPackagesUserInstallsARemovedProgramAgain(t *testing.T) {
	h := newBrewHome(t)
	h.ok(t, applyPackagesUser...)
	record := h.read(t, brewRecord)
	if err := os.RemoveAll(filepath.Join(h.brew.Root, "opt/homebrew/Cellar/jq")); err != nil {
		t.Fatal(err)
	}
	h.fails(t, contract.ExitFailed, nil, "packages-user", "verify")
	says(t, h.ok(t, "packages-user", "plan"), "set brew:install jq\n")
	h.ok(t, applyPackagesUser...)
	if got := h.installed(t); !slices.Equal(got, h.all) || h.read(t, brewRecord) != record {
		t.Fatalf("installed = %q, record:\n%s", got, h.read(t, brewRecord))
	}
}

func TestPackagesUserReinstallsTrashedCaskApp(t *testing.T) {
	h := newBrewHome(t)
	h.ok(t, applyPackagesUser...)
	appPath := filepath.Join(h.brew.Root, "Applications", "Ghostty.app")
	if err := os.RemoveAll(appPath); err != nil {
		t.Fatal(err)
	}
	h.fails(t, contract.ExitFailed, nil, "packages-user", "verify")
	planOut := h.ok(t, "packages-user", "plan")
	says(t, planOut, "set brew:reinstall ghostty\n")
	if strings.Contains(planOut, "brew:install ghostty") {
		t.Fatalf("plan advertised brew:install instead of brew:reinstall:\n%s", planOut)
	}
	h.ok(t, applyPackagesUser...)
	if _, err := os.Stat(filepath.Join(appPath, "Contents", "Info.plist")); err != nil {
		t.Fatalf("Ghostty.app bundle not restored: %v", err)
	}
	says(t, h.ok(t, "packages-user", "verify"), "packages-user: verified")
}

// After a failure of brew the record goes and what was installed stays. The same
// command then goes on with the rest.
func TestPackagesUserGoesOnAfterAFailure(t *testing.T) {
	h := newBrewHome(t)
	works := h.onRun
	h.onRun = func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if !slices.Contains(spec.Argv, "--cask") {
			return works(ctx, spec)
		}
		return contract.CommandResult{ExitCode: 1}, nil
	}
	h.fails(t, contract.ExitFailed, []string{"brew did not finish", "ghostty is missing"}, applyPackagesUser...)
	h.onRun = works
	if got := h.read(t, brewRecord); got != "(absent)" || !slices.Contains(h.installed(t), "jq") {
		t.Fatalf("record %q, installed %q", got, h.installed(t))
	}
	h.ok(t, applyPackagesUser...)
	if got := h.installed(t); !slices.Equal(got, h.all) {
		t.Fatalf("installed = %q", got)
	}
}

// After a cut in the middle of brew no command starts brew again until a person has
// closed the run, as for every part of an account.
func TestPackagesUserAfterACut(t *testing.T) {
	h := newBrewHome(t)
	works := h.onRun
	h.onRun = func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if _, err := works(ctx, spec); err != nil {
			t.Error(err)
		}
		panic(errRecoveryCrash)
	}
	func() {
		defer func() {
			if r := recover(); r != errRecoveryCrash { //nolint:errorlint // the exact value this test panics with
				t.Fatalf("the apply ended with %v, want the cut", r)
			}
			h.table = platformtest.NewProcessTable("boot-2")
		}()
		h.run(applyPackagesUser...)
	}()
	h.onRun = works
	runs := len(h.brew.Changes())
	h.unchanged(t, func() {
		h.fails(t, contract.ExitRecoveryBlocks, []string{"packages-user", "by hand"}, applyPackagesUser...)
	})
	if got := len(h.brew.Changes()); got != runs || !slices.Contains(h.installed(t), "jq") {
		t.Fatalf("%d runs of brew, then %d; installed %q", runs, got, h.installed(t))
	}
}

func TestPackagesUserIsBlocked(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, h *brewHome)
		says   string
	}{
		"without Homebrew": {says: "this Mac has no Homebrew", change: func(t *testing.T, h *brewHome) {
			t.Helper()
			if err := os.Remove(filepath.Join(h.brew.Root, "opt/homebrew/bin/brew")); err != nil {
				t.Fatal(err)
			}
		}},
		"without the baseline": {says: "wskit baseline apply", change: func(_ *testing.T, h *brewHome) { h.public = "" }},
		"on Ubuntu":            {says: "this part is for a Mac", change: func(_ *testing.T, h *brewHome) { h.homebrew.osName = "linux" }},
		"a file of a person": {says: "exists and wskit did not write it", change: func(t *testing.T, h *brewHome) {
			t.Helper()
			h.write(t, brewRecord, "mine\n")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newBrewHome(t)
			tc.change(t, h)
			h.unchanged(t, func() {
				says(t, h.ok(t, "packages-user", "apply"), "blocked: ", tc.says)
				h.fails(t, contract.ExitRefused, []string{tc.says}, applyPackagesUser...)
			})
			if changes := h.brew.Changes(); len(changes) != 0 {
				t.Fatalf("a refused apply started %q", changes)
			}
		})
	}
}

func TestPackagesUserLeavesAnEditedRecord(t *testing.T) {
	h := newBrewHome(t)
	h.ok(t, applyPackagesUser...)
	record := h.read(t, brewRecord)
	h.write(t, brewRecord, record+"mine\n")
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(brewRecord)}, revertPackagesUser...)
		says(t, h.ok(t, "packages-user", "status"), "a file changed since")
	})
}

func TestPackagesUserJSON(t *testing.T) {
	h := newBrewHome(t)
	validateJSON(t, compileSchema(t, "plan"), []byte(h.ok(t, "packages-user", "plan", "--json")))
	validateJSON(t, compileSchema(t, "explain"), []byte(h.ok(t, "packages-user", "explain", "--json")))
	h.ok(t, applyPackagesUser...)
	validateJSON(t, compileSchema(t, "status"), []byte(h.ok(t, "packages-user", "status", "--json")))
}

// Without the name of its program, a browser that somebody downloaded would be
// installed a second time.
func TestEveryCaskNamesItsProgram(t *testing.T) {
	t.Parallel()
	programs, err := packagesuser.Programs()
	if err != nil || len(programs) == 0 {
		t.Fatalf("programs = %v, %v", programs, err)
	}
	for _, p := range programs {
		if p.Cask && p.App == "" {
			t.Errorf("%s has no name in packagesuser.apps", p.Name)
		}
	}
}
