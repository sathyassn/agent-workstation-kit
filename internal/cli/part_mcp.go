package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
	"github.com/sathyassn/agent-workstation-kit/internal/units/mcp"
)

// The two commands that only the part mcp has.
const (
	cmdMCPAdd    = "add"
	cmdMCPRemove = "remove"
)

// mcpPart gives every agent program of the account the same MCP servers.
func mcpPart() ownAccountPart {
	return ownAccountPart{keys: mcp.Keys(), part: accountPart{
		id: contract.UnitMCP,
		open: func(opts Options, home string) (contract.Unit, error) {
			state, err := workspaceState(opts, home)
			if err != nil {
				return nil, err
			}
			list, err := mcp.LoadDefaultCatalog()
			if err != nil {
				return nil, fmt.Errorf("read the list of MCP servers: %w", err)
			}
			u, err := mcp.New(mcp.Options{
				Home: home, StateDir: state, Catalog: list, Replace: engine.ReplaceFilePreservingMetadata, Getenv: opts.Getenv,
				AgentsOnly: func(ctx context.Context) bool { return onlyAgentsUseLogin(ctx, opts) },
			})
			if err != nil {
				return nil, fmt.Errorf("open the MCP servers of the account: %w", err)
			}
			return u, nil
		},
		options: func(c planner.Config) (map[contract.ConfigKey]string, error) {
			values := map[contract.ConfigKey]string{}
			for _, key := range mcp.Keys() {
				if v, ok := c.Options[key]; ok {
					values[key] = v
				}
			}
			return values, checkMCPOptions(values)
		},
		provider: func(u contract.Unit) contract.StateProvider {
			if servers, ok := u.(*mcp.Unit); ok {
				return servers.Provider()
			}
			// Without the list no server is known, and then an undo leaves them all.
			list, _ := mcp.LoadDefaultCatalog()
			return mcp.NewSettings(list, engine.ReplaceFilePreservingMetadata)
		},
		stays: []string{"a sign-in to a server. The agent programs keep it themselves"},
		explain: contract.Explain{
			What: "Writes the MCP servers that you choose into the settings of Claude Code, Codex, Grok and agy of this account. " +
				"The servers come from registry/mcp.toml, with exact versions. It keeps your choice in " + mcp.RecordFilename + " in the state folder of wskit. " +
				"In a login that only agents use, Claude Code also stops loading the connectors of the claude.ai account.",
			Why: "You choose a server once, and every agent program has it. A server that you or a program added yourself stays as it is. " +
				"A person signs in to a server in each program, and wskit never writes or shows a token.",
			Options: []string{string(mcp.ConfigKeyServers), string(mcp.ConfigKeyAllowChatConnectors)},
			Default: json.RawMessage(`{"mcp.servers":[]}`),
			ManualEquivalent: "Run `claude mcp add --scope user`, `codex mcp add` and `grok mcp add` for each server, " +
				"and write it into ~/.gemini/config/mcp_config.json for agy.",
			Sources: []contract.ExplainSource{
				{URL: "https://code.claude.com/docs/en/mcp", Purpose: "file, form and sign-in of the servers of Claude Code", LastVerified: mcpCheckedOn},
				{URL: "https://learn.chatgpt.com/docs/extend/mcp", Purpose: "file, form and sign-in of the servers of Codex", LastVerified: mcpCheckedOn},
				{URL: "https://docs.grok.com/build/features/mcp-servers", Purpose: "file, form and sign-in of the servers of Grok", LastVerified: mcpCheckedOn},
				{URL: "https://antigravity.google/docs/cli/mcp", Purpose: "file, form and sign-in of the servers of agy", LastVerified: mcpCheckedOn},
			},
		},
	}}
}

// mcpCheckedOn is the day on which the pages about the servers were read.
const mcpCheckedOn = "2026-12-25"

func checkMCPOptions(values map[contract.ConfigKey]string) error {
	list, err := mcp.LoadDefaultCatalog()
	if err != nil {
		return fmt.Errorf("read the list of MCP servers: %w", err)
	}
	if err := mcp.CheckOptions(list, values); err != nil {
		return fmt.Errorf("%w: %w", planner.ErrInput, err)
	}
	return nil
}

// onlyAgentsUseLogin reads the answer that agent-settings keeps. In doubt a person
// uses the login.
func onlyAgentsUseLogin(ctx context.Context, opts Options) bool {
	r, err := openAgentSettings(ctx, opts, &sharedFlags{})
	return err == nil && r.stored == agentsettings.LoginAgentsOnly && r.problem == ""
}

// wireMCPChoice adds `wskit mcp add NAME` and `wskit mcp remove NAME`. Each is the
// apply of the part with a changed choice, with the same preview and the same undo.
func wireMCPChoice(unit *cobra.Command, opts Options, f *sharedFlags, part accountPart) {
	for _, c := range []struct {
		name, short string
		key         contract.ConfigKey
	}{
		{cmdMCPAdd, "Give every agent program one more MCP server", mcp.ConfigKeyAdd},
		{cmdMCPRemove, "Take one MCP server out of every agent program", mcp.ConfigKeyRemove},
	} {
		unit.AddCommand(&cobra.Command{
			Use: c.name + " NAME", Short: c.short, Args: cobra.ExactArgs(1),
			RunE: runE(func(cmd *cobra.Command, args []string) error {
				chosen := map[contract.ConfigKey]string{c.key: args[0]}
				if err := checkMCPOptions(chosen); err != nil {
					return NewError(ClassUsage, err)
				}
				with := part
				with.chosen = chosen
				verbs := &cobra.Command{}
				wireAccountPart(verbs, opts, f, with)
				openRunFirst(verbs, opts, f, part.id)
				all := verbs.Commands()
				i := slices.IndexFunc(all, func(v *cobra.Command) bool { return v.Name() == contract.VerbApply.String() })
				return all[i].RunE(cmd, nil)
			}),
		})
	}
}
