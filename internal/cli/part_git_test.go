package cli

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/gitidentity"
)

const (
	gitConfigFile   = gitidentity.ConfigFilename
	gitIdentityFile = gitidentity.IdentityFilename
	optionsFile     = "options.toml"
	ownGitConfig    = "[core]\n\teditor = vi\n"
	laterGitConfig  = "[pull]\n\trebase = true\n"
	gitOptions      = "[git]\nname = \"Lab Agent\"\nemail = \"agent@example.com\"\n"
	gitBlock        = gitidentity.BlockBegin + "\n[include]\n\tpath = .gitconfig-wskit\n" + gitidentity.BlockEnd + "\n"
)

var (
	applyGitAgain = []string{"git-identity", "apply", "--apply"}
	revertGit     = []string{"git-identity", "revert"}
)

// newGitHome is an account with a Git configuration of a person and a file for
// --config.
func newGitHome(t *testing.T) *recoveryHome {
	t.Helper()
	h := newRecoveryHome(t)
	h.write(t, gitConfigFile, ownGitConfig)
	h.write(t, optionsFile, gitOptions)
	return h
}

// withOptions adds the file for --config.
func (h *recoveryHome) withOptions(args ...string) []string {
	return append(slices.Clone(args), "--config", h.path(optionsFile))
}

// gitFiles proves what the two files of the part hold.
func (h *recoveryHome) gitFiles(t *testing.T, config, identity string) {
	t.Helper()
	for name, want := range map[string]string{gitConfigFile: config, gitIdentityFile: identity} {
		if got := h.read(t, name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
}

// gitReads returns what Git itself reads for key in this account.
func (h *recoveryHome) gitReads(t *testing.T, key string) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("this test asks Git, and there is none here")
	}
	cmd := exec.CommandContext(t.Context(), git, "config", "--includes", "--get", key) //nolint:gosec // reads the test's own home
	cmd.Dir = h.home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + h.home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CEILING_DIRECTORIES=" + h.home}
	out, err := cmd.Output()
	if err != nil {
		return "" // Git ends with status 1 when nothing sets the key
	}
	return strings.TrimSuffix(string(out), "\n")
}

// useGit lets the commands of this account find the Git of this machine.
func (h *recoveryHome) useGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("this test asks Git, and there is none here")
	}
	h.searchPath = os.Getenv("PATH")
}

// git runs Git as this account.
func (h *recoveryHome) git(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // prepares the test's own home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + h.home, "GIT_CONFIG_NOSYSTEM=1"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %q: %v\n%s", args, err, out)
	}
}

func TestGitPartWholeCircle(t *testing.T) {
	h := newGitHome(t)
	h.unchanged(t, func() {
		for _, verb := range []string{"plan", "apply"} {
			says(t, h.ok(t, h.withOptions("git-identity", verb)...), "replace "+h.path(gitConfigFile), "create "+h.path(gitIdentityFile),
				"Git will write Lab Agent <agent@example.com> into new commits.")
		}
		says(t, h.ok(t, "git-identity", "status"), "not in place", "no changes recorded")
		says(t, h.ok(t, revertGit...), "Nothing to undo")
		h.fails(t, contract.ExitFailed, nil, h.withOptions("git-identity", "verify")...)
		// Nobody gave a name yet, and wskit does not guess one.
		h.fails(t, contract.ExitRefused, []string{"does not know the name and the address yet", "[git]", "--config"}, applyGitAgain...)
	})
	says(t, h.ok(t, h.withOptions(applyGitAgain...)...), "Applied git-identity", "wskit git-identity revert")
	identity := h.read(t, gitIdentityFile)
	h.gitFiles(t, ownGitConfig+gitBlock, identity)
	if name, email := h.gitReads(t, "user.name"), h.gitReads(t, "user.email"); name != "Lab Agent" || email != "agent@example.com" {
		t.Fatalf("Git reads %q and %q", name, email)
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, "git-identity", "verify"), "git-identity: verified")
		says(t, h.ok(t, "git-identity", "status"), "git-identity: in place", "can take the changes back")
	})
	// A second apply finds nothing to change, with and without the options.
	for _, args := range [][]string{applyGitAgain, h.withOptions(applyGitAgain...)} {
		says(t, h.ok(t, args...), "no file changes needed")
		h.gitFiles(t, ownGitConfig+gitBlock, identity)
	}
	h.unchanged(t, func() {
		says(t, h.ok(t, revertGit...), "Undo all changes of git-identity", "put back  "+h.path(gitConfigFile), "remove    "+h.path(gitIdentityFile))
	})
	h.ok(t, h.approved(t, revertGit)...)
	h.gitFiles(t, ownGitConfig, "(absent)")
	if name := h.gitReads(t, "user.name"); name != "" {
		t.Fatalf("Git still reads %q after the undo", name)
	}
	// The circle works again, this time with the command for the whole account.
	h.ok(t, h.withOptions(applyGitAgain...)...)
	h.ok(t, h.approved(t, undoArgs)...)
	h.gitFiles(t, ownGitConfig, "(absent)")
}

// An account without any Git configuration has none again after the undo.
func TestGitPartInANewAccount(t *testing.T) {
	h := newGitHome(t)
	if err := os.Remove(h.path(gitConfigFile)); err != nil {
		t.Fatal(err)
	}
	h.ok(t, h.withOptions(applyGitAgain...)...)
	if h.read(t, gitConfigFile) != gitBlock {
		t.Fatalf("%s = %q", gitConfigFile, h.read(t, gitConfigFile))
	}
	h.ok(t, h.approved(t, revertGit)...)
	h.gitFiles(t, "(absent)", "(absent)")
}

// Another name replaces the first one, and the undo goes back before both.
func TestGitPartTakesNewValues(t *testing.T) {
	h := newGitHome(t)
	h.ok(t, h.withOptions(applyGitAgain...)...)
	h.write(t, optionsFile, strings.Replace(gitOptions, "Lab Agent", "Second Agent", 1))
	out := h.ok(t, h.withOptions("git-identity", "apply")...)
	says(t, out, "replace "+h.path(gitIdentityFile), "Second Agent <agent@example.com>")
	if strings.Contains(out, "blocked") {
		t.Fatalf("new values are blocked:\n%s", out)
	}
	h.ok(t, h.withOptions(applyGitAgain...)...)
	if name := h.gitReads(t, "user.name"); name != "Second Agent" {
		t.Fatalf("Git reads %q", name)
	}
	h.ok(t, h.approved(t, revertGit)...)
	h.gitFiles(t, ownGitConfig, "(absent)")
}

func TestGitPartJSON(t *testing.T) {
	h := newGitHome(t)
	validateJSON(t, compileSchema(t, "plan"), []byte(h.ok(t, h.withOptions("git-identity", "plan", "--json")...)))
	validateJSON(t, compileSchema(t, "explain"), []byte(h.ok(t, "git-identity", "explain", "--json")))
	h.ok(t, h.withOptions(applyGitAgain...)...)
	validateJSON(t, compileSchema(t, "status"), []byte(h.ok(t, "git-identity", "status", "--json")))
}

// A person's lines around the block stay through a second apply and an undo.
func TestGitPartKeepsAPersonsLines(t *testing.T) {
	h := newGitHome(t)
	h.ok(t, h.withOptions(applyGitAgain...)...)
	identity := h.read(t, gitIdentityFile)
	h.write(t, gitConfigFile, ownGitConfig+gitBlock+laterGitConfig)
	says(t, h.ok(t, applyGitAgain...), "no file changes needed")
	h.gitFiles(t, ownGitConfig+gitBlock+laterGitConfig, identity)
	h.unchanged(t, func() {
		says(t, h.ok(t, revertGit...), "take out  "+h.path(gitConfigFile), "remove    "+h.path(gitIdentityFile))
	})
	h.ok(t, h.approved(t, revertGit)...)
	h.gitFiles(t, ownGitConfig+laterGitConfig, "(absent)")
}

// An edit of what the part wrote is neither written over nor removed.
func TestGitPartRefusesItsEditedFiles(t *testing.T) {
	for name, tc := range map[string]struct{ file, old, now string }{
		"the block": {gitConfigFile, "path = .gitconfig-wskit", "path = mine"},
		"the file":  {gitIdentityFile, "Lab Agent", "Somebody Else"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newGitHome(t)
			h.ok(t, h.withOptions(applyGitAgain...)...)
			wrote := h.read(t, tc.file)
			h.write(t, tc.file, strings.Replace(wrote, tc.old, tc.now, 1))
			h.unchanged(t, func() {
				for _, args := range [][]string{applyGitAgain, h.withOptions(applyGitAgain...)} {
					h.fails(t, contract.ExitDriftFound, []string{"git-identity was not applied, and wskit changed nothing", h.path(tc.file)}, args...)
				}
				h.fails(t, contract.ExitDriftFound, []string{"nothing was undone", h.path(tc.file)}, revertGit...)
				says(t, h.ok(t, "git-identity", "status"), "a file changed since")
			})
			h.write(t, tc.file, wrote)
			h.ok(t, h.approved(t, revertGit)...)
			h.gitFiles(t, ownGitConfig, "(absent)")
		})
	}
}

// What a person set is named, and nothing is changed.
func TestGitPartIsBlocked(t *testing.T) {
	for name, tc := range map[string]struct {
		file, text string
		want       string
	}{
		"another name": {gitConfigFile, "[user]\n\tname = Somebody\n", gitConfigFile + ", line 2 sets user.name to another value"},
		"another file": {gitConfigFile, "[include]\n\tpath = work\n", gitConfigFile + ", line 2 makes Git read another file"},
		"own file":     {gitIdentityFile, "[user]\n\tname = Somebody\n", gitIdentityFile + " exists and wskit did not write it"},
		"no address":   {optionsFile, "[git]\nname = \"Lab Agent\"\n", "git.email is missing"},
		"no values":    {optionsFile, "", "does not know the name and the address yet"},
		"unknown key":  {optionsFile, "[git]\nuser = \"Lab Agent\"\n", "invalid planning input"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newGitHome(t)
			h.write(t, tc.file, tc.text)
			h.unchanged(t, func() {
				h.fails(t, contract.ExitRefused, []string{tc.want}, h.withOptions(applyGitAgain...)...)
			})
		})
	}
	t.Run("a link", func(t *testing.T) {
		h := newGitHome(t)
		if err := os.Rename(h.path(gitConfigFile), h.path("dotfiles")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("dotfiles", h.path(gitConfigFile)); err != nil {
			t.Fatal(err)
		}
		h.unchanged(t, func() {
			h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", "is a symlink"}, h.withOptions(applyGitAgain...)...)
		})
	})
	t.Run("options for a command that takes none", func(t *testing.T) {
		h := newGitHome(t)
		h.unchanged(t, func() {
			for _, verb := range []string{"status", "revert"} {
				h.fails(t, contract.ExitRefused, []string{"git-identity " + verb + " takes no options from --config"}, h.withOptions("git-identity", verb)...)
			}
		})
	})
}

// A block with the marker lines of the kit that no journal knows is somebody
// else's, also when it holds exactly what the kit would write.
func TestGitPartLeavesABlockItDidNotWrite(t *testing.T) {
	for name, block := range map[string]string{
		"with a setting of a person": gitidentity.BlockBegin + "\n[user]\n\tname = Somebody\n" + gitidentity.BlockEnd + "\n",
		"as the kit writes it":       gitBlock,
	} {
		t.Run(name, func(t *testing.T) {
			h := newGitHome(t)
			h.write(t, gitConfigFile, ownGitConfig+block)
			h.unchanged(t, func() {
				says(t, h.ok(t, h.withOptions("git-identity", "plan")...), "blocked: "+h.path(gitConfigFile))
				h.fails(t, contract.ExitRefused, []string{"wskit changed nothing", h.path(gitConfigFile), "wskit did not write it"}, h.withOptions(applyGitAgain...)...)
			})
		})
	}
}

// What Git itself uses decides, not the files alone: an include after the block
// can set another name.
func TestGitPartAsksGit(t *testing.T) {
	const somebody = "[user]\n\tname = Somebody\n"
	for name, tc := range map[string]struct {
		later string // in ~/.gitconfig after the block
		repo  string // a folder that is a repository
		ok    bool
		want  []string
	}{
		"an include with another name":    {later: "[include]\n\tpath = mine\n", want: []string{"user.name", "/mine"}},
		"an include with the same name":   {later: "[include]\n\tpath = same\n", want: []string{"user.name", "/same"}},
		"an include without a name":       {later: "[include]\n\tpath = colours\n", ok: true},
		"another author":                  {later: "[author]\n\tname = Somebody\n", want: []string{"author.name", gitConfigFile}},
		"a condition for a known folder":  {later: "[includeIf \"gitdir:~/workspace/projects/\"]\n\tpath = mine\n", repo: projectsFolder, want: []string{"user.name", "/mine", projectsFolder}},
		"a condition that nothing tests":  {later: "[includeIf \"gitdir:~/elsewhere/\"]\n\tpath = mine\n", ok: true, want: []string{"follows the block", gitConfigFile + ", line 8"}},
		"a condition in another include":  {later: "[include]\n\tpath = nested\n", ok: true, want: []string{"follows the block", "/nested, line 2"}},
		"a setting of the project folder": {repo: projectsFolder, later: "", ok: false, want: []string{"user.name", projectsFolder}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newGitHome(t)
			h.useGit(t)
			h.write(t, "mine", somebody)
			h.write(t, "same", "[user]\n\tname = Lab Agent\n")
			h.write(t, "colours", laterGitConfig)
			h.write(t, "nested", "[includeIf \"gitdir:~/elsewhere/\"]\n\tpath = mine\n")
			h.ok(t, applyWorkspace...)
			h.ok(t, h.withOptions(applyGitAgain...)...)
			says(t, h.ok(t, "git-identity", "verify"), "git-identity: verified")
			if tc.repo != "" {
				h.git(t, "init", "-q", h.path(tc.repo))
				if tc.later == "" {
					h.git(t, "-C", h.path(tc.repo), "config", "user.name", "Somebody")
				}
			}
			h.write(t, gitConfigFile, ownGitConfig+gitBlock+tc.later)
			h.unchanged(t, func() {
				if tc.ok {
					says(t, h.ok(t, "git-identity", "verify"), append([]string{"git-identity: verified"}, tc.want...)...)
					says(t, h.ok(t, "git-identity", "status"), append([]string{"git-identity: in place"}, tc.want...)...)
					says(t, h.ok(t, h.withOptions("git-identity", "plan")...), tc.want...)
					return
				}
				r := h.fails(t, contract.ExitFailed, nil, "git-identity", "verify")
				says(t, r.stdout, tc.want...)
				if strings.Contains(r.stdout, "Somebody") {
					t.Errorf("the output repeats a value of the person:\n%s", r.stdout)
				}
				says(t, h.ok(t, "git-identity", "status"), append([]string{"git-identity: not in place"}, tc.want...)...)
				h.fails(t, contract.ExitRefused, append([]string{"wskit changed nothing"}, tc.want...), h.withOptions(applyGitAgain...)...)
			})
		})
	}
}

// Without Git nobody can say what an include after the block does, also when it
// has a condition.
func TestGitPartWithoutGit(t *testing.T) {
	h := newGitHome(t)
	h.write(t, "mine", "[user]\n\tname = Somebody\n")
	h.ok(t, h.withOptions(applyGitAgain...)...)
	h.write(t, gitConfigFile, ownGitConfig+gitBlock+"[include]\n\tpath = mine\n")
	says(t, h.fails(t, contract.ExitFailed, nil, "git-identity", "verify").stdout, "line 8", "cannot ask Git")
	h.write(t, gitConfigFile, ownGitConfig+gitBlock+"[includeIf \"gitdir:~/work/\"]\n\tpath = mine\n")
	says(t, h.fails(t, contract.ExitFailed, nil, "git-identity", "verify").stdout, "not checked", gitConfigFile+", line 8")
	says(t, h.ok(t, "git-identity", "status"), "git-identity: not in place", "not checked")
}

// verify compares with the last apply in the journal, not with the file that it
// checks.
func TestGitPartVerifiesAgainstTheJournal(t *testing.T) {
	h := newGitHome(t)
	h.ok(t, h.withOptions(applyGitAgain...)...)
	wrote := h.read(t, gitIdentityFile)
	h.write(t, gitIdentityFile, strings.Replace(wrote, "Lab Agent", "Somebody Else", 1))
	h.unchanged(t, func() {
		says(t, h.fails(t, contract.ExitFailed, nil, "git-identity", "verify").stdout, h.path(gitIdentityFile), "last apply")
		says(t, h.ok(t, "git-identity", "status"), "git-identity: not in place")
	})
	h.write(t, gitIdentityFile, wrote)
	says(t, h.ok(t, "git-identity", "verify"), "git-identity: verified")
	if err := os.Rename(h.partJournal(contract.UnitGitIdentity), h.path("moved")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"git-identity", "verify"}, h.withOptions("git-identity", "verify")} {
		says(t, h.fails(t, contract.ExitFailed, nil, args...).stdout, "cannot be confirmed")
	}
}

// After an interruption nothing is written, and the steps that resume names lead
// back to the state before the run.
func TestGitPartAfterAnInterruption(t *testing.T) {
	needsNoPutBack(t)
	for name, betweenTheFiles := range map[string]bool{"after both files": false, "between the two files": true} {
		t.Run(name, func(t *testing.T) {
			h := newGitHome(t)
			h.ok(t, h.withOptions(applyGitAgain...)...)
			h.openRun(t, contract.UnitGitIdentity)
			wants := []string{"of git-identity was interrupted", h.path(gitIdentityFile) + ": it was not there before the run", h.partJournal(contract.UnitGitIdentity) + "/backups/"}
			if betweenTheFiles {
				h.write(t, gitConfigFile, ownGitConfig)
			} else {
				wants = append(wants, h.path(gitConfigFile)+": it is different")
			}
			var message string
			h.unchanged(t, func() {
				for _, args := range [][]string{h.withOptions(applyGitAgain...), revertGit} {
					h.fails(t, contract.ExitRecoveryBlocks, []string{"wskit resume", "by hand"}, args...)
				}
				h.fails(t, contract.ExitRecoveryBlocks, []string{"shell was not changed", "of git-identity was interrupted"}, applyShell...)
				message = h.fails(t, contract.ExitRefused, wants, putBackArgs...).stderr
			})
			for _, m := range shownCommand.FindAllStringSubmatch(message, -1) {
				if out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", m[1]).CombinedOutput(); err != nil { //nolint:gosec // the command under test
					t.Fatalf("%s: %v\n%s", m[1], err, out)
				}
			}
			h.gitFiles(t, ownGitConfig, "(absent)")
			closeByHand(t, message)
			h.ok(t, h.withOptions(applyGitAgain...)...)
			h.ok(t, h.approved(t, revertGit)...)
			h.gitFiles(t, ownGitConfig, "(absent)")
		})
	}
}
