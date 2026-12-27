package gitidentity

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// gitList returns what Git itself reads from a file, in the form key=value.
func gitList(t *testing.T, text string) ([]string, error) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("this test compares with Git, and there is none here")
	}
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), git, "config", "--file", path, "--list", "--null") //nolint:gosec // reads a file of the test
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Dir(path), "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var list []string
	for _, entry := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if entry != "" {
			key, value, _ := strings.Cut(entry, "\n")
			list = append(list, key+"="+value)
		}
	}
	return list, nil
}

// The parser reads every file as Git does.
func TestParseGitConfigLikeGit(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"empty":               "",
		"plain":               "[user]\n\tname = Lab Agent\n\temail = agent@example.com\n",
		"no last line break":  "[user]\n\tname = Lab Agent",
		"other letter cases":  "[USER]\nName = Lab Agent\n",
		"on the header line":  "[user] name = Lab Agent\n",
		"two headers":         "[core] [user] name = Lab Agent\n",
		"quotes":              "[user]\nname = \"Lab \\\"One\\\" \\\\ Agent \" # why\n",
		"comments":            "# [user]\n; name = no\n[user] ; here\nname = Lab ; Agent\n",
		"comment with a mark": "[user]\n# goes on \\\nname = Lab Agent\n",
		"a line that goes on": "[user]\nname = Lab \\\n  Agent\n",
		"inner spaces":        "[user]\nname =   Lab   Agent   \n",
		"without a value":     "[user]\nuseConfigOnly\n",
		"an empty value":      "[user]\nname =\n",
		"line breaks of DOS":  "[user]\r\nname = Lab Agent\r\n",
		"include":             "[include]\n\tpath = other\n",
		"include with a rule": "[includeIf \"gitdir:~/work/\"]\n\tpath = work\n",
		"old section form":    "[user.old]\nname = Lab Agent\n",
		"no section":          "name = Lab Agent\n",
		"a quote in a rule":   "[includeIf \"gitdir:~/a\\\"b/\"]\npath = work\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want, err := gitList(t, text)
			if err != nil {
				t.Fatalf("Git does not read this file: %v", err)
			}
			settings, err := parseGitConfig(text)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, s := range settings {
				got = append(got, s.key+"="+s.value)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("read %q, and Git reads %q", got, want)
			}
		})
	}
}

func TestParseGitConfigRefusesWhatGitRefuses(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"an open header":       "[user\nname = Lab Agent\n",
		"an open quote":        "[user]\nname = \"Lab Agent\n",
		"an unknown escape":    "[user]\nname = Lab \\q\n",
		"a name with an error": "[user]\nna!me = Lab Agent\n",
		"a rule without quote": "[includeIf gitdir]\npath = work\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if list, err := gitList(t, text); err == nil {
				t.Fatalf("Git reads this file: %q", list)
			}
			if got, err := parseGitConfig(text); !errors.Is(err, ErrUnreadable) {
				t.Fatalf("read %v, %v, want ErrUnreadable", got, err)
			}
		})
	}
}

func TestSettingsNameTheirLine(t *testing.T) {
	t.Parallel()
	settings, err := parseGitConfig("# first\n[user]\n\n\tname = Lab \\\n Agent\n\temail = agent@example.com\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(settings) != 2 || settings[0].line != 4 || settings[1].line != 6 {
		t.Fatalf("settings = %+v, want lines 4 and 6", settings)
	}
}

// What quote writes, Git reads back.
func TestIdentityFileSurvivesGit(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"Lab Agent", `Lab "One" Agent`, `back\slash`, "hash # and ; semicolon", "Ägent Straße"} {
		id := Identity{Name: name, Email: "agent@example.com"}
		if problems := id.problems(); len(problems) > 0 {
			t.Fatalf("%q is refused: %q", name, problems)
		}
		if got := identityOf(id.file()); got != id {
			t.Errorf("read back %+v, want %+v", got, id)
		}
		list, err := gitList(t, string(id.file()))
		if want := []string{"user.name=" + name, "user.email=agent@example.com"}; err != nil || !slices.Equal(list, want) {
			t.Errorf("Git reads %q, %v, want %q", list, err, want)
		}
	}
}
