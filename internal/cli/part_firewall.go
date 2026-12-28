package cli

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
)

// firewallPart closes the machine to every network except the private one.
func firewallPart(g guard.Guard) machinePart {
	return machinePart{
		id: contract.UnitFirewall, guarded: true, keys: firewall.Keys(),
		root: firewallWith(firewall.Options{Guard: g, Login: loginOfThisMachine}).connect(),
	}
}

func firewallWith(o firewall.Options) managedPart {
	return managedPart{
		id: contract.UnitFirewall, keys: firewall.Keys(), check: firewall.CheckOptions, planDependsOnLogin: true,
		new: func() (*managed.Unit, error) { return firewall.New(o) },
		settings: func(s planner.Settings) map[contract.ConfigKey]string {
			return map[contract.ConfigKey]string{firewall.KeyRemoteAccess: managed.Access(s.RemoteAccess)}
		},
	}
}

func loginOfThisMachine(ctx context.Context) (firewall.Login, error) {
	if runtime.GOOS == platform.Darwin {
		return ownLogin(ctx, darwin.ConnectionReader{})
	}
	return ownLogin(ctx, linux.ConnectionReader{})
}

// ownLogin is the login of the person who runs wskit, as the safety timer finds it. When
// the end of the connection at this machine is not known, it is not valid here either,
// and the firewall then closes nothing.
func ownLogin(ctx context.Context, r platform.ConnectionReader) (firewall.Login, error) {
	l, err := safetytimer.OwnLogin(ctx, r)
	if errors.Is(err, safetytimer.ErrNoConnection) {
		return firewall.Login{}, firewall.ErrNoLogin
	}
	if err != nil {
		return firewall.Login{}, fmt.Errorf("read the connections: %w", err)
	}
	return firewall.Login(l), nil
}
