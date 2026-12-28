package cli

import (
	"encoding/json"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
	"github.com/sathyassn/agent-workstation-kit/internal/units/tools"
)

// toolsPart installs the tools of config/mise.toml with mise.
func toolsPart() ownAccountPart {
	return ownAccountPart{part: accountPart{
		id: contract.UnitTools,
		open: func(opts Options, home string) (contract.Unit, error) {
			git := func() tools.Git { return tools.FindGit(partOS()) }
			if opts.git != nil {
				git = opts.git
			}
			mise := runtimes.NewOSHost(partOS(), home, runtimes.WithMiseSource(opts.miseSource))
			asked := stopSignals
			if opts.runtimesWatch != nil {
				asked = opts.runtimesWatch.Stopped
			}
			return tools.New(partOS(), home, mise.MiseBinary, git, asked), nil
		},
		wholeFiles: []string{tools.ConfigFilename},
		undoNotes:  tools.UndoNotes,
		blocks: func() (map[string]contract.ManagedBlock, error) {
			return map[string]contract.ManagedBlock{tools.GitConfigFilename: tools.LFSBlock()}, nil
		},
		explain: contract.Explain{
			What: "Writes ~/" + tools.ConfigFilename + " with the exact version of each tool in config/mise.toml, and lets mise install them. " +
				"Adds the lines for Git LFS to ~/" + tools.GitConfigFilename + " when Git LFS is installed and Git does not know it yet.",
			Why: "Coding agents get the same version of each tool on every machine, among them Codex, Claude Code, gh and glab. " +
				"Only Claude Code may run its install step. Without the lines for Git LFS, a clone has small text files in place of the large ones.",
			Options: []string{},
			Default: json.RawMessage(`{}`),
			ManualEquivalent: "Copy config/mise.toml of the kit to ~/" + tools.ConfigFilename + ", run `mise install`, and then " +
				"`git lfs install --skip-repo`.",
			Sources: []contract.ExplainSource{},
		},
	}}
}
