package vpn

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// fakeRunner answers commands by their argv joined with spaces.
type fakeRunner struct {
	replies map[string]platform.ExecResult
	err     error
	calls   [][]string
}

func (r *fakeRunner) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	r.calls = append(r.calls, slices.Clone(spec.Argv))
	if r.err != nil {
		return platform.ExecResult{}, r.err
	}
	return r.replies[strings.Join(spec.Argv, " ")], nil
}

func ipJSON(routes ...string) string { return "[" + strings.Join(routes, ",") + "]" }

func TestIPRouteTableManaged(t *testing.T) {
	r := &fakeRunner{replies: map[string]platform.ExecResult{
		"/usr/sbin/ip -j -4 route show dev xfrm7 proto 214": {Stdout: ipJSON(
			fmt.Sprintf(`{"dst":%q,"flags":[]}`, pub4(2)),
			fmt.Sprintf(`{"dst":%q,"flags":[]}`, host(pub4(1))),
			fmt.Sprintf(`{"dst":%q,"flags":[]}`, netip.PrefixFrom(pub4(0), 24)),
		)},
		"/usr/sbin/ip -j -6 route show dev xfrm7 proto 214": {Stdout: ipJSON(fmt.Sprintf(`{"dst":%q}`, pub6(1)))},
	}}
	tbl := &IPRouteTable{Runner: r, Interface: "xfrm7"}
	got, err := tbl.Managed(context.Background())
	if err != nil {
		t.Fatalf("Managed: %v", err)
	}
	want := []netip.Prefix{host(pub4(1)), host(pub4(2)), host(pub6(1))}
	if !slices.Equal(got, want) {
		t.Fatalf("Managed = %v, want %v", got, want)
	}
	for _, c := range r.calls {
		if !slices.Equal(c[len(c)-2:], []string{"proto", RouteProtocol}) {
			t.Fatalf("managed listing not filtered by the kit tag: %v", c)
		}
	}
}

func TestIPRouteTableMissingDeviceAndErrors(t *testing.T) {
	r := &fakeRunner{replies: map[string]platform.ExecResult{
		"/usr/sbin/ip -j -4 route show dev xfrm7 proto 214": {ExitCode: 1, Stderr: `Cannot find device "xfrm7"`},
	}}
	tbl := &IPRouteTable{Runner: r, Interface: "xfrm7"}
	if got, err := tbl.Managed(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("missing device: %v %v", got, err)
	}
	secret := pub4(77).String()
	r.replies["/usr/sbin/ip -j -4 route show dev xfrm7 proto 214"] = platform.ExecResult{ExitCode: 2, Stderr: "error near " + secret}
	_, err := tbl.Managed(context.Background())
	if !errors.Is(err, ErrRouteTable) || strings.Contains(err.Error(), secret) {
		t.Fatalf("failure must be ErrRouteTable without stderr: %v", err)
	}
	r.replies["/usr/sbin/ip -j -4 route show dev xfrm7 proto 214"] = platform.ExecResult{Stdout: "not json"}
	if _, err := tbl.Managed(context.Background()); !errors.Is(err, ErrRouteTable) {
		t.Fatalf("bad JSON: %v", err)
	}
	r.err = errInjected
	if _, err := tbl.Managed(context.Background()); !errors.Is(err, ErrRouteTable) || !errors.Is(err, errInjected) {
		t.Fatalf("runner error: %v", err)
	}
}

func TestIPRouteTableChanges(t *testing.T) {
	r := &fakeRunner{replies: map[string]platform.ExecResult{}}
	tbl := &IPRouteTable{Runner: r, Interface: "xfrm7"}
	ctx := context.Background()
	if err := tbl.Add(ctx, host(pub4(1))); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := tbl.Delete(ctx, host(pub6(1))); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	want := [][]string{
		{"/usr/sbin/ip", "-4", "route", "replace", host(pub4(1)).String(), "dev", "xfrm7", "proto", RouteProtocol},
		{"/usr/sbin/ip", "-6", "route", "del", host(pub6(1)).String(), "dev", "xfrm7", "proto", RouteProtocol},
	}
	for i := range want {
		if !slices.Equal(r.calls[i], want[i]) {
			t.Fatalf("call %d = %v, want %v", i, r.calls[i], want[i])
		}
	}
	if err := tbl.Add(ctx, netip.PrefixFrom(pub4(0), 24)); !errors.Is(err, ErrRouteTable) {
		t.Fatalf("network route accepted: %v", err)
	}
	r.replies[strings.Join(append([]string{"/usr/sbin/ip"}, want[0][1:]...), " ")] = platform.ExecResult{ExitCode: 2}
	if err := tbl.Add(ctx, host(pub4(1))); !errors.Is(err, ErrRouteTable) {
		t.Fatalf("failed add: %v", err)
	}
}

func TestIPRouteTableProtected(t *testing.T) {
	gw := priv4(254)
	r := &fakeRunner{replies: map[string]platform.ExecResult{
		"/usr/sbin/ip -j -4 route show table all": {Stdout: ipJSON(
			fmt.Sprintf(`{"dst":"default","gateway":%q,"dev":"eth0"}`, gw),
			fmt.Sprintf(`{"dst":%q,"dev":"eth0","protocol":"kernel"}`, netip.PrefixFrom(priv4(0), 24)),
			fmt.Sprintf(`{"dst":%q,"dev":"xfrm7","protocol":"214"}`, host(pub4(1))),
			fmt.Sprintf(`{"type":"local","dst":%q,"dev":"eth0"}`, priv4(5)),
		)},
		"/usr/sbin/ip -j -6 route show table all": {Stdout: ipJSON(
			fmt.Sprintf(`{"dst":%q,"dev":"eth0"}`, netip.PrefixFrom(a6(0xfe80, 0), 64)),
		)},
	}}
	tbl := &IPRouteTable{Runner: r, Interface: "xfrm7"}
	prot, err := tbl.Protected(context.Background())
	if err != nil {
		t.Fatalf("Protected: %v", err)
	}
	if !slices.Equal(prot.Gateways, []netip.Prefix{host(gw)}) {
		t.Fatalf("gateways = %v", prot.Gateways)
	}
	if len(prot.Routes) != 3 || slices.Contains(prot.Routes, host(pub4(1))) {
		t.Fatalf("local = %v; tunnel routes must be excluded", prot.Routes)
	}
	r.replies["/usr/sbin/ip -j -6 route show table all"] = platform.ExecResult{Stdout: `[{"dst":"nonsense"}]`}
	if _, err := tbl.Protected(context.Background()); !errors.Is(err, ErrRouteTable) {
		t.Fatalf("unparsed destination must fail closed: %v", err)
	}
}

// dotted joins numbers with dots, for netstat's shortened destinations.
func dotted(n ...int) string {
	parts := make([]string, len(n))
	for i, v := range n {
		parts[i] = fmt.Sprint(v)
	}
	return strings.Join(parts, ".")
}

func netstatOut(header string, rows ...[4]string) string {
	var b strings.Builder
	b.WriteString("Routing tables\n\n" + header + ":\nDestination        Gateway            Flags               Netif Expire\n")
	for _, r := range rows {
		line := fmt.Sprintf("%-18s %-18s %-19s %s", r[0], r[1], r[2], r[3])
		b.WriteString(line + "\n")
	}
	return b.String()
}

func TestBSDRouteTableManagedAndProtected(t *testing.T) {
	gw := priv4(254)
	inet := netstatOut("Internet",
		[4]string{"default", gw.String(), "UGScg", "en0"},
		[4]string{"127", a4(127, 0, 0, 1).String(), "UCS", "lo0"},
		[4]string{strings.TrimSuffix(priv4(0).String(), ".0"), "link#6", "UCS", "en0"},
		[4]string{dotted(169, 254), "link#6", "UCS", "en0"},
		[4]string{dotted(224, 0, 0) + "/4", "link#6", "UmCS", "en0"},
		[4]string{pub4(1).String(), "link#20", "UHS", "utun7"},
		[4]string{host(pub4(2)).String(), "link#20", "UHS", "utun7"},
		[4]string{pub4(3).String(), "link#20", "UH", "utun7"},
	)
	inet6 := netstatOut("Internet6",
		[4]string{"default", a6(0xfe80, 0).WithZone("utun0").String(), "UGcIg", "utun0"},
		[4]string{netip.IPv6Loopback().String(), netip.IPv6Loopback().String(), "UHL", "lo0"},
		[4]string{a6(0xfe80, 0).WithZone("lo0").String() + "/64", a6(0xfe80, 1).WithZone("lo0").String(), "UcI", "lo0"},
		[4]string{pub6(1).String(), "link#20", "UHS", "utun7"},
	)
	r := &fakeRunner{replies: map[string]platform.ExecResult{
		"/usr/sbin/netstat -rn -f inet":  {Stdout: inet},
		"/usr/sbin/netstat -rn -f inet6": {Stdout: inet6},
	}}
	tbl := &BSDRouteTable{Runner: r, Interface: "utun7"}
	got, err := tbl.Managed(context.Background())
	if err != nil {
		t.Fatalf("Managed: %v", err)
	}
	want := []netip.Prefix{host(pub4(1)), host(pub4(2)), host(pub6(1))}
	if !slices.Equal(got, want) {
		t.Fatalf("Managed = %v, want %v (non-static routes excluded)", got, want)
	}
	prot, err := tbl.Protected(context.Background())
	if err != nil {
		t.Fatalf("Protected: %v", err)
	}
	if !slices.Contains(prot.Gateways, host(gw)) {
		t.Fatalf("gateway missing: %v", prot.Gateways)
	}
	if !slices.Contains(prot.Routes, netip.PrefixFrom(priv4(0), 24)) || !slices.Contains(prot.Routes, netip.PrefixFrom(a4(127, 0, 0, 0), 8)) {
		t.Fatalf("shorthand destinations not parsed: %v", prot.Routes)
	}
	for _, p := range prot.Routes {
		if p == host(pub4(1)) {
			t.Fatalf("tunnel route listed as protected")
		}
	}
	r.replies["/usr/sbin/netstat -rn -f inet"] = platform.ExecResult{Stdout: netstatOut("Internet", [4]string{dotted(999, 1), "link#1", "UCS", "en0"})}
	if _, err := tbl.Protected(context.Background()); !errors.Is(err, ErrRouteTable) {
		t.Fatalf("unparsed destination must fail closed: %v", err)
	}
	r.replies["/usr/sbin/netstat -rn -f inet"] = platform.ExecResult{ExitCode: 1}
	if _, err := tbl.Managed(context.Background()); !errors.Is(err, ErrRouteTable) {
		t.Fatalf("netstat failure: %v", err)
	}
}

func TestBSDRouteTableChanges(t *testing.T) {
	r := &fakeRunner{replies: map[string]platform.ExecResult{}}
	tbl := &BSDRouteTable{Runner: r, Interface: "utun7"}
	ctx := context.Background()
	if err := tbl.Add(ctx, host(pub4(1))); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := tbl.Delete(ctx, host(pub6(1))); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	want := [][]string{
		{"/sbin/route", "-n", "add", "-inet", "-host", pub4(1).String(), "-interface", "utun7"},
		{"/sbin/route", "-n", "delete", "-inet6", "-host", pub6(1).String(), "-interface", "utun7"},
	}
	for i := range want {
		if !slices.Equal(r.calls[i], want[i]) {
			t.Fatalf("call %d = %v, want %v", i, r.calls[i], want[i])
		}
	}
	if err := tbl.Delete(ctx, netip.PrefixFrom(pub6(0), 64)); !errors.Is(err, ErrRouteTable) {
		t.Fatalf("network route accepted: %v", err)
	}
	r.replies[strings.Join(want[0], " ")] = platform.ExecResult{ExitCode: 1}
	if err := tbl.Add(ctx, host(pub4(1))); !errors.Is(err, ErrRouteTable) {
		t.Fatalf("failed add: %v", err)
	}
}

func TestParseBSDDst(t *testing.T) {
	tests := map[string]netip.Prefix{
		"10":                                   netip.PrefixFrom(a4(10, 0, 0, 0), 8),
		"10/8":                                 netip.PrefixFrom(a4(10, 0, 0, 0), 8),
		dotted(172, 16) + "/12":                netip.PrefixFrom(a4(172, 16, 0, 0), 12),
		dotted(169, 254):                       netip.PrefixFrom(a4(169, 254, 0, 0), 16),
		dotted(224, 0, 0) + "/4":               netip.PrefixFrom(a4(224, 0, 0, 0), 4),
		a6(0xfe80, 0).WithZone("lo0").String(): netip.PrefixFrom(a6(0xfe80, 0), 128),
	}
	for in, want := range tests {
		got, err := parseBSDDst(in)
		if err != nil || got != want {
			t.Fatalf("parseBSDDst(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", dotted(1, 2, 3, 4, 5), "a.b", "10/40", "link#4"} {
		if _, err := parseBSDDst(bad); !errors.Is(err, ErrRouteTable) {
			t.Fatalf("parseBSDDst(%q) accepted", bad)
		}
	}
}

func TestTableConstructorsRefuseBadInterface(t *testing.T) {
	if _, err := NewIPRouteTable("bad name"); !errors.Is(err, ErrConfig) {
		t.Fatalf("NewIPRouteTable: %v", err)
	}
	if _, err := NewBSDRouteTable(""); !errors.Is(err, ErrConfig) {
		t.Fatalf("NewBSDRouteTable: %v", err)
	}
}
