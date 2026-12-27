package cli

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/packagesuser"
)

// homebrewHost is the system that packages-user looks at.
type homebrewHost struct {
	osName string
	host   platform.HostReader
}

// packagesUserPart installs the Mac programs of config/packages.toml, as the
// account that owns Homebrew.
func packagesUserPart() ownAccountPart {
	return ownAccountPart{part: accountPart{
		id: contract.UnitPackagesUser,
		open: func(opts Options, home string) (contract.Unit, error) {
			at := homebrewHost{osName: partOS()}
			if opts.homebrew != nil {
				at = *opts.homebrew
			}
			return packagesuser.New(at.osName, home, at.host, func() string {
				// The engine reads the receipt itself. This look only says it earlier and in
				// words that name the command.
				if opts.PublicDir != "" {
					if _, err := os.Stat(filepath.Join(opts.PublicDir, engine.BaselineReceiptFile)); err == nil {
						return ""
					}
				}
				return "this Mac has no baseline yet. An administrator records it first with `" + rootCommand(contract.UnitBaseline, contract.VerbApply) + "`"
			}), nil
		},
		wholeFiles: []string{packagesuser.RecordFilename},
		undoNotes:  packagesuser.UndoNotes,
		explain: contract.Explain{
			What: "On a Mac, installs the missing programs of config/packages.toml with Homebrew, and writes their names to ~/" + packagesuser.RecordFilename + ".",
			Why: "The other parts and the coding agents need them. Homebrew runs only as the account that owns it, never as root. " +
				"A program that is there already is not changed or updated.",
			Options:          []string{},
			Default:          json.RawMessage(`{}`),
			ManualEquivalent: "Run `brew install --formula NAME` and `brew install --cask NAME` for each missing program of [macos] in config/packages.toml.",
			Sources:          []contract.ExplainSource{},
		},
	}}
}
