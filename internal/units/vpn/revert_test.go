package vpn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
)

// Regression tests for vpn revert, status freshness, macOS foreign routes,
// re-planning and record validation.

// run is one apply as the engine records it: the plan and a receipt that
// holds only that run's changes.
type run struct {
	plan    contract.Plan
	receipt contract.Receipt
	routes  []netip.Prefix
}

func (h *harness) applyRun(cfg map[contract.ConfigKey]string) run {
	h.t.Helper()
	before := len(h.tx.Changes())
	p := h.plan(cfg)
	if err := h.apply(p); err != nil {
		h.t.Fatalf("Apply: %v", err)
	}
	return run{plan: p, receipt: h.receiptSince(before, p), routes: h.live()}
}

// receiptSince builds the receipt of the changes made after the first n.
func (h *harness) receiptSince(n int, p contract.Plan) contract.Receipt {
	r := h.tx.Receipt(contract.RunID(fmt.Sprintf("run-%d", n)), p.Digest, contract.OutcomeVerified)
	r.Changes = r.Changes[n:]
	return r
}

func (h *harness) live() []netip.Prefix {
	h.t.Helper()
	got, err := h.table.Managed(context.Background())
	if err != nil {
		h.t.Fatalf("Managed: %v", err)
	}
	return got
}

func (h *harness) assertRoutes(want []netip.Prefix, what string) {
	h.t.Helper()
	if got := h.live(); !slices.Equal(got, want) {
		h.t.Fatalf("%s: %d routes, want %d, or the same count with other addresses", what, len(got), len(want))
	}
}

// assertVerified re-plans cfg, as a later run would, and verifies it.
func (h *harness) assertVerified(cfg map[contract.ConfigKey]string, what string) {
	h.t.Helper()
	res, err := h.unit.Verify(context.Background(), h.plan(cfg))
	if err != nil || res.Outcome != contract.OutcomeVerified {
		h.t.Fatalf("%s: Verify = %+v, %v", what, res, err)
	}
	st, err := h.unit.Status(context.Background())
	if err != nil || !st.Applied || len(st.Drift) != 0 {
		h.t.Fatalf("%s: Status = %+v, %v", what, st, err)
	}
}

func (h *harness) revert(r contract.Receipt) error {
	return h.unit.Revert(context.Background(), h.tx, r)
}

func (h *harness) assertNoFiles(what string) {
	h.t.Helper()
	for _, path := range []string{h.unit.Paths().Resolved, h.unit.Paths().Status} {
		if _, ok := h.tx.File(path); ok {
			h.t.Fatalf("%s: %s left", what, path)
		}
	}
}

// M1: a revert returns to the record of the previous receipt, not to no
// routes; a revert of a receipt that no longer wrote the current record is
// refused; a repeated revert changes nothing.
func TestRevertRestoresPreviousReceipt(t *testing.T) {
	for _, osName := range bothOS {
		t.Run(osName, func(t *testing.T) {
			h := newHarness(t, osName)
			a := h.applyRun(h.config())
			h.dns.addrs["api"] = []netip.Addr{pub4(4)}
			b := h.applyRun(h.config()) // same plan, new addresses
			only := h.config()
			only[KeyDestinations] = "api"
			delete(only, "network.vpn.destination.db.kind")
			delete(only, "network.vpn.destination.db.targets")
			delete(only, "network.vpn.destination.db.check_port")
			c := h.applyRun(only)
			if len(c.routes) != 1 || slices.Equal(a.routes, b.routes) {
				t.Fatalf("setup: routes a=%d b=%d c=%d", len(a.routes), len(b.routes), len(c.routes))
			}

			if err := h.revert(c.receipt); err != nil {
				t.Fatalf("revert c: %v", err)
			}
			h.assertRoutes(b.routes, "after revert c")
			h.assertVerified(h.config(), "after revert c")
			statusFile, _ := h.tx.File(h.unit.Paths().Status)
			if st, err := DecodeStatus(statusFile.Data); err != nil || st.RoutesWanted != len(b.routes) || len(st.Destinations) != 2 {
				t.Fatalf("status after revert c = %+v, %v", st, err)
			}

			changes, arms := len(h.tx.Changes()), h.dead.armed
			if err := h.revert(c.receipt); err != nil {
				t.Fatalf("repeated revert c: %v", err)
			}
			if len(h.tx.Changes()) != changes || h.dead.armed != arms {
				t.Fatalf("repeated revert changed %d things, armed %d times", len(h.tx.Changes())-changes, h.dead.armed-arms)
			}

			if err := h.revert(a.receipt); !errors.Is(err, ErrReceiptMismatch) {
				t.Fatalf("revert of a receipt that did not write the current record: %v", err)
			}
			h.assertRoutes(b.routes, "after refused revert")

			if err := h.revert(b.receipt); err != nil {
				t.Fatalf("revert b: %v", err)
			}
			h.assertRoutes(a.routes, "after revert b")
			h.assertVerified(h.config(), "after revert b")

			if err := h.revert(a.receipt); err != nil {
				t.Fatalf("revert a: %v", err)
			}
			h.assertRoutes(nil, "after revert a")
			h.assertNoFiles("after revert a")
			assertNoAddress(t, "events", eventsText(h.tx.Events()))
		})
	}
}

// failingWriteTx fails the first WriteFile of one path, like a revert
// killed at that step.
type failingWriteTx struct {
	*contracttest.FakeTx
	mu   sync.Mutex
	path string
	done bool
}

func (f *failingWriteTx) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	f.mu.Lock()
	fail := path == f.path && !f.done
	f.done = f.done || fail
	f.mu.Unlock()
	if fail {
		return errInjected
	}
	return f.FakeTx.WriteFile(ctx, path, data, perm, owner) //nolint:wrapcheck // test double passes the fake's error through
}

// M1 and AC-4: a revert to a previous record that is stopped at the route
// step or at the record step resumes to that same record.
func TestInterruptedRevertToPreviousResumes(t *testing.T) {
	for _, osName := range bothOS {
		t.Run(osName+"/route step", func(t *testing.T) {
			h := newHarness(t, osName)
			a := h.applyRun(h.config())
			h.dns.addrs["api"] = []netip.Addr{pub4(4)}
			b := h.applyRun(h.config())
			h.table.failDel = h.table.dels + 1
			if err := h.revert(b.receipt); !errors.Is(err, errInjected) {
				t.Fatalf("interrupted revert: %v", err)
			}
			h.assertRoutes(b.routes, "a failed route step restores the routes")
			h.table.failDel = 0
			if err := h.revert(b.receipt); err != nil {
				t.Fatalf("resumed revert: %v", err)
			}
			h.assertRoutes(a.routes, "after resume")
			h.assertVerified(h.config(), "after resume")
		})
		t.Run(osName+"/record step", func(t *testing.T) {
			h := newHarness(t, osName)
			a := h.applyRun(h.config())
			h.dns.addrs["api"] = []netip.Addr{pub4(4)}
			b := h.applyRun(h.config())
			ftx := &failingWriteTx{FakeTx: h.tx, path: h.unit.Paths().Resolved}
			if err := h.unit.Revert(context.Background(), ftx, b.receipt); !errors.Is(err, errInjected) {
				t.Fatalf("interrupted revert: %v", err)
			}
			h.assertRoutes(a.routes, "routes change before the record")
			if st, _ := h.unit.Status(context.Background()); !st.Applied {
				t.Fatalf("the record must remain until the last step")
			}
			arms := h.dead.armed
			if err := h.unit.Revert(context.Background(), ftx, b.receipt); err != nil {
				t.Fatalf("resumed revert: %v", err)
			}
			if h.dead.armed != arms {
				t.Fatalf("resume re-armed with no route change")
			}
			h.assertRoutes(a.routes, "after resume")
			h.assertVerified(h.config(), "after resume")
		})
	}
}

// M1: the record keeps maxHistory earlier records; a revert past them is
// refused and changes nothing.
func TestRevertHistoryIsCapped(t *testing.T) {
	h := newHarness(t, OSLinux)
	var runs []run
	for i := range maxHistory + 2 {
		h.dns.addrs["api"] = []netip.Addr{pub4(byte(10 + i))}
		runs = append(runs, h.applyRun(h.config()))
	}
	for i := len(runs) - 1; i >= 2; i-- {
		if err := h.revert(runs[i].receipt); err != nil {
			t.Fatalf("revert run %d: %v", i, err)
		}
		h.assertRoutes(runs[i-1].routes, fmt.Sprintf("after revert of run %d", i))
	}
	if err := h.revert(runs[1].receipt); !errors.Is(err, ErrRevertHistory) {
		t.Fatalf("revert past the history: %v", err)
	}
	h.assertRoutes(runs[1].routes, "after refused revert")
}

// L2 and L3: Status and Verify apply the readers' age rule; a re-apply
// refreshes the status file and, after half a day, the resolution time; a
// revert of a refresh changes nothing.
func TestStatusAndResolutionAge(t *testing.T) {
	h := newHarness(t, OSLinux)
	a := h.applyRun(h.config())
	h.assertVerified(h.config(), "after apply")

	h.now = h.now.Add(DefaultStatusMaxAge + time.Minute)
	st, err := h.unit.Status(context.Background())
	if err != nil || len(st.Drift) != 1 || !strings.Contains(st.Drift[0], "status file older") {
		t.Fatalf("Status with a stale file = %+v, %v", st, err)
	}
	if res, _ := h.unit.Verify(context.Background(), h.plan(h.config())); res.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify passed with a stale status file")
	}
	refresh := h.applyRun(h.config())
	if lastWrite(refresh.receipt, h.unit.Paths().Status) == "" || lastWrite(refresh.receipt, h.unit.Paths().Resolved) != "" {
		t.Fatalf("re-apply must refresh the status file only: %+v", refresh.receipt.Changes)
	}
	h.assertVerified(h.config(), "after status refresh")
	if err := h.revert(refresh.receipt); err != nil {
		t.Fatalf("revert of a status refresh: %v", err)
	}
	h.assertRoutes(a.routes, "after revert of a status refresh")

	h.now = h.now.Add(DefaultResolutionMaxAge/2 + time.Minute)
	again := h.applyRun(h.config())
	if lastWrite(again.receipt, h.unit.Paths().Resolved) == "" {
		t.Fatalf("re-apply after half a day must rewrite the resolution time")
	}
	arms := h.dead.armed
	if err := h.revert(again.receipt); err != nil {
		t.Fatalf("revert of a resolution refresh: %v", err)
	}
	if h.dead.armed != arms {
		t.Fatalf("revert of a refresh changed routes")
	}
	h.assertVerified(h.config(), "after revert of a resolution refresh")

	h.now = h.now.Add(DefaultResolutionMaxAge + time.Minute)
	st, _ = h.unit.Status(context.Background())
	if !slices.ContainsFunc(st.Drift, func(d string) bool { return strings.Contains(d, "last resolved") }) {
		t.Fatalf("stale resolution not flagged: %v", st.Drift)
	}

	if err := h.revert(a.receipt); err != nil {
		t.Fatalf("revert of the first apply: %v", err)
	}
	h.assertRoutes(nil, "after revert of the first apply")
	h.assertNoFiles("after revert of the first apply")
}

// L4: on macOS, with no record of its own, the unit leaves host routes on
// the tunnel interface alone, on apply and on revert.
func TestMacOSForeignHostRoutesAreKept(t *testing.T) {
	h := newHarness(t, OSMacOS)
	h.table.routes[host(pub4(77))] = true
	if err := h.apply(h.plan(h.config())); !errors.Is(err, ErrForeignRoutes) {
		t.Fatalf("Apply over foreign routes: %v", err)
	}
	if err := h.revert(contract.Receipt{Unit: contract.UnitVPN}); !errors.Is(err, ErrForeignRoutes) {
		t.Fatalf("Revert with foreign routes: %v", err)
	}
	if h.table.count() != 1 || h.dead.armed != 0 {
		t.Fatalf("foreign route touched: %d routes, %d arms", h.table.count(), h.dead.armed)
	}

	linux := newHarness(t, OSLinux)
	linux.table.routes[host(pub4(77))] = true
	if err := linux.revert(contract.Receipt{Unit: contract.UnitVPN}); err != nil || linux.table.count() != 0 {
		t.Fatalf("Linux routes carry the kit's tag and are removed: %v, %d left", err, linux.table.count())
	}
}

// L5: a new process re-plans the same config on the same machine and gets
// the same plan, which it then accepts.
func TestFreshUnitAcceptsReplannedPlan(t *testing.T) {
	h := newHarness(t, OSLinux)
	p := h.plan(h.config())
	fresh := h.build(Options{})
	if err := fresh.Apply(context.Background(), h.tx, p); !errors.Is(err, ErrPlanUnknown) {
		t.Fatalf("a plan this process never made: %v", err)
	}
	again, err := fresh.Plan(context.Background(), h.inputs(h.config()))
	if err != nil || !reflect.DeepEqual(again, p) {
		t.Fatalf("re-plan differs: %v", err)
	}
	if err := fresh.Apply(context.Background(), h.tx, p); err != nil {
		t.Fatalf("Apply after re-plan: %v", err)
	}
}

// L6: the resolved record must carry a full plan ID and nothing after it.
func TestResolvedRecordIsStrict(t *testing.T) {
	h := newHarness(t, OSLinux)
	a := h.applyRun(h.config())
	path := h.unit.Paths().Resolved
	good, _ := h.tx.File(path)
	for name, data := range map[string][]byte{
		"short plan id":  bytes.Replace(good.Data, []byte(a.plan.ID), []byte(planIDPrefix+"abc"), 1),
		"upper plan id":  bytes.Replace(good.Data, []byte(a.plan.ID), []byte(strings.ToUpper(string(a.plan.ID))), 1),
		"trailing value": append(bytes.Clone(good.Data), []byte("{}\n")...),
		"oversize":       bytes.Repeat([]byte(" "), maxResolvedBytes+1),
	} {
		if err := h.tx.WriteFile(context.Background(), path, data, resolvedPerm, contract.Owner{}); err != nil {
			t.Fatalf("%s: write: %v", name, err)
		}
		if _, _, err := readResolved(context.Background(), h.files, path); !errors.Is(err, ErrResolvedFile) {
			t.Fatalf("%s accepted: %v", name, err)
		}
	}
}

// L7: only the engine's exact dropped-attribute note about an owned path
// may be appended to a plan.
func TestOwnedPathNoteIsExact(t *testing.T) {
	h := newHarness(t, OSMacOS)
	status := h.unit.Paths().Status
	for note, want := range map[string]bool{
		status + ": replacing drops OS-protected extended attribute com.apple.macl (cannot be re-set)": true,
		status + ": anything": false,
		status + ": replacing drops OS-protected extended attribute com.apple.macl (cannot be re-set) extra": false,
		status + ": replacing drops OS-protected extended attribute  (cannot be re-set)":                     false,
		status + ": replacing drops OS-protected extended attribute a b (cannot be re-set)":                  false,
		"/etc/other: replacing drops OS-protected extended attribute com.apple.macl (cannot be re-set)":      false,
	} {
		if got := h.unit.ownedPathNote(note); got != want {
			t.Errorf("ownedPathNote(%q) = %v, want %v", note, got, want)
		}
	}
}
