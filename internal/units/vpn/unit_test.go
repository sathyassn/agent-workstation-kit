package vpn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
)

var bothOS = []string{OSLinux, OSMacOS}

// allTestAddrs lists every address the fakes can return, in text form, so
// tests can prove none of them leaks.
func allTestAddrs() []string {
	var out []string
	for i := range 256 {
		out = append(out, pub4(byte(i)).String(), pub6(byte(i)).String(), priv4(byte(i)).String())
	}
	return out
}

func assertNoAddress(t *testing.T, what string, text string) {
	t.Helper()
	for _, a := range allTestAddrs() {
		if strings.Contains(text, a) {
			t.Fatalf("%s leaks an address: %q", what, text)
		}
	}
}

func eventsText(events []contract.Event) string {
	b, _ := json.Marshal(events)
	return string(b)
}

func TestUnitContract(t *testing.T) {
	h := newHarness(t, OSLinux)
	contracttest.TestUnit(t, h.unit)
}

func TestDescribe(t *testing.T) {
	for _, osName := range bothOS {
		t.Run(osName, func(t *testing.T) {
			h := newHarness(t, osName)
			d, err := h.unit.Describe(context.Background())
			if err != nil {
				t.Fatalf("Describe: %v", err)
			}
			paths, _ := PathsFor(osName)
			if d.Unit != contract.UnitVPN || d.Scope != contract.ScopeRoot {
				t.Fatalf("unit or scope wrong: %+v", d)
			}
			if !slices.Equal(d.DependsOn, []contract.UnitID{contract.UnitPackages}) {
				t.Fatalf("depends = %v", d.DependsOn)
			}
			if !slices.Equal(d.OwnedPaths, []string{paths.Resolved, paths.Status}) {
				t.Fatalf("owned paths = %v", d.OwnedPaths)
			}
			if !slices.Equal(d.OwnedStateKeys, []contract.StateKey{StateKeyRoutes}) || len(d.DeclaredEnv) != 0 {
				t.Fatalf("state keys or env wrong: %+v", d)
			}
		})
	}
	if _, err := New(Options{OS: "windows"}); !errors.Is(err, ErrUnsupportedPlatform) {
		t.Fatalf("unsupported OS: %v", err)
	}
}

// TestPlanIsReadOnly proves the preview changes nothing: no route-table,
// resolver, dead-man or transaction activity.
func TestPlanIsReadOnly(t *testing.T) {
	for _, osName := range bothOS {
		t.Run(osName, func(t *testing.T) {
			h := newHarness(t, osName)
			before := h.tx.BackingState()
			p := h.plan(h.config())
			p2 := h.plan(h.config())
			if p.Digest != p2.Digest || p.ID != p2.ID {
				t.Fatalf("plan not deterministic")
			}
			if !bytes.Equal(before, h.tx.BackingState()) {
				t.Fatalf("plan changed the transaction state")
			}
			if len(h.log.list()) != 0 || h.dns.calls+h.srv.calls != 0 || h.dead.armed != 0 {
				t.Fatalf("plan touched the host: ops=%v resolves=%d arms=%d", h.log.list(), h.dns.calls+h.srv.calls, h.dead.armed)
			}
			if len(p.Changes) != 3 || p.Changes[0].Risk != contract.RiskHigh || p.Outcome != nil {
				t.Fatalf("unexpected plan %+v", p)
			}
			if want, _ := planDigest(p); want != p.Digest {
				t.Fatalf("digest is not the canonical digest")
			}
			if len(p.BlockedBy) != 0 {
				t.Fatalf("fully wired unit reported blockers %v", p.BlockedBy)
			}
		})
	}
}

func TestPlanDisabledIsSkipped(t *testing.T) {
	h := newHarness(t, OSLinux)
	p := h.plan(map[contract.ConfigKey]string{})
	if p.Outcome == nil || *p.Outcome != contract.OutcomeSkipped || len(p.Changes) != 0 {
		t.Fatalf("disabled plan = %+v", p)
	}
	if err := h.apply(p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(h.tx.Changes()) != 0 || len(h.log.list()) != 0 {
		t.Fatalf("disabled apply changed something")
	}
	res, err := h.unit.Verify(context.Background(), p)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: %+v %v", res, err)
	}
}

func TestPlanBlockersAndRefusals(t *testing.T) {
	u, err := New(Options{OS: OSLinux, Files: &txFiles{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := newHarness(t, OSLinux)
	p, err := u.Plan(context.Background(), h.inputs(h.config()))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(p.BlockedBy) != 2 {
		t.Fatalf("an unwired unit must list its blockers: %v", p.BlockedBy)
	}
	in := h.inputs(h.config())
	in.Platform.OS = OSLinux
	mac := newHarness(t, OSMacOS)
	if _, err := mac.unit.Plan(context.Background(), in); !errors.Is(err, ErrUnsupportedPlatform) {
		t.Fatalf("platform mismatch: %v", err)
	}
	cfg := h.config()
	cfg["network.vpn.destination.db.kind"] = string(KindCloudCluster)
	cfg["network.vpn.destination.db.targets"] = "project-one"
	if _, err := h.unit.Plan(context.Background(), h.inputs(cfg)); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("cloud-cluster with no source: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.unit.Plan(ctx, h.inputs(h.config())); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled plan: %v", err)
	}
}

// TestLifecycle runs apply, verify, status, re-apply and revert on both
// OSes (AC-4, AC-5).
func TestLifecycle(t *testing.T) {
	for _, osName := range bothOS {
		t.Run(osName, func(t *testing.T) {
			h := newHarness(t, osName)
			ctx := context.Background()
			p := h.plan(h.config())
			if err := h.apply(p); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			if h.table.count() != 4 {
				t.Fatalf("routes = %d, want 4", h.table.count())
			}
			ops := h.log.list()
			if ops[0] != "arm" || ops[len(ops)-1] != "rearm" || h.dead.armed != 1 {
				t.Fatalf("dead-man order wrong: %v", ops)
			}
			for _, g := range h.dead.guards {
				if g.Unit != contract.UnitVPN || g.Change != ChangeVPNRoutes || g.PlanDigest != p.Digest {
					t.Fatalf("guard = %+v", g)
				}
			}
			paths := h.unit.Paths()
			resolved, ok := h.tx.File(paths.Resolved)
			if !ok || resolved.Perm != resolvedPerm || resolved.Owner != (contract.Owner{}) {
				t.Fatalf("resolved file missing or wrong mode: %+v", resolved)
			}
			statusFile, ok := h.tx.File(paths.Status)
			if !ok || statusFile.Perm != statusPerm {
				t.Fatalf("status file missing or wrong mode")
			}
			st, err := DecodeStatus(statusFile.Data)
			if err != nil || st.State != StateUp || st.RoutesWanted != 4 || st.RoutesPresent != 4 {
				t.Fatalf("status = %+v %v", st, err)
			}

			res, err := h.unit.Verify(ctx, p)
			if err != nil || res.Outcome != contract.OutcomeVerified {
				t.Fatalf("Verify: %+v %v", res, err)
			}
			status, err := h.unit.Status(ctx)
			if err != nil || !status.Applied || len(status.Drift) != 0 {
				t.Fatalf("Status: %+v %v", status, err)
			}

			changes := len(h.tx.Changes())
			h.now = h.now.Add(1)
			if err := h.apply(p); err != nil {
				t.Fatalf("second Apply: %v", err)
			}
			if len(h.tx.Changes()) != changes || h.dead.armed != 1 {
				t.Fatalf("re-apply was not a no-op: %d changes, %d arms", len(h.tx.Changes())-changes, h.dead.armed)
			}

			receipt := h.receipt(p)
			if err := h.unit.Revert(ctx, h.tx, receipt); err != nil {
				t.Fatalf("Revert: %v", err)
			}
			if h.table.count() != 0 || h.dead.armed != 2 {
				t.Fatalf("revert left %d routes, %d arms", h.table.count(), h.dead.armed)
			}
			revertOps := h.log.list()[len(ops):]
			if revertOps[0] != "arm" || revertOps[len(revertOps)-1] != "rearm" {
				t.Fatalf("revert did not arm before the route change: %v", revertOps)
			}
			if _, ok := h.tx.File(paths.Resolved); ok {
				t.Fatalf("resolved file left after revert")
			}
			if _, ok := h.tx.File(paths.Status); ok {
				t.Fatalf("status file left after revert")
			}
			status, err = h.unit.Status(ctx)
			if err != nil || status.Applied {
				t.Fatalf("Status after revert: %+v %v", status, err)
			}

			changes = len(h.tx.Changes())
			if err := h.unit.Revert(ctx, h.tx, receipt); err != nil {
				t.Fatalf("second Revert: %v", err)
			}
			if len(h.tx.Changes()) != changes || h.dead.armed != 2 {
				t.Fatalf("repeated revert was not a no-op")
			}
		})
	}
}

func TestApplyFollowsDestinationChanges(t *testing.T) {
	h := newHarness(t, OSLinux)
	if err := h.apply(h.plan(h.config())); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	h.dns.addrs["api"] = []netip.Addr{pub4(1), pub4(4)}
	if err := h.apply(h.plan(h.config())); err != nil {
		t.Fatalf("Apply after DNS change: %v", err)
	}
	live, _ := h.table.Managed(context.Background())
	want := []netip.Prefix{host(pub4(1)), host(pub4(2)), host(pub4(3)), host(pub4(4))}
	if !slices.Equal(live, want) || h.dead.armed != 2 {
		t.Fatalf("routes = %v, arms = %d", live, h.dead.armed)
	}
}

// TestApplyArmFailureChangesNothing covers AC-5: no route changes when the
// dead-man timer cannot be armed.
func TestApplyArmFailureChangesNothing(t *testing.T) {
	h := newHarness(t, OSLinux)
	h.dead.armErr = errInjected
	err := h.apply(h.plan(h.config()))
	if !errors.Is(err, ErrDeadManArm) || !errors.Is(err, errInjected) {
		t.Fatalf("got %v", err)
	}
	if h.table.count() != 0 || len(h.tx.Changes()) != 0 {
		t.Fatalf("routes or files changed after a failed arm")
	}
}

func TestApplyWithoutSafeguards(t *testing.T) {
	h := newHarness(t, OSLinux)
	u, err := New(Options{OS: OSLinux, Files: h.files, Sources: map[Kind]Source{KindDNS: h.dns, KindSRV: h.srv}, Routes: h.unit.opts.Routes, Table: h.table})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p, err := u.Plan(context.Background(), h.inputs(h.config()))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := u.Apply(context.Background(), h.tx, p); !errors.Is(err, ErrDeadManUnavailable) {
		t.Fatalf("no dead-man: %v", err)
	}
	noRoutes, _ := New(Options{OS: OSLinux, Files: h.files, Sources: map[Kind]Source{KindDNS: h.dns, KindSRV: h.srv}, DeadMan: h.dead})
	p, _ = noRoutes.Plan(context.Background(), h.inputs(h.config()))
	if err := noRoutes.Apply(context.Background(), h.tx, p); !errors.Is(err, ErrRoutesUnavailable) {
		t.Fatalf("no route provider: %v", err)
	}
	if h.table.count() != 0 || len(h.tx.Changes()) != 0 || h.dns.calls != 0 {
		t.Fatalf("refused apply touched something")
	}
}

// TestApplyRefusesUnsafeAddresses covers AC-1 and AC-2 at the unit level.
func TestApplyRefusesUnsafeAddresses(t *testing.T) {
	tests := []struct {
		name  string
		addrs []netip.Addr
		prot  Protected
		want  Reason
	}{
		{"private", []netip.Addr{pub4(1), priv4(9)}, Protected{}, ReasonPrivate},
		{"cgnat", []netip.Addr{a4(100, 64, 1, 1)}, Protected{}, ReasonSharedAddress},
		{"loopback v6", []netip.Addr{netip.IPv6Loopback()}, Protected{}, ReasonLoopback},
		{"local route", []netip.Addr{pub4(1)}, Protected{Routes: []netip.Prefix{netip.PrefixFrom(pub4(0), 24)}}, ReasonLocalRoute},
		{"gateway", []netip.Addr{pub4(1)}, Protected{Gateways: []netip.Prefix{host(pub4(1))}}, ReasonDefaultGateway},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, OSLinux)
			h.dns.addrs["api"] = tc.addrs
			h.table.prot = tc.prot
			err := h.apply(h.plan(h.config()))
			var re *RefusedError
			if !errors.As(err, &re) || re.Reason != tc.want || re.Destination != "api" {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
			assertNoAddress(t, "error", err.Error())
			assertNoAddress(t, "events", eventsText(h.tx.Events()))
			if h.table.count() != 0 || h.dead.armed != 0 || len(h.tx.Changes()) != 0 {
				t.Fatalf("a refused destination changed something")
			}
		})
	}
}

func TestApplyCapAndConfirmation(t *testing.T) {
	h := newHarness(t, OSLinux)
	cfg := h.config()
	cfg[KeyMaxRoutes] = "3"
	if err := h.apply(h.plan(cfg)); !errors.Is(err, ErrRouteCap) {
		t.Fatalf("cap: %v", err)
	}

	h.unit = h.build(Options{LargeChange: 2})
	if err := h.apply(h.plan(h.config())); !errors.Is(err, ErrConfirmationRequired) {
		t.Fatalf("no confirmer: %v", err)
	}
	no := &fakeConfirm{answer: false}
	h.unit = h.build(Options{LargeChange: 2, Confirm: no})
	if err := h.apply(h.plan(h.config())); !errors.Is(err, ErrConfirmationRequired) {
		t.Fatalf("declined: %v", err)
	}
	if h.table.count() != 0 || h.dead.armed != 0 {
		t.Fatalf("unconfirmed change applied")
	}
	yes := &fakeConfirm{answer: true}
	h.unit = h.build(Options{LargeChange: 2, Confirm: yes})
	if err := h.apply(h.plan(h.config())); err != nil {
		t.Fatalf("confirmed: %v", err)
	}
	if len(yes.asked) != 1 || yes.asked[0] != (ChangeSummary{Add: 4, Remove: 0, Total: 4}) {
		t.Fatalf("confirmation summary = %+v", yes.asked)
	}
}

func TestApplyResolveErrorsAreSanitised(t *testing.T) {
	h := newHarness(t, OSLinux)
	h.dns.err = fmt.Errorf("lookup api.example.org on %s:53: no such host", priv4(53))
	err := h.apply(h.plan(h.config()))
	var re *ResolveError
	if !errors.As(err, &re) || re.Destination != "api" || !errors.Is(err, ErrResolve) {
		t.Fatalf("got %v", err)
	}
	assertNoAddress(t, "error", err.Error())

	h.dns.err = nil
	h.dns.addrs["api"] = nil
	err = h.apply(h.plan(h.config()))
	if !errors.As(err, &re) || !re.Empty {
		t.Fatalf("empty resolution: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = sanitiseLookup(ctx, "api", errInjected)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrResolve) {
		t.Fatalf("cancelled lookup: %v", err)
	}
}

func TestApplyUnknownPlan(t *testing.T) {
	h := newHarness(t, OSLinux)
	p := h.plan(h.config())
	other := newHarness(t, OSLinux)
	if err := other.unit.Apply(context.Background(), other.tx, p); !errors.Is(err, ErrPlanUnknown) {
		t.Fatalf("foreign plan: %v", err)
	}
	p.Digest = "0000"
	if err := h.apply(p); !errors.Is(err, ErrPlanUnknown) {
		t.Fatalf("tampered digest: %v", err)
	}
	p.Unit = contract.UnitSSH
	if _, err := h.unit.Verify(context.Background(), p); !errors.Is(err, ErrPlanUnknown) {
		t.Fatalf("other unit's plan: %v", err)
	}
}

// TestApplyRouteFailureRestores shows that a route command failing mid-way
// leaves the table as it was, through the transaction's snapshot restore,
// and that a retry then succeeds.
func TestApplyRouteFailureRestores(t *testing.T) {
	h := newHarness(t, OSMacOS)
	h.table.failAdd = 3
	p := h.plan(h.config())
	if err := h.apply(p); !errors.Is(err, errInjected) {
		t.Fatalf("got %v", err)
	}
	if h.table.count() != 0 {
		t.Fatalf("partial routes left after a failed write: %d", h.table.count())
	}
	h.table.failAdd = 0
	if err := h.apply(p); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if res, err := h.unit.Verify(context.Background(), p); err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: %+v %v", res, err)
	}
}

// failingRemoveTx fails the first Remove of one path, like a revert killed
// at that step.
type failingRemoveTx struct {
	*contracttest.FakeTx
	mu   sync.Mutex
	path string
	done bool
}

func (f *failingRemoveTx) Remove(ctx context.Context, path string) error {
	f.mu.Lock()
	fail := path == f.path && !f.done
	f.done = f.done || fail
	f.mu.Unlock()
	if fail {
		return errInjected
	}
	return f.FakeTx.Remove(ctx, path) //nolint:wrapcheck // test double passes the fake's error through
}

// TestInterruptedRevertResumes covers AC-4: a revert stopped at any step
// finishes on the next run and ends at the state before the apply.
func TestInterruptedRevertResumes(t *testing.T) {
	for _, osName := range bothOS {
		t.Run(osName+"/route step", func(t *testing.T) {
			h := newHarness(t, osName)
			baseline := h.tx.BackingState()
			p := h.plan(h.config())
			if err := h.apply(p); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			h.table.failDel = 2
			if err := h.unit.Revert(context.Background(), h.tx, h.receipt(p)); !errors.Is(err, errInjected) {
				t.Fatalf("interrupted revert: %v", err)
			}
			if h.table.count() != 4 {
				t.Fatalf("a failed route step must restore the applied routes, got %d", h.table.count())
			}
			if st, _ := h.unit.Status(context.Background()); !st.Applied {
				t.Fatalf("unit must still read as applied")
			}
			h.table.failDel = 0
			if err := h.unit.Revert(context.Background(), h.tx, h.receipt(p)); err != nil {
				t.Fatalf("resumed revert: %v", err)
			}
			assertBaseline(t, h, baseline)
		})
		t.Run(osName+"/file step", func(t *testing.T) {
			h := newHarness(t, osName)
			p := h.plan(h.config())
			if err := h.apply(p); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			ftx := &failingRemoveTx{FakeTx: h.tx, path: h.unit.Paths().Resolved}
			if err := h.unit.Revert(context.Background(), ftx, h.receipt(p)); !errors.Is(err, errInjected) {
				t.Fatalf("interrupted revert: %v", err)
			}
			if h.table.count() != 0 {
				t.Fatalf("routes should be gone before the file step")
			}
			if st, _ := h.unit.Status(context.Background()); !st.Applied {
				t.Fatalf("resolved record must remain until the last step")
			}
			arms := h.dead.armed
			if err := h.unit.Revert(context.Background(), ftx, h.receipt(p)); err != nil {
				t.Fatalf("resumed revert: %v", err)
			}
			if h.dead.armed != arms {
				t.Fatalf("resume re-armed with no route change")
			}
			if _, ok := h.tx.File(h.unit.Paths().Resolved); ok {
				t.Fatalf("resolved record left after resume")
			}
		})
	}
}

func assertBaseline(t *testing.T, h *harness, baseline []byte) {
	t.Helper()
	if h.table.count() != 0 {
		t.Fatalf("routes left: %d", h.table.count())
	}
	var before, after struct {
		Declarative struct {
			Files map[string]contracttest.FileEntry `json:"files"`
		} `json:"declarative"`
	}
	if err := json.Unmarshal(baseline, &before); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	if err := json.Unmarshal(h.tx.BackingState(), &after); err != nil {
		t.Fatalf("state: %v", err)
	}
	if len(before.Declarative.Files) != len(after.Declarative.Files) {
		t.Fatalf("files differ from the baseline: %d vs %d", len(before.Declarative.Files), len(after.Declarative.Files))
	}
}

func TestRevertRefusals(t *testing.T) {
	h := newHarness(t, OSLinux)
	p := h.plan(h.config())
	r := h.receipt(p)
	r.Unit = contract.UnitSSH
	if err := h.unit.Revert(context.Background(), h.tx, r); !errors.Is(err, ErrReceiptMismatch) {
		t.Fatalf("foreign receipt: %v", err)
	}
	if err := h.apply(p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	noDead, _ := New(Options{OS: OSLinux, Files: h.files, Routes: h.unit.opts.Routes, Table: h.table})
	if err := noDead.Revert(context.Background(), h.tx, h.receipt(p)); !errors.Is(err, ErrDeadManUnavailable) {
		t.Fatalf("revert without dead-man: %v", err)
	}
	noRoutes, _ := New(Options{OS: OSLinux, Files: h.files, DeadMan: h.dead})
	if err := noRoutes.Revert(context.Background(), h.tx, h.receipt(p)); !errors.Is(err, ErrRoutesUnavailable) {
		t.Fatalf("revert without routes: %v", err)
	}
	if h.table.count() != 4 {
		t.Fatalf("refused revert changed routes")
	}
}

func TestStatusReportsDrift(t *testing.T) {
	h := newHarness(t, OSLinux)
	p := h.plan(h.config())
	if err := h.apply(p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	delete(h.table.routes, host(pub4(2)))
	h.table.routes[host(pub4(99))] = true
	st, err := h.unit.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(st.Drift) != 2 || !strings.Contains(st.Drift[0], "destination db") {
		t.Fatalf("drift = %v", st.Drift)
	}
	assertNoAddress(t, "drift", strings.Join(st.Drift, "\n"))
	res, err := h.unit.Verify(context.Background(), p)
	if err != nil || res.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify must fail on drift: %+v %v", res, err)
	}
	b, _ := json.Marshal(res)
	assertNoAddress(t, "verify result", string(b))
}

// TestNoAddressInOutput covers AC-2: plans, events, the published status,
// verify results and status carry names and counts only. Only the
// root-only resolved record (0600) holds addresses.
func TestNoAddressInOutput(t *testing.T) {
	for _, osName := range bothOS {
		t.Run(osName, func(t *testing.T) {
			h := newHarness(t, osName)
			p := h.plan(h.config())
			pj, _ := json.Marshal(p)
			assertNoAddress(t, "plan", string(pj))
			if err := h.apply(p); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			res, _ := h.unit.Verify(context.Background(), p)
			rj, _ := json.Marshal(res)
			assertNoAddress(t, "verify", string(rj))
			st, _ := h.unit.Status(context.Background())
			sj, _ := json.Marshal(st)
			assertNoAddress(t, "status", string(sj))
			statusFile, _ := h.tx.File(h.unit.Paths().Status)
			assertNoAddress(t, "published status", string(statusFile.Data))
			if err := h.unit.Revert(context.Background(), h.tx, h.receipt(p)); err != nil {
				t.Fatalf("Revert: %v", err)
			}
			assertNoAddress(t, "events", eventsText(h.tx.Events()))
			assertNoAddress(t, "sink", eventsText(h.sink.Events()))
			for _, c := range h.tx.Changes() {
				assertNoAddress(t, "receipt change", c.Target)
			}
		})
	}
}

func TestSourcesOverResolver(t *testing.T) {
	r := &fakeResolver{
		hosts: map[string][]netip.Addr{"api.example.org": {pub4(1)}, "db1.example.org": {pub4(2)}, "db2.example.org": {pub6(2)}},
		srv:   map[string][]string{"_db._tcp.example.org": {"db1.example.org", "db2.example.org"}},
	}
	ctx := context.Background()
	got, err := DNSSource{Resolver: r}.Resolve(ctx, Destination{Name: "api", Targets: []string{"api.example.org"}})
	if err != nil || !slices.Equal(got, []netip.Addr{pub4(1)}) {
		t.Fatalf("dns: %v %v", got, err)
	}
	got, err = SRVSource{Resolver: r}.Resolve(ctx, Destination{Name: "db", Targets: []string{"_db._tcp.example.org"}})
	if err != nil || len(got) != 2 {
		t.Fatalf("srv: %v %v", got, err)
	}
	_, err = DNSSource{Resolver: r}.Resolve(ctx, Destination{Name: "x", Targets: []string{"missing.example.org"}})
	var re *ResolveError
	if !errors.As(err, &re) || re.Destination != "x" {
		t.Fatalf("missing host: %v", err)
	}
	if _, ok := DefaultSources()[KindCloudCluster]; ok {
		t.Fatalf("cloud-cluster must have no built-in source")
	}
}
