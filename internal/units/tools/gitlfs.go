package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/block"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	// GitConfigFilename is the file with the Git settings of the account, below its
	// home folder.
	GitConfigFilename = ".gitconfig"

	lfsBlockID = "wskit-git-lfs"
	lfsByHand  = "`git lfs install --skip-repo`"
	lfsCheck   = "git-lfs"

	localBin = "/usr/local/bin"

	gitTimeout    = 10 * time.Second
	gitNothingSet = 1
)

// LFSBlock are the lines that `git lfs install --skip-repo` writes. With them Git
// gives the files that a repository keeps in Git LFS to the program git-lfs.
func LFSBlock() contract.ManagedBlock {
	return contract.ManagedBlock{
		ID: lfsBlockID, Begin: "# BEGIN " + lfsBlockID, End: "# END " + lfsBlockID,
		Body: "[filter \"lfs\"]\n" +
			"\tclean = git-lfs clean -- %f\n" +
			"\tsmudge = git-lfs smudge -- %f\n" +
			"\tprocess = git-lfs filter-process\n" +
			"\trequired = true\n",
	}
}

// Git are the programs of Git on this machine. Empty is a program that is not
// there.
type Git struct{ Git, LFS string }

// FindGit looks for both. It does not take /usr/bin/git of a Mac, because that one
// opens an installer when the developer tools are missing.
func FindGit(osName string) Git {
	folders := []string{localBin, "/usr/bin"}
	if osName == osMacOS {
		folders = []string{"/opt/homebrew/bin", localBin, "/Library/Developer/CommandLineTools/usr/bin"}
	}
	find := func(name string) string {
		for _, folder := range folders {
			path := filepath.Join(folder, name)
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
				return path
			}
		}
		return ""
	}
	return Git{Git: find("git"), LFS: find("git-lfs")}
}

// lfs says what the part does with the Git settings. want is nil when they stay as
// they are, and note says why. ok is false while the lines of the kit are missing or
// changed.
func (p part) lfs(ctx context.Context) (want *contract.ManagedBlock, ok bool, note string, err error) {
	lines := LFSBlock()
	path := filepath.Join(p.home, GitConfigFilename)
	text, err := os.ReadFile(path) //nolint:gosec // the Git settings of the account itself
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false, "", fmt.Errorf("read the Git settings: %w", err)
	}
	found, err := block.Find(string(text), lines.ID)
	switch {
	case err != nil:
		return nil, false, "the lines of wskit for Git LFS in " + path + " are damaged. Take out every line with the word " + lfsBlockID, nil //nolint:nilerr // a person settles it in the file
	case found != "":
		ok = strings.TrimSuffix(found, "\n") == strings.TrimSuffix(block.Text(lines), "\n")
		return &lines, ok, "the lines of wskit for Git LFS are in " + path, nil
	}
	git := p.git()
	switch {
	case git.LFS == "":
		return nil, true, "Git LFS is not installed, so its lines for Git are left out", nil
	case git.Git == "":
		return nil, true, "there is no Git that wskit can ask, so the lines for Git LFS are left out", nil
	}
	set, err := p.lfsLines(ctx, git.Git)
	if err != nil {
		return nil, false, "", err
	}
	info, err := os.Lstat(path)
	switch {
	case set == lfsAll:
		return nil, true, "Git knows Git LFS already. wskit did not write those lines and leaves them", nil
	case set == lfsUnreadable:
		return nil, true, "Git cannot read its settings, so the lines for Git LFS are left out. `git config --list` says why", nil
	case set == lfsSome:
		return nil, true, "only some of the lines for Git LFS are there, so wskit leaves them. Run " + lfsByHand + ", and read what it says", nil
	case err == nil && !info.Mode().IsRegular():
		return nil, true, path + " is a link or no file, so wskit leaves it alone. Run " + lfsByHand + " yourself", nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return nil, false, "", fmt.Errorf("look at the Git settings: %w", err)
	}
	return &lines, false, "Git does not know Git LFS yet. wskit adds its lines to " + path + ", for this account only", nil
}

// lfsSet says how many of the three filter lines Git knows.
type lfsSet int

const (
	lfsNone lfsSet = iota
	lfsSome
	lfsAll
	lfsUnreadable
)

// lfsLines asks Git, because the lines can also be in a file that another one
// includes, or in the settings of the whole machine.
func (p part) lfsLines(ctx context.Context, git string) (lfsSet, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, git, "config", "--includes", "--name-only", "--get-regexp", `^filter\.lfs\.(clean|smudge|process)$`) //nolint:gosec // git is one of the fixed paths of FindGit
	cmd.Dir, cmd.Env = "/", []string{"PATH=" + systemPath, "HOME=" + p.home, "LC_ALL=C"}
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return lfsNone, fmt.Errorf("ask Git: %w", ctx.Err())
	case errors.As(err, &exit) && exit.ExitCode() == gitNothingSet:
		return lfsNone, nil
	case errors.As(err, &exit):
		return lfsUnreadable, nil
	case err != nil:
		return lfsNone, fmt.Errorf("ask Git: %w", err)
	}
	names := map[string]bool{}
	for _, name := range strings.Fields(out.String()) {
		names[name] = true
	}
	const lines = 3
	if len(names) < lines {
		return lfsSome, nil
	}
	return lfsAll, nil
}
