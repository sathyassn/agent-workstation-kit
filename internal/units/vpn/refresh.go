package vpn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	// RefreshCommand is the command of wskit that the job of the system calls.
	RefreshCommand = "vpn-refresh"

	swanctlTool = "/usr/sbin/swanctl"
	// tunnelUp is the word of swanctl for a tunnel that carries traffic.
	tunnelUp = "INSTALLED"
	// initiateSeconds is how long the job waits for the gateway.
	initiateSeconds = "20"

	statusFile = "/run/wskit-vpn/status.json"
	// statusAge is how long a status counts. The job runs more often than that.
	statusAge = 25 * time.Minute

	folderMode fs.FileMode = 0o755
	statusMode fs.FileMode = 0o644
)

var (
	// ErrNoGateway reports a connection without a gateway, because the file of the
	// person is not there or has none.
	ErrNoGateway = errors.New("the VPN connection has no gateway")
	// ErrTunnel reports a gateway that did not take the connection.
	ErrTunnel = errors.New("the VPN gateway did not take the connection")
	// ErrPeer reports an open connection whose gateway cannot be read. A route could
	// then lead the tunnel into itself.
	ErrPeer = errors.New("strongSwan does not say which gateway the VPN is connected to, so no route changed")
)

// Status is what the job found. It holds names and counts, so everybody may read it.
type Status struct {
	// Started is when the job last began. It writes that first, so a run that ends
	// without its result leaves Updated before Started.
	Started      time.Time           `json:"started,omitzero"`
	Updated      time.Time           `json:"updated"`
	Tunnel       bool                `json:"tunnel"`
	Problem      string              `json:"problem,omitempty"`
	Destinations []DestinationStatus `json:"destinations"`
	// For is the digest of the list of hosts that the job read, or empty when it read
	// none. The check compares it with the list of the last apply, so the status of an
	// earlier list never counts for a host that was added later.
	For string `json:"for,omitempty"`
}

// listDigest is the digest of the file with the list of hosts.
func listDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// DestinationStatus is one name behind the VPN.
type DestinationStatus struct {
	Name    string `json:"name"`
	Routes  int    `json:"routes"`
	Problem string `json:"problem,omitempty"`
}

// Job brings the tunnel up and sets the routes. The system calls it every few
// minutes, because the addresses behind a name change.
type Job struct {
	// Host is the machine. Its zero value is this one.
	Host platform.HostReader
	// Resolver is that of the system when nil, and Now is time.Now.
	Resolver Resolver
	Now      func() time.Time
}

// Refresh does the work once. In doubt it changes no route: without the address of
// the gateway a route could lead the tunnel into itself, and a name that has no
// address for a moment keeps the routes that it had.
func (j Job) Refresh(ctx context.Context) error {
	if j.Resolver == nil {
		j.Resolver = net.DefaultResolver
	}
	if j.Now == nil {
		j.Now = time.Now
	}
	// The start comes first, so a run that is stopped before its end does not leave
	// an earlier result that counts (A42).
	started := j.Now().UTC()
	before, err := readStatus(j.Host)
	if err != nil {
		before = Status{Destinations: []DestinationStatus{}}
	}
	before.Started = started
	if err := writeRun(j.Host, statusFile, before, statusMode); err != nil {
		return err
	}
	s, routesErr := j.look(ctx)
	var tunnelErr error
	if !s.Tunnel && !errors.Is(routesErr, ErrNoGateway) && !errors.Is(routesErr, ErrPeer) {
		if tunnelErr = j.initiate(ctx); tunnelErr == nil {
			// strongSwan looked the gateway up itself, and may have found another
			// address than this job.
			s, routesErr = j.look(ctx)
			if !s.Tunnel {
				tunnelErr = fmt.Errorf("%w: the tunnel disappeared before verification", ErrTunnel)
				if s.Problem == "" {
					s.Problem = oneLine(tunnelErr)
				}
			}
		}
	}
	// Each look makes a new status, so the start is set once, on the last one.
	s.Started, s.Updated = started, j.Now().UTC()
	return errors.Join(routesErr, tunnelErr, writeRun(j.Host, statusFile, s, statusMode))
}

// look sets the routes for the tunnel that is there now.
func (j Job) look(ctx context.Context) (Status, error) {
	s := Status{Destinations: []DestinationStatus{}}
	peers, up, err := j.tunnel(ctx)
	if s.Tunnel = up; err == nil {
		err = j.refreshRoutes(ctx, &s, peers)
	}
	if err != nil && len(s.Destinations) == 0 {
		s.Problem = oneLine(err)
	}
	return s, err
}

// oneLine joins the different lines of err.
func oneLine(err error) string {
	var out []string
	for line := range strings.Lines(err.Error()) {
		if line = strings.TrimSpace(line); !slices.Contains(out, line) {
			out = append(out, line)
		}
	}
	return strings.Join(out, "; ")
}

func (j Job) refreshRoutes(ctx context.Context, s *Status, peers []netip.Prefix) error {
	text, err := j.Host.Text(destinationsFile)
	if err != nil {
		return fmt.Errorf("read the hosts behind the VPN: %w", err)
	}
	all, err := decodeDestinations(text)
	if err != nil {
		return err
	}
	s.For = listDigest([]byte(text))
	table := routes{j.Host}
	own, others, err := table.look(ctx)
	if err != nil {
		return err
	}
	gateways, err := j.gateways(ctx)
	if err != nil {
		return err
	}
	// The name of the gateway can have another address by now than the tunnel that is
	// up, and a route to either would lead the tunnel into itself.
	others.Gateways = slices.Concat(others.Gateways, gateways, peers)
	now := j.Now().UTC()
	list, err := readKept(j.Host)
	if err != nil {
		return err
	}
	list = withOwn(list, own, now)
	var errs []error
	for _, d := range all {
		found, problems := j.allowed(ctx, d, others)
		one := DestinationStatus{Name: d.Name, Routes: len(found)}
		err := errors.Join(problems...)
		if err != nil {
			one.Problem = problems[0].Error()
			errs = append(errs, err)
		}
		list = seen(list, d.Name, found, !errors.Is(err, ErrResolve), now)
		s.Destinations = append(s.Destinations, one)
	}
	list, err = j.place(ctx, table, own, list, all, others, now)
	if err = errors.Join(err, writeRun(j.Host, routesFile, list, rootOnly)); err != nil {
		s.Problem = oneLine(err)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// allowed returns the addresses of d that may go through the VPN.
func (j Job) allowed(ctx context.Context, d Destination, others Protected) (out []netip.Prefix, problems []error) {
	found, err := lookUp(ctx, j.Resolver, d)
	if err != nil {
		return nil, []error{err}
	}
	for _, a := range found {
		p, err := checkRoute(d.Name, a, others)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		out = append(out, p)
	}
	return sortPrefixes(out), problems
}

// gateways are the addresses of the VPN gateway, as strongSwan has loaded it from
// the file of the person.
func (j Job) gateways(ctx context.Context) ([]netip.Prefix, error) {
	res, err := j.Host.RunTool(ctx, swanctlTool, "--list-conns")
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("%w: strongSwan does not answer", ErrNoGateway)
	}
	var out []netip.Prefix
	for _, name := range remoteEnds(res.Stdout) {
		if a, err := netip.ParseAddr(name); err == nil {
			out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
			continue
		}
		found, err := j.Resolver.LookupNetIP(ctx, "ip", name)
		if err != nil {
			return nil, fmt.Errorf("%w: its name has no address now", ErrNoGateway)
		}
		for _, a := range found {
			out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
		}
	}
	if len(out) == 0 {
		return nil, ErrNoGateway
	}
	return out, nil
}

// remoteEnds reads the gateway of the connection of the kit from the list of
// swanctl. The first line of a connection is not indented, and the ends of its
// tunnels are indented more than its own.
func remoteEnds(list string) []string {
	inside := false
	for line := range strings.Lines(list) {
		if !strings.HasPrefix(line, " ") {
			inside = strings.HasPrefix(line, Interface+":")
			continue
		}
		value, ok := strings.CutPrefix(line, "  remote:")
		if !inside || !ok {
			continue
		}
		ends := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' })
		return slices.DeleteFunc(ends, func(end string) bool { return strings.HasPrefix(end, "%") })
	}
	return nil
}

// tunnel reads where the connections that are open now lead to, and whether one
// carries traffic.
func (j Job) tunnel(ctx context.Context) (peers []netip.Prefix, up bool, err error) {
	res, err := j.Host.RunTool(ctx, swanctlTool, "--list-sas", "--ike", Interface)
	if err != nil || res.ExitCode != 0 {
		return nil, false, ErrPeer
	}
	peers, err = peerEnds(res.Stdout)
	return peers, strings.Contains(res.Stdout, tunnelUp), err
}

// peerEnds reads the address of the gateway of each open connection. Its first line is
// not indented, and a later one is: remote 'NAME' @ ADDRESS[PORT].
func peerEnds(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	open := 0
	for line := range strings.Lines(list) {
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, " ") {
			open++
			continue
		}
		at := strings.LastIndex(line, " @ ")
		if !strings.HasPrefix(line, "  remote ") || at < 0 {
			continue
		}
		text, _, _ := strings.Cut(strings.TrimSpace(line[at+len(" @ "):]), "[")
		if a, err := netip.ParseAddr(text); err == nil {
			a = a.Unmap().WithZone("")
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	if len(out) != open || (open == 0 && strings.Contains(list, tunnelUp)) {
		return nil, ErrPeer
	}
	return out, nil
}

// initiate starts the tunnel. One try for each call, so a wrong password does not lock
// the account at the gateway.
func (j Job) initiate(ctx context.Context) error {
	// What it writes names the gateway, so it is not shown.
	res, err := j.Host.RunTool(ctx, swanctlTool, "--initiate", "--child", Interface, "--timeout", initiateSeconds)
	if err != nil || res.ExitCode != 0 {
		return ErrTunnel
	}
	return nil
}

func readStatus(host platform.HostReader) (Status, error) {
	var s Status
	text, err := host.Text(statusFile)
	if err != nil {
		return s, fmt.Errorf("read the status of the VPN: %w", err)
	}
	if text == "" {
		return s, nil
	}
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		return s, fmt.Errorf("read the status of the VPN: %w", err)
	}
	return s, nil
}
