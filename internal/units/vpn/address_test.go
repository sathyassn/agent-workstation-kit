package vpn

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func a4(a, b, c, d byte) netip.Addr { return netip.AddrFrom4([4]byte{a, b, c, d}) }

func a6(g0 uint16, last byte) netip.Addr {
	var b [16]byte
	binary.BigEndian.PutUint16(b[0:2], g0)
	b[15] = last
	return netip.AddrFrom16(b)
}

// TestClassify covers AC-1: every non-global address class is refused.
func TestClassify(t *testing.T) {
	tests := []struct {
		name string
		addr netip.Addr
		want Reason
	}{
		{"invalid", netip.Addr{}, ReasonReserved},
		{"unspecified v4", a4(0, 0, 0, 0), ReasonUnspecified},
		{"this network", a4(0, 1, 2, 3), ReasonReserved},
		{"rfc1918 10", a4(10, 9, 8, 7), ReasonPrivate},
		{"rfc1918 172", a4(172, 20, 1, 1), ReasonPrivate},
		{"rfc1918 192", a4(192, 168, 1, 1), ReasonPrivate},
		{"cgnat and mesh", a4(100, 100, 1, 1), ReasonSharedAddress},
		{"loopback v4", a4(127, 0, 0, 1), ReasonLoopback},
		{"link-local v4", a4(169, 254, 9, 9), ReasonLinkLocal},
		{"ietf v4", a4(192, 0, 0, 9), ReasonReserved},
		{"test-net-1", a4(192, 0, 2, 1), ReasonDocumentation},
		{"test-net-2", a4(198, 51, 100, 1), ReasonDocumentation},
		{"test-net-3", a4(203, 0, 113, 1), ReasonDocumentation},
		{"benchmark", a4(198, 19, 1, 1), ReasonReserved},
		{"6to4 relay", a4(192, 88, 99, 1), ReasonReserved},
		{"multicast v4", a4(239, 1, 1, 1), ReasonMulticast},
		{"class e", a4(250, 1, 1, 1), ReasonReserved},
		{"broadcast", a4(255, 255, 255, 255), ReasonReserved},
		{"unspecified v6", netip.IPv6Unspecified(), ReasonUnspecified},
		{"loopback v6", netip.IPv6Loopback(), ReasonLoopback},
		{"ula and mesh", a6(0xfd7a, 1), ReasonPrivate},
		{"link-local v6", a6(0xfe80, 1), ReasonLinkLocal},
		{"zoned", a6(0xfe80, 1).WithZone("en0"), ReasonZoned},
		{"multicast v6", a6(0xff02, 1), ReasonMulticast},
		{"documentation v6", netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 15: 1}), ReasonDocumentation},
		{"documentation 3fff", a6(0x3fff, 1), ReasonDocumentation},
		{"teredo", a6(0x2001, 1), ReasonReserved},
		{"6to4", a6(0x2002, 1), ReasonReserved},
		{"benchmark v6", netip.AddrFrom16([16]byte{0x20, 0x01, 0, 0x02, 15: 1}), ReasonReserved},
		{"orchid v2", netip.AddrFrom16([16]byte{0x20, 0x01, 0, 0x2a, 15: 1}), ReasonReserved},
		{"as112 v6", netip.AddrFrom16([16]byte{0x20, 0x01, 0, 0x04, 0x01, 0x12, 15: 1}), ReasonReserved},
		{"as112 v6 delegation", netip.AddrFrom16([16]byte{0x26, 0x20, 0, 0x4f, 0x80, 0, 15: 1}), ReasonReserved},
		{"as112 v4", a4(192, 31, 196, 1), ReasonReserved},
		{"amt", a4(192, 52, 193, 1), ReasonReserved},
		{"as112 v4 delegation", a4(192, 175, 48, 1), ReasonReserved},
		{"nat64", netip.AddrFrom16([16]byte{0, 0x64, 0xff, 0x9b, 15: 1}), ReasonNotGlobal},
		{"mapped private", netip.AddrFrom16([16]byte{10: 0xff, 11: 0xff, 12: 10, 13: 1, 14: 1, 15: 1}), ReasonPrivate},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Classify(tc.addr)
			if ok || got != tc.want {
				t.Fatalf("Classify = %q, %v; want %q, false", got, ok, tc.want)
			}
		})
	}
	for _, a := range []netip.Addr{pub4(1), pub6(1), netip.AddrFrom16([16]byte{10: 0xff, 11: 0xff, 12: 9, 13: 9, 14: 9, 15: 9})} {
		if r, ok := Classify(a); !ok {
			t.Fatalf("global address refused: %s", r)
		}
	}
}

func TestCheckRouteOverlaps(t *testing.T) {
	prot := Protected{
		Routes:   []netip.Prefix{netip.PrefixFrom(a4(9, 9, 8, 0), 24)},
		Gateways: []netip.Prefix{host(pub4(200))},
	}
	tests := []struct {
		addr netip.Addr
		want Reason
	}{
		{a4(9, 9, 8, 7), ReasonLocalRoute},
		{pub4(200), ReasonDefaultGateway},
		{priv4(1), ReasonPrivate},
	}
	for _, tc := range tests {
		_, err := checkRoute("svc", tc.addr, prot)
		var re *RefusedError
		if !errors.As(err, &re) || re.Reason != tc.want || re.Destination != "svc" {
			t.Fatalf("checkRoute: got %v, want reason %s", err, tc.want)
		}
		if !errors.Is(err, ErrRefusedAddress) {
			t.Fatalf("error does not match ErrRefusedAddress")
		}
		if strings.Contains(err.Error(), tc.addr.String()) {
			t.Fatalf("error quotes the address: %v", err)
		}
	}
	p, err := checkRoute("svc", pub4(1), prot)
	if err != nil || p != host(pub4(1)) {
		t.Fatalf("global route refused: %v", err)
	}
	mapped := netip.AddrFrom16([16]byte{10: 0xff, 11: 0xff, 12: 9, 13: 9, 14: 9, 15: 1})
	p, err = checkRoute("svc", mapped, prot)
	if err != nil || p != host(pub4(1)) {
		t.Fatalf("mapped address not unmapped: %v %v", p, err)
	}
}
