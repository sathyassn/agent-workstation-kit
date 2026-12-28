package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os/user"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/units/auditagent"
)

// auditAgentPart checks the parts that coding agents need in their account.
func auditAgentPart() ownAccountPart {
	return ownAccountPart{keys: []contract.ConfigKey{auditagent.ConfigKeyRequireChecks}, part: accountPart{
		id: contract.UnitAuditAgent,
		open: func(opts Options, home string) (contract.Unit, error) {
			state, err := workspaceState(opts, home)
			if err != nil {
				return nil, err
			}
			me, err := user.Current()
			if err != nil {
				return nil, fmt.Errorf("find the name of this account: %w", err)
			}
			return auditagent.New(auditagent.Options{StateDir: state, System: partOS(), Account: me.Username, Ask: askParts(opts)}), nil
		},
		options: auditAgentOptions,
		explain: contract.Explain{
			What: "Asks the parts shell, tools, agent-settings and mcp of this account how they are, and names what is wrong. " +
				"When all are in place, it writes that into " + auditagent.RecordFilename + " in the state folder of wskit. It changes nothing else.",
			Why: "Coding agents work only as well as the account that they run in. One command shows whether it is still set up, " +
				"and verify asks again each time. It does not look at sign-ins.",
			Options:          []string{string(auditagent.ConfigKeyRequireChecks)},
			Default:          json.RawMessage(`{"audit_agent.require_checks":["agent-settings","mcp","shell","tools"]}`),
			ManualEquivalent: "Run `wskit shell verify`, `wskit tools verify`, `wskit agent-settings verify` and `wskit mcp verify`.",
			Sources:          []contract.ExplainSource{},
		},
	}}
}

// askParts asks parts of this account the questions of the health check.
func askParts(opts Options) func(context.Context, []contract.UnitID) []health.Report {
	return func(ctx context.Context, ids []contract.UnitID) []health.Report {
		parts := make([]health.Part, len(ids))
		for i, id := range ids {
			parts[i] = accountHealth(opts, id)
		}
		return health.AskAll(ctx, parts, health.DefaultLimit)
	}
}

func auditAgentOptions(c planner.Config) (map[contract.ConfigKey]string, error) {
	values := map[contract.ConfigKey]string{}
	if c.Accounts.Agent != "" {
		values[auditagent.ConfigKeyAgentAccount] = c.Accounts.Agent
	}
	text, ok := c.Options[auditagent.ConfigKeyRequireChecks]
	if !ok {
		return values, nil
	}
	if _, err := auditagent.ParseParts(text); err != nil {
		return nil, fmt.Errorf("read the options: %w", err)
	}
	values[auditagent.ConfigKeyRequireChecks] = text
	return values, nil
}
