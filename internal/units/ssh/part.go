package ssh

import (
	"context"
	"fmt"
	"net/netip"
	"runtime"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
)

const (
	// ownFile comes before every file that Ubuntu, macOS and the earlier scripts of
	// the kit put there, except for one that the preview finds.
	ownFile  = "/sshd_config.d/00-agent-workstation-kit.conf"
	mainFile = "/sshd_config"

	ownMode = 0o600

	socketUnit  = "ssh.socket"
	serviceUnit = "ssh.service"
	macService  = "com.openssh.sshd"
	macPlist    = "/System/Library/LaunchDaemons/ssh.plist"
)

// Accounts finds the local accounts.
type Accounts interface {
	Account(ctx context.Context, name string) (entry contract.AccountEntry, found bool, err error)
	Group(ctx context.Context, name string) (entry contract.GroupEntry, found bool, err error)
	// InGroup also finds an account that is in a group through another group.
	InGroup(ctx context.Context, group, user string) (in, known bool, err error)
	Names(ctx context.Context) ([]string, error)
}

// Options connect the part to a machine.
type Options struct {
	// Accounts are those of Host when nil.
	Accounts Accounts
	// Person is the account that called sudo for wskit, or empty. It counts as an
	// administrator.
	Person string
	// Guard is the safety timer.
	Guard guard.Guard
	// PrivateNetwork says whether the private network is up. nil asks the machine.
	PrivateNetwork func(context.Context) (meshvpn.Network, error)
	// AddressesOf are the addresses of this machine on a network interface. nil asks the
	// machine.
	AddressesOf func(name string) ([]netip.Addr, error)
	// Host is the machine. Its zero value is this one.
	Host platform.HostReader
	// OS overrides runtime.GOOS, and Dir the folder of the record.
	OS, Dir string
}

// Keys are the options that a person can set.
func Keys() []contract.ConfigKey {
	return []contract.ConfigKey{KeyAllowUsers, KeyPort, KeyListenAddress}
}

type part struct {
	o        Options
	folder   string // of the settings
	services *platform.Services
	unit     *managed.Unit
}

// New returns the part.
func New(o Options) (*managed.Unit, error) {
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.Accounts == nil {
		o.Accounts = linux.NewAccounts(o.Host)
		if o.OS == platform.Darwin {
			o.Accounts = darwin.NewAccounts(o.Host)
		}
	}
	if o.PrivateNetwork == nil {
		o.PrivateNetwork = meshvpn.Reader{Host: o.Host, OS: o.OS}.Look
	}
	if o.AddressesOf == nil {
		o.AddressesOf = addressesOf
	}
	p := &part{o: o, folder: "/etc/ssh"}
	keep := managed.Options{
		Unit: contract.UnitSSH, Guard: o.Guard, Host: o.Host, Dir: o.Dir,
		DependsOn: []contract.UnitID{contract.UnitAccounts, contract.UnitFirewall},
		Want:      p.want, Check: p.check,
	}
	var err error
	if o.OS == platform.Darwin {
		p.folder = "/private/etc/ssh"
		// Each connection starts a new sshd, so there is nothing to reload.
		p.services, err = darwin.NewServices(o.Host, darwin.Daemon{Label: macService, Plist: macPlist})
	} else {
		keep.Reload = [][]string{reloadCommand()}
		p.services, err = linux.NewServices(o.Host, serviceUnit, socketUnit)
	}
	if err != nil {
		return nil, fmt.Errorf("ssh: %w", err)
	}
	keep.Paths = []string{p.folder + ownFile}
	keep.CheckFiles = [][]string{p.ask("-t")}
	keep.Providers, keep.Keys = []contract.StateProvider{p.services}, p.services.Keys()
	if p.unit, err = managed.New(keep); err != nil {
		return nil, fmt.Errorf("ssh: %w", err)
	}
	return p.unit, nil
}

// ask is the command that asks sshd about its settings.
func (p *part) ask(args ...string) []string {
	if p.o.OS == platform.Darwin {
		return checkCommand(noFolder, args...)
	}
	return checkCommand(runFolder, args...)
}

func (p *part) want(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	c, err := parseConfig(p.o.OS, in)
	if err != nil {
		return managed.Want{}, err
	}
	w := managed.Want{Files: []managed.File{{Path: p.folder + ownFile, Data: c.file(), Mode: ownMode}}}
	if _, installed, err := p.o.Host.File(sshdProgram); err != nil {
		return managed.Want{}, fmt.Errorf("look for the SSH server: %w", err)
	} else if !installed {
		return managed.Want{Blocked: []string{"The SSH server is not installed. Apply the part packages first"}}, nil
	}
	now, err := readSettings(p.o.Host, p.folder+mainFile, p.folder+ownFile)
	if err != nil {
		return managed.Want{}, err
	}
	w.Blocked, w.Notes = now.conflicts(c, p.groups(ctx))
	says := []string{"Only these accounts get in over SSH, and only with a key: " + strings.Join(c.users, ", ")}
	if c.agent != "" {
		says = append(says, c.agent+", the account of the agents, never gets in over SSH")
	}
	w.Notes = append(says, w.Notes...)
	server, err := p.look(ctx)
	if err != nil {
		return managed.Want{}, err
	}
	if !c.remoteAccess {
		w.Notes = append(w.Notes, "This machine takes no incoming access, so the kit does not turn the SSH server on")
		if !server.on() {
			return w, nil
		}
		// The file still changes who gets in now.
		w.Notes = append(w.Notes, "The SSH server is on already, and it stays on. To turn it off, use the settings of the system")
	}
	w.Ways = []guard.Way{guard.PrivateNetworkSSH}
	if err := p.people(ctx, c, now, server.on(), &w); err != nil {
		return managed.Want{}, err
	}
	if c.remoteAccess {
		p.turnOn(server, &w)
	}
	return w, nil
}

// serverNow is how the SSH server is before the change. On a Mac, socket is empty.
type serverNow struct{ service, socket platform.ServiceState }

// listens says that the socket of Ubuntu waits for connections, now or after a restart.
func (s serverNow) listens() bool {
	return s.socket.Boot == platform.ServiceOn || s.socket.Running == platform.ServiceRunning
}

// on says that somebody can come in, now or after a restart.
func (s serverNow) on() bool {
	return s.listens() || s.service.Boot == platform.ServiceOn || s.service.Running == platform.ServiceRunning
}

func (p *part) look(ctx context.Context) (s serverNow, err error) {
	name := serviceUnit
	if p.o.OS == platform.Darwin {
		name = macService
	}
	if s.service, err = p.services.Look(ctx, name); err != nil {
		return s, fmt.Errorf("ssh: %w", err)
	}
	if p.o.OS != platform.Darwin {
		if s.socket, err = p.services.Look(ctx, socketUnit); err != nil {
			return s, fmt.Errorf("ssh: %w", err)
		}
	}
	return s, nil
}

// turnOn turns the SSH server on. On Ubuntu that is the socket, which starts the
// server for the first connection. A server that a person runs without the socket
// stays that way.
func (p *part) turnOn(now serverNow, w *managed.Want) {
	if !now.on() {
		// The undo turns it off again, so nobody comes in over SSH after it.
		w.UndoWays = []guard.Way{guard.Console}
		w.Notes = append(w.Notes, "The SSH server is off now, and an undo turns it off again. Nobody can confirm that undo over SSH, so it needs a person at the machine")
	}
	set := func(key contract.StateKey, value, label string) {
		w.Settings = append(w.Settings, managed.Setting{Provider: p.services, Key: key, Value: value, Label: label})
	}
	on := func(name string) {
		set(platform.ServiceBootKey(name), platform.ServiceOn, "The SSH server when the machine starts ("+name+")")
		set(platform.ServiceRunningKey(name), platform.ServiceRunning, "The SSH server now ("+name+")")
	}
	if p.o.OS == platform.Darwin {
		on(macService)
		return
	}
	service, socket, listens := now.service, now.socket, now.listens()
	masked, running := service.Boot == platform.ServiceMasked, service.Running == platform.ServiceRunning
	switch {
	case !service.Installed:
		w.Blocked = append(w.Blocked, "The SSH server has no "+serviceUnit+", so wskit cannot turn it on")
	case len(p.personMasks(service, socket)) > 0:
		// systemd keeps the setting for the start of the machine under the mask, and the
		// mask hides it. The undo would mask again over another setting, so the server would
		// start with the machine where it did not, or not where it did. The masks of the
		// part packages hide no choice of a person, so they go without a question.
		units := p.personMasks(service, socket)
		is := map[bool]string{true: " is masked", false: " are masked"}[len(units) == 1]
		w.Blocked = append(w.Blocked, strings.Join(units, " and ")+is+", and the Kit cannot tell who placed the mask, so the SSH server stays off. "+
			"wskit cannot see whether it starts with the machine under the mask, so an undo could not bring that back. "+
			"To turn the server on, an administrator runs `sudo systemctl unmask "+strings.Join(units, " ")+"`, and then makes this preview again")
	case masked && running && !listens:
		w.Blocked = append(w.Blocked, serviceUnit+" is masked and still runs, so an undo could not bring it back. Stop it or unmask it first")
	case !socket.Installed || (!listens && !masked && (running || service.Boot == platform.ServiceOn)):
		on(serviceUnit)
	default:
		boot := service.Boot
		if masked {
			boot = platform.ServiceOff // the socket starts it
		}
		if masked || socket.Boot == platform.ServiceMasked {
			w.Notes = append(w.Notes, "The part packages blocked the SSH server until now, with systemctl mask. This takes that block away, and an undo puts it back")
		}
		set(platform.ServiceBootKey(serviceUnit), boot, "The SSH server without its socket ("+serviceUnit+")")
		on(socketUnit)
	}
}

// personMasks names the units of the SSH server that are masked, and not by the part
// packages.
func (p *part) personMasks(service, socket platform.ServiceState) []string {
	var names []string
	for _, u := range []struct {
		name  string
		state platform.ServiceState
	}{{serviceUnit, service}, {socketUnit, socket}} {
		if u.state.Boot == platform.ServiceMasked && !linux.KitMasked(p.o.Host, u.name) {
			names = append(names, u.name)
		}
	}
	return names
}
