package platformtest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	brewBin = "/opt/homebrew/bin/brew"
	// caskMark stands before the name of a cask.
	caskMark = "cask/"
)

// Brew is a made-up Homebrew in the folder Root of a test. It keeps its programs
// in the same folders as the real one, so the code that reads them works. It never
// starts the Homebrew of the computer it runs on.
type Brew struct {
	// Root is the made-up machine.
	Root string
	// Offers are the programs that it can install; a cask is "cask/NAME".
	Offers []string
	// Apps maps a cask name to its bundle name under /Applications.
	Apps map[string]string
	// Status is how every installation ends after it installed what it can.
	Status int

	mu      sync.Mutex
	changes []string
}

// Setup makes a Homebrew that belongs to the account of the test, with these
// programs installed.
func (b *Brew) Setup(installed ...string) error {
	program := filepath.Join(b.Root, brewBin)
	if err := os.MkdirAll(filepath.Dir(program), 0o750); err != nil {
		return fmt.Errorf("make the made-up Homebrew: %w", err)
	}
	if err := os.WriteFile(program, []byte("made up\n"), 0o700); err != nil { //nolint:gosec // it stands for a program
		return fmt.Errorf("make the made-up Homebrew: %w", err)
	}
	for _, name := range installed {
		if err := b.add(name); err != nil {
			return err
		}
	}
	return nil
}

func (b *Brew) add(name string) error {
	folder := "Cellar/" + name
	cask, isCask := strings.CutPrefix(name, caskMark)
	if isCask {
		folder = "Caskroom/" + cask
	}
	dir := filepath.Join(b.Root, "/opt/homebrew", folder, "1.0")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("install %s in the made-up Homebrew: %w", name, err)
	}
	err := os.WriteFile(filepath.Join(dir, "INSTALL_RECEIPT.json"), []byte(`{"installed_on_request":true}`), 0o600)
	if err != nil {
		return fmt.Errorf("install %s in the made-up Homebrew: %w", name, err)
	}
	if isCask {
		if app := b.Apps[cask]; app != "" {
			plist := filepath.Join(b.Root, "Applications", app, "Contents", "Info.plist")
			if err := os.MkdirAll(filepath.Dir(plist), 0o750); err != nil {
				return fmt.Errorf("install app %s in the made-up Homebrew: %w", app, err)
			}
			if err := os.WriteFile(plist, []byte("<plist/>\n"), 0o600); err != nil {
				return fmt.Errorf("install app %s in the made-up Homebrew: %w", app, err)
			}
		}
	}
	return nil
}

// Installed returns the installed programs, sorted.
func (b *Brew) Installed() ([]string, error) {
	var out []string
	for folder, mark := range map[string]string{"Cellar": "", "Caskroom": caskMark} {
		entries, err := os.ReadDir(filepath.Join(b.Root, "/opt/homebrew", folder))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("read the made-up Homebrew: %w", err)
		}
		for _, e := range entries {
			out = append(out, mark+e.Name())
		}
	}
	slices.Sort(out)
	return out, nil
}

// Changes returns every command that changed something, in order.
func (b *Brew) Changes() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.changes)
}

// Handles reports whether argv starts brew.
func (b *Brew) Handles(argv []string) bool { return slices.Contains(argv, brewBin) }

// Change answers a command of a transaction. It has the form of a RunFunc.
func (b *Brew) Change(_ context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.changes = append(b.changes, strings.Join(spec.Argv, " "))
	at := slices.Index(spec.Argv, brewBin)
	if at < 0 || len(spec.Argv) < at+4 || (spec.Argv[at+1] != "install" && spec.Argv[at+1] != "reinstall") {
		return contract.CommandResult{}, fmt.Errorf("the made-up Homebrew does not know %q", spec.Argv)
	}
	mark := map[string]string{"--formula": "", "--cask": caskMark}[spec.Argv[at+2]]
	names := spec.Argv[at+3:]
	for _, name := range names {
		if !slices.Contains(b.Offers, mark+name) {
			return contract.CommandResult{ExitCode: 1}, nil
		}
	}
	for _, name := range names {
		if err := b.add(mark + name); err != nil {
			return contract.CommandResult{}, err
		}
	}
	return contract.CommandResult{ExitCode: b.Status}, nil
}
