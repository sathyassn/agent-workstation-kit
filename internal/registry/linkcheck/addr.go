package linkcheck

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// ErrUnsafeAddress marks a connection the checker refused because of where
// it leads.
var ErrUnsafeAddress = errors.New("refused address")

// UnsafeAddressError is a refused connection and the rule that refused it.
type UnsafeAddressError struct {
	Addr netip.Addr
	Rule Rule
}

func (e *UnsafeAddressError) Error() string {
	return fmt.Sprintf("%v %s (rule: %s)", ErrUnsafeAddress, e.Addr, e.Rule)
}

// Is reports whether target is ErrUnsafeAddress.
func (e *UnsafeAddressError) Is(target error) bool { return target == ErrUnsafeAddress }

// sharedSpace is the shared address space of RFC 6598.
var sharedSpace = netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10)

// hostRule returns the rule that refuses a URL host name, or RuleNone. A
// name other than localhost passes here; NewClient checks the address it
// resolves to when it connects.
func hostRule(host string) Rule {
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if name == "localhost" || strings.HasSuffix(name, ".localhost") {
		return RuleLocalhost
	}
	addr, err := netip.ParseAddr(name)
	if err != nil {
		return RuleNone
	}
	return addrRule(addr)
}

// IPv6 ranges that carry an IPv4 address inside them. A translator or relay
// on the path can deliver a connection to such an address to the IPv4
// address it carries.
var (
	// nat64WellKnown is the NAT64 well-known prefix of RFC 6052.
	nat64WellKnown = netip.PrefixFrom(netip.AddrFrom16([16]byte{0x00, 0x64, 0xff, 0x9b}), 96)
	// nat64Local is the local-use NAT64 range of RFC 8215. A network picks
	// its own prefix length inside it, so every RFC 6052 layout that fits is
	// checked.
	nat64Local = netip.PrefixFrom(netip.AddrFrom16([16]byte{0x00, 0x64, 0xff, 0x9b, 0x00, 0x01}), 48)
	// sixToFour is the 6to4 range of RFC 3056.
	sixToFour = netip.PrefixFrom(netip.AddrFrom16([16]byte{0x20, 0x02}), 16)
	// teredo is the Teredo range of RFC 4380.
	teredo = netip.PrefixFrom(netip.AddrFrom16([16]byte{0x20, 0x01}), 32)
	// v4Translated is the IPv4-translated range of RFC 2765: bytes 8 and 9
	// all ones, the rest of the first twelve zero.
	v4Translated = netip.PrefixFrom(netip.AddrFrom16([16]byte{8: 0xff, 9: 0xff}), 96)
	// v4Compatible is the deprecated IPv4-compatible range of RFC 4291: the
	// first twelve bytes zero.
	v4Compatible = netip.PrefixFrom(netip.IPv6Unspecified(), 96)
)

// rfc6052Layouts gives, for each NAT64 prefix length that fits inside the
// local-use range, the byte offsets of the embedded IPv4 address. Byte 8 is
// the reserved "u" octet and never holds address bits.
var rfc6052Layouts = [][4]int{
	{6, 7, 9, 10},    // /48
	{7, 9, 10, 11},   // /56
	{9, 10, 11, 12},  // /64
	{12, 13, 14, 15}, // /96
}

// embeddedIPv4 returns the IPv4 addresses an IPv6 address carries: NAT64,
// 6to4, Teredo (server and client), IPv4-translated and IPv4-compatible.
func embeddedIPv4(addr netip.Addr) []netip.Addr {
	if !addr.Is6() {
		return nil
	}
	b := addr.As16()
	at := func(i, j, k, l int) netip.Addr { return netip.AddrFrom4([4]byte{b[i], b[j], b[k], b[l]}) }
	switch {
	case nat64WellKnown.Contains(addr), v4Translated.Contains(addr), v4Compatible.Contains(addr):
		return []netip.Addr{at(12, 13, 14, 15)}
	case nat64Local.Contains(addr):
		out := make([]netip.Addr, 0, len(rfc6052Layouts))
		for _, l := range rfc6052Layouts {
			out = append(out, at(l[0], l[1], l[2], l[3]))
		}
		return out
	case sixToFour.Contains(addr):
		return []netip.Addr{at(2, 3, 4, 5)}
	case teredo.Contains(addr):
		// The client address is stored with every bit inverted.
		client := netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]})
		return []netip.Addr{at(4, 5, 6, 7), client}
	}
	return nil
}

// addrRule returns the rule that refuses an address, or RuleNone. An IPv6
// address that carries an IPv4 address is refused by the rule that refuses
// the address it carries. A carried 0.0.0.0 is not refused: no translator or
// relay can deliver to it, and the zero bits of a local-use NAT64 prefix read
// as 0.0.0.0 in the shorter layouts.
func addrRule(addr netip.Addr) Rule {
	addr = addr.Unmap().WithZone("")
	if rule := plainAddrRule(addr); rule != RuleNone {
		return rule
	}
	for _, v4 := range embeddedIPv4(addr) {
		if rule := plainAddrRule(v4); rule != RuleNone && rule != RuleUnspecified {
			return rule
		}
	}
	return RuleNone
}

// plainAddrRule classifies an address by its own ranges alone.
func plainAddrRule(addr netip.Addr) Rule {
	switch {
	case addr.IsUnspecified():
		return RuleUnspecified
	case addr.IsLoopback():
		return RuleLoopback
	case addr.IsPrivate():
		return RulePrivate
	case addr.IsLinkLocalUnicast(), addr.IsLinkLocalMulticast():
		return RuleLinkLocal
	case addr.IsMulticast(), addr.IsInterfaceLocalMulticast():
		return RuleMulticast
	case sharedSpace.Contains(addr):
		return RuleShared
	}
	return RuleNone
}
