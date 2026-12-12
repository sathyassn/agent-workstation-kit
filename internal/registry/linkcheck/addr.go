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

// addrRule returns the rule that refuses an address, or RuleNone.
func addrRule(addr netip.Addr) Rule {
	addr = addr.Unmap().WithZone("")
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
