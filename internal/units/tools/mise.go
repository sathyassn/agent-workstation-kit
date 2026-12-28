package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

const (
	systemPath  = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	askTimeout  = time.Minute
	folderPerm  = 0o700
	configPerm  = 0o600
	configName  = "config.toml"
	osMacOS     = "macos"
	saysNothing = "it says nothing"
)

// isolated is an empty private folder in which mise sees one settings file and no
// other. mise also reads the settings of the folder it starts in and of the folders
// above it, of the home folder and of /etc/mise, and many variables. Each of them
// can choose another version or let another package run its install step. Its
// folder for programs stays that of the account. For an install its folders for
// downloads and state do too. For a question they are copies, and mise may install
// nothing. scripts/lib/mise_tools.py does the same.
type isolated struct {
	dir string
	env []string
	// limit ends a question.
	limit time.Duration
}

func (p part) isolate(config []byte, question bool) (isolated, func(), error) {
	fail := func(err error) (isolated, func(), error) {
		return isolated{}, func() {}, fmt.Errorf("make a private folder for mise: %w", err)
	}
	top, err := os.MkdirTemp("", "wskit-mise-")
	if err != nil {
		return fail(err)
	}
	remove := func() { _ = os.RemoveAll(top) } // a leftover in the temporary folder harms nobody
	dir, err := filepath.EvalSymlinks(top)
	if err != nil {
		remove()
		return fail(err)
	}
	for _, name := range []string{"home", "system", "work"} {
		if err := os.Mkdir(filepath.Join(dir, name), folderPerm); err != nil {
			remove()
			return fail(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, configName), config, configPerm); err != nil {
		remove()
		return fail(err)
	}
	account := runtimes.MiseFoldersOf(p.osName, p.home)
	folders := []string{"MISE_CACHE_DIR=" + account.Cache, "MISE_STATE_DIR=" + account.State}
	if question {
		if folders, err = runtimes.QuestionEnv(account, dir); err != nil {
			remove()
			return fail(err)
		}
		folders = append(folders, "MISE_OFFLINE=true") // everything that counts is on this machine
	}
	return isolated{dir: filepath.Join(dir, "work"), limit: p.limit, env: append([]string{
		"HOME=" + filepath.Join(dir, "home"),
		"MISE_DATA_DIR=" + filepath.Join(p.home, ".local/share/mise"),
		"MISE_GLOBAL_CONFIG_FILE=" + filepath.Join(dir, configName),
		"MISE_SYSTEM_CONFIG_DIR=" + filepath.Join(dir, "system"),
		// mise looks in the folders above its own until it reaches this one.
		"MISE_CEILING_PATHS=" + dir,
	}, folders...)}, remove, nil
}

// ask runs one question to mise and returns what it prints. An error has the words
// of mise.
func (i isolated) ask(ctx context.Context, bin string, args ...string) (string, error) {
	var out, errs bytes.Buffer
	err := runtimes.Ask(ctx, i.limit, "mise "+strings.Join(args, " "), func(ctx context.Context) *exec.Cmd {
		cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // bin is mise, and the arguments are fixed
		cmd.Dir, cmd.Env = i.dir, append([]string{"PATH=" + systemPath}, i.env...)
		cmd.Stdout, cmd.Stderr = &out, &errs
		return cmd
	})
	switch {
	case err == nil:
		return out.String(), nil
	case errors.Is(err, runtimes.ErrNoAnswer), ctx.Err() != nil:
		return "", err //nolint:wrapcheck // it names the question already
	}
	said := strings.TrimSpace(errs.String())
	if said == "" {
		said = saysNothing
	}
	return "", fmt.Errorf("%w: %s", err, said)
}

// row is one version in the answer of `mise ls --json`.
type row struct {
	Version     string `json:"version"`
	Installed   bool   `json:"installed"`
	InstallPath string `json:"install_path"`
}

// installed returns the installed versions by tool.
func (i isolated) installed(ctx context.Context, bin string) (map[string][]row, error) {
	text, err := i.ask(ctx, bin, "ls", "--current", "--json")
	if err != nil {
		return nil, err
	}
	var rows map[string][]row
	if err := json.Unmarshal([]byte(text), &rows); err != nil {
		return nil, fmt.Errorf("read the answer of mise: %w", err)
	}
	for name, versions := range rows {
		rows[name] = slices.DeleteFunc(versions, func(r row) bool { return !r.Installed })
	}
	return rows, nil
}

// claude starts Claude Code from the folder of mise and compares its version. Its
// folder can be there without the program in it, so only the answer counts. The look
// at its place comes first: when mise may install nothing, `mise exec` takes any
// claude on PATH in place of a missing one.
func (i isolated) claude(ctx context.Context, bin, folder, version string) error {
	where, err := i.ask(ctx, bin, "which", claudeProgram)
	if err != nil {
		return err
	}
	if path, err := filepath.Rel(folder, strings.TrimSpace(where)); err != nil || !filepath.IsLocal(path) {
		return fmt.Errorf("%w: it is %s, not in %s", errClaude, strings.TrimSpace(where), folder)
	}
	said, err := i.ask(ctx, bin, "exec", "--", claudeProgram, "--version")
	if err != nil {
		return err
	}
	if fields := strings.Fields(said); len(fields) == 0 || fields[0] != version {
		return fmt.Errorf("%w: it says %q", errClaude, strings.TrimSpace(said))
	}
	return nil
}

var (
	errClaude  = errors.New("this is not the Claude Code of the list")
	errVersion = errors.New("this is no version")
)

// older says whether the version have is older than need. Both are three numbers.
func older(have, need string) (bool, error) {
	numbers := func(text string) ([]int, error) {
		parts := strings.Split(text, ".")
		if len(parts) != 3 {
			return nil, fmt.Errorf("%w: %q", errVersion, text)
		}
		out := make([]int, 0, len(parts))
		for _, part := range parts {
			n, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("%w: %q", errVersion, text)
			}
			out = append(out, n)
		}
		return out, nil
	}
	a, err := numbers(have)
	if err != nil {
		return false, err
	}
	b, err := numbers(need)
	if err != nil {
		return false, err
	}
	return slices.Compare(a, b) < 0, nil
}
