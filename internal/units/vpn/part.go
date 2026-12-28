package vpn

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

const (
	routeTool = "/sbin/route"

	// macStep is what a person does on a Mac.
	macStep = "Open System Settings, VPN, Add VPN Configuration, and add the connection of your office. The kit adds none and sets no routes: the gateway says which traffic goes through it"
)

// Options connect the part to a machine.
type Options struct {
	// Guard is the safety timer.
	Guard guard.Guard
	// Host is the machine. Its zero value is this one.
	Host platform.HostReader
	// Resolver is that of the system when nil, and Now is time.Now.
	Resolver Resolver
	Now      func() time.Time
	// OS overrides runtime.GOOS, and Dir the folder of the record.
	OS, Dir string
	// Owner says which account owns a path, for tests. nil asks the system.
	Owner func(path string) int
}

// Keys are the options that a person can set.
func Keys() []contract.ConfigKey { return []contract.ConfigKey{KeyProfile, KeyHosts, KeySRV} }

type part struct {
	o        Options
	services *platform.Services
	unit     *managed.Unit
}

// New returns the part.
func New(o Options) (*managed.Unit, error) {
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.Resolver == nil {
		o.Resolver = net.DefaultResolver
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	p := &part{o: o}
	keep := managed.Options{
		Unit: contract.UnitVPN, Guard: o.Guard, Host: o.Host, Dir: o.Dir,
		DependsOn: []contract.UnitID{contract.UnitPackages},
		Paths:     []string{macDestinationsFile}, Want: p.wantMac, Check: p.checkMac,
	}
	if o.OS != platform.Darwin {
		services, err := linux.NewServices(o.Host, interfaceUnit, daemonUnit, refreshTimer)
		if err != nil {
			return nil, fmt.Errorf("vpn: %w", err)
		}
		p.services = services
		keep.Providers, keep.Keys = []contract.StateProvider{services}, services.Keys()
		keep.Paths = []string{destinationsFile, connectionFile, daemonFile, unitFolder + interfaceUnit, unitFolder + refreshUnit, unitFolder + refreshTimer}
		keep.Want, keep.Check = p.want, p.check
		// strongSwan reads some of its settings only when it starts.
		keep.Reload = [][]string{linux.ReloadUnits(), restart(daemonUnit), linux.ReloadService(refreshTimer), runJob(), nothingLeft()}
	}
	unit, err := managed.New(keep)
	if err != nil {
		return nil, fmt.Errorf("vpn: %w", err)
	}
	p.unit = unit
	return unit, nil
}

func (p *part) destinations(in contract.Inputs) (config, []byte, error) {
	c, err := parseConfig(p.o.OS, in.Config)
	if err != nil {
		return config{}, nil, err
	}
	data, err := encodeDestinations(c.destinations)
	return c, data, err
}

// wantMac waits for the connection of the person. Without it the check after the
// apply would fail and take the list of hosts back.
func (p *part) wantMac(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	c, data, err := p.destinations(in)
	if err != nil {
		return managed.Want{}, err
	}
	w := managed.Want{
		Files: []managed.File{{Path: macDestinationsFile, Data: data}},
		Notes: []string{"The kit only keeps the names of the hosts. wskit vpn verify says for each whether its route goes through a tunnel"},
	}
	for _, d := range c.destinations {
		if ok, why := p.macRoute(ctx, d); !ok {
			w.Blocked = append(w.Blocked, d.Name+": "+why)
		}
	}
	if len(w.Blocked) > 0 {
		w.Blocked = append([]string{macStep}, w.Blocked...)
	}
	return w, nil
}

func (p *part) want(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	c, data, err := p.destinations(in)
	if err != nil {
		return managed.Want{}, err
	}
	w := managed.Want{
		Files: []managed.File{
			{Path: destinationsFile, Data: data},
			{Path: connectionFile, Data: connection(c.profile), Mode: rootOnly},
			{Path: daemonFile, Data: daemonSettings()},
			{Path: unitFolder + interfaceUnit, Data: interfaceText()},
			{Path: unitFolder + refreshUnit, Data: refreshText()},
			{Path: unitFolder + refreshTimer, Data: timerText()},
		},
		// The way of a login can change, and only a person at the machine is sure to
		// come in without the network.
		Ways: []guard.Way{guard.Console},
		Notes: []string{
			"Only the traffic to the addresses of these hosts goes through the VPN: " + strings.Join(hostNames(c.destinations), ", "),
			"A host that is not in this list goes through it too if it has the same address as one of them",
			"While the VPN is down, this machine does not reach an address that has a route of the kit",
			"Traffic to these hosts can go out without the VPN after each start of the machine, until the kit has set the routes, at the earliest after 20 seconds. " +
				"A new address of a host has no route either until the kit finds it. See docs/vpn.md",
			"An undo leaves " + personFile + " with your sign-in. Remove it yourself when you no longer need it",
		},
	}
	for _, name := range []string{interfaceUnit, daemonUnit, refreshTimer} {
		w.Settings = append(w.Settings,
			managed.Setting{Provider: p.services, Key: platform.ServiceBootKey(name), Value: platform.ServiceOn, Label: name + " when the machine starts"},
			managed.Setting{Provider: p.services, Key: platform.ServiceRunningKey(name), Value: platform.ServiceRunning, Label: name + " now"})
	}
	if w.Blocked, err = p.blocked(ctx, c); err != nil {
		return managed.Want{}, err
	}
	return w, nil
}

func hostNames(all []Destination) []string {
	out := make([]string, 0, len(all))
	for _, d := range all {
		out = append(out, d.Name)
	}
	return out
}

func (p *part) blocked(ctx context.Context, c config) ([]string, error) {
	daemon, err := p.services.Look(ctx, daemonUnit)
	if err != nil {
		return nil, fmt.Errorf("vpn: %w", err)
	}
	_, tool, err := p.o.Host.File(swanctlTool)
	if err != nil {
		return nil, fmt.Errorf("look for strongSwan: %w", err)
	}
	// The part packages blocks the service before it installs it, and systemd knows a
	// blocked service without its program.
	if !daemon.Installed || !tool {
		return []string{"strongSwan is not installed. Apply the part packages with the VPN first"}, nil
	}
	var out []string
	for _, look := range []func() (string, error){
		p.otherConnections, func() (string, error) { return p.otherInterface(ctx) }, func() (string, error) { return p.signInProblem(c.profile) },
	} {
		why, err := look()
		if errors.Is(err, fs.ErrPermission) {
			return nil, managed.ErrNeedsAdministrator
		}
		if err != nil {
			return nil, err
		}
		if why != "" {
			out = append(out, why)
		}
	}
	return out, nil
}

// otherConnections looks for settings of strongSwan that are not from the kit. The kit
// restarts strongSwan, so it accepts only what it knows.
func (p *part) otherConnections() (string, error) {
	files, err := p.o.Host.Names(connectionFolder)
	if err != nil {
		return "", fmt.Errorf("look for other VPN connections: %w", err)
	}
	for _, name := range files {
		full := connectionFolder + "/" + name
		if strings.HasSuffix(name, ".conf") && full != connectionFile && full != personFile {
			return full + " is another VPN connection. The kit changes settings for all of strongSwan, so it does not work beside it", nil
		}
	}
	text, err := p.o.Host.Text(mainFile)
	if err != nil {
		return "", fmt.Errorf("look for other VPN connections: %w", err)
	}
	reads, number := false, 0
	for line := range strings.Lines(text) {
		number++
		line, _, _ = strings.Cut(line, "#")
		switch strings.Join(strings.Fields(line), " ") {
		case "":
		case "include conf.d/*.conf", "include " + connectionFolder + "/*.conf":
			reads = true
		default:
			return mainFile + " has a setting in line " + strconv.Itoa(number) + " that the kit does not know. It can be another VPN connection, and the kit does not work beside one", nil
		}
	}
	if !reads {
		return mainFile + " does not read " + connectionFolder + ". Add this line to it: include conf.d/*.conf", nil
	}
	return "", nil
}

// otherInterface looks for an interface with the name of the kit without the service of
// the kit. The service removes its own one when it ends, but that can fail.
func (p *part) otherInterface(ctx context.Context) (string, error) {
	there, err := routes{p.o.Host.Within(ctx)}.hasInterface(ctx)
	if err != nil || !there {
		return "", err
	}
	_, applied, err := p.unit.Remembered()
	if err != nil {
		return "", err //nolint:wrapcheck // managed names the part
	}
	service, err := p.services.Look(ctx, interfaceUnit)
	if err != nil {
		return "", fmt.Errorf("vpn: %w", err)
	}
	if applied && service.Running == platform.ServiceRunning {
		return "", nil
	}
	return "There is already a network interface " + Interface + ", left over from the kit or made by another program. Find out who uses it. The kit needs this name", nil
}

// signInProblem looks at the file of the person and at the folders above it. It does not
// look into the file. strongSwan reads it with the rights of root, so nobody else may
// change it.
func (p *part) signInProblem(profile string) (string, error) {
	for _, dir := range []string{"/", "/etc", "/etc/swanctl", connectionFolder} {
		info, err := os.Lstat(p.o.Host.Path(dir))
		if errors.Is(err, fs.ErrNotExist) {
			break // then the file is missing too
		}
		if err != nil {
			return "", fmt.Errorf("look at %s: %w", dir, err)
		}
		if !info.IsDir() {
			return dir + " is not a plain folder, so the kit cannot tell who can change your sign-in", nil
		}
		if !p.ofRoot(dir, info) || info.Mode().Perm()&0o022 != 0 {
			return "Others than root can change the folder " + dir + ", and with it your sign-in. Find out why, and then run: sudo chown root:root " + dir + " && sudo chmod go-w " + dir, nil
		}
	}
	info, err := os.Lstat(p.o.Host.Path(personFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return personFile + " is missing. " + personStep(profile), nil
	case err != nil:
		return "", fmt.Errorf("look for %s: %w", personFile, err)
	case !info.Mode().IsRegular():
		return personFile + " is not a plain file. Move it away, and start this preview again to see how to write one", nil
	case linksOf(info) != 1:
		return personFile + " has a second name on the disk (a hard link), so it could be read or changed there. Make it a file of its own: sudo cp -p " +
			personFile + " " + personFile + ".new && sudo mv " + personFile + ".new " + personFile, nil
	case !p.ofRoot(personFile, info) || info.Mode().Perm()&0o077 != 0:
		return personFile + " is not only for root, so others could read or change it. Run: " + ownStep +
			". This keeps what you wrote. Then check the lines, and change your password if somebody else uses this machine", nil
	}
	return "", nil
}

func (p *part) ofRoot(path string, info fs.FileInfo) bool {
	if p.o.Owner != nil {
		return p.o.Owner(path) == 0
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}

func linksOf(info fs.FileInfo) uint64 {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return uint64(st.Nlink) //nolint:unconvert // its type differs between the systems
}

// check reads what the job found.
func (p *part) check(ctx context.Context) ([]contract.CheckResult, error) {
	in, found, err := p.unit.Remembered()
	if err != nil || !found {
		return nil, err //nolint:wrapcheck // managed names the part
	}
	_, hosts, err := p.destinations(in)
	if err != nil {
		return nil, err
	}
	s, err := readStatus(p.o.Host)
	if err != nil {
		return nil, err
	}
	one, counts := tunnelCheck(s, hosts, p.o.Now())
	if !counts {
		return []contract.CheckResult{one}, nil
	}
	if one.OK {
		// A success counts only while the tunnel is there now (A42).
		switch _, up, err := (Job{Host: p.o.Host.Within(ctx)}).tunnel(ctx); {
		case ctx.Err() != nil:
			return nil, fmt.Errorf("ask strongSwan about the tunnel: %w", ctx.Err())
		case err != nil:
			one.OK, one.Detail = false, "cannot tell whether the VPN is connected now: "+err.Error()
			return []contract.CheckResult{one}, nil
		case !up:
			one.OK, one.Detail = false, "the VPN is not connected now, although it was"+lookedAt(s)+". The job tries again within 10 minutes. Look at it with: systemctl status "+refreshUnit
			return []contract.CheckResult{one}, nil
		}
	}
	when := lookedAt(s)
	list, err := readKept(p.o.Host)
	if errors.Is(err, fs.ErrPermission) {
		return nil, managed.ErrNeedsAdministrator
	}
	if err != nil {
		return nil, err
	}
	out := []contract.CheckResult{one}
	table := routes{p.o.Host.Within(ctx)}
	for _, d := range s.Destinations {
		all, lost := 0, 0
		for _, k := range list {
			if k.Name != d.Name {
				continue
			}
			if all++; !table.throughKit(ctx, k.To.Addr()) {
				lost++
			}
		}
		check := contract.CheckResult{Name: contract.CheckName("route to " + d.Name), Detail: d.Problem}
		switch {
		case lost > 0 || all < d.Routes:
			check.Detail = strconv.Itoa(max(lost, d.Routes-all)) + " of its " + strconv.Itoa(max(all, d.Routes)) + " addresses do not go through the VPN now. " +
				"The kit sets missing routes again within 10 minutes. If this stays, another program changes the routes"
		case all == 0 || d.Problem != "":
		case !s.Tunnel: // the packets stop at the interface
			check.Detail = "it is not reached, because the VPN was not connected" + when
		default:
			check.OK, check.Detail = true, "it goes through the VPN, which was connected"+when
		}
		out = append(out, check)
	}
	return out, nil
}

// lookedAt says when the job wrote s. The tunnel can end between two runs of the job.
// On one line, the public scan takes the call for a host name.
func lookedAt(s Status) string {
	return " when the job last looked, at " + s.Updated.
		Local().Format("2006-01-02 15:04")
}

// tunnelCheck is the check of the tunnel from the status s. hosts is the list of hosts
// that the last apply wrote. counts is false for a status that says nothing about
// these hosts: one that is too old, or one of another list, as when the job failed or
// was stopped before it wrote a new one.
func tunnelCheck(s Status, hosts []byte, now time.Time) (one contract.CheckResult, counts bool) {
	one = contract.CheckResult{Name: "vpn tunnel", OK: true, Detail: "the VPN was connected" + lookedAt(s)}
	switch age := now.Sub(s.Updated); {
	case s.Updated.IsZero() || age > statusAge || age < -statusAge:
		one.OK, one.Detail = false, "the job "+refreshUnit+" did not run lately. Look at it with: systemctl status "+refreshUnit
		return one, false
	case s.Started.IsZero() || s.Updated.Before(s.Started):
		one.OK, one.Detail = false, "the job "+refreshUnit+" started again and wrote no result after that, so wskit cannot tell whether the VPN works. "+
			"Look at it with: systemctl status "+refreshUnit
		return one, false
	case s.Problem != "":
		one.OK, one.Detail = false, s.Problem
	case s.For != listDigest(hosts):
		one.OK, one.Detail = false, "the job "+refreshUnit+" did not look at the hosts of the last apply yet, so wskit cannot say whether their traffic goes through the VPN. "+
			"Look at it with: systemctl status "+refreshUnit
		return one, false
	case !s.Tunnel:
		one.OK, one.Detail = false, ErrTunnel.Error()+". Check your lines in "+personFile
	}
	return one, true
}

// checkMac asks the system for the route to each host.
func (p *part) checkMac(ctx context.Context) ([]contract.CheckResult, error) {
	in, found, err := p.unit.Remembered()
	if err != nil || !found {
		return nil, err //nolint:wrapcheck // managed names the part
	}
	c, err := parseConfig(p.o.OS, in.Config)
	if err != nil {
		return nil, err
	}
	var out []contract.CheckResult
	for _, d := range c.destinations {
		check := contract.CheckResult{Name: contract.CheckName("route to " + d.Name)}
		check.OK, check.Detail = p.macRoute(ctx, d)
		out = append(out, check)
	}
	return out, nil
}

func (p *part) macRoute(ctx context.Context, d Destination) (ok bool, detail string) {
	found, err := lookUp(ctx, p.o.Resolver, d)
	if err != nil {
		return false, err.Error()
	}
	outside := 0
	for _, a := range found {
		family := "-inet"
		if a.Unmap().Is6() {
			family = "-inet6"
		}
		res, err := p.o.Host.Within(ctx).RunTool(ctx, routeTool, "-n", "get", family, a.Unmap().WithZone("").String())
		if err != nil {
			return false, "the system does not say which way it goes"
		}
		if res.ExitCode != 0 || !throughTunnel(res.Stdout) {
			outside++
		}
	}
	if outside > 0 {
		return false, strconv.Itoa(outside) + " of its " + strconv.Itoa(len(found)) + " addresses do not go through a tunnel. Connect the VPN in System Settings. If it is connected, its gateway does not send this host through it"
	}
	return true, "it goes through a tunnel"
}

// throughTunnel reads the answer of route. The names are those of the interfaces
// that macOS makes for a VPN.
func throughTunnel(answer string) bool {
	for line := range strings.Lines(answer) {
		name, ok := strings.CutPrefix(strings.TrimSpace(line), "interface: ")
		if !ok {
			continue
		}
		for _, kind := range []string{"ipsec", "ppp", "utun"} {
			if strings.HasPrefix(name, kind) {
				return true
			}
		}
	}
	return false
}
