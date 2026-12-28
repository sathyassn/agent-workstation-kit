// Package packagesuser installs the Mac programs of the list config/packages.toml
// with Homebrew, as the account that owns Homebrew. An undo leaves them installed.
package packagesuser

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/units/ownfile"
	"github.com/sathyassn/agent-workstation-kit/internal/units/packages"
)

const (
	// RecordFilename is the file, below the home folder, with the programs that the
	// kit installed.
	RecordFilename = ".wskit-homebrew"

	recordHead = "# Programs that wskit installed with Homebrew. An undo removes this file and\n# leaves the programs.\n"
	caskMark   = "cask "

	osMacOS = "macos"
)

// apps are the names under /Applications of the programs with a window. With them
// a program that somebody installed without Homebrew counts as installed. A program
// of the list without a name here is a mistake, and a test finds it.
func apps() map[string]string {
	return map[string]string{
		"ghostty":            "Ghostty.app",
		"google-chrome":      "Google Chrome.app",
		"visual-studio-code": "Visual Studio Code.app",
	}
}

// Programs are the Mac programs of the list.
func Programs() ([]darwin.BrewPackage, error) {
	list, err := packages.ReadList()
	if err != nil {
		return nil, fmt.Errorf("programs for Homebrew: %w", err)
	}
	var out []darwin.BrewPackage
	for _, name := range list.MacOS.Formulae {
		out = append(out, darwin.BrewPackage{Name: name})
	}
	for _, name := range list.MacOS.Casks {
		out = append(out, darwin.BrewPackage{Name: name, Cask: true, App: apps()[name]})
	}
	return out, nil
}

// New returns the part for the account with this home folder. osName is "macos" or
// "linux". first returns what must happen before this part, or "".
func New(osName, home string, host platform.HostReader, first func() string) *ownfile.Unit {
	p := part{osName: osName, brew: darwin.Brew{Host: host}, first: first}
	return ownfile.New(ownfile.Options{
		Unit: contract.UnitPackagesUser, DependsOn: []contract.UnitID{contract.UnitBaseline},
		Path: filepath.Join(home, RecordFilename), Want: p.want,
	})
}

type part struct {
	osName string
	brew   darwin.Brew
	first  func() string
}

func (p part) want(ctx context.Context, _ contract.Inputs, now []byte) (ownfile.Want, error) {
	if p.osName != osMacOS {
		return ownfile.Want{Data: now, Blocked: []string{"this part is for a Mac. On Ubuntu an administrator installs the programs with the part packages"}}, nil
	}
	programs, err := Programs()
	if err != nil {
		return ownfile.Want{}, err
	}
	install, reinstall, err := p.brew.Plan(ctx, programs...)
	if err != nil {
		return ownfile.Want{}, fmt.Errorf("look at the installed programs: %w", err)
	}
	record := recorded(now)
	var w ownfile.Want
	var installNames, reinstallNames []string
	var missing []darwin.BrewPackage
	for _, one := range programs {
		inInstall := slices.Contains(install, one)
		inReinstall := slices.Contains(reinstall, one)
		ok := !inInstall && !inReinstall
		check := contract.CheckResult{Name: contract.CheckName("brew:" + one.Name), OK: ok, Detail: "installed"}
		if !ok {
			if inReinstall {
				check.Detail = "app bundle missing (reinstall needed)"
				reinstallNames = append(reinstallNames, one.Name)
			} else {
				check.Detail = "not installed"
				installNames = append(installNames, one.Name)
			}
			missing = append(missing, one)
			if entry := entryOf(one); !slices.Contains(record, entry) {
				record = append(record, entry)
			}
		}
		w.Checks = append(w.Checks, check)
	}
	w.Data = []byte(recordHead)
	for _, entry := range record {
		w.Data = append(w.Data, (entry + "\n")...)
	}
	if len(record) > 0 {
		w.Stays = []string{staying(record)}
	}
	if reason := p.first(); reason != "" {
		w.Blocked = []string{reason}
	}
	if len(missing) == 0 {
		return w, nil
	}
	var actions []string
	if len(installNames) > 0 {
		actions = append(actions, "brew:install "+strings.Join(installNames, " "))
	}
	if len(reinstallNames) > 0 {
		actions = append(actions, "brew:reinstall "+strings.Join(reinstallNames, " "))
	}
	w.Install = strings.Join(actions, "; ")
	w.Do = func(ctx context.Context, tx contract.Tx) error { return p.brew.Install(ctx, tx, missing...) }
	switch err := p.brew.Ready(); {
	case errors.Is(err, darwin.ErrBrewMissing), errors.Is(err, darwin.ErrBrewOwner):
		w.Blocked = append(w.Blocked, err.Error())
	case err != nil:
		return ownfile.Want{}, fmt.Errorf("look at Homebrew: %w", err)
	}
	return w, nil
}

// staying names the programs of the record for a person.
func staying(record []string) string {
	return "the programs that wskit installed with Homebrew: " + strings.ReplaceAll(strings.Join(record, ", "), caskMark, "") +
		". `brew uninstall NAME` removes one"
}

// UndoNotes are the lines for the preview of the undo, for the account with this
// home folder. The undo removes the record, so a person reads the names here.
func UndoNotes(home string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(home, RecordFilename)) //nolint:gosec // the file of the part
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read which programs wskit installed: %w", err)
	}
	record := recorded(data)
	if len(record) == 0 {
		return []string{"wskit installed no program here, so none stays because of it."}, nil
	}
	return []string{"These stay: " + staying(record) + "."}, nil
}

func entryOf(p darwin.BrewPackage) string {
	if p.Cask {
		return caskMark + p.Name
	}
	return p.Name
}

// recorded are the entries of the file that an earlier apply wrote.
func recorded(data []byte) []string {
	var out []string
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}
