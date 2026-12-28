package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runtimes"
)

// runtimesPart is the pinned Node.js of the account, installed by mise.
func runtimesPart() accountPart {
	return accountPart{
		id: contract.UnitRuntimes,
		open: func(opts Options, home string) (contract.Unit, error) {
			check := opts.pinChecker
			if check == nil {
				check = runtimes.NodePinChecker(nil)
			}
			// What counts is the version that mise starts in the home folder, and
			// only if it is installed.
			source := runtimes.WithMiseSource(opts.miseSource)
			probe := runtimes.NewOSHost(partOS(), home, source)
			watch := runtimes.Watch{Stopped: stopSignals, Received: probe.ReceivedBytes}
			if opts.runtimesWatch != nil {
				watch = *opts.runtimesWatch
			}
			watch = opts.stopping.watch(watch)
			return runtimes.New(runtimes.NewOSHost(partOS(), home, source,
				runtimes.WithPinChecker(check),
				runtimes.WithVersionProbe(func(ctx context.Context, name string) (string, error) {
					version, err := probe.ActiveVersion(ctx, home, name)
					if err != nil {
						return "", fmt.Errorf("ask mise for the version: %w", err)
					}
					return version, nil
				}),
			)).Watching(watch), nil
		},
		wholeFiles: []string{runtimes.MiseConfigRelPath, runtimes.MiseLockfileRelPath},
		undoNotes:  runtimes.UndoNotes,
		stays:      []string{"the runtimes that mise downloaded to its own folder. `mise prune` removes those that nothing uses"},
		explain: contract.Explain{
			What: "Writes ~/" + runtimes.MiseConfigRelPath + " and ~/" + runtimes.MiseLockfileRelPath + " with one exact version of Node.js, and lets mise install it. " +
				"On Ubuntu it installs mise first if the account has none, with the checked installer of the kit.",
			Why:              "Coding agents and their tools get the same checked version of Node.js on every machine.",
			Options:          []string{},
			Default:          json.RawMessage(`{"node":"` + runtimes.DefaultPinSet().Pins[0].Version + `"}`),
			ManualEquivalent: "Write the two files yourself and run `mise install --locked` in ~/.config/mise.",
			Sources:          []contract.ExplainSource{},
		},
	}
}
