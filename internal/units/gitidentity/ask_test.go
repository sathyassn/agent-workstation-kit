package gitidentity

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// environment is a getenv with only PATH and what GIT_CONFIG_NOSYSTEM says.
func environment(searchPath string) func(string) string {
	return func(name string) string {
		switch name {
		case envPath:
			return searchPath
		case "GIT_CONFIG_NOSYSTEM":
			return "1"
		}
		return ""
	}
}

func TestAskGitNamesTheFileOfEachValue(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("this test asks Git, and there is none here")
	}
	home, _ := newLab(t)
	ask := AskGit(home, environment(os.Getenv("PATH")))
	if got, err := ask(t.Context(), home); err != nil || len(got) != 0 {
		t.Fatalf("an account without settings: %+v, %v", got, err)
	}
	write(t, filepath.Join(home, ConfigFilename), "[core]\n\teditor = vi\n[include]\n\tpath = other\n[includeIf \"gitdir:~/Work/\"]\n\tpath = work\n")
	write(t, filepath.Join(home, "other"), "[user]\n\tname = \"two\\nlines\"\n")
	got, err := ask(t.Context(), home)
	if err != nil || len(got) != 3 {
		t.Fatalf("readings = %+v, %v, want 3", got, err)
	}
	if name := got[1]; name.Key != gitUserName || name.Value != "two\nlines" || name.file() != filepath.Join(home, "other") || name.ofRepository() {
		t.Errorf("the name = %+v", name)
	}
	if !got[2].conditional() || got[0].conditional() {
		t.Errorf("the conditions = %t and %t", got[0].conditional(), got[2].conditional())
	}
	write(t, filepath.Join(home, "other"), "[user\n")
	if _, err := ask(t.Context(), home); !errors.Is(err, ErrGitFailed) || !strings.Contains(err.Error(), filepath.Join(home, "other")+", line 1") {
		t.Errorf("a file that Git cannot read = %v, want ErrGitFailed with the file and the line", err)
	}
}

// Only the file and the line are taken from a message of Git.
func TestFailedAt(t *testing.T) {
	t.Parallel()
	for stderr, want := range map[string]string{
		"fatal: bad config line 3 in file /lab/config\n":                                             "/lab/config, line 3",
		"fatal: bad config line 3 in file .git/config\n":                                             "/repo/.git/config, line 3",
		"error: could not expand include path 'value'\nfatal: bad config line 9 in file /lab/config": "/lab/config, line 9",
		"fatal: bad config line value in file /lab/config\n":                                         "run `git config --get user.name` there to see why",
		"fatal: another value\n":                                                                     "run `git config --get user.name` there to see why",
	} {
		if got := failedAt(stderr, "/repo"); got != want {
			t.Errorf("%q = %q, want %q", stderr, got, want)
		}
	}
}

// Without a Git that can answer, the unit says so. It never takes the program of
// a Mac that opens an installer window.
func TestAskGitWithoutAUsableGit(t *testing.T) {
	t.Parallel()
	home, _ := newLab(t)
	old := filepath.Join(home, "old")
	write(t, filepath.Join(old, "git"), "#!/bin/sh\necho 'error: unknown option' >&2\nexit 129\n")
	if err := os.Chmod(filepath.Join(old, "git"), 0o700); err != nil { //nolint:gosec // a program of the test
		t.Fatal(err)
	}
	for _, searchPath := range []string{"", home, "relative", old} {
		if _, err := AskGit(home, environment(searchPath))(t.Context(), home); !errors.Is(err, ErrNoGit) {
			t.Errorf("PATH %q = %v, want ErrNoGit", searchPath, err)
		}
	}
	if program := findGit(t.Context(), "/usr/bin"); strings.HasPrefix(program, appleGit) && executable(appleSelect) {
		t.Errorf("on a Mac, %s would be started", program)
	}
}

func TestParseReadingsRefusesHalfAnAnswer(t *testing.T) {
	t.Parallel()
	if _, err := parseReadings("global\x00file:/x\x00", true); !errors.Is(err, ErrGitFailed) {
		t.Errorf("half an answer = %v, want ErrGitFailed", err)
	}
	if got, err := parseReadings("user.name\nLab\x00user.email\nlab\x00", false); err != nil || len(got) != 2 || got[1].Value != "lab" || got[1].located() {
		t.Errorf("an answer without places = %+v, %v", got, err)
	}
}
