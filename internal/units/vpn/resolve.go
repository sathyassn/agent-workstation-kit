package vpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
)

// Reason says why an address was refused. It never holds the address.
type Reason string

// Reasons.
const (
	ReasonUnspecified    Reason = "it is the empty address"
	ReasonLoopback       Reason = "it is this machine"
	ReasonPrivate        Reason = "it is in a private network"
	ReasonLinkLocal      Reason = "it is only for one cable or radio network"
	ReasonSharedAddress  Reason = "it is in the range of the private network between your machines"
	ReasonMulticast      Reason = "it is for a group of machines"
	ReasonReserved       Reason = "it is in a reserved range"
	ReasonDocumentation  Reason = "it is only for examples"
	ReasonNotGlobal      Reason = "it is not a public address"
	ReasonZoned          Reason = "it belongs to one network interface"
	ReasonLocalRoute     Reason = "this machine already has a route for it"
	ReasonDefaultGateway Reason = "it is the way to the internet or the VPN gateway itself"
)

var (
	// ErrRefusedAddress reports an address that must not go through the VPN.
	ErrRefusedAddress = errors.New("the address must not go through the VPN")
	// ErrResolve reports a name without an address.
	ErrResolve = errors.New("the name has no address now")
)

// RefusedError names the destination and the reason, never the address.
type RefusedError struct {
	Destination string
	Reason      Reason
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("%s: an address of it must not go through the VPN, because %s", e.Destination, e.Reason)
}

// Unwrap returns ErrRefusedAddress.
func (*RefusedError) Unwrap() error { return ErrRefusedAddress }

// Resolver looks up names. *net.Resolver is one.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
}

// lookUp returns the addresses of d. The text of the resolver is dropped, because it
// names the server that it asked.
func lookUp(ctx context.Context, r Resolver, d Destination) ([]netip.Addr, error) {
	failed := func() error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrResolve, d.Name, err)
		}
		return fmt.Errorf("%w: %s", ErrResolve, d.Name)
	}
	hosts := []string{d.Name}
	if d.SRV {
		_, records, err := r.LookupSRV(ctx, "", "", d.Name)
		if err != nil {
			return nil, failed()
		}
		hosts = nil
		for _, record := range records {
			hosts = append(hosts, record.Target)
		}
	}
	var out []netip.Addr
	for _, host := range hosts {
		found, err := r.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, failed()
		}
		out = append(out, found...)
	}
	if len(out) == 0 {
		return nil, failed()
	}
	return out, nil
}

func sortPrefixes(all []netip.Prefix) []netip.Prefix {
	out := slices.Clone(all)
	slices.SortFunc(out, func(a, b netip.Prefix) int {
		if n := a.Addr().Compare(b.Addr()); n != 0 {
			return n
		}
		return a.Bits() - b.Bits()
	})
	return slices.Compact(out)
}
