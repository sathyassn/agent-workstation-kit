package runtimes_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

// A question to mise gets its own folders, with what an answer depends on: the marks of
// installs that were cut off, and the settings files that the account trusts.
func TestQuestionEnv(t *testing.T) {
	t.Parallel()
	home, private := t.TempDir(), t.TempDir()
	account := runtimes.MiseFoldersOf("linux", home)
	if account.State != filepath.Join(home, ".local/state/mise") || account.Cache != filepath.Join(home, ".cache/mise") {
		t.Fatalf("folders = %+v", account)
	}
	if got := runtimes.MiseFoldersOf("macos", home).Cache; got != filepath.Join(home, "Library/Caches/mise") {
		t.Errorf("cache on a Mac = %s", got)
	}
	if _, err := runtimes.QuestionEnv(account, t.TempDir()); err != nil {
		t.Fatalf("an account without these folders: %v", err)
	}
	copied := []string{
		"state/incomplete-installs/.migrated",
		"state/incomplete-installs/gh/2.103.3/incomplete",
		"cache/npm-made-up/1.0.0/incomplete",
	}
	left := []string{"state/tracked-configs/made-up", "cache/gh/2.103.3/remote-versions"}
	place := func(top, cache, state, name string) string {
		if rest, ok := filepath.Rel("cache", name); ok == nil && filepath.IsLocal(rest) {
			return filepath.Join(top, cache, rest)
		}
		rest, _ := filepath.Rel("state", name)
		return filepath.Join(top, state, rest)
	}
	for _, name := range slices.Concat(copied, left) {
		path := place(home, ".cache/mise", ".local/state/mise", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	trusted := filepath.Join(account.State, "trusted-configs")
	if err := os.Mkdir(trusted, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/made-up/repo", filepath.Join(trusted, "repo")); err != nil {
		t.Fatal(err)
	}
	env, err := runtimes.QuestionEnv(account, private)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"MISE_AUTO_INSTALL=false", "MISE_CACHE_DIR=" + filepath.Join(private, "cache"), "MISE_STATE_DIR=" + filepath.Join(private, "state")}
	if !slices.Equal(env, want) {
		t.Errorf("env = %q", env)
	}
	for _, name := range copied {
		if _, err := os.Stat(place(private, "cache", "state", name)); err != nil {
			t.Error(err)
		}
	}
	for _, name := range left {
		if _, err := os.Stat(place(private, "cache", "state", name)); err == nil {
			t.Errorf("%s was copied, and no answer depends on it", name)
		}
	}
	if target, err := os.Readlink(filepath.Join(private, "state/trusted-configs/repo")); err != nil || target != "/made-up/repo" {
		t.Errorf("the trusted file: %q, %v", target, err)
	}
}
