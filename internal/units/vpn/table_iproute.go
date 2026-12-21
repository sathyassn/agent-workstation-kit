package vpn

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Linux route table through ip(8). The kit tags its routes with its own
// routing protocol number, so it lists and removes only its own routes.
const (
	defaultIPBin = "/usr/sbin/ip"
	// RouteProtocol is the rtnetlink protocol number the kit's routes carry.
	// It is unassigned in iproute2's rt_protos list.
	RouteProtocol = "214"
	ipEnvPath     = "PATH=/usr/sbin:/usr/bin:/sbin:/bin"
	ipEnvLocale   = "LANG=C"
	ipNoDevice    = "Cannot find device"
	ipDefaultDst  = "default"
	familyV4      = "-4"
	familyV6      = "-6"
)

// IPRouteTable is the Linux RouteTable.
type IPRouteTable struct {
	Runner    platform.CommandRunner
	Bin       string
	Interface string
}

var _ RouteTable = (*IPRouteTable)(nil)

// NewIPRouteTable returns the Linux table for iface after checking that ip
// is a trusted root-owned binary.
func NewIPRouteTable(iface string) (*IPRouteTable, error) {
	if err := ValidateInterface(iface); err != nil {
		return nil, err
	}
	if err := platform.CheckTrustedBinary(defaultIPBin); err != nil {
		return nil, fmt.Errorf("vpn linux route table: %w", err)
	}
	return &IPRouteTable{Runner: platform.OSCommandRunner{}, Bin: defaultIPBin, Interface: iface}, nil
}

func (t *IPRouteTable) bin() string {
	if t.Bin != "" {
		return t.Bin
	}
	return defaultIPBin
}

func (t *IPRouteTable) run(ctx context.Context, argv ...string) (platform.ExecResult, error) {
	r := platform.CommandRunnerFromContext(ctx)
	if r == nil {
		r = t.Runner
	}
	if r == nil {
		r = platform.OSCommandRunner{}
	}
	res, err := r.Run(ctx, platform.ExecSpec{
		Argv: append([]string{t.bin()}, argv...),
		Env:  []string{ipEnvPath, ipEnvLocale},
	})
	if err != nil {
		// The argv is not quoted: it can hold an address.
		return res, fmt.Errorf("%w: ip route: %w", ErrRouteTable, err)
	}
	return res, nil
}

func family(p netip.Prefix) string {
	if p.Addr().Is4() {
		return familyV4
	}
	return familyV6
}

type ipRoute struct {
	Dst      string `json:"dst"`
	Gateway  string `json:"gateway"`
	Dev      string `json:"dev"`
	Protocol string `json:"protocol"`
}

func (t *IPRouteTable) list(ctx context.Context, args ...string) ([]ipRoute, error) {
	var all []ipRoute
	for _, fam := range []string{familyV4, familyV6} {
		argv := append([]string{"-j", fam, "route", "show"}, args...)
		res, err := t.run(ctx, argv...)
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			if strings.Contains(res.Stderr, ipNoDevice) {
				return nil, nil
			}
			// stderr is not quoted: it can name an address.
			return nil, fmt.Errorf("%w: ip route show exited %d", ErrRouteTable, res.ExitCode)
		}
		out := strings.TrimSpace(res.Stdout)
		if out == "" {
			continue
		}
		var routes []ipRoute
		if err := json.Unmarshal([]byte(out), &routes); err != nil {
			return nil, fmt.Errorf("%w: ip route show output is not JSON", ErrRouteTable)
		}
		all = append(all, routes...)
	}
	return all, nil
}

// parseRouteDst parses an ip(8) destination: a prefix or a bare address.
func parseRouteDst(s string) (netip.Prefix, error) {
	if i := strings.IndexByte(s, '%'); i >= 0 {
		rest := ""
		if j := strings.IndexByte(s[i:], '/'); j >= 0 {
			rest = s[i+j:]
		}
		s = s[:i] + rest
	}
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%w: unparsed route destination", ErrRouteTable)
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%w: unparsed route destination", ErrRouteTable)
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// Managed lists the kit-tagged routes on the tunnel interface. A missing
// interface has no routes.
func (t *IPRouteTable) Managed(ctx context.Context) ([]netip.Prefix, error) {
	routes, err := t.list(ctx, "dev", t.Interface, "proto", RouteProtocol)
	if err != nil {
		return nil, err
	}
	out := make([]netip.Prefix, 0, len(routes))
	for _, r := range routes {
		p, err := parseRouteDst(r.Dst)
		if err != nil {
			return nil, err
		}
		if p.IsSingleIP() {
			out = append(out, p)
		}
	}
	return sortPrefixes(out), nil
}

// Add installs a host route on the tunnel interface with the kit's tag.
func (t *IPRouteTable) Add(ctx context.Context, p netip.Prefix) error {
	return t.change(ctx, "replace", p)
}

// Delete removes one kit-tagged host route.
func (t *IPRouteTable) Delete(ctx context.Context, p netip.Prefix) error {
	return t.change(ctx, "del", p)
}

func (t *IPRouteTable) change(ctx context.Context, verb string, p netip.Prefix) error {
	if !p.IsSingleIP() {
		return fmt.Errorf("%w: only host routes are managed", ErrRouteTable)
	}
	res, err := t.run(ctx, family(p), "route", verb, p.String(), "dev", t.Interface, "proto", RouteProtocol)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: ip route %s exited %d", ErrRouteTable, verb, res.ExitCode)
	}
	return nil
}

// Protected lists every route in every table except the unit's own
// (kit-tagged on the tunnel interface), plus the default routes' gateways.
// Other routes on the tunnel interface stay protected. A zero-length prefix
// is a default route.
func (t *IPRouteTable) Protected(ctx context.Context) (Protected, error) {
	routes, err := t.list(ctx, "table", "all")
	if err != nil {
		return Protected{}, err
	}
	var prot Protected
	for _, r := range routes {
		if r.Dev == t.Interface && r.Protocol == RouteProtocol {
			continue
		}
		var p netip.Prefix
		if r.Dst != ipDefaultDst {
			if p, err = parseRouteDst(r.Dst); err != nil {
				return Protected{}, err
			}
		}
		if r.Dst == ipDefaultDst || p.Bits() == 0 {
			if r.Gateway != "" {
				g, err := parseRouteDst(r.Gateway)
				if err != nil {
					return Protected{}, err
				}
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
