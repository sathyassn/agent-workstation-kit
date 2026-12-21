package vpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
)

// Source resolves one destination to addresses. Whatever a source returns
// still goes through the unit's safety rules, cap and undo. A source's error
// text is never shown: the unit reports a *ResolveError instead.
type Source interface {
	Resolve(ctx context.Context, d Destination) ([]netip.Addr, error)
}

// Resolver is the part of the system resolver the built-in sources use.
// *net.Resolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
}

// DNSSource resolves each target host name.
type DNSSource struct{ Resolver Resolver }

// Resolve looks up every target and returns the union of addresses.
func (s DNSSource) Resolve(ctx context.Context, d Destination) ([]netip.Addr, error) {
	if s.Resolver == nil {
		return nil, noResolver(d)
	}
	var out []netip.Addr
	for _, host := range d.Targets {
		addrs, err := s.Resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, sanitiseLookup(ctx, d.Name, err)
		}
		out = append(out, addrs...)
	}
	return out, nil
}

// SRVSource resolves each target SRV owner name to hosts, then addresses.
type SRVSource struct{ Resolver Resolver }

// Resolve looks up every SRV record, then every host it names.
func (s SRVSource) Resolve(ctx context.Context, d Destination) ([]netip.Addr, error) {
	if s.Resolver == nil {
		return nil, noResolver(d)
	}
	var out []netip.Addr
	for _, name := range d.Targets {
		_, recs, err := s.Resolver.LookupSRV(ctx, "", "", name)
		if err != nil {
			return nil, sanitiseLookup(ctx, d.Name, err)
		}
		for _, rec := range recs {
			addrs, err := s.Resolver.LookupNetIP(ctx, "ip", rec.Target)
			if err != nil {
				return nil, sanitiseLookup(ctx, d.Name, err)
			}
			out = append(out, addrs...)
		}
	}
	return out, nil
}

func noResolver(d Destination) error {
	return fmt.Errorf("%w: destination %q has no resolver", ErrSourceUnavailable, d.Name)
}

// DefaultSources returns the built-in dns and srv sources over the system
// resolver. cloud-cluster is not among them: its ClusterSource needs a
// lister that runs the cloud CLI as a named user's login, which the caller
// wires (for GKE, ClusterSource{Lister: GKELister{...}}).
func DefaultSources() map[Kind]Source {
	r := net.DefaultResolver
	return map[Kind]Source{KindDNS: DNSSource{Resolver: r}, KindSRV: SRVSource{Resolver: r}}
}

// sanitiseLookup drops the resolver's text, which can name the resolver's
// address, and keeps only a context error.
func sanitiseLookup(ctx context.Context, dest string, err error) error {
	re := &ResolveError{Destination: dest}
	switch {
	case ctx.Err() != nil:
		re.cause = ctx.Err()
	case errors.Is(err, context.Canceled):
		re.cause = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		re.cause = context.DeadlineExceeded
	}
	return re
}

// resolveAll resolves every destination and applies the safety rules. It
// returns each destination's sorted host prefixes, keyed by name.
func resolveAll(ctx context.Context, sources map[Kind]Source, dests []Destination, prot Protected) (map[string][]netip.Prefix, error) {
	out := make(map[string][]netip.Prefix, len(dests))
	for _, d := range dests {
		src, ok := sources[d.Kind]
		if !ok || src == nil {
			return nil, sourceUnavailable(d)
		}
		addrs, err := src.Resolve(ctx, d)
		if err != nil {
			var re *ResolveError
			if errors.As(err, &re) {
				return nil, re
			}
			var missing *ClusterMissingError
			if errors.As(err, &missing) {
				return nil, missing
			}
			if errors.Is(err, ErrSourceUnavailable) {
				return nil, fmt.Errorf("%w: destination %q", ErrSourceUnavailable, d.Name)
			}
			return nil, sanitiseLookup(ctx, d.Name, err)
		}
		if len(addrs) == 0 {
			return nil, &ResolveError{Destination: d.Name, Empty: true}
		}
		prefixes := make([]netip.Prefix, 0, len(addrs))
		for _, a := range addrs {
			p, err := checkRoute(d.Name, a, prot)
			if err != nil {
				return nil, err
			}
			prefixes = append(prefixes, p)
		}
		out[d.Name] = sortPrefixes(prefixes)
	}
	return out, nil
}

func sortPrefixes(ps []netip.Prefix) []netip.Prefix {
	out := slices.Clone(ps)
	slices.SortFunc(out, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		return a.Bits() - b.Bits()
	})
	return slices.Compact(out)
}
