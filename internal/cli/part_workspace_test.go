package cli

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/workspace"
)

const (
	workspaceRecord = ".local/state/agent-workstation-kit/" + workspace.RecordFilename
	rootFolder      = "workspace"
	projectsFolder  = "workspace/projects"
	scratchFolder   = "workspace/scratch"
)

var (
	applyWorkspace  = []string{"workspace", "apply", "--apply"}
	revertWorkspace = []string{"workspace", "revert"}
)

// folders proves which of the default folders are there.
func (h *recoveryHome) folders(t *testing.T, want ...string) {
	t.Helper()
	for _, name := range []string{rootFolder, projectsFolder, scratchFolder} {
		info, err := os.Lstat(h.path(name))
		if there := err == nil && info.IsDir(); there != slices.Contains(want, name) {
			t.Fatalf("the folder %s is there: %t (%v), want %q", name, there, err, want)
		}
	}
}

func (h *recoveryHome) allFolders(t *testing.T) {
	t.Helper()
	h.folders(t, rootFolder, projectsFolder, scratchFolder)
}

func TestWorkspacePartWholeCircle(t *testing.T) {
	h := newRecoveryHome(t)
	h.unchanged(t, func() {
		for _, verb := range []string{"plan", "apply"} {
			says(t, h.ok(t, "workspace", verb), "create "+h.path(workspaceRecord), "create folder:"+h.path(rootFolder), "create folder:"+h.path(projectsFolder),
				"create folder:"+h.path(scratchFolder), "An undo does not take back: a folder that is not empty then")
		}
		says(t, h.ok(t, "workspace", "status"), "not in place", "no changes recorded")
		says(t, h.ok(t, revertWorkspace...), "Nothing to undo")
		h.fails(t, contract.ExitFailed, nil, "workspace", "verify")
	})
	says(t, h.ok(t, applyWorkspace...), "Applied workspace", "wskit workspace revert")
	h.allFolders(t)
	h.unchanged(t, func() {
		says(t, h.ok(t, "workspace", "verify"), "workspace: verified")
		says(t, h.ok(t, "workspace", "status"), "workspace: in place", "can take the changes back")
	})
	record := h.read(t, workspaceRecord)
	says(t, h.ok(t, applyWorkspace...), "no file changes needed")
	if h.read(t, workspaceRecord) != record {
		t.Fatalf("the record after a second apply = %q", h.read(t, workspaceRecord))
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, revertWorkspace...), "Undo all changes of workspace", "remove    "+h.path(workspaceRecord), "remove    folder:"+h.path(rootFolder),
			"remove    folder:"+h.path(projectsFolder), "remove    folder:"+h.path(scratchFolder))
	})
	h.ok(t, h.approved(t, revertWorkspace)...)
	h.folders(t)
	if h.read(t, workspaceRecord) != "(absent)" {
		t.Fatal("the record is still there after the undo")
	}
	h.unchanged(t, func() { says(t, h.ok(t, revertWorkspace...), "Nothing to undo") })
	// The circle works again, this time with the command for the whole account.
	h.ok(t, applyWorkspace...)
	h.ok(t, h.approved(t, undoArgs)...)
	h.folders(t)
}

func TestWorkspacePartJSON(t *testing.T) {
	h := newRecoveryHome(t)
	validateJSON(t, compileSchema(t, "plan"), []byte(h.ok(t, "workspace", "plan", "--json")))
	validateJSON(t, compileSchema(t, "explain"), []byte(h.ok(t, "workspace", "explain", "--json")))
	h.ok(t, applyWorkspace...)
	validateJSON(t, compileSchema(t, "status"), []byte(h.ok(t, "workspace", "status", "--json")))
}

// The files of a person hold the folder that they are in, and nothing else.
func TestWorkspacePartKeepsAPersonsFiles(t *testing.T) {
	const notes = projectsFolder + "/notes.txt"
	h := newRecoveryHome(t)
	h.ok(t, applyWorkspace...)
	h.write(t, notes, recoveryLater)
	says(t, h.ok(t, applyWorkspace...), "no file changes needed")
	h.unchanged(t, func() {
		says(t, h.ok(t, revertWorkspace...), "remove    folder:"+h.path(scratchFolder),
			"no change folder:"+h.path(projectsFolder)+" (it is not empty, so it stays)", "no change folder:"+h.path(rootFolder)+" (it is not empty, so it stays)")
	})
	h.ok(t, h.approved(t, revertWorkspace)...)
	h.folders(t, rootFolder, projectsFolder)
	if h.read(t, notes) != recoveryLater {
		t.Fatalf("the file of the person = %q", h.read(t, notes))
	}
	h.unchanged(t, func() { says(t, h.ok(t, revertWorkspace...), "Nothing to undo") })
	// A next circle finds the folders that stayed, and keeps them again.
	h.ok(t, applyWorkspace...)
	h.allFolders(t)
	h.ok(t, h.approved(t, revertWorkspace)...)
	h.folders(t, rootFolder, projectsFolder)
}

// An approval names what the preview showed. A file that appears after it makes
// the approval void.
func TestWorkspaceUndoLooksAgain(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyWorkspace...)
	args := h.approved(t, revertWorkspace)
	h.write(t, scratchFolder+"/notes.txt", recoveryLater)
	h.unchanged(t, func() {
		h.fails(t, contract.ExitPersonMustAct, []string{"does not name what would happen now"}, args...)
	})
}

// A folder that was there before is not from the kit, and an undo leaves it.
func TestWorkspacePartLeavesFoldersFromBefore(t *testing.T) {
	h := newRecoveryHome(t)
	if err := os.MkdirAll(h.path(projectsFolder), 0o700); err != nil {
		t.Fatal(err)
	}
	h.ok(t, applyWorkspace...)
	h.allFolders(t)
	h.ok(t, h.approved(t, revertWorkspace)...)
	h.folders(t, rootFolder, projectsFolder)
}

// A folder that a person removed is made again, and the undo still works.
func TestWorkspacePartMakesARemovedFolderAgain(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyWorkspace...)
	if err := os.Remove(h.path(scratchFolder)); err != nil {
		t.Fatal(err)
	}
	says(t, h.ok(t, "workspace", "status"), "not in place", h.path(scratchFolder)+" is missing")
	h.ok(t, applyWorkspace...)
	h.allFolders(t)
	h.ok(t, h.approved(t, revertWorkspace)...)
	h.folders(t)
}

func TestWorkspacePartTakesOptions(t *testing.T) {
	h := newRecoveryHome(t)
	h.write(t, optionsFile, "[workspace]\nroot = \"~/lab/work\"\nsubdirs = [\"apps/web\"]\n")
	h.ok(t, h.withOptions(applyWorkspace...)...)
	for _, name := range []string{"lab", "lab/work", "lab/work/apps", "lab/work/apps/web"} {
		if info, err := os.Lstat(h.path(name)); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v, %v, want a private folder", name, info, err)
		}
	}
	h.folders(t)
	// Later commands know the folders without the options.
	says(t, h.ok(t, "workspace", "verify"), "workspace: verified")
	says(t, h.ok(t, applyWorkspace...), "no file changes needed")
	h.ok(t, h.approved(t, revertWorkspace)...)
	if _, err := os.Lstat(h.path("lab")); !os.IsNotExist(err) {
		t.Fatalf("after the undo: %v, want no folder", err)
	}
}

func TestWorkspacePartIsBlocked(t *testing.T) {
	for name, tc := range map[string]struct{ options, want string }{
		"not absolute":       {"[workspace]\nroot = \"work\"\n", "must be an absolute path"},
		"a name with commas": {"[workspace]\nsubdirs = [\"a,b\"]\n", "cannot be the name of a folder here"},
		"repositories":       {"[[workspace.repos]]\nname = \"lab\"\n", "unknown TOML keys"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHome(t)
			h.write(t, optionsFile, tc.options)
			h.unchanged(t, func() { h.fails(t, contract.ExitRefused, []string{tc.want}, h.withOptions(applyWorkspace...)...) })
		})
	}
	t.Run("a link", func(t *testing.T) {
		h := newRecoveryHome(t)
		if err := os.Symlink(".", h.path(rootFolder)); err != nil {
			t.Fatal(err)
		}
		h.unchanged(t, func() {
			h.fails(t, contract.ExitRefused, []string{h.path(rootFolder) + " is a link", "wskit changed nothing"}, applyWorkspace...)
		})
	})
}

// An edited record is neither written over nor removed.
func TestWorkspacePartRefusesAnEditedRecord(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyWorkspace...)
	record := h.read(t, workspaceRecord)
	h.write(t, workspaceRecord, strings.Replace(record, "scratch", "mine", 1))
	h.unchanged(t, func() {
		h.fails(t, contract.ExitDriftFound, []string{"workspace was not applied, and wskit changed nothing", h.path(workspaceRecord)}, applyWorkspace...)
		h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(workspaceRecord)}, revertWorkspace...)
	})
	h.write(t, workspaceRecord, record)
	h.ok(t, h.approved(t, revertWorkspace)...)
	h.folders(t)
}

// A record that no journal knows is somebody else's, whatever it holds, and with
// or without --config.
func TestWorkspacePartLeavesARecordItDidNotWrite(t *testing.T) {
	const mine = "root = \"/somewhere/else\"\nsubdirs = []\n"
	h := newRecoveryHome(t)
	h.write(t, optionsFile, "[workspace]\nroot = \"~/lab\"\n")
	if err := os.MkdirAll(h.path(".local/state/agent-workstation-kit"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.write(t, workspaceRecord, mine)
	refused := func() {
		h.unchanged(t, func() {
			for _, args := range [][]string{applyWorkspace, h.withOptions(applyWorkspace...)} {
				h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", h.path(workspaceRecord) + " exists and wskit did not write it"}, args...)
			}
		})
	}
	refused()
	// The same text as from the kit, without a journal that proves it.
	if err := os.Remove(h.path(workspaceRecord)); err != nil {
		t.Fatal(err)
	}
	h.ok(t, h.withOptions(applyWorkspace...)...)
	if err := os.Rename(h.partJournal(contract.UnitWorkspace), h.path("moved")); err != nil {
		t.Fatal(err)
	}
	refused()
}

// verify compares with the last apply in the journal, not with the record that
// it checks.
func TestWorkspacePartVerifiesAgainstTheJournal(t *testing.T) {
	h := newRecoveryHome(t)
	h.ok(t, applyWorkspace...)
	record := h.read(t, workspaceRecord)
	if err := os.MkdirAll(h.path("other/projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(h.path("other/scratch"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.write(t, workspaceRecord, strings.Replace(record, h.path(rootFolder), h.path("other"), 1))
	h.unchanged(t, func() {
		says(t, h.fails(t, contract.ExitFailed, nil, "workspace", "verify").stdout, h.path(workspaceRecord), "last apply")
		says(t, h.ok(t, "workspace", "status"), "workspace: not in place")
	})
	h.write(t, workspaceRecord, record)
	says(t, h.ok(t, "workspace", "verify"), "workspace: verified")
	if err := os.Rename(h.partJournal(contract.UnitWorkspace), h.path("moved")); err != nil {
		t.Fatal(err)
	}
	says(t, h.fails(t, contract.ExitFailed, nil, "workspace", "verify").stdout, "cannot be confirmed")
}

// Only the undo that belongs to the run removes a folder. What it left, and what
// somebody made there since, stays in every later undo.
func TestWorkspacePartUndoesAFolderOnlyOnce(t *testing.T) {
	const notes = projectsFolder + "/notes.txt"
	h := newRecoveryHome(t)
	h.ok(t, applyWorkspace...)
	h.write(t, notes, recoveryLater)
	h.ok(t, h.approved(t, revertWorkspace)...)
	h.folders(t, rootFolder, projectsFolder)
	if err := os.Remove(h.path(notes)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(h.path(scratchFolder), 0o700); err != nil { // the undo had removed this one
		t.Fatal(err)
	}
	h.unchanged(t, func() { says(t, h.ok(t, revertWorkspace...), "Nothing to undo") })
	// A next run makes nothing here, so its undo removes only the record.
	h.ok(t, applyWorkspace...)
	h.ok(t, h.approved(t, revertWorkspace)...)
	h.allFolders(t)
	// A folder that a next run makes belongs to the undo of that run.
	if err := os.Remove(h.path(scratchFolder)); err != nil {
		t.Fatal(err)
	}
	h.ok(t, applyWorkspace...)
	h.allFolders(t)
	h.ok(t, h.approved(t, revertWorkspace)...)
	h.folders(t, rootFolder, projectsFolder)
}

// A folder that the account cannot use is not ready, before and after an apply.
func TestWorkspacePartNeedsUsableFolders(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can use every folder")
	}
	h := newRecoveryHome(t)
	h.write(t, optionsFile, "[workspace]\nsubdirs = []\n")
	root := h.path(rootFolder)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) }) //nolint:gosec // lets the test folder be removed
	mode := func(m os.FileMode) {
		t.Helper()
		if err := os.Chmod(root, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []os.FileMode{0o600, 0o500, 0o300} {
		mode(m)
		h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", "cannot use " + root}, h.withOptions(applyWorkspace...)...)
	}
	mode(0o700)
	h.ok(t, h.withOptions(applyWorkspace...)...)
	says(t, h.ok(t, "workspace", "verify"), "workspace: verified")
	mode(0o500)
	says(t, h.fails(t, contract.ExitFailed, nil, "workspace", "verify").stdout, "cannot use "+root)
	says(t, h.ok(t, "workspace", "status"), "workspace: not in place", "cannot use "+root)
}

// After an interruption nothing is changed. The steps that resume names lead back
// to the state before the run, in the order in which they are listed.
func TestWorkspacePartAfterAnInterruption(t *testing.T) {
	needsNoPutBack(t)
	h := newRecoveryHome(t)
	h.ok(t, applyWorkspace...)
	h.openRun(t, contract.UnitWorkspace)
	var message string
	h.unchanged(t, func() {
		for _, args := range [][]string{applyWorkspace, revertWorkspace, {"workspace", "status"}} {
			h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume", "by hand"}, args...)
		}
		message = h.fails(t, contract.ExitRefused, []string{
			"of workspace was interrupted", h.path(workspaceRecord) + ": it was not there before the run",
			"folder:" + h.path(rootFolder) + ": it was not there before the run", "rmdir '" + h.path(scratchFolder) + "'",
		}, putBackArgs...).stderr
	})
	for _, m := range shownCommand.FindAllStringSubmatch(message, -1) {
		if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", m[1]).CombinedOutput(); err != nil { //nolint:gosec // the command under test
			t.Fatalf("%s: %v\n%s", m[1], err, out)
		}
	}
	// The record file is named in words, not by a command (A22).
	if files := followWords(t, message); !slices.Contains(files, h.path(workspaceRecord)) {
		t.Fatalf("the words do not name %s:\n%s", h.path(workspaceRecord), message)
	}
	h.folders(t)
	closeByHand(t, message)
	h.ok(t, applyWorkspace...)
	h.ok(t, h.approved(t, revertWorkspace)...)
	h.folders(t)
}
