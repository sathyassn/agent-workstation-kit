package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	madeUpPassword = "made-up-password"
	somebodysName  = "[user]\n\tname = Somebody\n"
)

// everyOutput runs the commands that look at the Git part, as text and as JSON,
// and proves that none of them prints one of the words.
func (h *recoveryHome) everyOutput(t *testing.T, never ...string) (all string) {
	t.Helper()
	for _, args := range [][]string{
		{"git-identity", "verify"}, {"git-identity", "verify", "--json"},
		{"git-identity", "status"}, {"git-identity", "status", "--json"},
		{"git-identity", "plan"}, {"git-identity", "plan", "--json"},
		applyGitAgain,
	} {
		r := h.run(args...)
		text := r.stdout + r.stderr
		for _, word := range never {
			if strings.Contains(text, word) {
				t.Errorf("%q prints %q:\n%s", args, word, text)
			}
		}
		all += text
	}
	return all
}

// A condition, a path and a value can hold a password. Only the file and the line
// are named, in text and in JSON.
func TestGitPartRepeatsNothingFromTheFiles(t *testing.T) {
	condition := "[includeIf \"hasconfig:remote.*.url:https://agent:" + madeUpPassword + "@git.example.com/**\"]\n\tpath = mine\n"
	for name, tc := range map[string]struct {
		later, nested string
		noGit         bool
		want          string // a file and a line
	}{
		"a condition after the block":     {later: condition, want: gitConfigFile + ", line 8"},
		"a condition without Git":         {later: condition, noGit: true, want: gitConfigFile + ", line 8"},
		"a condition in another file":     {later: "[include]\n\tpath = nested\n", nested: "[pull]\n\trebase = true\n" + condition, want: "nested, line 4"},
		"a path that Git cannot resolve":  {later: "[include]\n\tpath = ~nobody-has-this-name/" + madeUpPassword + "\n", want: gitConfigFile + ", line 8"},
		"a file with an error in a value": {later: "[include]\n\tpath = nested\n", nested: "[user]\n\tname = \"" + madeUpPassword + "\n", want: "nested, line 2"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newGitHome(t)
			if !tc.noGit {
				h.useGit(t)
			}
			h.write(t, "mine", somebodysName)
			h.write(t, "nested", tc.nested)
			h.ok(t, h.withOptions(applyGitAgain...)...)
			h.write(t, gitConfigFile, ownGitConfig+gitBlock+tc.later)
			says(t, h.everyOutput(t, madeUpPassword, "hasconfig", "Somebody"), tc.want)
		})
	}
}

// Once somebody changed the file of the kit, what is in it is not the kit's any
// more. The output says that it was changed, and where, and shows nothing of it.
func TestGitPartShowsNothingFromAChangedFile(t *testing.T) {
	for name, edit := range map[string]func(text string) string{
		"another name":            func(text string) string { return strings.Replace(text, "Lab Agent", madeUpPassword, 1) },
		"another address":         func(text string) string { return strings.Replace(text, "agent@", madeUpPassword+"@", 1) },
		"no address any more":     func(text string) string { return strings.Replace(text, "agent@example.com", madeUpPassword, 1) },
		"an error in a value":     func(string) string { return "[user]\n\tname = \"" + madeUpPassword + "\n" },
		"another setting":         func(text string) string { return text + "[author]\n\tname = " + madeUpPassword + "\n" },
		"nothing":                 func(string) string { return "" },
		"the file was taken away": nil,
	} {
		t.Run(name, func(t *testing.T) {
			h := newGitHome(t)
			h.useGit(t)
			h.ok(t, h.withOptions(applyGitAgain...)...)
			wrote := h.read(t, gitIdentityFile)
			if edit == nil {
				if err := os.Remove(h.path(gitIdentityFile)); err != nil {
					t.Fatal(err)
				}
			} else {
				h.write(t, gitIdentityFile, edit(wrote))
			}
			h.unchanged(t, func() {
				h.everyOutput(t, madeUpPassword)
				for _, args := range [][]string{
					{"git-identity", "plan"}, {"git-identity", "apply"},
					h.withOptions("git-identity", "plan"), h.withOptions("git-identity", "apply"),
				} {
					out := h.ok(t, args...)
					says(t, out, h.path(gitIdentityFile)+" was changed since the last apply")
					if strings.Contains(out, "Git will write") {
						t.Errorf("%q shows a name although the file was changed:\n%s", args, out)
					}
				}
				for _, args := range [][]string{applyGitAgain, h.withOptions(applyGitAgain...)} {
					h.fails(t, contract.ExitDriftFound, []string{"wskit changed nothing", h.path(gitIdentityFile)}, args...)
				}
			})
			// With the change taken back the preview shows the name again.
			h.write(t, gitIdentityFile, wrote)
			says(t, h.ok(t, "git-identity", "plan"), "Git will write Lab Agent <agent@example.com> into new commits.")
		})
	}
}

// Which project folders there are comes from the last apply in the journal. The
// file with their names counts only while it is as that apply left it.
func TestGitPartTakesTheFoldersFromTheJournal(t *testing.T) {
	for name, edit := range map[string]func(t *testing.T, h *recoveryHome){
		"the file names other folders": func(t *testing.T, h *recoveryHome) {
			h.write(t, workspaceRecord, "root = \""+h.path("elsewhere")+"\"\nsubdirs = []\n")
		},
		"the file is gone": func(t *testing.T, h *recoveryHome) {
			if err := os.Remove(h.path(workspaceRecord)); err != nil {
				t.Fatal(err)
			}
		},
		"the file cannot be read": func(t *testing.T, h *recoveryHome) {
			if err := os.Chmod(h.path(workspaceRecord), 0); err != nil {
				t.Fatal(err)
			}
		},
		"the file is a link to the same contents": func(t *testing.T, h *recoveryHome) {
			if err := os.Rename(h.path(workspaceRecord), h.path("same")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(h.path("same"), h.path(workspaceRecord)); err != nil {
				t.Fatal(err)
			}
		},
		"the file has an error": func(t *testing.T, h *recoveryHome) {
			h.write(t, workspaceRecord, "root = "+madeUpPassword+"\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newGitHome(t)
			h.useGit(t)
			h.ok(t, applyWorkspace...)
			h.ok(t, h.withOptions(applyGitAgain...)...)
			says(t, h.ok(t, "git-identity", "verify"), "git-identity: verified")
			edit(t, h)
			// The file alone is reason enough, also when every folder is in order.
			says(t, h.fails(t, contract.ExitFailed, nil, "git-identity", "verify").stdout, h.path(workspaceRecord))
			says(t, h.ok(t, "git-identity", "status"), "git-identity: not in place", h.path(workspaceRecord))
			// The part that wrote the file refuses the same state.
			if r := h.run("workspace", "verify"); r.err == nil {
				t.Errorf("workspace verify accepts it:\n%s", r.stdout)
			}
			// The journal still knows the folders that wskit made.
			h.git(t, "init", "-q", h.path(projectsFolder))
			h.git(t, "-C", h.path(projectsFolder), "config", "user.name", "Somebody")
			says(t, h.everyOutput(t, madeUpPassword, "Somebody"), h.path(workspaceRecord), "in "+h.path(projectsFolder)+", Git takes user.name")
		})
	}
	t.Run("the journal knows of no apply", func(t *testing.T) {
		h := newGitHome(t)
		h.useGit(t)
		h.ok(t, applyWorkspace...)
		h.ok(t, h.withOptions(applyGitAgain...)...)
		if err := os.Rename(h.partJournal(contract.UnitWorkspace), h.path("moved")); err != nil {
			t.Fatal(err)
		}
		says(t, h.fails(t, contract.ExitFailed, nil, "git-identity", "verify").stdout, h.path(workspaceRecord), "journal")
	})
	t.Run("the folders were taken back", func(t *testing.T) {
		h := newGitHome(t)
		h.useGit(t)
		h.ok(t, applyWorkspace...)
		h.ok(t, h.withOptions(applyGitAgain...)...)
		h.ok(t, h.approved(t, revertWorkspace)...)
		says(t, h.ok(t, "git-identity", "verify"), "git-identity: verified")
	})
}

// oldGit puts a Git first that does not know --show-scope, as before 2.26.
func (h *recoveryHome) oldGit(t *testing.T) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("this test asks Git, and there is none here")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do\n  case \"$a\" in --show-scope) echo 'error: unknown option' >&2; exit 129;; esac\ndone\nexec '" + git + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // a program of the test
		t.Fatal(err)
	}
	h.searchPath = dir + string(filepath.ListSeparator) + os.Getenv("PATH")
}

// A Git that cannot name the place of a value still says which value it uses, so
// the values are compared in every project folder.
func TestGitPartWithAnOldGit(t *testing.T) {
	for name, tc := range map[string]struct {
		later string
		own   bool // the repository sets a name of its own
		ok    bool
		want  []string
	}{
		"nothing after the block":       {ok: true},
		"another name":                  {later: "[include]\n\tpath = mine\n", want: []string{"another user.name"}},
		"the same name":                 {later: "[include]\n\tpath = same\n", ok: true},
		"another author":                {later: "[include]\n\tpath = author\n", want: []string{"author.name"}},
		"a condition that holds":        {later: "[includeIf \"gitdir:~/workspace/projects/\"]\n\tpath = mine\n", want: []string{"another user.name", projectsFolder}},
		"a condition that holds nested": {later: "[include]\n\tpath = nested\n", want: []string{"another user.name", projectsFolder}},
		"a condition that nothing tests": {later: "[includeIf \"gitdir:~/elsewhere/\"]\n\tpath = mine\n", ok: true,
			want: []string{gitConfigFile + ", line 8", "follows the block"}},
		"a name in the project folder": {own: true, want: []string{"another user.name", projectsFolder}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newGitHome(t)
			h.oldGit(t)
			h.write(t, "mine", somebodysName)
			h.write(t, "same", "[user]\n\tname = Lab Agent\n")
			h.write(t, "author", "[author]\n\tname = Somebody\n")
			h.write(t, "nested", "[includeIf \"gitdir:~/workspace/projects/\"]\n\tpath = mine\n")
			h.ok(t, applyWorkspace...)
			h.git(t, "init", "-q", h.path(projectsFolder))
			h.ok(t, h.withOptions(applyGitAgain...)...)
			if tc.own {
				h.git(t, "-C", h.path(projectsFolder), "config", "user.name", "Somebody")
			}
			h.write(t, gitConfigFile, ownGitConfig+gitBlock+tc.later)
			h.unchanged(t, func() {
				if tc.ok {
					says(t, h.ok(t, "git-identity", "verify"), append([]string{"git-identity: verified"}, tc.want...)...)
				} else {
					says(t, h.fails(t, contract.ExitFailed, nil, "git-identity", "verify").stdout, tc.want...)
					says(t, h.ok(t, "git-identity", "status"), append([]string{"git-identity: not in place"}, tc.want...)...)
				}
			})
			h.everyOutput(t, "Somebody")
		})
	}
	// Before the block is there, this Git cannot say what would override it. The
	// check after the first apply finds it, and the files go back.
	t.Run("the first apply", func(t *testing.T) {
		h := newGitHome(t)
		h.oldGit(t)
		h.ok(t, applyWorkspace...)
		h.git(t, "init", "-q", h.path(projectsFolder))
		h.git(t, "-C", h.path(projectsFolder), "config", "user.name", "Somebody")
		if r := h.run(h.withOptions(applyGitAgain...)...); r.err == nil {
			t.Fatalf("the apply reports success:\n%s", r.stdout)
		}
		h.gitFiles(t, ownGitConfig, "(absent)")
	})
}
