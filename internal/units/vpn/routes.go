package vpn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	// Interface is the tunnel interface of the kit on Ubuntu.
	Interface = "wskit-vpn"
	// routeProtocol marks the routes of the kit. No program of Ubuntu uses it.
	routeProtocol = "214"

	ipTool       = "/usr/bin/ip"
	routeDefault = "default"
)

// ErrRoutes reports a list of routes that cannot be read, or a route that cannot be
// changed. The text of the tool is dropped, because it names addresses.
var ErrRoutes = errors.New("the routes of the machine cannot be read or changed")

// routes are those of Ubuntu, through ip.
type routes struct{ host platform.HostReader }

func (r routes) run(ctx context.Context, args ...string) (string, error) {
	res, err := r.host.RunTool(ctx, append([]string{ipTool}, args...)...)
	switch {
	case ctx.Err() != nil:
		return "", fmt.Errorf("%w: %w", ErrRoutes, ctx.Err())
	case err != nil:
		return "", fmt.Errorf("%w: %s did not run", ErrRoutes, ipTool)
	case res.ExitCode != 0:
		return "", fmt.Errorf("%w: %s ended with %d", ErrRoutes, ipTool, res.ExitCode)
	}
	return res.Stdout, nil
}

type nextHop struct {
	Gateway string `json:"gateway"`
}

type route struct {
	nextHop

	Dst      string    `json:"dst"`
	Dev      string    `json:"dev"`
	Protocol string    `json:"protocol"`
	NextHops []nextHop `json:"nexthops"`
	// Via is the next hop of a route whose gateway has the other kind of address.
	Via struct {
		Host string `json:"host"`
	} `json:"via"`
}

func (r route) own() bool { return r.Dev == Interface && r.Protocol == routeProtocol }

func (r routes) list(ctx context.Context) ([]route, error) {
	var all []route
	for _, family := range []string{"-4", "-6"} {
		out, err := r.run(ctx, "-json", family, "route", "show", "table", "all")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(out) == "" {
			continue
		}
		var found []route
		if err := json.Unmarshal([]byte(out), &found); err != nil {
			return nil, fmt.Errorf("%w: %s wrote no list", ErrRoutes, ipTool)
		}
		all = append(all, found...)
	}
	return all, nil
}

// parseEnd reads an address or a network, without the interface that can follow a %.
func parseEnd(text string) (netip.Prefix, error) {
	addr, bits, network := strings.Cut(text, "/")
	addr, _, _ = strings.Cut(addr, "%")
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%w: a route has no address", ErrRoutes)
	}
	if !network {
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(a.String() + "/" + bits)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%w: a route has no network", ErrRoutes)
	}
	return p.Masked(), nil
}

// look returns the routes of the kit, and what no route of the kit may overlap.
func (r routes) look(ctx context.Context) (own []netip.Prefix, others Protected, err error) {
	all, err := r.list(ctx)
	if err != nil {
		return nil, Protected{}, err
	}
	for _, one := range all {
		var to netip.Prefix // of no size for the default route
		if one.Dst != routeDefault {
			if to, err = parseEnd(one.Dst); err != nil {
				return nil, Protected{}, err
			}
		}
		switch {
		case one.own():
			own = append(own, to)
		case one.Dst != routeDefault && to.Bits() > 0:
			others.Routes = append(others.Routes, to)
		default:
			for _, hop := range append([]nextHop{one.nextHop, {one.Via.Host}}, one.NextHops...) {
				if hop.Gateway == "" {
					continue
				}
				gateway, err := parseEnd(hop.Gateway)
				if err != nil {
					return nil, Protected{}, err
				}
				others.Gateways = append(others.Gateways, gateway)
			}
		}
	}
	return sortPrefixes(own), others, nil
}

// change adds or removes one route of the kit.
func (r routes) change(ctx context.Context, verb string, to netip.Prefix) error {
	family := "-4"
	if to.Addr().Is6() {
		family = "-6"
	}
	res, err := r.host.RunTool(ctx, ipTool, family, "route", verb, to.String(), "dev", Interface, "proto", routeProtocol)
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("%w: %w", ErrRoutes, ctx.Err())
	case err != nil:
		return fmt.Errorf("%w: %s did not run", ErrRoutes, ipTool)
	case res.ExitCode != 0:
		if verb == "add" && strings.Contains(strings.ToLower(res.Stderr), "file exists") {
			return fmt.Errorf("%w: another route already exists for a destination", ErrRoutes)
		}
		return fmt.Errorf("%w: %s ended with %d", ErrRoutes, ipTool, res.ExitCode)
	}
	return nil
}

// throughKit reports whether the system sends traffic for a into the interface of the
// kit. It asks for the way itself, because another rule can count before a route.
func (r routes) throughKit(ctx context.Context, a netip.Addr) bool {
	out, err := r.run(ctx, "-json", "route", "get", a.String())
	var way []route
	return err == nil && json.Unmarshal([]byte(out), &way) == nil && len(way) == 1 && way[0].Dev == Interface
}

// hasInterface reports whether an interface with the name of the kit is there.
func (r routes) hasInterface(ctx context.Context) (bool, error) {
	out, err := r.run(ctx, "-json", "link", "show")
	if err != nil {
		return false, err
	}
	var all []struct {
		Name string `json:"ifname"`
	}
	if json.Unmarshal([]byte(out), &all) != nil || len(all) == 0 { // each machine has one for itself
		return false, fmt.Errorf("%w: %s wrote no list of the interfaces", ErrRoutes, ipTool)
	}
	for _, one := range all {
		if one.Name == Interface {
			return true, nil
		}
	}
	return false, nil
}
