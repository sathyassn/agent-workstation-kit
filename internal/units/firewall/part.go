package firewall

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"runtime"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
)

// Options connect the part to a machine.
type Options struct {
	// Guard is the safety timer. Without it the part changes nothing.
	Guard guard.Guard
	// Login says how the person who runs wskit is connected, or ErrNoLogin. nil never
	// knows, so nothing is closed.
	Login func(context.Context) (Login, error)
	// PrivateNetwork says whether the private network is up. nil asks the machine.
	PrivateNetwork func(context.Context) (meshvpn.Network, error)
	// InterfaceOf finds the network interface with an address of this machine, or "".
	// nil asks the machine.
	InterfaceOf func(netip.Addr) (string, error)
	// Host is the machine. Its zero value is this one.
	Host platform.HostReader
	// OS overrides runtime.GOOS, and Dir the folder of the record.
	OS, Dir string
}

type part struct {
	o    Options
	ufw  linux.UFW
	mac  darwin.AppFirewall
	unit *managed.Unit
}

// New returns the part.
func New(o Options) (*managed.Unit, error) {
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.Login == nil {
		o.Login = noLogin
	}
	if o.PrivateNetwork == nil {
		o.PrivateNetwork = meshvpn.Reader{Host: o.Host, OS: o.OS}.Look
	}
	if o.InterfaceOf == nil {
		o.InterfaceOf = interfaceOf
	}
	p := &part{o: o, ufw: linux.UFW{Host: o.Host}, mac: darwin.AppFirewall{Host: o.Host}}
	keep := managed.Options{
		Unit: contract.UnitFirewall, Guard: o.Guard, Host: o.Host, Dir: o.Dir,
		DependsOn: []contract.UnitID{contract.UnitPackages}, Want: p.want, Check: p.check,
	}
	if o.OS == platform.Darwin {
		keep.Providers, keep.Keys = []contract.StateProvider{p.mac}, p.mac.Keys()
	} else {
		keep.Paths = []string{linux.AvahiConfig, reliedFile}
		keep.Providers, keep.Keys, keep.OwnsKey = []contract.StateProvider{p.ufw}, p.ufw.Keys(), linux.IsUFWRuleKey
		keep.Reload = [][]string{linux.SettleUFW(), linux.SettleAvahi()}
	}
	var err error
	if p.unit, err = managed.New(keep); err != nil {
		return nil, fmt.Errorf("firewall: %w", err)
	}
	return p.unit, nil
}

func (p *part) want(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	c, err := parseConfig(in.Config)
	if err != nil {
		return managed.Want{}, err
	}
	look := p.onUbuntu
	if p.o.OS == platform.Darwin {
		look = p.onMac
	}
	w, err := look(ctx, c)
	if errors.Is(err, fs.ErrPermission) {
		err = fmt.Errorf("%w: %w", managed.ErrNeedsAdministrator, err)
	}
	return w, err
}

// present is the login of the person who runs wskit.
type present struct {
	known bool
	Login
	// via is the network interface that a login over a network comes in on.
	via string
}

func (p *part) login(ctx context.Context) (present, error) {
	l, err := p.o.Login(ctx)
	if errors.Is(err, ErrNoLogin) {
		return present{}, nil
	}
	if err != nil {
		return present{}, fmt.Errorf("find out how you are connected: %w", err)
	}
	now := present{known: true, Login: l}
	if !l.network() {
		return now, nil
	}
	if now.via, err = p.o.InterfaceOf(l.Local.Addr()); err != nil {
		return present{}, err
	}
	// A connection from the machine to itself says nothing about the way in.
	now.known = now.via != "" && !l.Local.Addr().IsLoopback() && l.Local.Port() != 0
	return now, nil
}

const (
	unknownLogin = "wskit cannot tell how you are connected to this machine, so it closes nothing. " +
		"Run the command in a new SSH connection or at the machine itself, not in tmux, screen or an agent"
	consoleLogin = "You are at the machine itself, so no connection of yours can be cut. wskit sees no connection of yours. It cannot tell about a remote desktop program that it does not know; such a connection can still be cut"
	confirmAtIt  = "The SSH server is off. You confirm the change with a new login at the machine itself"
)

// through names the way of a login over a network.
func (n present) through() string {
	if n.Way == guard.RemoteDesktop {
		return "the remote desktop"
	}
	return "SSH"
}

// ways are the ways in over which a person confirms the change. A new SSH connection
// proves something only while the SSH server is on.
func ways(remoteAccess, server bool) ([]guard.Way, []string) {
	switch {
	case !remoteAccess:
		return []guard.Way{guard.Console}, nil
	case !server:
		return []guard.Way{guard.Console}, []string{confirmAtIt}
	}
	return []guard.Way{guard.PrivateNetworkSSH}, nil
}

func (p *part) check(ctx context.Context) ([]contract.CheckResult, error) {
	in, found, err := p.unit.Remembered()
	if err != nil || !found {
		return nil, err //nolint:wrapcheck // managed names the part
	}
	c, err := parseConfig(in.Config)
	if err != nil {
		return nil, err
	}
	if p.o.OS == platform.Darwin {
		return p.checkMac(ctx, c)
	}
	return p.checkUbuntu(ctx, c)
}

func result(name, wrong, right string) contract.CheckResult {
	if wrong != "" {
		return contract.CheckResult{Name: contract.CheckName(name), Detail: wrong}
	}
	return contract.CheckResult{Name: contract.CheckName(name), OK: true, Detail: right}
}
