package meshvpn

import (
	"context"
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

const (
	linuxService  = "tailscaled.service"
	darwinService = "com.tailscale.tailscaled"

	downloadPage = "https://tailscale.com/download"
)

// Options connect the part to a machine. The zero value is the real machine.
type Options struct {
	Reader Reader
	// Dir is the folder of the record in a test.
	Dir string
}

// New returns the part.
func New(o Options) (*managed.Unit, error) {
	name, services, err := o.Reader.service()
	if err != nil {
		return nil, fmt.Errorf("set up mesh-vpn: %w", err)
	}
	s := &connection{Services: services, running: platform.ServiceRunningKey(name), look: o.Reader.Look}
	p := part{reader: o.Reader, name: name, service: s}
	u, err := managed.New(managed.Options{
		Unit: contract.UnitMeshVPN, DependsOn: []contract.UnitID{contract.UnitBaseline},
		Providers: []contract.StateProvider{s}, Keys: services.Keys(),
		Want: p.want, Host: o.Reader.Host, Dir: o.Dir,
	})
	if err != nil {
		return nil, fmt.Errorf("set up mesh-vpn: %w", err)
	}
	return u, nil
}

// service returns the service of Tailscale on this system.
func (r Reader) service() (name string, services *platform.Services, err error) {
	if r.os() == platform.Darwin {
		services, err = darwin.NewServices(r.Host, darwin.Daemon{Label: darwinService, Plist: darwinPlist})
		return darwinService, services, err //nolint:wrapcheck // New says what it sets up
	}
	services, err = linux.NewServices(r.Host, linuxService)
	return linuxService, services, err //nolint:wrapcheck // New says what it sets up
}

type part struct {
	reader  Reader
	name    string
	service *connection
}

func (p part) want(ctx context.Context, _ contract.Inputs) (managed.Want, error) {
	if app, err := p.reader.app(); err != nil {
		return managed.Want{}, err
	} else if app {
		return managed.Want{Skip: "On this Mac the app of Tailscale runs the private network itself, so there is no service that wskit turns on. " +
			"wskit cannot see whether the network is up. Look at the app."}, nil
	}
	n, err := p.reader.Look(ctx)
	switch {
	case errors.Is(err, ErrCannotAsk):
		return managed.Want{Blocked: []string{err.Error()}}, nil
	case err != nil:
		return managed.Want{}, err
	case n.State == NotInstalled:
		return managed.Want{Blocked: []string{p.install()}}, nil
	}
	now, err := p.service.Look(ctx, p.name)
	if err != nil {
		if p.reader.os() == platform.Darwin && (errors.Is(err, platform.ErrUnsafeLink) || errors.Is(err, platform.ErrUntrustedBinary)) {
			return managed.Want{Blocked: []string{darwinPlist + " or the program it starts is missing, or an account that is no administrator can change it. " +
				"It would run as administrator, so wskit does not turn it on"}}, nil
		}
		return managed.Want{}, fmt.Errorf("look at the service of Tailscale: %w", err)
	}
	if !now.Installed {
		return managed.Want{Blocked: []string{p.withoutService()}}, nil
	}
	if p.reader.os() == platform.Darwin {
		if err := darwin.CheckDaemon(ctx, p.reader.Host, darwinPlist); err != nil {
			return managed.Want{Blocked: []string{darwinPlist + " or the program it starts is missing, or an account that is no administrator can change it. " +
				"It would run as administrator, so wskit does not turn it on"}}, nil
		}
	}
	w := managed.Want{
		Settings: []managed.Setting{
			{Provider: p.service, Key: platform.ServiceBootKey(p.name), Value: platform.ServiceOn, Label: "Tailscale starts with the machine"},
			{Provider: p.service, Key: p.service.running, Value: platform.ServiceRunning, Label: "Tailscale runs now"},
		},
		Notes: p.notes(n),
	}
	return w, nil
}

// install says why the kit does not install the program, and who does it.
func (p part) install() string {
	if p.reader.os() == platform.Darwin {
		return "Tailscale is not installed. On a Mac an administrator installs it, as " + downloadPage + " and docs/mesh-vpn.md say. Then start again"
	}
	return "Tailscale is not installed, and wskit does not install it: we found no page of its maker with the fingerprint of the key of its package source, " +
		"so wskit cannot check that key. An administrator installs it as " + downloadPage + "/linux says. Then start again"
}

// withoutService is for a machine that has the program and not its service.
func (p part) withoutService() string {
	if p.reader.os() == platform.Darwin {
		check := p.reader.Host.CheckTool
		if check == nil {
			check = p.reader.Host.CheckTrustedBinary
		}
		if check(darwinDaemon) != nil {
			return darwinDaemon + " is missing, or an account that is no administrator can change it. " +
				"It would run as administrator, so wskit does not turn it on"
		}
		return "Tailscale is installed without its service. An administrator adds it with `sudo " + darwinDaemon + " install-system-daemon`. Then start again"
	}
	return "Tailscale is installed without its service " + p.name + ". An administrator installs it again, as " + downloadPage + "/linux says. Then start again"
}

func (p part) notes(n Network) []string {
	notes := []string{"  wskit does not sign in and changes no account, device name or access rule."}
	switch n.State {
	case Up:
		notes = append(notes, "  The private network is up. It stays up.")
	case ServiceStopped, NeedsSignIn:
		notes = append(notes,
			"  Afterwards a person signs in, if nobody has: "+SignIn,
			"  It prints \"To authenticate, visit:\" and a link. Open the link, sign in, and wait for \"Success.\" Give the link to nobody.",
			"  `wskit mesh-vpn verify` then says whether the network is up.")
	default:
		notes = append(notes, "  Now "+n.Reason()+".")
	}
	if p.reader.os() == platform.Linux {
		notes = append(notes, "  Tailscale lets in everything that comes over its interface, before the rules of UFW. "+
			"So a UFW rule for one port there limits nothing by itself. The access rules of the private network decide who reaches what.")
	}
	return notes
}

// Connected is the check for a person whether the network is up. It is not part of
// the checks after an apply, because a person signs in only then.
func Connected(ctx context.Context, r Reader) contract.CheckResult {
	c := contract.CheckResult{Name: "private-network"}
	if app, err := r.app(); err == nil && app {
		// Not checked is not good: the check does not pass.
		c.Detail = "not checked, because the app of Tailscale runs it. Look at the app"
		return c
	}
	n, err := r.Look(ctx)
	switch {
	case err != nil:
		c.Detail = err.Error()
	case n.Up():
		c.OK, c.Detail = true, "up on "+n.Interface
	default:
		c.Detail = n.Reason()
	}
	return c
}

// PersonStep says what a person does before the network is up, or is empty when no step
// of a person is open. An error means that nobody can say it.
func PersonStep(ctx context.Context, r Reader) (string, error) {
	n, err := r.Look(ctx)
	if err != nil {
		return "", err
	}
	switch n.State {
	case NeedsSignIn, NeedsApproval, Disconnected:
		return n.Reason(), nil
	default:
		return "", nil
	}
}

// connection is the service of Tailscale. A stopped service counts as a value that
// is not set, so that the shared undo asks CanGo before it stops the service.
type connection struct {
	*platform.Services

	running contract.StateKey
	look    func(context.Context) (Network, error)
}

var _ platform.Remover = (*connection)(nil)

// Read returns the value of key.
func (c *connection) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	st, err := c.Services.Read(ctx, key)
	if err != nil {
		return st, fmt.Errorf("look at the service of Tailscale: %w", err)
	}
	if key == c.running && st.Value == platform.ServiceStopped {
		return contract.State{}, fmt.Errorf("%s: %w", key, platform.ErrStateNotSet)
	}
	return st, nil
}

// Unset stops the service.
func (c *connection) Unset(ctx context.Context, key contract.StateKey) error {
	if key != c.running {
		return fmt.Errorf("%w: %q always has a value", platform.ErrStateKeyNotFound, key)
	}
	if err := c.Write(ctx, key, contract.State{Value: platform.ServiceStopped}); err != nil {
		return fmt.Errorf("stop the service of Tailscale: %w", err)
	}
	return nil
}

// CanGo asks a person to end a connection first, because somebody can sit at the
// other end of it.
func (c *connection) CanGo(ctx context.Context, key contract.StateKey, _ []contract.StateKey) (stays, first string, err error) {
	if key != c.running {
		return "", "", nil
	}
	n, err := c.look(ctx)
	switch {
	case errors.Is(err, ErrCannotAsk):
		return "", cannotTell, nil
	case err != nil:
		return "", "", err
	case n.Up(), n.State == NoInterface:
		return "", "The private network is in use, and the undo stops it. Everybody who is connected over it is cut off, also you. " +
			"When nobody needs it, run `" + Disconnect + "` at the machine itself.", nil
	}
	// ServiceStopped comes only from the service manager: on Ubuntu from the states
	// inactive and failed of systemd, and Look cannot tell for any other state.
	return "", "", nil
}

// cannotTell is what a person does first when wskit cannot tell whether somebody is connected.
const cannotTell = "The undo stops the service of Tailscale, and wskit cannot tell whether somebody is connected. " +
	"Stop it yourself when nobody needs it."

var _ platform.Keeper = (*connection)(nil)

// Keeps leaves the service running after an interrupted apply when the undo would ask a
// person first: somebody can be connected over it, the person who runs this too. The
// service does not start with the machine afterwards, as before the apply.
func (c *connection) Keeps(ctx context.Context, key contract.StateKey, _ error) (platform.Kept, error) {
	_, first, err := c.CanGo(ctx, key, nil)
	if err != nil || first == "" {
		return platform.Kept{}, err
	}
	return platform.Kept{
		Stays: "Tailscale keeps running, because stopping it can cut off whoever is connected over it. " +
			"wskit does not stop it later.",
		Instead: "When nobody needs the private network, run `" + Disconnect + "` at the machine itself.",
	}, nil
}

// HalfMade is false: a cut-off write leaves no value of its own.
func (*connection) HalfMade(string) bool { return false }
