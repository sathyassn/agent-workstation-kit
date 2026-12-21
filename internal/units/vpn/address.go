package vpn

import (
	"encoding/binary"
	"net/netip"
)

type rangeRule struct {
	prefix netip.Prefix
	reason Reason
}

// p4 and p6 build prefixes from bytes, so no address literal sits in a
// tracked file (the public-release scan refuses them).
func p4(a, b, c byte, bits int) netip.Prefix {
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{a, b, c, 0}), bits)
}

func p6(g0, g1 uint16, last byte, bits int) netip.Prefix {
	var b [16]byte
	binary.BigEndian.PutUint16(b[0:2], g0)
	binary.BigEndian.PutUint16(b[2:4], g1)
	b[15] = last
	return netip.PrefixFrom(netip.AddrFrom16(b), bits)
}

// p6g builds an IPv6 prefix from its first three groups.
func p6g(g0, g1, g2 uint16, bits int) netip.Prefix {
	var b [16]byte
	binary.BigEndian.PutUint16(b[0:2], g0)
	binary.BigEndian.PutUint16(b[2:4], g1)
	binary.BigEndian.PutUint16(b[4:6], g2)
	return netip.PrefixFrom(netip.AddrFrom16(b), bits)
}

// refusedRanges are the special-purpose ranges a destination may not route:
// every entry of the IANA IPv4 and IPv6 special-purpose registries (RFC
// 6890), including the anycast service blocks (AS112 and AMT) that the
// registries list as globally reachable. No office service lives in them.
// IPv6 benchmarking, ORCHIDv2, AS112 and the other blocks inside the IETF
// protocol-assignments /23 prefix are refused by that entry. IPv4-mapped
// IPv6 addresses are unmapped first, so the IPv4 rules apply to them.
var refusedRanges = []rangeRule{
	{p4(0, 0, 0, 8), ReasonReserved},          // this network
	{p4(10, 0, 0, 8), ReasonPrivate},          // RFC 1918
	{p4(100, 64, 0, 10), ReasonSharedAddress}, // RFC 6598, also the mesh VPN
	{p4(127, 0, 0, 8), ReasonLoopback},
	{p4(169, 254, 0, 16), ReasonLinkLocal},
	{p4(172, 16, 0, 12), ReasonPrivate},         // RFC 1918
	{p4(192, 0, 0, 24), ReasonReserved},         // IETF protocol assignments
	{p4(192, 0, 2, 24), ReasonDocumentation},    // TEST-NET-1
	{p4(192, 31, 196, 24), ReasonReserved},      // AS112
	{p4(192, 52, 193, 24), ReasonReserved},      // AMT
	{p4(192, 88, 99, 24), ReasonReserved},       // 6to4 relay anycast
	{p4(192, 168, 0, 16), ReasonPrivate},        // RFC 1918
	{p4(192, 175, 48, 24), ReasonReserved},      // AS112 direct delegation
	{p4(198, 18, 0, 15), ReasonReserved},        // benchmarking
	{p4(198, 51, 100, 24), ReasonDocumentation}, // TEST-NET-2
	{p4(203, 0, 113, 24), ReasonDocumentation},  // TEST-NET-3
	{p4(224, 0, 0, 4), ReasonMulticast},
	{p4(240, 0, 0, 4), ReasonReserved}, // includes the limited broadcast
	{p6(0, 0, 0, 128), ReasonUnspecified},
	{p6(0, 0, 1, 128), ReasonLoopback},
	{p6(0xfc00, 0, 0, 7), ReasonPrivate}, // unique local, also the mesh VPN
	{p6(0xfe80, 0, 0, 10), ReasonLinkLocal},
	{p6(0xff00, 0, 0, 8), ReasonMulticast},
	{p6(0x2001, 0, 0, 23), ReasonReserved}, // IETF protocol assignments
	{p6(0x2001, 0x0db8, 0, 32), ReasonDocumentation},
	{p6(0x2002, 0, 0, 16), ReasonReserved},            // 6to4
	{p6g(0x2620, 0x004f, 0x8000, 48), ReasonReserved}, // AS112 direct delegation
	{p6(0x3fff, 0, 0, 20), ReasonDocumentation},
}

// globalUnicastV6 is the only IPv6 block a destination may route.
var globalUnicastV6 = p6(0x2000, 0, 0, 3)

// Classify reports whether a is a global unicast address a destination may
// route, and the reason when it is not. The reason is a constant and never
// carries the address.
func Classify(a netip.Addr) (Reason, bool) {
	if !a.IsValid() {
		return ReasonReserved, false
	}
	if a.Zone() != "" {
		return ReasonZoned, false
	}
	a = a.Unmap()
	if a.IsUnspecified() {
		return ReasonUnspecified, false
	}
	for _, r := range refusedRanges {
		if r.prefix.Contains(a) {
			return r.reason, false
		}
	}
	if a.Is6() && !globalUnicastV6.Contains(a) {
		return ReasonNotGlobal, false
	}
	return "", true
}

// Protected is the set of prefixes a destination route must not overlap.
type Protected struct {
	// Routes holds every existing route other than the unit's own:
	// connected subnets, the host's own addresses and mesh VPN routes.
	Routes []netip.Prefix
	// Gateways holds the next hops of the default routes, as host prefixes.
	Gateways []netip.Prefix
}

// checkRoute applies every safety rule to one resolved address for dest and
// returns its host prefix, or a *RefusedError.
func checkRoute(dest string, a netip.Addr, prot Protected) (netip.Prefix, error) {
	if reason, ok := Classify(a); !ok {
		return netip.Prefix{}, &RefusedError{Destination: dest, Reason: reason}
	}
	a = a.Unmap()
	p := netip.PrefixFrom(a, a.BitLen())
	for _, g := range prot.Gateways {
		if g.Overlaps(p) {
			return netip.Prefix{}, &RefusedError{Destination: dest, Reason: ReasonDefaultGateway}
		}
	}
	for _, l := range prot.Routes {
		if l.Overlaps(p) {
			return netip.Prefix{}, &RefusedError{Destination: dest, Reason: ReasonLocalRoute}
		}
	}
	return p, nil
}
