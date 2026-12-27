package gitidentity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	askTimeout = 10 * time.Second
	askGrace   = time.Second

	envHome = "HOME"
	envPath = "PATH"

	// appleGit starts the Git of the developer tools. Without them it opens an
	// installer window, so it is never started.
	appleGit      = "/usr/bin/git"
	appleSelect   = "/usr/bin/xcode-select"
	appleGitBelow = "usr/bin/git"

	// Exit statuses of `git config`.
	gitNothingSet    = 1
	gitUnknownOption = 129

	// askedKeys are the names and addresses that Git can write into a commit, and
	// what makes it read another file.
	askedKeys = `^((user|author|committer)\.(name|email)|include\.path|includeif\..*\.path)$`

	originFile = "file:"
)

var (
	// ErrNoGit says that there is no Git here that can be asked.
	ErrNoGit = errors.New("git-identity: there is no Git here that wskit can ask")
	// ErrGitFailed says that Git itself could not read its settings.
	ErrGitFailed = errors.New("git-identity: Git cannot read its settings")

	errUnknownOption = errors.New("git-identity: this Git does not know an option")
)

// Reading is one setting that Git read, with the place that it comes from. A Git
// before 2.26 cannot name the place; then Scope and Origin are empty.
type Reading struct {
	Scope  string // such as global, or local for the settings of a repository
	Origin string // file: and the path, for a value from a file
	Key    string // the section and the name in lower case
	Value  string
}

// located reports whether Git named the place of the setting.
func (r Reading) located() bool { return r.Origin != "" }

// file is the file that sets the value, in words when it is no file by its full
// path.
func (r Reading) file() string {
	if !r.located() {
		return "a file that this Git is too old to name"
	}
	path, ok := strings.CutPrefix(r.Origin, originFile)
	if !ok || !filepath.IsAbs(path) {
		return "the settings of the repository there"
	}
	return filepath.Clean(path)
}

// ofRepository reports whether Git read the setting after the files of the
// account.
func (r Reading) ofRepository() bool {
	return r.Scope == "local" || r.Scope == "worktree" || r.Scope == "command"
}

// conditional reports whether the setting is an includeIf. Its condition is never
// printed: it can hold an address with a password in it.
func (r Reading) conditional() bool { return strings.HasPrefix(r.Key, gitIncludeIf) }

// AskFunc returns the names, the addresses and the includes that Git reads in the
// folder dir, in the order in which it reads them. The last value counts.
type AskFunc func(ctx context.Context, dir string) ([]Reading, error)

// AskGit asks the Git that the account would start. getenv gives the environment
// of the account, and home is its home folder.
func AskGit(home string, getenv func(string) string) AskFunc {
	return func(ctx context.Context, dir string) ([]Reading, error) {
		program := findGit(ctx, getenv(envPath))
		if program == "" {
			return nil, ErrNoGit
		}
		env := []string{envHome + "=" + home, envPath + "=" + getenv(envPath), "LC_ALL=C"}
		// These decide which files Git reads.
		for _, name := range []string{"XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM"} {
			if v := getenv(name); v != "" {
				env = append(env, name+"="+v)
			}
		}
		readings, err := query(ctx, dir, env, program, true)
		if errors.Is(err, errUnknownOption) { // then it still says which values it uses
			readings, err = query(ctx, dir, env, program, false)
		}
		if errors.Is(err, errUnknownOption) {
			return nil, fmt.Errorf("%w: %s is too old", ErrNoGit, program)
		}
		return readings, err
	}
}

// query asks once. With places, Git also names the scope and the file of each
// setting.
func query(ctx context.Context, dir string, env []string, program string, places bool) ([]Reading, error) {
	args := []string{"config", "--includes"}
	if places {
		args = append(args, "--show-scope", "--show-origin")
	}
	out, stderr, err := runQuery(ctx, dir, env, program, append(args, "-z", "--get-regexp", askedKeys)...)
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return nil, fmt.Errorf("ask Git: %w", ctx.Err())
	case errors.As(err, &exit) && exit.ExitCode() == gitNothingSet:
		return nil, nil
	case errors.As(err, &exit) && exit.ExitCode() == gitUnknownOption:
		return nil, errUnknownOption
	case err != nil:
		return nil, fmt.Errorf("%w in %s: %w: %s", ErrGitFailed, dir, err, failedAt(stderr, dir))
	}
	return parseReadings(out, places)
}

// failedAt takes only the file and the line from the message of Git. The rest of
// the message can repeat what the file holds.
func failedAt(stderr, dir string) string {
	for line := range strings.Lines(stderr) {
		place, ok := strings.CutPrefix(strings.TrimSpace(line), "fatal: bad config line ")
		if !ok {
			continue
		}
		number, file, ok := strings.Cut(place, " in file ")
		if _, err := strconv.Atoi(number); !ok || err != nil {
			continue
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		return file + ", line " + number
	}
	return "run `git config --get user.name` there to see why"
}

// parseReadings reads what `git config -z` prints: with places the scope and the
// origin, and then the key with a line break and the value, each with a zero byte
// after it.
func parseReadings(out string, places bool) ([]Reading, error) {
	if out == "" {
		return nil, nil
	}
	each := 1
	if places {
		each = 3
	}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(fields)%each != 0 {
		return nil, fmt.Errorf("%w: its answer has %d parts", ErrGitFailed, len(fields))
	}
	var all []Reading
	for f := range slices.Chunk(fields, each) {
		var r Reading
		if places {
			r.Scope, r.Origin = f[0], f[1]
		}
		r.Key, r.Value, _ = strings.Cut(f[each-1], "\n")
		all = append(all, r)
	}
	return all, nil
}

// findGit returns the first Git in the folders of searchPath, or nothing.
func findGit(ctx context.Context, searchPath string) string {
	for _, dir := range filepath.SplitList(searchPath) {
		if !filepath.IsAbs(dir) {
			continue
		}
		program := filepath.Join(dir, "git")
		if !executable(program) {
			continue
		}
		if started, err := filepath.EvalSymlinks(program); runtime.GOOS == platform.Darwin && (err != nil || started == appleGit) {
			if program = developerGit(ctx); program == "" {
				continue
			}
		}
		return program
	}
	return ""
}

// developerGit returns the Git of the developer tools of a Mac, when they are
// installed. xcode-select only names their folder and opens no window.
func developerGit(ctx context.Context) string {
	out, _, err := runQuery(ctx, "/", nil, appleSelect, "-p")
	dir := strings.TrimSpace(out)
	if err != nil || !filepath.IsAbs(dir) {
		return ""
	}
	if program := filepath.Join(dir, appleGitBelow); executable(program) {
		return program
	}
	return ""
}

func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// runQuery runs one program that only reads, with nothing but env in its
// environment.
func runQuery(ctx context.Context, dir string, env []string, program string, args ...string) (stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...) //nolint:gosec // Git or xcode-select by its full path, with fixed arguments
	cmd.Dir, cmd.WaitDelay = dir, askGrace
	cmd.Env = append([]string{}, env...) // not nil: that would be the environment of wskit
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err = cmd.Run()
	return out.String(), errs.String(), err
}
