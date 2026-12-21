package vpn

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
)

// Test addresses are built from bytes so no address literal sits in a
// tracked file. pub4 and pub6 are global unicast.
func pub4(last byte) netip.Addr { return netip.AddrFrom4([4]byte{9, 9, 9, last}) }

func pub6(last byte) netip.Addr {
	return netip.AddrFrom16([16]byte{0x26, 0x06, 0x47, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, last})
}

func host(a netip.Addr) netip.Prefix { return netip.PrefixFrom(a, a.BitLen()) }

func priv4(last byte) netip.Addr { return netip.AddrFrom4([4]byte{10, 1, 2, last}) }

// opLog records the order of dead-man and route-table calls.
type opLog struct {
	mu  sync.Mutex
	ops []string
}

func (l *opLog) add(op string) {
	l.mu.Lock()
	l.ops = append(l.ops, op)
	l.mu.Unlock()
}

func (l *opLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.ops)
}

var errInjected = errors.New("injected failure")

type fakeTable struct {
	mu        sync.Mutex
	log       *opLog
	routes    map[netip.Prefix]bool
	prot      Protected
	failAdd   int // fail the Nth Add (1-based); 0 never
	failDel   int // fail the Nth Delete (1-based); 0 never
	adds      int
	dels      int
	managedEr error
}

func newFakeTable(log *opLog) *fakeTable {
	return &fakeTable{log: log, routes: map[netip.Prefix]bool{}}
}

func (t *fakeTable) Managed(context.Context) ([]netip.Prefix, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.managedEr != nil {
		return nil, t.managedEr
	}
	out := make([]netip.Prefix, 0, len(t.routes))
	for p := range t.routes {
		out = append(out, p)
	}
	return sortPrefixes(out), nil
}

func (t *fakeTable) Add(_ context.Context, p netip.Prefix) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.adds++
	if t.failAdd != 0 && t.adds == t.failAdd {
		return errInjected
	}
	t.log.add("add")
	t.routes[p] = true
	return nil
}

func (t *fakeTable) Delete(_ context.Context, p netip.Prefix) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.dels++
	if t.failDel != 0 && t.dels == t.failDel {
		return errInjected
	}
	t.log.add("del")
	delete(t.routes, p)
	return nil
}

func (t *fakeTable) Protected(context.Context) (Protected, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.prot, nil
}

func (t *fakeTable) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.routes)
}

type fakeDeadMan struct {
	log     *opLog
	armErr  error
	guards  []Guard
	armed   int
	rearmed int
}

func (d *fakeDeadMan) Arm(_ context.Context, g Guard) error {
	if d.armErr != nil {
		return d.armErr
	}
	d.armed++
	d.guards = append(d.guards, g)
	d.log.add("arm")
	return nil
}

func (d *fakeDeadMan) Rearm(_ context.Context, g Guard) error {
	d.rearmed++
	d.guards = append(d.guards, g)
	d.log.add("rearm")
	return nil
}

type fakeSource struct {
	addrs map[string][]netip.Addr
	err   error
	calls int
}

func (s *fakeSource) Resolve(_ context.Context, d Destination) ([]netip.Addr, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return s.addrs[d.Name], nil
}

type fakeConfirm struct {
	answer bool
	asked  []ChangeSummary
}

func (c *fakeConfirm) ConfirmLargeChange(_ context.Context, s ChangeSummary) (bool, error) {
	c.asked = append(c.asked, s)
	return c.answer, nil
}

// txFiles reads the owned files a FakeTx holds, standing in for the disk.
type txFiles struct {
	mu sync.Mutex
	tx *contracttest.FakeTx
}

func (f *txFiles) set(tx *contracttest.FakeTx) {
	f.mu.Lock()
	f.tx = tx
	f.mu.Unlock()
}

func (f *txFiles) ReadFile(_ context.Context, path string) ([]byte, error) {
	f.mu.Lock()
	tx := f.tx
	f.mu.Unlock()
	if tx == nil {
		return nil, fs.ErrNotExist
	}
	e, ok := tx.File(path)
	if !ok {
		return nil, fs.ErrNotExist
	}
	return e.Data, nil
}

// harness wires a unit to fakes for one OS.
type harness struct {
	t       *testing.T
	osName  string
	log     *opLog
	table   *fakeTable
	dead    *fakeDeadMan
	dns     *fakeSource
	srv     *fakeSource
	files   *txFiles
	confirm *fakeConfirm
	unit    *Unit
	sink    *contracttest.FakeSink
	tx      *contracttest.FakeTx
	now     time.Time
}

func newHarness(t *testing.T, osName string) *harness {
	t.Helper()
	h := &harness{t: t, osName: osName, log: &opLog{}, files: &txFiles{}, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	h.table = newFakeTable(h.log)
	h.dead = &fakeDeadMan{log: h.log}
	h.dns = &fakeSource{addrs: map[string][]netip.Addr{"api": {pub4(1), pub6(1)}}}
	h.srv = &fakeSource{addrs: map[string][]netip.Addr{"db": {pub4(2), pub4(3)}}}
	h.confirm = nil
	h.unit = h.build(Options{})
	h.sink = contracttest.NewFakeSink(1024)
	desc, err := h.unit.Describe(context.Background())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	h.tx = contracttest.NewFakeTx(desc, h.sink)
	h.files.set(h.tx)
	return h
}

func (h *harness) build(extra Options) *Unit {
	h.t.Helper()
	provider, err := NewRouteProvider(h.osName, h.table, h.files)
	if err != nil {
		h.t.Fatalf("NewRouteProvider: %v", err)
	}
	opts := Options{
		OS: h.osName, Routes: provider, Table: h.table, DeadMan: h.dead, Files: h.files,
		Sources: map[Kind]Source{KindDNS: h.dns, KindSRV: h.srv},
		Now:     func() time.Time { return h.now },
	}
	for kind, src := range extra.Sources {
		opts.Sources[kind] = src
	}
	if extra.Confirm != nil {
		opts.Confirm = extra.Confirm
	}
	if extra.LargeChange != 0 {
		opts.LargeChange = extra.LargeChange
	}
	u, err := New(opts)
	if err != nil {
		h.t.Fatalf("New: %v", err)
	}
	return u
}

func (h *harness) iface() string {
	if h.osName == OSMacOS {
		return "utun7"
	}
	return "xfrm7"
}

func (h *harness) config() map[contract.ConfigKey]string {
	return map[contract.ConfigKey]string{
		KeyEnabled:                               "true",
		KeyProvider:                              string(ProviderIKEv2),
		KeyInterface:                             h.iface(),
		KeyDestinations:                          "db, api",
		"network.vpn.destination.api.kind":       string(KindDNS),
		"network.vpn.destination.api.targets":    "api.example.org",
		"network.vpn.destination.api.check_port": "443",
		"network.vpn.destination.db.kind":        string(KindSRV),
		"network.vpn.destination.db.targets":     "_db._tcp.example.org",
		"network.vpn.destination.db.check_port":  "5432",
	}
}

func (h *harness) inputs(cfg map[contract.ConfigKey]string) contract.Inputs {
	osFact := h.osName
	if osFact == OSMacOS {
		osFact = osDarwin
	}
	return contract.Inputs{
		Config:     cfg,
		Platform:   contract.PlatformFacts{OS: osFact, Arch: "arm64", OSVersion: "test"},
		FormFactor: contract.FormFactorPortable,
		Topology:   contract.TopologySeparate,
	}
}

func (h *harness) plan(cfg map[contract.ConfigKey]string) contract.Plan {
	h.t.Helper()
	p, err := h.unit.Plan(context.Background(), h.inputs(cfg))
	if err != nil {
		h.t.Fatalf("Plan: %v", err)
	}
	return p
}

func (h *harness) apply(p contract.Plan) error {
	return h.unit.Apply(context.Background(), h.tx, p)
}

func (h *harness) receipt(p contract.Plan) contract.Receipt {
	return h.tx.Receipt("run-test", p.Digest, contract.OutcomeVerified)
}

type fakeResolver struct {
	hosts map[string][]netip.Addr
	srv   map[string][]string
}

func (r *fakeResolver) LookupNetIP(_ context.Context, _, name string) ([]netip.Addr, error) {
	a, ok := r.hosts[name]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return a, nil
}

func (r *fakeResolver) LookupSRV(_ context.Context, _, _, name string) (string, []*net.SRV, error) {
	targets, ok := r.srv[name]
	if !ok {
		return "", nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	out := make([]*net.SRV, 0, len(targets))
	for _, t := range targets {
		out = append(out, &net.SRV{Target: t, Port: 1})
	}
	return name, out, nil
}
