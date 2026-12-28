package cli

import (
	"encoding/json"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/units/browsertunnel"
)

// browserTunnelPart lets a person finish the sign-in of a remote program in their own
// browser. On the workstation it is the hook that keeps the address of the sign-in, on
// the person's machine the entries for SSH. `wskit tunnel` uses both.
func browserTunnelPart() ownAccountPart {
	return ownAccountPart{keys: browsertunnel.Keys(), part: accountPart{
		id: contract.UnitBrowserTunnel,
		open: func(opts Options, home string) (contract.Unit, error) {
			host := opts.tunnelHost()
			u, err := browsertunnel.New(browsertunnel.Options{
				Home: home, OS: host.os, Program: host.program,
				Settings: sshSettings(host.runner, browsertunnel.EnvForSSH(opts.Getenv), nil),
			})
			if err != nil {
				return nil, fmt.Errorf("open the browser tunnel of the account: %w", err)
			}
			return u, nil
		},
		options: func(c planner.Config) (map[contract.ConfigKey]string, error) {
			values := map[contract.ConfigKey]string{}
			for _, key := range browsertunnel.Keys() {
				if value, ok := c.Options[key]; ok {
					values[key] = value
				}
			}
			topology, err := accountTopology(c, "")
			if err != nil {
				return nil, err
			}
			values[browsertunnel.ConfigKeyTopology] = string(topology)
			if _, _, err := browsertunnel.ParseConfig(values); err != nil {
				return nil, fmt.Errorf("read the options of %s: %w", contract.UnitBrowserTunnel, err)
			}
			return values, nil
		},
		blocks: func() (map[string]contract.ManagedBlock, error) { return browsertunnel.Blocks(), nil },
		stays:  []string{"folders that this part made, such as ~/.ssh/config.d or ~/.local/bin"},
		undoNotes: func(home string) ([]string, error) {
			ports, err := openTunnelPorts(home)
			if err != nil {
				return nil, err
			}
			var notes []string
			for _, port := range ports {
				notes = append(notes, fmt.Sprintf("A tunnel on port %d has a record. The undo does not close it. Close it first: `%s %s %s %d`",
					port, programName, cmdTunnel, cmdTunnelClose, port))
			}
			return notes, nil
		},
		explain: contract.Explain{
			What: "On a workstation with Ubuntu, writes ~/" + browsertunnel.HookFilename + " and adds one marked block to ~/" + browsertunnel.ShellFilename +
				" that makes programs in an SSH session open pages with it. On your own machine, writes the workstations into ~/" + browsertunnel.HostsFilename +
				" and adds one marked block to ~/" + browsertunnel.SSHFilename + " that makes SSH read that file.",
			Why: "A program on a remote workstation often wants to finish its sign-in in a browser on the same machine, and there is none. " +
				"With this part it prints a command. You run it on your own machine, and the sign-in opens in your own browser. " +
				"The tunnel for the answer listens only on your own machine and closes itself.",
			Options: []string{
				string(browsertunnel.ConfigKeyAlias), string(browsertunnel.ConfigKeyWorkstations), string(browsertunnel.ConfigKeyTimeoutSeconds),
			},
			Default: json.RawMessage(fmt.Sprintf(`{%q:%d}`, browsertunnel.ConfigKeyTimeoutSeconds, browsertunnel.DefaultTimeoutSeconds)),
			ManualEquivalent: "Copy the address of the sign-in into your own browser, and before that run `ssh -N -L 127.0.0.1:PORT:localhost:PORT WORKSTATION` " +
				"with the port from its redirect_uri. Stop that command after the sign-in.",
			Sources: []contract.ExplainSource{},
		},
	}}
}
