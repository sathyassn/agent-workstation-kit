package meshvpn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// State is how the private network of this machine is.
type State string

// States of the private network.
const (
	NotInstalled State = "not-installed"
	// ServiceStopped is a program whose service does not answer.
	ServiceStopped State = "service-stopped"
	// NeedsSignIn waits for a person who signs in.
	NeedsSignIn State = "needs-sign-in"
	// NeedsApproval waits for an administrator of the network, who admits the
	// machine.
	NeedsApproval State = "needs-approval"
	// Disconnected is signed in, and a person turned the network off.
	Disconnected State = "disconnected"
	Starting     State = "starting"
	// NoInterface is connected without a network interface, so programs on this
	// machine cannot be reached in the usual way.
	NoInterface State = "no-interface"
	Up          State = "up"
)

// Commands for a person.
const (
	SignIn     = "sudo tailscale up"
	Disconnect = "sudo tailscale down"
)

const (
	linuxProgram = "/usr/bin/tailscale"
	// linuxDaemon is the service program of the package of Tailscale.
	linuxDaemon    = "/usr/sbin/tailscaled"
	linuxSystemctl = "/usr/bin/systemctl"
	// The words of systemd for a unit that it does not know, and for one that is sure not
	// to run.
	unitNotFound  = "not-found"
	unitInactive  = "inactive"
	unitFailed    = "failed"
	darwinProgram = "/usr/local/bin/tailscale"
	// darwinDaemon is the service without the app, and darwinPlist its definition.
	darwinDaemon = "/usr/local/bin/tailscaled"
	darwinPlist  = "/Library/LaunchDaemons/com.tailscale.tailscaled.plist"
	darwinApp    = "/Applications/Tailscale.app"
)

// ErrCannotAsk reports a machine on which nobody can say how the private network is.
// The text never repeats what the program said, because that can hold addresses.
var ErrCannotAsk = errors.New("wskit cannot tell how the private network is")

// Network is what a part may know. It has no address, no name and no network ID.
type Network struct {
	State State
	// Interface is set only when State is Up, such as "tailscale0". On a Mac its
	// number can change with each start.
	Interface string
}

// Up says that this machine is connected. It does not say that another device can
// reach a program here.
func (n Network) Up() bool { return n.State == Up && n.Interface != "" }

// Reason says for a person why the network is not up, and what to do. It is empty
// when it is up.
func (n Network) Reason() string {
	switch n.State {
	case Up:
		return ""
	case NotInstalled:
		return "Tailscale is not installed"
	case ServiceStopped:
		return "the service of Tailscale does not run. The part mesh-vpn turns it on"
	case NeedsSignIn:
		return "nobody signed this machine in to the private network yet. A person runs `" + SignIn + "`"
	case NeedsApproval:
		return "an administrator of the private network must admit this machine first"
	case Disconnected:
		return "the private network is turned off. A person turns it on with `" + SignIn + "`"
	case Starting:
		return "the private network is still starting. Try again in a moment"
	case NoInterface:
		return "Tailscale runs without a network interface, so nobody can reach this machine over it in the usual way"
	default:
		return "the private network is in a state that wskit does not know"
	}
}

// Interface is a network interface of this machine.
type Interface struct {
	Name      string
	Up        bool
	Addresses []netip.Addr
}

// Reader asks the machine. It changes nothing. The zero value is the real machine.
type Reader struct {
	Host platform.HostReader
	// OS is platform.Linux or platform.Darwin. Empty is this system.
	OS string
	// Interfaces is for tests.
	Interfaces func() ([]Interface, error)
}

func (r Reader) os() string {
	if r.OS == "" {
		return runtime.GOOS
	}
	return r.OS
}

func (r Reader) there(path string) (bool, error) {
	_, err := os.Stat(r.Host.Path(path))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look for %s: %w", path, err)
	}
	return true, nil
}

// app says that the private network of this Mac belongs to the app of Tailscale.
func (r Reader) app() (bool, error) {
	if r.os() != platform.Darwin {
		return false, nil
	}
	if daemon, err := r.there(darwinPlist); err != nil || daemon {
		return false, err
	}
	return r.there(darwinApp)
}

// program is the command that can be asked. It is empty when Tailscale is not
// installed.
func (r Reader) program() (string, error) {
	path, others := linuxProgram, []string(nil)
	if r.os() == platform.Darwin {
		path, others = darwinProgram, []string{darwinPlist, darwinApp}
	}
	found, err := r.there(path)
	if err != nil || found {
		return path, err
	}
	for _, other := range others {
		if found, err := r.there(other); err != nil {
			return "", err
		} else if found {
			return "", fmt.Errorf("%w: %s is there, but not the command %s", ErrCannotAsk, other, path)
		}
	}
	return "", nil
}

// answer are the fields of `tailscale status --json` that the kit reads. The others
// hold names, the link to sign in and more, and are left alone.
type answer struct {
	BackendState string       `json:"BackendState"`
	TUN          bool         `json:"TUN"`
	Addresses    []netip.Addr `json:"TailscaleIPs"`
}

// Look returns how the private network is. An error means that nobody can say it, and
// is to be treated as not up.
func (r Reader) Look(ctx context.Context) (Network, error) {
	app, err := r.app()
	if err != nil {
		return Network{}, err
	}
	if app {
		return Network{}, fmt.Errorf("%w: it belongs to the app of Tailscale, which wskit does not start as administrator. Look at the app itself", ErrCannotAsk)
	}
	program, err := r.program()
	if err != nil {
		return Network{}, err
	}
	if program == "" {
		// On Ubuntu the command can be gone while its service still carries the network.
		// A unit that systemd knows counts, wherever its file lies.
		if r.os() == platform.Linux {
			if there, err := r.there(linuxDaemon); err != nil || there {
				return Network{}, fmt.Errorf("%w: the command %s is not there, and %s is, so its service can still carry the network", ErrCannotAsk, linuxProgram, linuxDaemon)
			}
			load, _, err := r.unitNow(ctx)
			if err != nil {
				return Network{}, fmt.Errorf("%w: the command %s is not there, and systemd does not say whether it knows %s", ErrCannotAsk, linuxProgram, linuxService)
			}
			if load != unitNotFound {
				return Network{}, fmt.Errorf("%w: the command %s is not there, and systemd knows %s, so its service can still carry the network", ErrCannotAsk, linuxProgram, linuxService)
			}
		}
		return Network{State: NotInstalled}, nil
	}
	res, err := r.Host.RunTool(ctx, program, "status", "--json", "--peers=false")
	switch {
	case errors.Is(err, platform.ErrUntrustedBinary):
		return Network{}, fmt.Errorf("%w: an account that is no administrator can change %s, so wskit does not start it", ErrCannotAsk, program)
	case err != nil:
		return Network{}, fmt.Errorf("%w: %s did not answer", ErrCannotAsk, program) //nolint:errorlint // the error can repeat what the program said
	case res.ExitCode != 0:
		// The program ends so when it does not reach its service, and also when it fails
		// or is killed while the service carries the network. Only the service manager
		// can say stopped.
		if stopped, err := r.stopped(ctx); err != nil || !stopped {
			return Network{}, fmt.Errorf("%w: %s ended with status %d, and the service of Tailscale runs, or the system does not say", ErrCannotAsk, program, res.ExitCode)
		}
		return Network{State: ServiceStopped}, nil
	}
	var said answer
	if err := json.Unmarshal([]byte(res.Stdout), &said); err != nil {
		return Network{}, fmt.Errorf("%w: %s answers in a form that wskit does not know", ErrCannotAsk, program) //nolint:errorlint // the error can repeat a part of the answer
	}
	return r.network(said)
}

// stopped says that the service manager is sure that the service of Tailscale does not
// run. On Ubuntu only the states inactive and failed are sure. Any other state, such as
// activating, deactivating or reloading, can still carry the network.
func (r Reader) stopped(ctx context.Context) (bool, error) {
	if r.os() == platform.Linux {
		_, active, err := r.unitNow(ctx)
		return active == unitInactive || active == unitFailed, err
	}
	name, services, err := r.service()
	if err != nil {
		return false, err
	}
	st, err := services.Look(ctx, name)
	return err == nil && st.Running == platform.ServiceStopped, err //nolint:wrapcheck // the callers say that they cannot tell
}

// unitNow is what systemd says about the unit of Tailscale, in its own words.
func (r Reader) unitNow(ctx context.Context) (load, active string, err error) {
	out, err := r.Host.Tool(ctx, linuxSystemctl, "--no-pager", "show", "--property=LoadState,ActiveState", linuxService)
	if err != nil {
		return "", "", fmt.Errorf("ask systemd about %s: %w", linuxService, err)
	}
	for line := range strings.Lines(out) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch name {
		case "LoadState":
			load = value
		case "ActiveState":
			active = value
		}
	}
	if load == "" || active == "" {
		return "", "", fmt.Errorf("systemd does not say how %s is", linuxService)
	}
	return load, active, nil
}

func (r Reader) network(said answer) (Network, error) {
	switch said.BackendState {
	case "Running":
	case "NeedsLogin":
		return Network{State: NeedsSignIn}, nil
	case "NeedsMachineAuth":
		return Network{State: NeedsApproval}, nil
	case "Stopped":
		return Network{State: Disconnected}, nil
	case "NoState", "Starting":
		return Network{State: Starting}, nil
	default:
		return Network{}, fmt.Errorf("%w: Tailscale is in a state that wskit does not know", ErrCannotAsk)
	}
	if !said.TUN {
		return Network{State: NoInterface}, nil
	}
	read := r.Interfaces
	if read == nil {
		read = systemInterfaces
	}
	all, err := read()
	if err != nil {
		return Network{}, fmt.Errorf("%w: the network interfaces cannot be read", ErrCannotAsk) //nolint:errorlint // the error can hold an address
	}
	for _, i := range all {
		if i.Up && slices.ContainsFunc(i.Addresses, func(a netip.Addr) bool { return slices.Contains(said.Addresses, a) }) {
			return Network{State: Up, Interface: i.Name}, nil
		}
	}
	// The service is ready a moment before its interface.
	return Network{State: Starting}, nil
}

func systemInterfaces() ([]Interface, error) {
	all, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list the network interfaces: %w", err)
	}
	out := make([]Interface, 0, len(all))
	for _, i := range all {
		addrs, err := i.Addrs()
		if err != nil {
			return nil, fmt.Errorf("read a network interface: %w", err)
		}
		one := Interface{Name: i.Name, Up: i.Flags&net.FlagUp != 0}
		for _, a := range addrs {
			text, _, _ := strings.Cut(a.String(), "/")
			if ip, err := netip.ParseAddr(text); err == nil {
				one.Addresses = append(one.Addresses, ip.WithZone(""))
			}
		}
		out = append(out, one)
	}
	return out, nil
}
