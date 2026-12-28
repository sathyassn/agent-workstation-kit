package engine_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// TestStaleTransitiveDependantsAndReverify covers TSK-020 AC-3: when a unit is
// restored after a failure or reverted, every applied unit that depends on it
// directly or transitively is marked stale in the persisted unit index, blocks
// subsequent applies until re-verified, and ReverifyStale checks them in
// dependency order (reapplying any unit whose Verify fails).
func TestStaleTransitiveDependantsAndReverify(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	eng, _ := w.engine(t)

	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{KitVersion: "1.0.0"}); err != nil {
		t.Fatalf("RecordBaselinePoint: %v", err)
	}

	const (
		shellF    = "/etc/wskit-test/stale-shell.conf"
		rtF       = "/etc/wskit-test/stale-rt.conf"
		toolsF    = "/etc/wskit-test/stale-tools.conf"
		settingsF = "/etc/wskit-test/stale-settings.conf"
		tunnelF   = "/etc/wskit-test/stale-tunnel.conf"
	)
	owner := testOwner()
	failShell := false
	var verifyOrder []contract.UnitID

	uShell := &fixtureUnit{
		id: contract.UnitShell, ownedPaths: []string{shellF},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			if err := tx.WriteFile(ctx, shellF, []byte("shell-ok\n"), 0o600, owner); err != nil {
				return err
			}
			if failShell {
				return errors.New("simulated shell failure")
			}
			return nil
		},
	}
	uRT := &fixtureUnit{
		id: contract.UnitRuntimes, deps: []contract.UnitID{contract.UnitShell}, ownedPaths: []string{rtF},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, rtF, []byte("rt-ok\n"), 0o600, owner)
		},
		verifyFn: func(_ context.Context, _ contract.Plan) (contract.Result, error) {
			verifyOrder = append(verifyOrder, contract.UnitRuntimes)
			return contract.Result{Unit: contract.UnitRuntimes, Outcome: contract.OutcomeVerified}, nil
		},
	}
	toolsNeedsReapply := true
	uTools := &fixtureUnit{
		id: contract.UnitTools, deps: []contract.UnitID{contract.UnitRuntimes}, ownedPaths: []string{toolsF},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			toolsNeedsReapply = false
			return tx.WriteFile(ctx, toolsF, []byte("tools-ok\n"), 0o600, owner)
		},
		verifyFn: func(_ context.Context, _ contract.Plan) (contract.Result, error) {
			verifyOrder = append(verifyOrder, contract.UnitTools)
			if toolsNeedsReapply {
				return contract.Result{Unit: contract.UnitTools, Outcome: contract.OutcomeFailed}, nil
			}
			return contract.Result{Unit: contract.UnitTools, Outcome: contract.OutcomeVerified}, nil
		},
	}
	uSettings := &fixtureUnit{
		id: contract.UnitAgentSettings, deps: []contract.UnitID{contract.UnitTools}, ownedPaths: []string{settingsF},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, settingsF, []byte("settings-ok\n"), 0o600, owner)
		},
		verifyFn: func(_ context.Context, _ contract.Plan) (contract.Result, error) {
			verifyOrder = append(verifyOrder, contract.UnitAgentSettings)
			return contract.Result{Unit: contract.UnitAgentSettings, Outcome: contract.OutcomeVerified}, nil
		},
	}
	uTunnel := &fixtureUnit{
		id: contract.UnitBrowserTunnel, ownedPaths: []string{tunnelF},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, tunnelF, []byte("tunnel-ok\n"), 0o600, owner)
		},
	}

	units := map[contract.UnitID]*fixtureUnit{
		uShell.id: uShell, uRT.id: uRT, uTools.id: uTools, uSettings.id: uSettings, uTunnel.id: uTunnel,
	}
	for _, u := range []*fixtureUnit{uShell, uRT, uTools, uSettings, uTunnel} {
		if err := eng.Apply(ctx, u, u.plan()); err != nil {
			t.Fatalf("Apply %s: %v", u.id, err)
		}
	}

	// Trigger a failed apply + restore on shell -> marks transitive closure stale.
	failShell = true
	if err := eng.Apply(ctx, uShell, uShell.plan()); !errors.Is(err, engine.ErrApplyFailed) {
		t.Fatalf("failed shell Apply = %v, want ErrApplyFailed", err)
	}
	failShell = false

	// Brand-new Engine instance (no in-memory state) sees persisted stale marks.
	freshEng, _ := w.engine(t)
	stale, err := freshEng.StaleUnits(ctx)
	if err != nil {
		t.Fatalf("StaleUnits: %v", err)
	}
	gotStale := make([]contract.UnitID, len(stale))
	for i, s := range stale {
		gotStale[i] = s.Unit
		if s.Cause != contract.UnitShell {
			t.Errorf("stale unit %s cause = %s, want shell", s.Unit, s.Cause)
		}
	}
	wantStale := []contract.UnitID{contract.UnitAgentSettings, contract.UnitRuntimes, contract.UnitTools}
	if !slices.Equal(gotStale, wantStale) {
		t.Fatalf("StaleUnits = %v, want %v (browser-tunnel must not be stale)", gotStale, wantStale)
	}

	// Applying a stale dependant or a unit depending on a stale unit is refused with ErrStaleDependant.
	if err := freshEng.Apply(ctx, uTools, uTools.plan()); !errors.Is(err, engine.ErrStaleDependant) {
		t.Fatalf("Apply(tools) while stale = %v, want ErrStaleDependant", err)
	} else if engine.ExitCode(err) != contract.ExitRecoveryBlocks {
		t.Fatalf("ExitCode = %d, want %d", engine.ExitCode(err), contract.ExitRecoveryBlocks)
	}
	uMCP := &fixtureUnit{
		id: contract.UnitMCP, deps: []contract.UnitID{contract.UnitAgentSettings},
		ownedPaths: []string{"/etc/wskit-test/stale-mcp.conf"},
	}
	if err := freshEng.Apply(ctx, uMCP, uMCP.plan()); !errors.Is(err, engine.ErrStaleDependant) {
		t.Fatalf("Apply(mcp) with stale dependency = %v, want ErrStaleDependant", err)
	}

	// ReverifyStale runs in topological order: runtimes -> tools (verify fails -> reapplies) -> agent-settings.
	toolsNeedsReapply = true
	verifyOrder = nil
	freshEng.CheckAfterApply(look(true))
	res, err := freshEng.ReverifyStale(ctx, mapResolver(units))
	if err != nil {
		t.Fatalf("ReverifyStale: %v", err)
	}
	if len(res) != 3 {
		t.Fatalf("ReverifyStale results = %+v, want 3", res)
	}
	if res[0].Unit != contract.UnitRuntimes || res[0].Reapplied {
		t.Errorf("res[0] = %+v, want runtimes verified without reapply", res[0])
	}
	if res[1].Unit != contract.UnitTools || !res[1].Reapplied {
		t.Errorf("res[1] = %+v, want tools reapplied after failed verify", res[1])
	}
	if res[2].Unit != contract.UnitAgentSettings || res[2].Reapplied {
		t.Errorf("res[2] = %+v, want agent-settings verified without reapply", res[2])
	}

	// Fresh Engine sees zero stale units, and applying mcp now succeeds.
	verifyEng, _ := w.engine(t)
	if staleAfter, err := verifyEng.StaleUnits(ctx); err != nil || len(staleAfter) != 0 {
		t.Fatalf("StaleUnits after ReverifyStale = (%+v, %v), want empty", staleAfter, err)
	}
	if err := verifyEng.Apply(ctx, uMCP, uMCP.plan()); err != nil {
		t.Fatalf("Apply(mcp) after ReverifyStale: %v", err)
	}
}

// TestRevertMarksRemainingDependantsStale verifies that reverting a unit to an
// earlier point marks every still-applied transitive dependant stale.
func TestRevertMarksRemainingDependantsStale(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	eng, _ := w.engine(t)

	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{KitVersion: "1.0.0"}); err != nil {
		t.Fatal(err)
	}
	const (
		shellF = "/etc/wskit-test/rev-stale-shell.conf"
		rtF    = "/etc/wskit-test/rev-stale-rt.conf"
		toolsF = "/etc/wskit-test/rev-stale-tools.conf"
	)
	owner := testOwner()
	shellVer := "v1\n"
	uShell := &fixtureUnit{
		id: contract.UnitShell, ownedPaths: []string{shellF},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, shellF, []byte(shellVer), 0o600, owner)
		},
	}
	uRT := &fixtureUnit{
		id: contract.UnitRuntimes, deps: []contract.UnitID{contract.UnitShell}, ownedPaths: []string{rtF},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, rtF, []byte("rt\n"), 0o600, owner)
		},
	}
	uTools := &fixtureUnit{
		id: contract.UnitTools, deps: []contract.UnitID{contract.UnitRuntimes}, ownedPaths: []string{toolsF},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, toolsF, []byte("tools\n"), 0o600, owner)
		},
	}
	units := map[contract.UnitID]*fixtureUnit{uShell.id: uShell, uRT.id: uRT, uTools.id: uTools}

	// Apply shell(v1), runtimes, tools -> record point sp-1.
	for _, u := range []*fixtureUnit{uShell, uRT, uTools} {
		if err := eng.Apply(ctx, u, u.plan()); err != nil {
			t.Fatalf("Apply %s: %v", u.id, err)
		}
	}
	pt1, err := eng.RecordPoint(ctx, engine.PointSpec{ID: "sp-agent-0001", Stage: contract.StageAgent, Stable: true})
	if err != nil {
		t.Fatalf("RecordPoint: %v", err)
	}
	// Apply a second shell receipt (v2) after sp-1.
	shellVer = "v2\n"
	if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
		t.Fatalf("Apply shell v2: %v", err)
	}

	// Preview shows runtimes and tools will be marked stale when shell's v2 receipt is undone.
	plan, err := eng.PlanRevert(ctx, pt1.ID, engine.RevertOptions{})
	if err != nil {
		t.Fatalf("PlanRevert: %v", err)
	}
	if !slices.Equal(plan.StaleAfter, []contract.UnitID{contract.UnitRuntimes, contract.UnitTools}) {
		t.Fatalf("PlanRevert.StaleAfter = %v, want [runtimes tools]", plan.StaleAfter)
	}

	// Execute revert to sp-1: only shell's v2 receipt is undone; runtimes and tools stay applied and are marked stale.
	res, err := eng.RevertTo(ctx, pt1.ID, mapResolver(units), engine.RevertOptions{})
	if err != nil {
		t.Fatalf("RevertTo: %v", err)
	}
	if !slices.Equal(res.StaleMarked, []contract.UnitID{contract.UnitRuntimes, contract.UnitTools}) {
		t.Fatalf("StaleMarked = %v, want [runtimes tools]", res.StaleMarked)
	}
	gotShell, err := os.ReadFile(filepath.Join(w.root, shellF))
	if err != nil || string(gotShell) != "v1\n" {
		t.Fatalf("shell file after revert = (%q, %v), want v1", string(gotShell), err)
	}

	// Fresh Engine confirms runtimes and tools are persisted as stale and block Apply until re-verified.
	freshEng, _ := w.engine(t)
	if err := freshEng.Apply(ctx, uTools, uTools.plan()); !errors.Is(err, engine.ErrStaleDependant) {
		t.Fatalf("Apply(tools) while stale = %v, want ErrStaleDependant", err)
	}
	freshEng.CheckAfterApply(look(true))
	if _, err := freshEng.ReverifyStale(ctx, mapResolver(units)); err != nil {
		t.Fatalf("ReverifyStale: %v", err)
	}
	if err := freshEng.Apply(ctx, uTools, uTools.plan()); err != nil {
		t.Fatalf("Apply(tools) after reverify: %v", err)
	}
}
