package cli

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/units/workspace"
)

// workspacePart is the folder for the projects of the account and the folders in
// it. It clones no repository yet.
func workspacePart() accountPart {
	return accountPart{
		id: contract.UnitWorkspace,
		open: func(opts Options, home string) (contract.Unit, error) {
			state, err := workspaceState(opts, home)
			if err != nil {
				return nil, err
			}
			u, err := workspace.NewFolderUnit(workspace.FolderOptions{Home: home, StateDir: state})
			if err != nil {
				return nil, fmt.Errorf("open the project folders of the account: %w", err)
			}
			return u, nil
		},
		options: workspaceOptions,
		provider: func(u contract.Unit) contract.StateProvider {
			if folders, ok := u.(*workspace.FolderUnit); ok {
				return folders.Provider()
			}
			return workspace.NewFolders()
		},
		stays: []string{"a folder that is not empty then"},
		explain: contract.Explain{
			What: "Makes a folder for projects, ~/" + workspace.DefaultRootName + " with projects and scratch in it, or the ones that root and subdirs " +
				"under [workspace] name in the file of --config. Only this account can open the new folders. It changes nothing in a folder that is already there.",
			Why: "Coding agents and people find the projects of the account in one known place. " +
				"An undo removes only folders that wskit made and that are empty then.",
			Options:          []string{string(workspace.ConfigKeyRoot), string(workspace.ConfigKeySubdirs)},
			Default:          json.RawMessage(`{"workspace.root":"~/workspace","workspace.subdirs":["projects","scratch"]}`),
			ManualEquivalent: "Run `mkdir -m 0700 ~/workspace ~/workspace/projects ~/workspace/scratch`.",
			Sources:          []contract.ExplainSource{},
		},
	}
}

func workspaceOptions(c planner.Config) (map[contract.ConfigKey]string, error) {
	values := map[contract.ConfigKey]string{}
	if c.Workspace.Root != "" {
		values[workspace.ConfigKeyRoot] = c.Workspace.Root
	}
	if c.Workspace.Subdirs == nil {
		return values, nil
	}
	for _, sub := range c.Workspace.Subdirs {
		// The unit reads one text with commas between the names.
		if sub == "" || strings.Contains(sub, ",") {
			return nil, fmt.Errorf("%w: %s: %q cannot be the name of a folder here", planner.ErrInput, workspace.ConfigKeySubdirs, sub)
		}
	}
	values[workspace.ConfigKeySubdirs] = strings.Join(c.Workspace.Subdirs, ",")
	return values, nil
}

// projectFolders are the project folders of the last apply in the journal of the
// workspace part. With an error, they are the ones that are known all the same.
func projectFolders(opts Options, home string) ([]string, error) {
	state, err := workspaceState(opts, home)
	if err != nil {
		return nil, err
	}
	part := partRun{part: workspacePart(), opts: opts, home: home}
	last, left, err := part.lastApply()
	if err != nil {
		return nil, err
	}
	folders, err := workspace.RecordedFolders(state, last, left)
	if err != nil {
		return folders, fmt.Errorf("project folders: %w", err)
	}
	return folders, nil
}

// workspaceState is the state folder of the account, which holds the record of
// the project folders.
func workspaceState(opts Options, home string) (string, error) {
	_, _, state, err := agentPlacementStatePaths(opts, home, false)
	if err != nil {
		return "", err
	}
	return resolveExisting(state)
}
