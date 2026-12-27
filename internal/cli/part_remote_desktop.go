package cli

import (
	"context"
	"errors"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/units/remotedesktop"
)

// remoteDesktopPart opens a NoMachine server that a person installed, on the private
// network only.
func remoteDesktopPart(g guard.Guard) machinePart {
	return machinePart{
		id: contract.UnitRemoteDesktop, guarded: true, keys: remotedesktop.Keys(),
		root: remoteDesktopRoot(remotedesktop.Options{Guard: g, Login: loginOfThisMachine}, planner.Selectors{}),
	}
}

func remoteDesktopWith(o remotedesktop.Options) managedPart {
	return managedPart{
		id: contract.UnitRemoteDesktop, keys: remotedesktop.Keys(), check: remotedesktop.CheckOptions, planDependsOnLogin: true,
		new: func() (*managed.Unit, error) { return remotedesktop.New(o) },
		settings: func(s planner.Settings) map[contract.ConfigKey]string {
			return map[contract.ConfigKey]string{remotedesktop.KeyRemoteAccess: managed.Access(s.RemoteAccess)}
		},
	}
}

// remoteDesktopRoot is the shared path, except that a machine without a server is "not
// set up" there: neither a failure nor done.
func remoteDesktopRoot(o remotedesktop.Options, sel planner.Selectors) RootPart {
	part := remoteDesktopWith(o)
	part.sel = sel
	root := part.connect()
	verify, status := root.Verify, root.Status
	root.Verify = func(ctx context.Context, u engine.RootUnit) (contract.Result, error) {
		if applied, err := isApplied(u); err != nil || applied {
			return verify(ctx, u) // it reports the error too
		}
		installed, text, err := remotedesktop.Found(ctx, o)
		if err != nil {
			return contract.Result{}, managedError(part.id, err)
		}
		if installed {
			return verify(ctx, u)
		}
		return contract.Result{Unit: part.id, Outcome: contract.OutcomeSkipped, Checks: []contract.CheckResult{
			{Name: "NoMachine server", OK: true, Detail: text},
		}}, nil
	}
	root.Status = func(ctx context.Context, u engine.RootUnit) (contract.Status, string, error) {
		st, line, err := status(ctx, u)
		if err != nil {
			return st, line, err
		}
		installed, text, err := remotedesktop.Found(ctx, o)
		switch {
		case errors.Is(err, managed.ErrNeedsAdministrator):
			return st, line, nil // the settings of the server are for administrators
		case err != nil:
			return st, line, managedError(part.id, err)
		case !installed && !st.Applied:
			return st, text, nil
		}
		return st, line + "\n" + text, nil
	}
	return root
}

// isApplied reports whether the kit applied the part here.
func isApplied(u engine.RootUnit) (bool, error) {
	return withManaged(u, func(m *managed.Unit) (bool, error) {
		_, found, err := m.Remembered()
		return found, err //nolint:wrapcheck // it names the part
	})
}
