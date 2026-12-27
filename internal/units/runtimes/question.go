package runtimes

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// ErrNoAnswer reports a program that did not answer in time. It says nothing about
// whether the program works.
var ErrNoAnswer = errors.New("did not answer in time")

// outputDelay is how long a question waits for the output of a program that a stopped
// one leaves behind.
const outputDelay = 2 * time.Second

// MiseFolders are the folders in which mise keeps its cache and its state.
type MiseFolders struct{ Cache, State string }

// MiseFoldersOf returns those of the account with this home folder. osName is "macos"
// or "linux".
func MiseFoldersOf(osName, home string) MiseFolders {
	caches := ".cache"
	if osName == osMacOS {
		caches = "Library/Caches"
	}
	return MiseFolders{Cache: filepath.Join(home, caches, miseName), State: filepath.Join(home, ".local/state", miseName)}
}

// QuestionEnv returns the variables with which mise answers a question and changes
// nothing in the account. On its own mise installs what is missing before it starts a
// program with `mise exec`, and every command writes into its cache and its state. So
// it gets a new cache and state below private, with a copy of what an answer depends on.
func QuestionEnv(account MiseFolders, private string) ([]string, error) {
	own := MiseFolders{Cache: filepath.Join(private, "cache"), State: filepath.Join(private, "state")}
	for _, c := range []struct{ from, to, pattern string }{
		// Installs that were cut off. Without these files mise takes them for complete.
		{account.State, own.State, "incomplete-installs/.migrated"},
		{account.State, own.State, "incomplete-installs/*/*/incomplete"},
		{account.Cache, own.Cache, "*/*/incomplete"}, // up to mise 2026.10.3
		// The settings files that the account trusts, and those it leaves out.
		{account.State, own.State, "trusted-configs/*"},
		{account.State, own.State, "ignored-configs/*"},
	} {
		if err := copyMatches(c.from, c.to, c.pattern); err != nil {
			return nil, fmt.Errorf("prepare a question to mise: %w", err)
		}
	}
	return []string{"MISE_AUTO_INSTALL=false", "MISE_CACHE_DIR=" + own.Cache, "MISE_STATE_DIR=" + own.State}, nil
}

// copyMatches copies the files and links below from that match pattern. mise can be at
// work, so one that goes in the meantime is no error.
func copyMatches(from, to, pattern string) error {
	names, err := fs.Glob(os.DirFS(from), pattern)
	if err != nil {
		return fmt.Errorf("look for %s: %w", pattern, err)
	}
	for _, name := range names {
		err := copyEntry(filepath.Join(from, name), filepath.Join(to, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func copyEntry(from, to string) error {
	info, err := os.Lstat(from)
	if err != nil {
		return fmt.Errorf("copy for mise: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(to), dirPerm); err != nil {
		return fmt.Errorf("copy for mise: %w", err)
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(from)
		if err == nil {
			err = os.Symlink(target, to)
		}
		if err != nil {
			return fmt.Errorf("copy for mise: %w", err)
		}
	case info.Mode().IsRegular():
		data, err := readBounded(from, info)
		if err == nil {
			err = os.WriteFile(to, data, filePerm) //nolint:gosec // in the private folder
		}
		if err != nil {
			return fmt.Errorf("copy for mise: %w", err)
		}
	}
	return nil
}

// Ask runs the command that ask makes, and ends it after limit. what names the question
// in an error.
func Ask(ctx context.Context, limit time.Duration, what string, ask func(context.Context) *exec.Cmd) error {
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := ask(limited)
	cmd.WaitDelay = outputDelay
	err := cmd.Run()
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("%s: %w", what, ctx.Err())
	case limited.Err() != nil:
		return fmt.Errorf("%s %w (%s)", what, ErrNoAnswer, limit)
	}
	return fmt.Errorf("%s: %w", what, err)
}
