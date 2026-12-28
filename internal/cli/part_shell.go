package cli

import (
	"encoding/json"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/shell"
)

// shellPart is the zsh baseline: one marked block in the zsh startup file and
// the list of pinned plugins. agent-placement can put its own block into the
// same startup file.
func shellPart() accountPart {
	return accountPart{
		id: contract.UnitShell,
		open: func(_ Options, home string) (contract.Unit, error) {
			return shell.New(shell.NewOSHost(partOS(), home)), nil
		},
		wholeFiles: []string{shell.PluginsFilename},
		blocks: func() (map[string]contract.ManagedBlock, error) {
			block, err := shell.ManagedBlock(shell.PromptDefault)
			if err != nil {
				return nil, fmt.Errorf("read the block of the shell part: %w", err)
			}
			return map[string]contract.ManagedBlock{shell.ZshrcFilename: block}, nil
		},
		explain: contract.Explain{
			What: "Adds one marked block to ~/" + shell.ZshrcFilename + " and writes the pinned plugin list ~/" + shell.PluginsFilename + ".",
			Why: "Every shell of the account finds the tools of the kit. Plugins, completion and aliases load only for a person, " +
				"not in the shells of coding agents.",
			Options: []string{},
			Default: json.RawMessage(`{"shell.prompt":"default"}`),
			ManualEquivalent: "Copy dotfiles/zshrc.managed into ~/" + shell.ZshrcFilename + " between the lines `" + shell.BlockBegin + "` and `" +
				shell.BlockEnd + "`, and dotfiles/zsh_plugins.txt to ~/" + shell.PluginsFilename + ".",
			Sources: []contract.ExplainSource{},
		},
	}
}
