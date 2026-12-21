package vpn

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Regression tests for vpn route state, table parsing, plan notes,
// config validation and status checks.

// Finding 1: live routes with no salt (no resolved record) must still read,
// snapshot, restore, apply, verify and report status.
func TestUnsaltedLiveRoutesRoundTrip(t *testing.T) {
	ctx := context.Background()
	table := newFakeTable(&opLog{})
	table.routes[host(pub4(7))] = true
	p := &RouteProvider{Table: table}
	snap, err := p.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := p.Write(ctx, StateKeyRoutes, contract.State{}); err != nil {
		t.Fatalf("Write empty: %v", err)
	}
	if err := p.Restore(ctx, snap); err != nil {
		t.Fatalf("Restore of an unsalted snapshot: %v", err)
	}
	if table.count() != 1 {
		t.Fatalf("restore did not bring the route back")
	}
	bad := &RouteProvider{Table: table, Salt: func(context.Context) (string, error) { return "not-a-salt", nil }}
	v, err := bad.Read(ctx, StateKeyRoutes)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if _, err := DecodeRouteState(v.Value); err != nil {
		t.Fatalf("Read value does not decode: %v", err)
	}
}

func TestApplyAndStatusWithOrphanedRoutes(t *testing.T) {
	h := newHarness(t, OSLinux)
	h.table.routes[host(pub4(99))] = true
	if st, err := h.unit.Status(context.Background()); err != nil || len(st.Drift) != 1 {
		t.Fatalf("Status with orphaned routes: %+v %v", st, err)
	}
	p := h.plan(h.config())
	if err := h.apply(p); err != nil {
		t.Fatalf("Apply with orphaned routes: %v", err)
	}
	if h.table.routes[host(pub4(99))] {
		t.Fatalf("orphaned route not removed")
	}
	if res, err := h.unit.Verify(context.Background(), p); err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: %+v %v", res, err)
	}
}

// Finding 2: an IPv6 destination ending in "::" is a route, not a header.
func TestNetstatKeepsIPv6EndingInColons(t *testing.T) {
	tunnel := netip.AddrFrom16([16]byte{0x26, 0x06, 0x47, 0x00})
	other := netip.AddrFrom16([16]byte{0x26, 0x06, 0x47, 0x01})
	inet6 := netstatOut("Internet6",
		[4]string{tunnel.String(), "link#20", "UHS", "utun7"},
		[4]string{other.String(), "link#4", "UHS", "en0"},
	)
	r := &fakeRunner{replies: map[string]platform.ExecResult{
		"/usr/sbin/netstat -rn -f inet":  {Stdout: netstatOut("Internet")},
		"/usr/sbin/netstat -rn -f inet6": {Stdout: inet6},
	}}
	tbl := &BSDRouteTable{Runner: r, Interface: "utun7"}
	got, err := tbl.Managed(context.Background())
	if err != nil || !slices.Equal(got, []netip.Prefix{host(tunnel)}) {
		t.Fatalf("Managed = %v %v", got, err)
	}
	prot, err := tbl.Protected(context.Background())
	if err != nil || !slices.Contains(prot.Routes, host(other)) {
		t.Fatalf("Protected = %+v %v", prot, err)
	}
}

// Finding 3: Engine.Plan may append notes about the unit's own paths to
// CannotUndo and recompute the digest; that plan must still apply.
func TestPlanWithEngineNotesApplies(t *testing.T) {
	h := newHarness(t, OSMacOS)
	p := h.plan(h.config())
	p.CannotUndo = append(slices.Clone(p.CannotUndo),
		h.unit.Paths().Status+": replacing drops OS-protected extended attribute com.apple.macl (cannot be re-set)")
	var err error
	if p.Digest, err = planDigest(p); err != nil {
		t.Fatalf("digest: %v", err)
	}
	if err := h.apply(p); err != nil {
		t.Fatalf("Apply of an engine-finalised plan: %v", err)
	}
	if res, err := h.unit.Verify(context.Background(), p); err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: %+v %v", res, err)
	}

	foreign := h.plan(h.config())
	foreign.CannotUndo = append(slices.Clone(foreign.CannotUndo), "/etc/other: something")
	foreign.Digest, _ = planDigest(foreign)
	if err := h.apply(foreign); !errors.Is(err, ErrPlanUnknown) {
		t.Fatalf("note about another path accepted: %v", err)
	}
	changed := h.plan(h.config())
	changed.Changes = changed.Changes[:1]
	changed.Digest, _ = planDigest(changed)
	if err := h.apply(changed); !errors.Is(err, ErrPlanUnknown) {
		t.Fatalf("edited plan accepted: %v", err)
	}
	stale := h.plan(h.config())
	stale.Digest = "0000"
	if err := h.apply(stale); !errors.Is(err, ErrPlanUnknown) {
		t.Fatalf("digest that does not match the content accepted: %v", err)
	}
}

// Finding 4: an address written as an absolute name, in brackets, or as a
// numeric name is still refused.
func TestConfigRefusesDisguisedAddresses(t *testing.T) {
	for _, target := range []string{
		pub4(1).String() + ".",
		"[" + pub6(1).String() + "]",
		"[" + pub6(1).String() + "]:443",
		dotted(9, 9, 9),
		dotted(9, 9, 9, 1, 2) + ".",
	} {
		cfg := baseConfig()
		cfg["network.vpn.destination.api.targets"] = target
		_, err := ParseConfig(cfg)
		if !errors.Is(err, ErrAddressInConfig) {
			t.Fatalf("target %q: got %v", target, err)
		}
		assertNoAddress(t, "error", err.Error())
	}
	cfg := baseConfig()
	cfg["network.vpn.destination.api.targets"] = "api.example.org."
	if _, err := ParseConfig(cfg); err != nil {
		t.Fatalf("absolute host name refused: %v", err)
	}
}

// Finding 5: the engine maps a declared key to its provider by the
// provider name plus "." or ":" (Engine.providerNameForKey), and only then
// snapshots it before apply.
func TestStateKeyMatchesProviderName(t *testing.T) {
	key, name := string(StateKeyRoutes), string(ProviderRoutes)
	if !strings.HasPrefix(key, name+".") && !strings.HasPrefix(key, name+":") && key != name {
		t.Fatalf("state key %q does not belong to provider %q", key, name)
	}
}

// Finding 6: Verify must check the resolved record against the plan it
// verifies, not only against the live table.
func TestVerifyRefusesRecordFromAnotherPlan(t *testing.T) {
	h := newHarness(t, OSLinux)
	if err := h.apply(h.plan(h.config())); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	cfg := h.config()
	cfg[KeyProvider] = string(ProviderIKEv1XAuthPSK)
	other := h.plan(cfg)
	res, err := h.unit.Verify(context.Background(), other)
	if err != nil || res.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify of an unapplied plan = %+v %v, want failed", res, err)
	}
}

// Finding 7: an unknown status carries no counts or destinations.
func TestUnknownStatusIsValidatedToo(t *testing.T) {
	bad := []PublishedStatus{
		{Schema: StatusSchema, State: StateUnknown, RoutesWanted: 3, Destinations: []DestinationStatus{}},
		{Schema: StatusSchema, State: StateUnknown, RoutesPresent: -1, Destinations: []DestinationStatus{}},
		{Schema: StatusSchema, State: StateUnknown, Provider: "pptp", Destinations: []DestinationStatus{}},
		{Schema: StatusSchema, State: StateUnknown},
		{Schema: StatusSchema, State: StateUnknown, Destinations: []DestinationStatus{{Name: "api", Kind: KindDNS}}},
	}
	for i, s := range bad {
		if _, err := EncodeStatus(s); !errors.Is(err, ErrStatusSchema) {
			t.Fatalf("case %d: writer accepted %+v", i, s)
		}
	}
	raw := fmt.Sprintf(`{"schema":%q,"state":"unknown","updated":%q,"provider":"","routes_wanted":5,"routes_present":9,"destinations":[]}`,
		StatusSchema, time.Time{}.Format(time.RFC3339))
	if _, err := DecodeStatus([]byte(raw)); !errors.Is(err, ErrStatusSchema) {
		t.Fatalf("reader accepted an unknown status with counts: %v", err)
	}
	if _, err := EncodeStatus(UnknownStatus()); err != nil {
		t.Fatalf("UnknownStatus refused: %v", err)
	}
}

// Finding 8: quick fixes.
func TestNilResolverIsAnError(t *testing.T) {
	d := Destination{Name: "api", Targets: []string{"api.example.org"}}
	if _, err := (DNSSource{}).Resolve(context.Background(), d); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("dns: %v", err)
	}
	if _, err := (SRVSource{}).Resolve(context.Background(), d); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("srv: %v", err)
	}
	h := newHarness(t, OSLinux)
	h.unit.opts.Sources[KindDNS] = DNSSource{}
	if err := h.apply(h.plan(h.config())); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("apply with a nil resolver: %v", err)
	}
}

func TestIPProtectedKeepsForeignTunnelRoutesAndTreatsZeroPrefixAsDefault(t *testing.T) {
	gw := priv4(254)
	foreign := netip.PrefixFrom(pub4(0), 28)
	r := &fakeRunner{replies: map[string]platform.ExecResult{
		"/usr/sbin/ip -j -4 route show table all": {Stdout: ipJSON(
			fmt.Sprintf(`{"dst":%q,"gateway":%q,"dev":"eth0"}`, netip.PrefixFrom(a4(0, 0, 0, 0), 0), gw),
			fmt.Sprintf(`{"dst":%q,"dev":"xfrm7","protocol":"kernel"}`, foreign),
			fmt.Sprintf(`{"dst":%q,"dev":"xfrm7","protocol":%q}`, host(pub4(1)), RouteProtocol),
		)},
		"/usr/sbin/ip -j -6 route show table all": {Stdout: "[]"},
	}}
	prot, err := (&IPRouteTable{Runner: r, Interface: "xfrm7"}).Protected(context.Background())
	if err != nil {
		t.Fatalf("Protected: %v", err)
	}
	if !slices.Equal(prot.Gateways, []netip.Prefix{host(gw)}) {
		t.Fatalf("a zero-length route must count as a default route: %+v", prot)
	}
	if !slices.Equal(prot.Routes, []netip.Prefix{foreign}) {
		t.Fatalf("routes = %v; keep foreign tunnel routes, drop the kit's own and the /0", prot.Routes)
	}
}

func TestBSDProtectedTreatsZeroPrefixAsDefault(t *testing.T) {
	gw := priv4(254)
	inet := netstatOut("Internet",
		[4]string{"0/0", gw.String(), "UGSc", "en0"},
		[4]string{netip.PrefixFrom(pub4(0), 28).String(), "link#20", "UCS", "utun7"},
	)
	r := &fakeRunner{replies: map[string]platform.ExecResult{
		"/usr/sbin/netstat -rn -f inet":  {Stdout: inet},
		"/usr/sbin/netstat -rn -f inet6": {Stdout: netstatOut("Internet6")},
	}}
	prot, err := (&BSDRouteTable{Runner: r, Interface: "utun7"}).Protected(context.Background())
	if err != nil {
		t.Fatalf("Protected: %v", err)
	}
	if !slices.Equal(prot.Gateways, []netip.Prefix{host(gw)}) || !slices.Equal(prot.Routes, []netip.Prefix{netip.PrefixFrom(pub4(0), 28)}) {
		t.Fatalf("Protected = %+v", prot)
	}
}

func TestIPRunnerErrorDoesNotQuoteArgv(t *testing.T) {
	tbl := &IPRouteTable{Runner: &fakeRunner{err: errInjected}, Interface: "xfrm7"}
	err := tbl.Add(context.Background(), host(pub4(42)))
	if !errors.Is(err, ErrRouteTable) || strings.Contains(err.Error(), pub4(42).String()) || strings.Contains(err.Error(), RouteProtocol) {
		t.Fatalf("error quotes the command line: %v", err)
	}
}
