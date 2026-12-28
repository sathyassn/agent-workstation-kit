package repotest

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// namesShown is how many changed files a message names.
const namesShown = 5

// state is what git says about a working folder.
type state struct {
	commit string
	tree   string
	// changes are the entries of git status, "XY path", with untracked files
	// and submodules. Ignored files are not among them.
	changes []string
	// hidden are files whose changes git was told not to report.
	hidden []string
}

func (s state) clean() bool { return len(s.changes) == 0 && len(s.hidden) == 0 }

// problems says why a test of this state is not a test of its commit.
func (s state) problems() []string {
	var out []string
	if len(s.changes) > 0 {
		out = append(out, "the folder held changes that are not in the commit: "+nameSome(paths(s.changes)))
	}
	if len(s.hidden) > 0 {
		out = append(out, "git does not report changes in some files (assume-unchanged or skip-worktree): "+nameSome(s.hidden))
	}
	return out
}

// changedSince returns the files whose status differs from before.
func (s state) changedSince(before state) []string {
	var changed []string
	for _, entry := range s.changes {
		if !slices.Contains(before.changes, entry) {
			changed = append(changed, entry)
		}
	}
	for _, entry := range before.changes {
		if !slices.Contains(s.changes, entry) {
			changed = append(changed, entry)
		}
	}
	names := paths(changed)
	for _, name := range s.hidden {
		if !slices.Contains(before.hidden, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func paths(changes []string) []string {
	out := make([]string, 0, len(changes))
	for _, entry := range changes {
		out = append(out, entry[min(len("XY "), len(entry)):])
	}
	return out
}

func nameSome(names []string) string {
	quoted := make([]string, 0, namesShown)
	for _, name := range names[:min(len(names), namesShown)] {
		quoted = append(quoted, strconv.Quote(name))
	}
	text := strings.Join(quoted, ", ")
	if more := len(names) - namesShown; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

// repositoryFolder resolves folder and checks that it is the top of a git
// working folder.
func (t Tester) repositoryFolder(ctx context.Context, folder string) (string, error) {
	folder, err := filepath.Abs(folder)
	if err != nil {
		return "", fmt.Errorf("resolve folder: %w", err)
	}
	info, err := os.Stat(folder)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrFolder, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %s is not a folder", ErrFolder, folder)
	}
	top, err := t.git(ctx, folder, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("%w: %s is not a git repository with files: %w", ErrFolder, folder, err)
	}
	top = strings.TrimSuffix(top, "\n")
	topInfo, err := os.Stat(top)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrFolder, err)
	}
	if !os.SameFile(info, topInfo) {
		return "", fmt.Errorf("%w: %s is inside the repository %s; name the repository folder itself", ErrFolder, folder, top)
	}
	return top, nil
}

func (t Tester) inspect(ctx context.Context, folder string) (state, error) {
	ids, err := t.git(ctx, folder, "rev-parse", "HEAD^{commit}", "HEAD^{tree}")
	if err != nil {
		return state{}, fmt.Errorf("read the commit of %s: %w", folder, err)
	}
	commit, tree, _ := strings.Cut(strings.TrimSpace(ids), "\n")
	status, err := t.git(ctx, folder, "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return state{}, fmt.Errorf("read the changes in %s: %w", folder, err)
	}
	files, err := t.git(ctx, folder, "ls-files", "-v", "-z")
	if err != nil {
		return state{}, fmt.Errorf("list the files of %s: %w", folder, err)
	}
	s := state{commit: commit, tree: tree, changes: entries(status)}
	for _, entry := range entries(files) {
		// A lower-case tag is assume-unchanged; S is skip-worktree.
		tag, path, _ := strings.Cut(entry, " ")
		if tag == "S" || tag != strings.ToUpper(tag) {
			s.hidden = append(s.hidden, path)
		}
	}
	return s, nil
}

// entries splits NUL-terminated output.
func entries(out string) []string {
	out = strings.TrimSuffix(out, "\x00")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\x00")
}

// repositoryAddress returns the address of the origin remote, or "" when it
// has none with a host name.
func (t Tester) repositoryAddress(ctx context.Context, folder string) string {
	raw, err := t.git(ctx, folder, "config", "--get", "remote.origin.url")
	if err != nil {
		return ""
	}
	return address(strings.TrimSpace(raw))
}

// address turns a remote URL into HOST/PATH. It drops the scheme, the user,
// the port and any password, so the result can be stored and compared.
func address(remote string) string {
	var host, path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return ""
		}
		host, path = u.Hostname(), u.Path
	} else {
		// The short SSH form, user@host:path. A path has no colon before
		// its first slash.
		login, rest, ok := strings.Cut(remote, ":")
		if !ok || strings.Contains(login, "/") {
			return ""
		}
		host, path = login[strings.LastIndex(login, "@")+1:], rest
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if host == "" || path == "" {
		return ""
	}
	return strings.ToLower(host) + "/" + path
}

// git runs one read-only git command in folder and returns its output.
func (t Tester) git(ctx context.Context, folder string, args ...string) (string, error) {
	// A file watcher or an untracked-files cache could answer from memory
	// instead of from the files.
	argv := append([]string{"git", "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false"}, args...)
	result, err := t.Commands.Run(ctx, platform.ExecSpec{
		Argv: argv,
		Env:  append(t.environment(folder), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"),
		Dir:  folder,
	})
	if err != nil {
		return "", fmt.Errorf("run git: %w", err)
	}
	if result.ExitCode != 0 {
		message, _, _ := strings.Cut(strings.TrimSpace(result.Stderr), "\n")
		if message == "" {
			message = "exit code " + strconv.Itoa(result.ExitCode)
		}
		return "", errors.New("git " + args[0] + ": " + message)
	}
	return result.Stdout, nil
}
