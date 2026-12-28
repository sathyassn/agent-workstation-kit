package darwin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	envTool       = "/usr/bin/env"
	brewInstall   = "install"
	brewReinstall = "reinstall"
	brewCaskFlag  = "--cask"
	appsFolder    = "/Applications"
	appInfoPlist  = "Contents/Info.plist"
	brewCellar    = "Cellar"
	brewCaskroom  = "Caskroom"
	caskEntryMark = "cask/"
)

// brewPrefixes are the folders of Homebrew, on Apple processors and on Intel.
func brewPrefixes() []string { return []string{"/opt/homebrew", "/usr/local"} }

// Errors of Brew. Each text says what a person does next.
var (
	// ErrBrewName reports a name that is none of Homebrew's own.
	ErrBrewName = errors.New("this is not the name of a program in Homebrew itself; an address, an option or another tap is not accepted")
	// ErrBrewMissing reports a Mac without Homebrew.
	ErrBrewMissing = errors.New("this Mac has no Homebrew. Install it from https://brew.sh first")
	// ErrBrewOwner reports an account that does not own Homebrew.
	ErrBrewOwner = errors.New("this account does not own Homebrew, and only its owner installs with it")
	// ErrBrewInstall reports an installation that Homebrew did not finish.
	ErrBrewInstall = errors.New("brew did not finish. Read what it said, and run the same command again; what is installed already stays")
)

var brewNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9+._-]*(@[a-z0-9][a-z0-9._-]*)?$`)

// BrewPackage is a program in Homebrew. Homebrew offers one version of each, the
// newest, so a package has no version here.
type BrewPackage struct {
	Name string
	// Cask is a program with a window, such as a browser.
	Cask bool
	// App is the name of a cask in /Applications, such as "Ghostty.app". With it,
	// a program that somebody installed without Homebrew counts as installed.
	App string
}

func (p BrewPackage) check() error {
	if !brewNamePattern.MatchString(p.Name) {
		return fmt.Errorf("%w: %q", ErrBrewName, p.Name)
	}
	if p.App != "" && (!p.Cask || filepath.Base(p.App) != p.App || filepath.Ext(p.App) != appSuffix) {
		return fmt.Errorf("%w: %q is not the name of a program in %s", ErrBrewName, p.App, appsFolder)
	}
	return nil
}

func (p BrewPackage) entry() string {
	if p.Cask {
		return caskEntryMark + p.Name
	}
	return p.Name
}

// Brew reads and installs programs of Homebrew. It never removes or updates one
// that is installed. The account that owns Homebrew runs it, never root. An undo of
// the kit leaves programs installed; the part says so.
type Brew struct {
	Host platform.HostReader
}

// prefix is the folder of the Homebrew of this Mac, or "".
func (b Brew) prefix() (string, error) {
	for _, prefix := range brewPrefixes() {
		info, err := os.Stat(b.Host.Path(brewProgram(prefix)))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("look for Homebrew: %w", err)
		}
		if info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return prefix, nil
		}
	}
	return "", nil
}

func brewProgram(prefix string) string { return filepath.Join(prefix, "bin", "brew") }

// Ready says why this account cannot install with Homebrew, or nil.
func (b Brew) Ready() error {
	prefix, err := b.prefix()
	if err != nil {
		return err
	}
	if prefix == "" {
		return ErrBrewMissing
	}
	info, err := os.Stat(b.Host.Path(brewProgram(prefix)))
	if err != nil {
		return fmt.Errorf("look at Homebrew: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() || os.Geteuid() == 0 {
		return ErrBrewOwner
	}
	return nil
}

func (b Brew) hasApp(app string) (bool, error) {
	appPath := b.Host.Path(filepath.Join(appsFolder, app))
	info, err := os.Stat(appPath)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look for %s: %w", app, err)
	}
	if !info.IsDir() {
		return false, nil
	}
	pinfo, err := os.Stat(filepath.Join(appPath, appInfoPlist))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look for %s: %w", app, err)
	}
	return pinfo.Mode().IsRegular(), nil
}

// Plan splits the missing programs of want into those that need `brew install`
// and casks already recorded in Caskroom whose app bundle is missing and need
// `brew reinstall`. It reads folders and needs neither Homebrew nor its owner.
func (b Brew) Plan(ctx context.Context, want ...BrewPackage) (install, reinstall []BrewPackage, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("read Homebrew: %w", err)
	}
	entries, err := readHomebrew(b.Host)
	if err != nil {
		return nil, nil, err
	}
	recorded := map[string]bool{}
	for _, e := range entries {
		recorded[e.Name] = true
	}
	for _, p := range want {
		if err := p.check(); err != nil {
			return nil, nil, err
		}
		if p.App != "" {
			ok, err := b.hasApp(p.App)
			if err != nil {
				return nil, nil, err
			}
			if ok {
				continue
			}
			if p.Cask && recorded[p.entry()] {
				reinstall = append(reinstall, p)
			} else {
				install = append(install, p)
			}
			continue
		}
		if recorded[p.entry()] {
			continue
		}
		install = append(install, p)
	}
	return install, reinstall, nil
}

// Missing returns the programs of want that are not installed. It reads folders
// and needs neither Homebrew nor its owner.
func (b Brew) Missing(ctx context.Context, want ...BrewPackage) ([]BrewPackage, error) {
	install, reinstall, err := b.Plan(ctx, want...)
	if err != nil {
		return nil, err
	}
	if len(install) == 0 && len(reinstall) == 0 {
		return nil, nil
	}
	need := make(map[BrewPackage]bool, len(install)+len(reinstall))
	for _, p := range install {
		need[p] = true
	}
	for _, p := range reinstall {
		need[p] = true
	}
	var missing []BrewPackage
	for _, p := range want {
		if need[p] {
			missing = append(missing, p)
		}
	}
	return missing, nil
}

// Install installs what is missing of want: first the command line programs, then
// those with a window. A cask still listed in Caskroom whose app bundle is gone is
// reinstalled. A second call with nothing missing does nothing.
func (b Brew) Install(ctx context.Context, tx contract.Tx, want ...BrewPackage) error {
	install, reinstall, err := b.Plan(ctx, want...)
	if err != nil || (len(install) == 0 && len(reinstall) == 0) {
		return err
	}
	if err := b.Ready(); err != nil {
		return err
	}
	prefix, err := b.prefix()
	if err != nil {
		return err
	}
	var runErrs []error
	for _, step := range []struct {
		verb string
		flag string
		cask bool
		list []BrewPackage
	}{
		{brewInstall, "--formula", false, install},
		{brewInstall, brewCaskFlag, true, install},
		{brewReinstall, brewCaskFlag, true, reinstall},
	} {
		var names []string
		for _, p := range step.list {
			if p.Cask == step.cask {
				names = append(names, p.Name)
			}
		}
		if len(names) == 0 {
			continue
		}
		argv := append(append(brewSettings(), brewProgram(prefix), step.verb, step.flag), names...)
		// Homebrew downloads and unpacks for minutes. It is waited for, not killed.
		res, err := tx.Run(ctx, contract.Command{Argv: argv, EnvKeys: []string{}, Dir: "/", PackageTransaction: true})
		switch {
		case err != nil:
			runErrs = append(runErrs, fmt.Errorf("run %s: %w", brewProgram(prefix), err))
		case res.ExitCode != 0:
			runErrs = append(runErrs, fmt.Errorf("%w: brew %s %s ended with %d", platform.ErrProviderCommandFailed, step.verb, step.flag, res.ExitCode))
		}
	}
	missing := append(append([]BrewPackage{}, install...), reinstall...)
	left, err := b.Missing(ctx, missing...)
	if err != nil {
		return errors.Join(append(runErrs, err)...)
	}
	for _, p := range left {
		runErrs = append(runErrs, fmt.Errorf("%s is missing", p.Name))
	}
	if len(runErrs) > 0 {
		return fmt.Errorf("%w: %w", ErrBrewInstall, errors.Join(runErrs...))
	}
	return nil
}

// brewSettings start brew so that it leaves everything else alone: it updates
// neither itself nor an installed program that somebody named, and removes no old
// version.
func brewSettings() []string {
	return []string{
		envTool, "HOMEBREW_NO_AUTO_UPDATE=1", "HOMEBREW_NO_INSTALL_UPGRADE=1", "HOMEBREW_NO_INSTALL_CLEANUP=1",
		"HOMEBREW_NO_AUTOREMOVE=1", "HOMEBREW_NO_ENV_HINTS=1", "NONINTERACTIVE=1",
	}
}
