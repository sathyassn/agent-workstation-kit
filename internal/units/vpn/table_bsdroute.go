package vpn

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// macOS route table through route(8) and netstat(1). The tunnel interface
// is the kit's own, so every static host route on it is managed.
const (
	defaultRouteBin   = "/sbin/route"
	defaultNetstatBin = "/usr/sbin/netstat"
	bsdFlagStatic     = "S"
	bsdFlagHost       = "H"
	bsdInet           = "-inet"
	bsdInet6          = "-inet6"
)

// BSDRouteTable is the macOS RouteTable.
type BSDRouteTable struct {
	Runner     platform.CommandRunner
	RouteBin   string
	NetstatBin string
	Interface  string
}

var _ RouteTable = (*BSDRouteTable)(nil)

// NewBSDRouteTable returns the macOS table for iface after checking that
// route and netstat are trusted root-owned binaries.
func NewBSDRouteTable(iface string) (*BSDRouteTable, error) {
	if err := ValidateInterface(iface); err != nil {
		return nil, err
	}
	for _, bin := range []string{defaultRouteBin, defaultNetstatBin} {
		if err := platform.CheckTrustedBinary(bin); err != nil {
			return nil, fmt.Errorf("vpn macos route table: %w", err)
		}
	}
	return &BSDRouteTable{
		Runner: platform.OSCommandRunner{}, RouteBin: defaultRouteBin,
		NetstatBin: defaultNetstatBin, Interface: iface,
	}, nil
}

func orDefault(v, def string) string {
	if v != "" {
		return v
	}
	return def
}

func (t *BSDRouteTable) run(ctx context.Context, argv []string) (platform.ExecResult, error) {
	r := platform.CommandRunnerFromContext(ctx)
	if r == nil {
		r = t.Runner
	}
	if r == nil {
		r = platform.OSCommandRunner{}
	}
	res, err := r.Run(ctx, platform.ExecSpec{Argv: argv, Env: []string{ipEnvPath, ipEnvLocale}})
	if err != nil {
		return res, fmt.Errorf("%w: %s: %w", ErrRouteTable, argv[0], err)
	}
	return res, nil
}

type bsdRoute struct {
	Dst     string
	Gateway string
	Flags   string
	Netif   string
}

// table reads netstat -rn for both families.
func (t *BSDRouteTable) table(ctx context.Context) ([]bsdRoute, error) {
	var all []bsdRoute
	for _, fam := range []string{"inet", "inet6"} {
		res, err := t.run(ctx, []string{orDefault(t.NetstatBin, defaultNetstatBin), "-rn", "-f", fam})
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("%w: netstat exited %d", ErrRouteTable, res.ExitCode)
		}
		all = append(all, parseNetstat(res.Stdout)...)
	}
	return all, nil
}

// parseNetstat reads the route lines of netstat -rn: Destination, Gateway,
// Flags, Netif and an optional Expire column. Headers are skipped.
func parseNetstat(out string) []bsdRoute {
	var routes []bsdRoute
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		// Section headers ("Internet:", "Internet6:") have one field and
		// the title two, so the length check skips them; a destination may
		// itself end in ':' (an IPv6 address such as one ending in "::").
		if len(f) < 4 || f[0] == "Destination" {
			continue
		}
		routes = append(routes, bsdRoute{Dst: f[0], Gateway: f[1], Flags: f[2], Netif: f[3]})
	}
	return routes
}

// parseBSDDst parses a netstat destination, including the IPv4 shorthand
// that drops trailing zero octets, such as "10/8" for a /8 or "127" for
// the loopback network.
func parseBSDDst(s string) (netip.Prefix, error) {
	if strings.Contains(s, ":") {
		return parseRouteDst(s)
	}
	addr, bitsStr, hasBits := strings.Cut(s, "/")
	octets := strings.Split(addr, ".")
	if len(octets) == 0 || len(octets) > 4 {
		return netip.Prefix{}, fmt.Errorf("%w: unparsed route destination", ErrRouteTable)
	}
	var b [4]byte
	for i, o := range octets {
		n, err := strconv.ParseUint(o, 10, 8)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%w: unparsed route destination", ErrRouteTable)
		}
		b[i] = byte(n)
	}
	bits := 8 * len(octets)
	if hasBits {
		n, err := strconv.Atoi(bitsStr)
		if err != nil || n < 0 || n > 32 {
			return netip.Prefix{}, fmt.Errorf("%w: unparsed route destination", ErrRouteTable)
		}
		bits = n
	}
	return netip.PrefixFrom(netip.AddrFrom4(b), bits).Masked(), nil
}

// Managed lists the static host routes on the tunnel interface.
func (t *BSDRouteTable) Managed(ctx context.Context) ([]netip.Prefix, error) {
	routes, err := t.table(ctx)
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, r := range routes {
		p, ok, err := t.managed(r)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, p)
		}
	}
	return sortPrefixes(out), nil
}

// managed reports whether r is one of the unit's routes: a static host route
// on the tunnel interface.
func (t *BSDRouteTable) managed(r bsdRoute) (netip.Prefix, bool, error) {
	if r.Netif != t.Interface || !strings.Contains(r.Flags, bsdFlagStatic) || r.Dst == ipDefaultDst {
		return netip.Prefix{}, false, nil
	}
	p, err := parseBSDDst(r.Dst)
	if err != nil {
		return netip.Prefix{}, false, err
	}
	host := p.IsSingleIP() && (strings.Contains(r.Flags, bsdFlagHost) || !strings.Contains(r.Dst, "/"))
	return p, host, nil
}

func bsdFamily(p netip.Prefix) string {
	if p.Addr().Is4() {
		return bsdInet
	}
	return bsdInet6
}

// Add installs a static host route on the tunnel interface.
func (t *BSDRouteTable) Add(ctx context.Context, p netip.Prefix) error {
	return t.change(ctx, "add", p)
}

// Delete removes one static host route from the tunnel interface.
func (t *BSDRouteTable) Delete(ctx context.Context, p netip.Prefix) error {
	return t.change(ctx, "delete", p)
}

func (t *BSDRouteTable) change(ctx context.Context, verb string, p netip.Prefix) error {
	if !p.IsSingleIP() {
		return fmt.Errorf("%w: only host routes are managed", ErrRouteTable)
	}
	argv := []string{
		orDefault(t.RouteBin, defaultRouteBin), "-n", verb, bsdFamily(p),
		"-host", p.Addr().String(), "-interface", t.Interface,
	}
	res, err := t.run(ctx, argv)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: route %s exited %d", ErrRouteTable, verb, res.ExitCode)
	}
	return nil
}

// Protected lists every route except the unit's own, plus the default
// routes' gateways when they are addresses. Other routes on the tunnel
// interface stay protected. A zero-length prefix is a default route.
func (t *BSDRouteTable) Protected(ctx context.Context) (Protected, error) {
	routes, err := t.table(ctx)
	if err != nil {
		return Protected{}, err
	}
	var prot Protected
	for _, r := range routes {
		if _, own, err := t.managed(r); err != nil {
			return Protected{}, err
		} else if own {
			continue
		}
		var p netip.Prefix
		if r.Dst != ipDefaultDst {
			if p, err = parseBSDDst(r.Dst); err != nil {
				return Protected{}, err
			}
		}
		if r.Dst == ipDefaultDst || p.Bits() == 0 {
			if g, err := parseRouteDst(r.Gateway); err == nil {
				prot.Gateways = append(prot.Gateways, g)
			}
			continue
		}
		prot.Routes = append(prot.Routes, p)
	}
	prot.Routes = sortPrefixes(prot.Routes)
	prot.Gateways = sortPrefixes(prot.Gateways)
	return prot, nil
}
