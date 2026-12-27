package cli

import (
	"context"
	"slices"
	"strconv"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/packages"
)

// packagesPart installs the Ubuntu programs of config/packages.toml.
func packagesPart() machinePart {
	var o packages.Options
	p := packagesWith(o)
	return machinePart{id: p.id, keys: p.keys, root: connectPackages(p, o.Host)}
}

func packagesWith(o packages.Options) managedPart {
	return managedPart{
		id:   contract.UnitPackages,
		new:  func() (*managed.Unit, error) { return packages.New(o) },
		keys: packages.Keys(),
		settings: func(s planner.Settings) map[contract.ConfigKey]string {
			return map[contract.ConfigKey]string{packages.KeyRemoteAccess: strconv.FormatBool(s.RemoteAccess)}
		},
	}
}

// connectPackages adds to the options whether the plan of the whole machine has the
// part vpn. The shared commands plan only the part itself. Options that the part
// remembers have the answer already. It also adds to the status what is not finished
// on host.
func connectPackages(p managedPart, host platform.HostReader) RootPart {
	root := p.connect()
	status := root.Status
	root.Status = func(ctx context.Context, u engine.RootUnit) (contract.Status, string, error) {
		st, line, err := status(ctx, u)
		if err != nil {
			return st, line, err
		}
		more, err := withManaged(u, func(m *managed.Unit) ([]string, error) { return packages.Problems(ctx, m, host) })
		st.Drift = append(st.Drift, more...)
		return st, line, err
	}
	inputs := root.Inputs
	root.Inputs = func(ctx context.Context, config string) (contract.Inputs, error) {
		in, err := inputs(ctx, config)
		if err != nil || in.Config[packages.KeyVPN] != "" {
			return in, err
		}
		cfg, err := readPlanningConfig(config)
		if err != nil {
			return contract.Inputs{}, err
		}
		plan, err := planner.Build(ctx, cfg, p.sel)
		if err != nil {
			return contract.Inputs{}, planningError(err)
		}
		chosen := slices.ContainsFunc(plan.Units, func(u planner.Unit) bool { return u.ID == contract.UnitVPN && u.Outcome == nil })
		in.Config[packages.KeyVPN] = strconv.FormatBool(chosen)
		return in, nil
	}
	return root
}
