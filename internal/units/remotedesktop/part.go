package remotedesktop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"slices"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/firewall"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
)

// MakerPage is where a person chooses a server and downloads it.
const MakerPage = "https://kb.nomachine.com/DT08U00300"

const (
	protocolTCP = "tcp"
	loopback    = "lo"

	// NotSetUp is the whole answer on a machine without a server.
	NotSetUp = "The remote desktop is not set up, because there is no NoMachine server on this machine. The kit does not install one. " +
		"To have one, choose it on the page of the maker, install it and activate your licence: " + MakerPage
	onMac = "The remote desktop is not set up: on a Mac the kit does nothing here. Use Screen Sharing in the System Settings"

	needsFirewall = "The firewall is not active, so other networks can reach the server. Apply that part first: " +
		"sudo /opt/agent-workstation-kit/bin/wskit firewall apply"
	noAccess = "The plan of this machine takes no incoming access. Set remote_access = true if you want a remote desktop"
	unknown  = "systemd does not know the service nxserver.service, so wskit cannot make this server read its settings. Nothing is changed"
	masked   = "The service nxserver.service is masked, so the NoMachine server cannot start. Allow and start it first: " +
		"sudo systemctl unmask nxserver.service && sudo systemctl start nxserver.service"
	stopped = "The NoMachine server does not run. Start it first: sudo systemctl start nxserver.service"
	overIt  = "You are connected over the remote desktop, and the change ends that connection. Run the command over SSH or at the machine itself"
	// ipv6Off is a firewall that does not look at IPv6 on a machine that has an
	// address for it, so the server is reachable over IPv6 from every network.
	ipv6Off = "UFW leaves IPv6 out (IPV6 in /etc/default/ufw is not yes), and this machine has an address for IPv6, so other networks can reach the server over IPv6. " +
		"Set IPV6=yes in that file first, and apply the part firewall again"
)

// Options connect the part to a machine.
type Options struct {
	// Guard is the safety timer. Without it the part changes nothing.
	Guard guard.Guard
	// Login says how the person who runs wskit is connected, or firewall.ErrNoLogin.
	// nil never knows.
	Login func(context.Context) (firewall.Login, error)
	// PrivateNetwork says whether the private network is up. nil asks the machine.
	PrivateNetwork func(context.Context) (meshvpn.Network, error)
	// Host is the machine. Its zero value is this one.
	Host platform.HostReader
	// OS overrides runtime.GOOS, and Dir the folder of the record.
	OS, Dir string
}

type part struct {
	o   Options
	ufw linux.UFW
	nx  linux.NoMachine
}

// New returns the part.
func New(o Options) (*managed.Unit, error) {
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.Login == nil {
		o.Login = func(context.Context) (firewall.Login, error) { return firewall.Login{}, firewall.ErrNoLogin }
	}
	if o.PrivateNetwork == nil {
		o.PrivateNetwork = meshvpn.Reader{Host: o.Host, OS: o.OS}.Look
	}
	p := &part{o: o, ufw: linux.UFW{Host: o.Host}, nx: linux.NoMachine{Host: o.Host}}
	unit, err := managed.New(managed.Options{
		Unit: contract.UnitRemoteDesktop, Guard: o.Guard, Host: o.Host, Dir: o.Dir,
		DependsOn: []contract.UnitID{contract.UnitPackages, contract.UnitFirewall},
		Paths:     []string{linux.NoMachineServerConfig, linux.NoMachineNodeConfig},
		Providers: []contract.StateProvider{p.ufw}, OwnsKey: linux.IsUFWRuleKey,
		Reload: [][]string{linux.SettleUFW(), linux.SettleNoMachine()},
		Want:   p.want, Check: p.check,
	})
	if err != nil {
		return nil, fmt.Errorf("remote desktop: %w", err)
	}
	return unit, nil
}

// Found reports whether the machine has a NoMachine server, and says for a person which
// one, or why there is none.
func Found(ctx context.Context, o Options) (installed bool, text string, err error) {
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.OS == platform.Darwin {
		return false, onMac, nil
	}
	now, err := linux.NoMachine{Host: o.Host}.Look(ctx)
	switch {
	case err != nil:
		return now.Installed, "", needsAdministrator(err)
	case !now.Installed:
		return false, NotSetUp, nil
	}
	return true, state(now), nil
}

func needsAdministrator(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("remote desktop: %w: %w", managed.ErrNeedsAdministrator, err)
	}
	return fmt.Errorf("remote desktop: %w", err)
}

func (p *part) want(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	hide, err := privacy(in.Config)
	if err != nil {
		return managed.Want{}, err
	}
	if p.o.OS == platform.Darwin {
		return managed.Want{Skip: onMac}, nil
	}
	now, err := p.nx.Look(ctx)
	if err != nil {
		return managed.Want{}, needsAdministrator(err)
	}
	if !now.Installed {
		return managed.Want{Skip: NotSetUp}, nil
	}
	wall, err := p.ufw.Look(ctx)
	if err != nil {
		return managed.Want{}, needsAdministrator(err)
	}
	w := managed.Want{Notes: []string{state(now)}}
	if !active(wall) {
		w.Blocked = []string{needsFirewall}
		return w, nil
	}
	if wall.WithoutIPv6 && wall.HasIPv6 {
		w.Blocked = []string{ipv6Off}
		return w, nil
	}
	switch access, err := managed.TakesAccess(in.Config, KeyRemoteAccess); {
	case err != nil:
		w.Blocked = []string{"The port of the remote desktop stays closed, because " + err.Error()}
		return w, nil
	case !access:
		w.Blocked = []string{noAccess}
		return w, nil
	}
	network, err := p.o.PrivateNetwork(ctx)
	if ctx.Err() != nil {
		return managed.Want{}, fmt.Errorf("ask about the private network: %w", ctx.Err())
	}
	if err != nil || !network.Up() {
		why := network.Reason()
		if err != nil {
			why = err.Error() // it names no address
		}
		w.Blocked = []string{"The remote desktop opens only on the private network, and that is not up: " + why}
		return w, nil
	}
	login, err := p.o.Login(ctx)
	switch {
	case err != nil && !errors.Is(err, firewall.ErrNoLogin):
		return managed.Want{}, fmt.Errorf("find out how you are connected: %w", err)
	case err == nil && login.Way == guard.RemoteDesktop:
		w.Blocked = append(w.Blocked, overIt)
	}
	switch {
	case now.Masked:
		w.Blocked = append(w.Blocked, masked)
	case !now.Known:
		w.Blocked = append(w.Blocked, unknown)
	case !now.Running:
		w.Blocked = append(w.Blocked, stopped)
	}
	opening := linux.UFWOpening{Interface: network.Interface, Port: now.Port, Protocol: protocolTCP}
	p.open(&w, wall, opening)
	w.Files = []managed.File{
		{Path: linux.NoMachineServerConfig, Data: []byte(set(now.Server, ofServer(hide)...)), Shared: true},
		{Path: linux.NoMachineNodeConfig, Data: []byte(set(now.Node, ofNode(hide)...)), Shared: true},
	}
	w.Notes = append(w.Notes,
		"NoMachine no longer changes the firewall or your router, and no longer announces this machine in the local network",
		"The server starts again, so every connection to the remote desktop ends. Connect again after that",
		"Do not count on UFW to limit which device of the private network reaches the remote desktop. Tailscale has a rule of its own that lets in "+
			"everything on "+network.Interface+", and it can stand before UFW. Set the limits in the access rules of your private network",
		"wskit does not check your licence. This shows it: sudo /etc/NX/nxserver --subscriptioninfo",
	)
	if hide {
		w.Notes = append(w.Notes, "The screen at the machine goes dark while somebody is connected, and it locks after that. NoMachine cannot do that in a virtual machine")
	}
	return w, nil
}

// state says for a person which server is there.
func state(now linux.NoMachineState) string {
	name, runs := now.Package, "it runs"
	if name == "" {
		name = "a server that did not come as a package"
	}
	if !now.Running {
		runs = "it does not run"
	}
	return fmt.Sprintf("NoMachine on this machine: %s, port %d, %s", name, now.Port, runs)
}

// active reports whether the firewall keeps out what no rule lets in.
func active(wall linux.UFWState) bool {
	return wall.Installed && wall.On && wall.Loaded && wall.Incoming != linux.UFWAllow
}

// open wants the rule for the private network, and no way in over another one.
func (p *part) open(w *managed.Want, wall linux.UFWState, o linux.UFWOpening) {
	w.Ways = []guard.Way{guard.RemoteDesktop}
	others := slices.DeleteFunc(slices.Clone(wall.Rules), linux.UFWRule.OfKit)
	i := slices.IndexFunc(others, func(r linux.UFWRule) bool { return r.Same(o) })
	switch {
	case i < 0:
		w.Settings = []managed.Setting{{
			Provider: p.ufw, Key: o.Key(), Value: linux.RuleOfKit,
			Label: fmt.Sprintf("Remote desktop: rule of UFW for port %d/%s on %s", o.Port, o.Protocol, o.Interface),
		}}
		// The rule of the kit comes before all others, in each address family.
		if rule, kitFirst, found := wall.KeptOut(o); found {
			if !kitFirst {
				w.Blocked = append(w.Blocked, "Your rule `"+rule.Text()+"` keeps some or all of the remote desktop out, and the rule of the kit would come before it. "+
					"Take your rule away first, or let it in yourself: "+o.AllowFirst())
			}
		}
	case !others[i].LetsIn():
		w.Blocked = append(w.Blocked, "Your rule keeps the remote desktop out. Take it away first: sudo ufw delete "+others[i].Text())
	default:
		// Your own rule is your choice, also a limit. What comes before it, in each
		// address family, can still keep the remote desktop out.
		// The same reading and the same words as the part firewall (A11).
		proof := wall.Own(o)
		if proof.HasStopped {
			w.Blocked = append(w.Blocked, "Your rule `"+others[i].Text()+"` lets the remote desktop in, but an earlier one can stop it: "+proof.Stopped.Text()+". Put them in the right order first")
			break
		}
		if proof.Unknown {
			w.Blocked = append(w.Blocked, "wskit cannot read the rule table of UFW for each address family, so it cannot tell whether your rule `"+others[i].Text()+"` lets the remote desktop in")
			break
		}
		if !proof.Proven {
			w.Blocked = append(w.Blocked, "Your rule `"+others[i].Text()+"` lets the remote desktop in for one address family only. "+
				"Add it again while UFW looks at IPv6, so that both have it: sudo ufw "+others[i].Text())
			break
		}
		w.Notes = append(w.Notes, "Your own rule lets the remote desktop in already: "+others[i].Text())
		if proof.HasLimit {
			w.Notes = append(w.Notes, firewall.LimitBefore(proof.Limit))
		}
	}
	if first, found := linux.FirstRule(others, o); !found || !first.LetsIn() {
		// The undo closes the port again, so nobody could confirm it over the
		// remote desktop.
		w.UndoWays = []guard.Way{guard.Console}
	}
	for _, r := range elsewhere(wall.Rules, o) {
		if r.OfKit() {
			w.Blocked = append(w.Blocked, "The part firewall opened the port on another network for a connection of yours: "+r.Text()+
				". Connect over the private network and run: sudo /opt/agent-workstation-kit/bin/wskit firewall apply")
			continue
		}
		if r.OpensEveryPort() {
			// The person can be connected through this rule, so there is no command to copy.
			w.Blocked = append(w.Blocked, "Your rule lets in every port, so it opens the remote desktop on other networks too: "+r.Text()+
				". First add a rule for each port that you need there, also the one of your own connection. Then take this rule away")
			continue
		}
		w.Blocked = append(w.Blocked, "Your rule opens the remote desktop on other networks too. Take it away first: sudo ufw delete "+r.Text())
	}
}

// elsewhere are the rules that open the port on another network, by its number or
// together with every other port. The machine itself is no network.
func elsewhere(rules []linux.UFWRule, o linux.UFWOpening) []linux.UFWRule {
	return slices.DeleteFunc(slices.Clone(rules), func(r linux.UFWRule) bool {
		all := r.OpensEveryPort() && (r.Protocol == "" || r.Protocol == o.Protocol)
		return (!all && !r.OpensPort(o.Port)) || r.InterfaceIn == o.Interface || r.InterfaceIn == loopback
	})
}

func (p *part) check(ctx context.Context) ([]contract.CheckResult, error) {
	if p.o.OS == platform.Darwin {
		return nil, nil
	}
	now, err := p.nx.Look(ctx)
	if err != nil {
		return nil, needsAdministrator(err)
	}
	wall, err := p.ufw.Look(ctx)
	if err != nil {
		return nil, needsAdministrator(err)
	}
	result := func(name string, ok bool, right, wrong string) contract.CheckResult {
		if ok {
			return contract.CheckResult{Name: contract.CheckName(name), OK: true, Detail: right}
		}
		return contract.CheckResult{Name: contract.CheckName(name), Detail: wrong}
	}
	// What the system does now, not only what the file of UFW says (A09).
	wallCheck := result("Firewall", active(wall), "it is active", "it is not active, so other networks can reach the server")
	if wallCheck.OK {
		loaded, err := p.ufw.LoadedIncoming(ctx, wall.IPv6)
		switch {
		case ctx.Err() != nil:
			return nil, fmt.Errorf("read the firewall: %w", ctx.Err())
		case err != nil:
			wallCheck = result("Firewall", false, "", "cannot tell: wskit could not read what the system lets in now: "+err.Error())
		case loaded == linux.UFWAllow:
			wallCheck = result("Firewall", false, "", "the system lets in what no rule lets in, although the settings of UFW say otherwise. Load them: sudo ufw reload")
		}
	}
	out := []contract.CheckResult{
		result("NoMachine server", now.Installed && now.Running, "it runs", "it is not there or does not run"),
		wallCheck,
	}
	// The server uses its files only after a start (A32).
	switch {
	case !now.Running:
	case !now.LoadedKnown:
		out = append(out, result("Settings of the server", false, "", "cannot tell whether the server uses its settings: systemd does not say when it started, or its files changed in the same second. "+
			"Restart it to be sure: sudo systemctl restart nxserver.service"))
	case !now.Loaded:
		out = append(out, result("Settings of the server", false, "",
			"the server runs with settings from before the last change of its files. Restart it: sudo systemctl restart nxserver.service"))
	default:
		out = append(out, result("Settings of the server", true, "it started after the last change of its files", ""))
	}
	if wall.WithoutIPv6 && wall.HasIPv6 {
		out = append(out, result("IPv6", false, "", ipv6Off))
	}
	if !now.Installed {
		return out, nil
	}
	network, err := p.o.PrivateNetwork(ctx)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("ask about the private network: %w", ctx.Err())
	}
	if err != nil || !network.Up() {
		return append(out, result("Private network", false, "", "it is not up, so nobody reaches the remote desktop")), nil
	}
	o := linux.UFWOpening{Interface: network.Interface, Port: now.Port, Protocol: protocolTCP}
	missing := wall.Works(o)
	out = append(out, result(fmt.Sprintf("Port %d on %s", o.Port, o.Interface), missing == "", "the firewall lets it in", missing))
	for _, r := range elsewhere(wall.Rules, o) {
		out = append(out, result("Other networks", false, "", "this rule opens the remote desktop there: "+r.Text()))
	}
	return out, nil
}
