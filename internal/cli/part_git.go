package cli

import (
	"encoding/json"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/units/gitidentity"
)

const configHomeEnv = "XDG_CONFIG_HOME"

// gitIdentityPart is the name and the address that Git writes into the commits
// of the account: a file of the kit, and one marked block in the Git
// configuration of the person that makes Git read it.
func gitIdentityPart() accountPart {
	return accountPart{
		id: contract.UnitGitIdentity,
		open: func(opts Options, home string) (contract.Unit, error) {
			u, err := gitidentity.New(gitidentity.Options{
				Home: home, ConfigHome: opts.Getenv(configHomeEnv), Ask: gitidentity.AskGit(home, opts.Getenv),
				Folders: func() ([]string, error) { return projectFolders(opts, home) },
			})
			if err != nil {
				return nil, fmt.Errorf("open the Git settings of the account: %w", err)
			}
			return u, nil
		},
		options: func(c planner.Config) (map[contract.ConfigKey]string, error) {
			return map[contract.ConfigKey]string{
				gitidentity.ConfigKeyName:  c.Git.Name,
				gitidentity.ConfigKeyEmail: c.Git.Email,
			}, nil
		},
		notes: func(u contract.Unit, p contract.Plan) []string {
			git, ok := u.(*gitidentity.Unit)
			if !ok || len(p.BlockedBy) > 0 {
				return nil
			}
			var notes []string
			if id, ok := git.Planned(p.ID); ok {
				notes = append(notes, fmt.Sprintf("Git will write %s <%s> into new commits.", id.Name, id.Email))
			}
			for _, note := range git.Notes(p.ID) {
				notes = append(notes, note+".")
			}
			return notes
		},
		blocks: func() (map[string]contract.ManagedBlock, error) {
			return map[string]contract.ManagedBlock{gitidentity.ConfigFilename: gitidentity.Block()}, nil
		},
		explain: contract.Explain{
			What: "Writes the name and the email address for Git into ~/" + gitidentity.IdentityFilename + ", and adds one marked block to ~/" +
				gitidentity.ConfigFilename + " that makes Git read that file. Both values come from name and email under [git] in the file of --config.",
			Why: "Every commit from this account carries the name and the address that a person chose for it. " +
				"wskit never guesses them, and it never overrides a name or an address that you set yourself. " +
				"It asks Git which name it really uses, in the home folder and in the project folders of `" + programName + " workspace`.",
			Options:          []string{string(gitidentity.ConfigKeyName), string(gitidentity.ConfigKeyEmail)},
			Default:          json.RawMessage(`null`),
			ManualEquivalent: "Run `git config --global user.name NAME` and `git config --global user.email ADDRESS`.",
			Sources:          []contract.ExplainSource{},
		},
	}
}
