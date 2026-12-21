package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

type rootFixtureUnit struct {
	*fixtureUnit
}

func (u *rootFixtureUnit) CheckPreconditions(_ context.Context, _ contract.Plan) error {
	return nil
}

func newSymlinkedFixtureWorld(t *testing.T, scope contract.Scope, isRoot bool) (*world, *engine.Engine, func() *engine.Engine) {
	t.Helper()
	realBase := t.TempDir()
	linkBase := filepath.Join(t.TempDir(), "sym-base")
	if err := os.Symlink(realBase, linkBase); err != nil {
		t.Fatalf("symlink temp base: %v", err)
	}
	w := worldAt(linkBase)
	if err := os.MkdirAll(w.root, 0o750); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	seedPublicBaselineReceipt(t, w.pubDir)

	now := time.Date(2026, 11, 21, 16, 0, 0, 0, time.UTC)
	advance := func() time.Time {
		now = now.Add(time.Minute)
		return now
	}
	reopen := func() *engine.Engine {
		self := w.table.Spawn()
		opts := engine.Options{
			JournalDir:      w.journal,
			HostLock:        w.hostLock,
			Root:            w.root,
			PublicExportDir: w.pubDir,
			Scope:           scope,
			Containment:     w.cont,
			Inspector:       w.table.Inspector(self),
			Now:             advance,
			LookupEnv:       func(string) (string, bool) { return "", false },
		}
		engine.SetIsRootForTest(&opts, isRoot)
		eng, err := engine.New(opts)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		return eng
	}
	return w, reopen(), reopen
}

func makeFileStateCollector(root string, paths []string) func(context.Context) (contract.StateView, error) {
	return func(_ context.Context) (contract.StateView, error) {
		files := make([]contract.FileEntry, 0, len(paths))
		for _, p := range paths {
			full := filepath.Join(root, p)
			data, err := os.ReadFile(full) //nolint:gosec // test temp root
			if errors.Is(err, os.ErrNotExist) {
				files = append(files, contract.FileEntry{Path: p, Kind: contract.StateFileAbsent})
				continue
			}
			if err != nil {
				return contract.StateView{}, err
			}
			files = append(files, contract.FileEntry{
				Path:   p,
				Kind:   contract.StateFileRegular,
				Mode:   0o600,
				Digest: sha256Hex(data),
			})
		}
		return contract.StateView{Files: files}, nil
	}
}

func makeDiskStatCollector(root string, paths []string) func(context.Context) (contract.StateView, error) {
	return func(_ context.Context) (contract.StateView, error) {
		files := make([]contract.FileEntry, 0, len(paths))
		for _, p := range paths {
			full := filepath.Join(root, p)
			info, err := os.Lstat(full)
			if errors.Is(err, os.ErrNotExist) {
				files = append(files, contract.FileEntry{Path: p, Kind: contract.StateFileAbsent})
				continue
			}
			if err != nil {
				return contract.StateView{}, err
			}
			data, err := os.ReadFile(full) //nolint:gosec // test temp root
			if err != nil {
				return contract.StateView{}, err
			}
			files = append(files, contract.FileEntry{
				Path:   p,
				Kind:   contract.StateFileRegular,
				Mode:   info.Mode().Perm(),
				UID:    os.Getuid(),
				GID:    os.Getgid(),
				Digest: sha256Hex(data),
			})
		}
		return contract.StateView{Files: files}, nil
	}
}

// TestUnmanageAndAdoptChangeRecordsOnlyNeverMachine covers TSK-025 AC-1 and
// EPC-005 AC-7/AC-8: unmanage and adopt mutate journal/config records only,
// never touch the machine, preserve foreign content around marked blocks,
// preserve unrelated local config settings, and persist cleanly across fresh
// Engine instances on macOS-style symlinked paths.
func TestUnmanageAndAdoptChangeRecordsOnlyNeverMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
	const (
		sharedFile = "/srv/accounts/agent/.zshrc"
		shellFile  = "/srv/accounts/agent/.config/shell.conf"
	)
	if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
		t.Fatal(err)
	}
	foreignBefore := "# foreign header\nexport USER_KEEP=1\n"
	foreignAfter := "# foreign footer\nexport USER_TAIL=2\n"
	initialShared := foreignBefore + foreignAfter
	if err := os.WriteFile(filepath.Join(w.root, sharedFile), []byte(initialShared), 0o600); err != nil {
		t.Fatal(err)
	}

	collect := makeFileStateCollector(w.root, []string{sharedFile, shellFile})
	baseState, err := collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
		Record:     &contract.BaselineRecord{Label: contract.BaselineLabelPreKit, Scope: contract.ScopeUser, State: baseState},
		KitVersion: "1.0.0-alpha.1",
	}); err != nil {
		t.Fatalf("RecordBaselinePoint: %v", err)
	}

	uShell := &fixtureUnit{
		id:         contract.UnitShell,
		scope:      contract.ScopeUser,
		ownedPaths: []string{sharedFile, shellFile},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			if err := tx.EnsureBlock(ctx, sharedFile, contract.ManagedBlock{
				ID:    "wskit-shell",
				Begin: "# wskit-shell begin",
				End:   "# wskit-shell end",
				Body:  "export WSKIT_SHELL=1\n",
			}); err != nil {
				return err
			}
			return tx.WriteFile(ctx, shellFile, []byte("shell-v1\n"), 0o600, testOwner())
		},
	}
	resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})

	if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
		t.Fatalf("Apply shell: %v", err)
	}
	if _, err := eng.RecordPoint(ctx, engine.PointSpec{
		ID:         "sp-agent-0001",
		Stage:      contract.StageAgent,
		Stable:     true,
		KitVersion: "1.0.0-alpha.1",
	}); err != nil {
		t.Fatalf("RecordPoint: %v", err)
	}

	appliedShared, err := os.ReadFile(filepath.Join(w.root, sharedFile)) //nolint:gosec // test temp root
	if err != nil {
		t.Fatal(err)
	}
	appliedShell, err := os.ReadFile(filepath.Join(w.root, shellFile)) //nolint:gosec // test temp root
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(appliedShared), initialShared) {
		t.Fatalf("foreign content altered by apply: %q", string(appliedShared))
	}

	// Preview unmanage: read-only, does not write tombstone or alter machine.
	unmPlan, err := eng.PlanUnmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{
		Reason:       "operator taking over shell",
		CollectState: collect,
	})
	if err != nil {
		t.Fatalf("PlanUnmanage: %v", err)
	}
	if unmPlan.Unit != contract.UnitShell || len(unmPlan.Receipts) != 1 || !slices.Equal(unmPlan.PointRefs, []engine.PointID{"sp-agent-0001"}) {
		t.Fatalf("unexpected UnmanagePlan: %+v", unmPlan)
	}
	if len(unmPlan.AcceptedExceptions) != 2 || len(unmPlan.Digest) != 64 {
		t.Fatalf("expected 2 bound exceptions and 64-hex digest, got %+v", unmPlan)
	}
	if tb, err := eng.Tombstone(ctx, contract.UnitShell); err != nil || tb != nil {
		t.Fatalf("PlanUnmanage must not write tombstone: tb=%+v err=%v", tb, err)
	}

	// Unmanage applies to records only.
	unmRes, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{
		Reason:       "operator taking over shell",
		Operator:     "ops",
		CollectState: collect,
	})
	if err != nil {
		t.Fatalf("Unmanage: %v", err)
	}
	if uShell.applyCalls != 1 || uShell.revertCalls != 0 {
		t.Fatalf("Unmanage must never invoke Apply/Revert: apply=%d revert=%d", uShell.applyCalls, uShell.revertCalls)
	}
	afterUnmShared, err := os.ReadFile(filepath.Join(w.root, sharedFile)) //nolint:gosec // test temp root
	if err != nil {
		t.Fatal(err)
	}
	afterUnmShell, err := os.ReadFile(filepath.Join(w.root, shellFile)) //nolint:gosec // test temp root
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(appliedShared, afterUnmShared) || !bytes.Equal(appliedShell, afterUnmShell) {
		t.Fatalf("Unmanage altered machine files!")
	}

	// Fresh Engine instance sees active membership removed and tombstone persisted.
	fresh1 := reopen()
	applied, err := fresh1.AppliedUnits(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 0 {
		t.Fatalf("expected no active units after unmanage, got %+v", applied)
	}
	gotTB, err := fresh1.Tombstone(ctx, contract.UnitShell)
	if err != nil || gotTB == nil {
		t.Fatalf("fresh Engine missing tombstone: tb=%+v err=%v", gotTB, err)
	}
	if !slices.Equal(gotTB.Receipts, unmRes.Tombstone.Receipts) || len(gotTB.AcceptedExceptions) != 2 {
		t.Fatalf("fresh Engine tombstone mismatch: %+v", gotTB)
	}

	// Prepare a local (non-fleet) config with existing unrelated settings.
	localCfg := filepath.Join(t.TempDir(), "workstation.toml")
	if err := os.WriteFile(localCfg, []byte("purpose = \"developer\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Preview adopt: read-only, does not alter config, tombstones or machine.
	adoptOpts := engine.AdoptOptions{
		ConfigPath:   localCfg,
		ConfigValues: map[string]any{"managed_by": "adopted", "shell": "zsh"},
	}
	adoptPlan, err := fresh1.PlanAdopt(ctx, contract.UnitShell, resolver, adoptOpts)
	if err != nil {
		t.Fatalf("PlanAdopt: %v", err)
	}
	if adoptPlan.DraftOnly || !adoptPlan.WasTombstoned || len(adoptPlan.PreservedHistory) != 1 {
		t.Fatalf("unexpected AdoptPlan: %+v", adoptPlan)
	}

	// Apply local user-scope adopt: updates records and local config only.
	adoptRes, err := fresh1.Adopt(ctx, contract.UnitShell, resolver, adoptOpts)
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}
	if !adoptRes.Applied || adoptRes.Drafted || !adoptRes.WasTombstoned || !adoptRes.ConfigUpdated {
		t.Fatalf("unexpected AdoptResult: %+v", adoptRes)
	}
	if uShell.applyCalls != 1 || uShell.revertCalls != 0 {
		t.Fatalf("Adopt must never invoke Apply/Revert: apply=%d revert=%d", uShell.applyCalls, uShell.revertCalls)
	}
	afterAdoptShared, err := os.ReadFile(filepath.Join(w.root, sharedFile)) //nolint:gosec // test temp root
	if err != nil {
		t.Fatal(err)
	}
	afterAdoptShell, err := os.ReadFile(filepath.Join(w.root, shellFile)) //nolint:gosec // test temp root
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(appliedShared, afterAdoptShared) || !bytes.Equal(appliedShell, afterAdoptShell) {
		t.Fatalf("Adopt altered machine files!")
	}

	// Existing local config key preserved alongside newly adopted unit section.
	cfgBytes, err := os.ReadFile(localCfg) //nolint:gosec // test temp file
	if err != nil {
		t.Fatal(err)
	}
	cfgText := string(cfgBytes)
	if !strings.Contains(cfgText, `purpose = "developer"`) || !strings.Contains(cfgText, `managed_by = "adopted"`) {
		t.Fatalf("adopted local config did not preserve existing settings and add unit table:\n%s", cfgText)
	}

	// Fresh Engine instance sees active membership restored with preserved history
	// plus the new adopt receipt, and tombstone cleared.
	fresh2 := reopen()
	applied2, err := fresh2.AppliedUnits(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied2) != 1 || applied2[0].Unit != contract.UnitShell || len(applied2[0].Receipts) != 2 {
		t.Fatalf("fresh Engine applied units after adopt = %+v, want shell with 2 receipts", applied2)
	}
	if tbs, err := fresh2.Tombstones(ctx); err != nil || len(tbs) != 0 {
		t.Fatalf("expected tombstones cleared after adopt, got %+v (err=%v)", tbs, err)
	}
}

// TestRevertToBaselinePassesAfterUnmanageAndPreservesHistoryAndPoints covers
// TSK-025 AC-2 and EPC-005 AC-4/AC-8/AC-9: unmanage preserves receipt history,
// point references, kept .deb files across Prune, and bound match exceptions so
// revert --to baseline reverts remaining active units, leaves unmanaged files
// and foreign content untouched, passes CompareMatchDigest, and fails closed if
// a tombstoned file is tampered with afterwards.
func TestRevertToBaselinePassesAfterUnmanageAndPreservesHistoryAndPoints(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
	const (
		sharedFile  = "/srv/accounts/agent/.zshrc"
		shellFile   = "/srv/accounts/agent/.config/shell.conf"
		runtimeFile = "/srv/accounts/agent/.config/runtimes.conf"
	)
	if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
		t.Fatal(err)
	}
	foreignShared := "# operator owned header\nexport PROMPT=custom\n"
	if err := os.WriteFile(filepath.Join(w.root, sharedFile), []byte(foreignShared), 0o600); err != nil {
		t.Fatal(err)
	}

	collect := makeFileStateCollector(w.root, []string{sharedFile, shellFile, runtimeFile})
	baseState, err := collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
		Record:     &contract.BaselineRecord{Label: contract.BaselineLabelPreKit, Scope: contract.ScopeUser, State: baseState},
		KitVersion: "1.0.0-alpha.1",
	}); err != nil {
		t.Fatalf("RecordBaselinePoint: %v", err)
	}

	uShell := &fixtureUnit{
		id:         contract.UnitShell,
		scope:      contract.ScopeUser,
		ownedPaths: []string{sharedFile, shellFile},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			if err := tx.EnsureBlock(ctx, sharedFile, contract.ManagedBlock{
				ID:    "wskit-shell",
				Begin: "# wskit-shell begin",
				End:   "# wskit-shell end",
				Body:  "export PATH=/srv/tools/bin:$PATH\n",
			}); err != nil {
				return err
			}
			return tx.WriteFile(ctx, shellFile, []byte("shell-active\n"), 0o600, testOwner())
		},
	}
	uRT := &fixtureUnit{
		id:         contract.UnitRuntimes,
		scope:      contract.ScopeUser,
		deps:       []contract.UnitID{contract.UnitShell},
		ownedPaths: []string{runtimeFile},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, runtimeFile, []byte("go=1.24\n"), 0o600, testOwner())
		},
	}
	resolver := mapResolver(map[contract.UnitID]*fixtureUnit{
		contract.UnitShell:    uShell,
		contract.UnitRuntimes: uRT,
	})

	if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
		t.Fatal(err)
	}
	appliedBeforeRT, err := eng.AppliedUnits(ctx)
	if err != nil || len(appliedBeforeRT) != 1 || len(appliedBeforeRT[0].Receipts) != 1 {
		t.Fatalf("AppliedUnits after shell = %+v, err=%v", appliedBeforeRT, err)
	}
	shellRunID := appliedBeforeRT[0].Receipts[0]

	keptDeb, err := eng.KeepDeb(ctx, engine.KeepDebInput{
		Package: "zsh-helper",
		Version: "1.2.3",
		Arch:    "amd64",
		RunID:   shellRunID,
		Data:    []byte("fake-deb-payload-for-shell"),
	})
	if err != nil {
		t.Fatalf("KeepDeb: %v", err)
	}

	if err := eng.Apply(ctx, uRT, uRT.plan()); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RecordPoint(ctx, engine.PointSpec{
		ID:         "sp-agent-full",
		Stage:      contract.StageAgent,
		Stable:     true,
		KitVersion: "1.0.0-alpha.1",
	}); err != nil {
		t.Fatalf("RecordPoint: %v", err)
	}

	expectedSharedAfterApply, err := os.ReadFile(filepath.Join(w.root, sharedFile)) //nolint:gosec // test temp root
	if err != nil {
		t.Fatal(err)
	}

	// Unmanage shell.
	if _, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{
		Reason:       "managed manually from now on",
		CollectState: collect,
	}); err != nil {
		t.Fatalf("Unmanage shell: %v", err)
	}

	// Restore point sp-agent-full still references shell's receipt.
	pt, err := eng.ResolvePoint(ctx, "sp-agent-full")
	if err != nil {
		t.Fatalf("ResolvePoint sp-agent-full: %v", err)
	}
	foundShellRef := false
	for _, pu := range pt.Units {
		if pu.Unit == contract.UnitShell && slices.Contains(pu.Receipts, shellRunID) {
			foundShellRef = true
		}
	}
	if !foundShellRef {
		t.Fatalf("restore point lost shell reference after unmanage: %+v", pt.Units)
	}

	// Even after retiring sp-agent-full and pruning, shell's tombstone retains
	// its receipt, backup and kept .deb file.
	if err := eng.RetirePoint(ctx, "sp-agent-full"); err != nil {
		t.Fatalf("RetirePoint: %v", err)
	}
	pruneRep, err := eng.Prune(ctx, engine.PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if !slices.Contains(pruneRep.KeptRuns, shellRunID) || slices.Contains(pruneRep.RemovedRuns, shellRunID) {
		t.Fatalf("Prune must retain tombstoned unit receipt %s: %+v", shellRunID, pruneRep)
	}
	if !slices.Contains(pruneRep.KeptDebs, keptDeb.Filename) || slices.Contains(pruneRep.RemovedDebs, keptDeb.Filename) {
		t.Fatalf("Prune must retain tombstoned unit kept deb %s: %+v", keptDeb.Filename, pruneRep)
	}
	if _, err := eng.VerifyKeptDeb(ctx, keptDeb); err != nil {
		t.Fatalf("VerifyKeptDeb after prune: %v", err)
	}

	// Fresh Engine reverts to baseline: undoes runtimes only, keeps shell's
	// files untouched, and passes CompareMatchDigest via persisted tombstone.
	fresh := reopen()
	revRes, err := fresh.RevertTo(ctx, engine.PointBaseline, resolver, engine.RevertOptions{
		CollectState: collect,
	})
	if err != nil {
		t.Fatalf("RevertTo baseline after unmanage: %v", err)
	}
	if len(revRes.StepsUndone) != 1 || revRes.StepsUndone[0].Unit != contract.UnitRuntimes {
		t.Fatalf("expected only runtimes reverted, got %+v", revRes.StepsUndone)
	}
	if uShell.revertCalls != 0 {
		t.Fatalf("unmanaged shell must not be reverted: revertCalls=%d", uShell.revertCalls)
	}
	if _, err := os.Lstat(filepath.Join(w.root, runtimeFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runtimeFile should be removed by revert, stat err=%v", err)
	}
	gotShared, err := os.ReadFile(filepath.Join(w.root, sharedFile)) //nolint:gosec // test temp root
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotShared, expectedSharedAfterApply) {
		t.Fatalf("unmanaged shared file changed during revert")
	}
	if revRes.MatchReport == nil || !revRes.MatchReport.Matched || len(revRes.MatchReport.Unexplained) != 0 {
		t.Fatalf("baseline match report failed after unmanage: %+v", revRes.MatchReport)
	}
	tombExemptCount := 0
	for _, ex := range revRes.MatchReport.Exempted {
		if ex.Origin == engine.OriginUnmanageTombstone {
			tombExemptCount++
		}
	}
	if tombExemptCount != 2 {
		t.Fatalf("expected 2 OriginUnmanageTombstone exemptions in match report, got %d (%+v)", tombExemptCount, revRes.MatchReport.Exempted)
	}

	// Tampering with a tombstoned file after unmanage breaks its bound
	// After digest, so baseline match fails closed.
	if err := os.WriteFile(filepath.Join(w.root, shellFile), []byte("tampered-after-unmanage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.RevertTo(ctx, engine.PointBaseline, resolver, engine.RevertOptions{
		CollectState: collect,
	}); !errors.Is(err, engine.ErrMatchFailed) {
		t.Fatalf("tampered tombstoned file err = %v, want ErrMatchFailed", err)
	}
}

// TestRevertToBaselinePassesAfterAdoptFromTombstoneDriftAndPreExisting covers
// TSK-025 AC-2 and EPC-005 AC-8/AC-9 across all adopt lifecycles.
func TestRevertToBaselinePassesAfterAdoptFromTombstoneDriftAndPreExisting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("re-adopt tombstoned unit with manual edit then revert to baseline", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const (
			sharedFile  = "/srv/accounts/agent/.zshrc"
			shellFile   = "/srv/accounts/agent/.config/shell.conf"
			runtimeFile = "/srv/accounts/agent/.config/runtimes.conf"
		)
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		foreignShared := "# pre-kit foreign line\nexport EDITOR=vim\n"
		if err := os.WriteFile(filepath.Join(w.root, sharedFile), []byte(foreignShared), 0o600); err != nil {
			t.Fatal(err)
		}

		collect := makeFileStateCollector(w.root, []string{sharedFile, shellFile, runtimeFile})
		baseState, err := collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
			Record:     &contract.BaselineRecord{Label: contract.BaselineLabelPreKit, Scope: contract.ScopeUser, State: baseState},
			KitVersion: "1.0.0-alpha.1",
		}); err != nil {
			t.Fatal(err)
		}

		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{sharedFile, shellFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				if err := tx.EnsureBlock(ctx, sharedFile, contract.ManagedBlock{
					ID:    "wskit-shell",
					Begin: "# wskit-shell begin",
					End:   "# wskit-shell end",
					Body:  "export WSKIT_OPT=v1\n",
				}); err != nil {
					return err
				}
				return tx.WriteFile(ctx, shellFile, []byte("shell-v1\n"), 0o600, testOwner())
			},
		}
		uRT := &fixtureUnit{
			id:         contract.UnitRuntimes,
			scope:      contract.ScopeUser,
			deps:       []contract.UnitID{contract.UnitShell},
			ownedPaths: []string{runtimeFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, runtimeFile, []byte("rt-v1\n"), 0o600, testOwner())
			},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{
			contract.UnitShell:    uShell,
			contract.UnitRuntimes: uRT,
		})

		if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(ctx, uRT, uRT.plan()); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{CollectState: collect}); err != nil {
			t.Fatal(err)
		}

		// Operator edits shell.conf while unmanaged, then hands ownership back.
		if err := os.WriteFile(filepath.Join(w.root, shellFile), []byte("shell-v2-manual\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		freshAdopt := reopen()
		if _, err := freshAdopt.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{}); err != nil {
			t.Fatalf("Adopt after unmanage: %v", err)
		}

		// Fresh Engine reverts to baseline: undoes runtimes, shell adopt receipt,
		// and original shell apply receipt back to exact pre-kit baseline.
		freshRev := reopen()
		revRes, err := freshRev.RevertTo(ctx, engine.PointBaseline, resolver, engine.RevertOptions{
			CollectState: collect,
		})
		if err != nil {
			t.Fatalf("RevertTo baseline after adopt: %v", err)
		}
		if revRes.MatchReport == nil || !revRes.MatchReport.Matched || len(revRes.MatchReport.Unexplained) != 0 {
			t.Fatalf("baseline match failed after adopt: %+v", revRes.MatchReport)
		}
		if len(revRes.StepsUndone) != 3 {
			t.Fatalf("expected 3 steps undone (runtimes, shell adopt, shell apply), got %d: %+v", len(revRes.StepsUndone), revRes.StepsUndone)
		}
		gotShared, err := os.ReadFile(filepath.Join(w.root, sharedFile)) //nolint:gosec // test temp root
		if err != nil {
			t.Fatal(err)
		}
		if string(gotShared) != foreignShared {
			t.Fatalf("shared file after revert = %q, want byte-identical foreign content %q", string(gotShared), foreignShared)
		}
		if _, err := os.Lstat(filepath.Join(w.root, shellFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("shellFile should be absent at baseline, err=%v", err)
		}
	})

	t.Run("adopt drifted active unit then revert to baseline", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const shellFile = "/srv/accounts/agent/.config/shell.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		collect := makeFileStateCollector(w.root, []string{shellFile})
		baseState, err := collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
			Record:     &contract.BaselineRecord{Label: contract.BaselineLabelPreKit, Scope: contract.ScopeUser, State: baseState},
			KitVersion: "1.0.0-alpha.1",
		}); err != nil {
			t.Fatal(err)
		}

		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{shellFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, shellFile, []byte("applied-v1\n"), 0o600, testOwner())
			},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})
		if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatal(err)
		}
		// Manual drift on disk.
		if err := os.WriteFile(filepath.Join(w.root, shellFile), []byte("drifted-v2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Adopt records the drifted state without touching disk.
		if _, err := eng.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{}); err != nil {
			t.Fatalf("Adopt drifted unit: %v", err)
		}
		// Revert to baseline now succeeds without DriftStop error and restores baseline.
		revRes, err := reopen().RevertTo(ctx, engine.PointBaseline, resolver, engine.RevertOptions{
			CollectState: collect,
		})
		if err != nil {
			t.Fatalf("RevertTo baseline after adopting drift: %v", err)
		}
		if revRes.MatchReport == nil || !revRes.MatchReport.Matched {
			t.Fatalf("match report failed: %+v", revRes.MatchReport)
		}
	})

	t.Run("adopt pre-existing baseline unit never applied then revert to baseline", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const shellFile = "/srv/accounts/agent/.config/shell.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		preExisting := []byte("pre-existing-config\n")
		if err := os.WriteFile(filepath.Join(w.root, shellFile), preExisting, 0o600); err != nil {
			t.Fatal(err)
		}
		collect := makeFileStateCollector(w.root, []string{shellFile})
		baseState, err := collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
			Record:     &contract.BaselineRecord{Label: contract.BaselineLabelAsFound, Scope: contract.ScopeUser, State: baseState},
			KitVersion: "1.0.0-alpha.1",
		}); err != nil {
			t.Fatal(err)
		}

		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{shellFile},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})
		if _, err := eng.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{}); err != nil {
			t.Fatalf("Adopt pre-existing unit: %v", err)
		}
		revRes, err := reopen().RevertTo(ctx, engine.PointBaseline, resolver, engine.RevertOptions{
			CollectState: collect,
		})
		if err != nil {
			t.Fatalf("RevertTo baseline after adopting pre-existing unit: %v", err)
		}
		if revRes.MatchReport == nil || !revRes.MatchReport.Matched {
			t.Fatalf("match report failed: %+v", revRes.MatchReport)
		}
		got, err := os.ReadFile(filepath.Join(w.root, shellFile)) //nolint:gosec // test temp root
		if err != nil || !bytes.Equal(got, preExisting) {
			t.Fatalf("pre-existing file changed: got=%q err=%v", string(got), err)
		}
	})

	t.Run("revert to pre-unmanage restore point skips unmanaged unit", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const (
			shellFile   = "/srv/accounts/agent/.config/shell.conf"
			runtimeFile = "/srv/accounts/agent/.config/runtimes.conf"
		)
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{shellFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, shellFile, []byte("shell-v1\n"), 0o600, testOwner())
			},
		}
		uRT := &fixtureUnit{
			id:         contract.UnitRuntimes,
			scope:      contract.ScopeUser,
			deps:       []contract.UnitID{contract.UnitShell},
			ownedPaths: []string{runtimeFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, runtimeFile, []byte("rt-v1\n"), 0o600, testOwner())
			},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{
			contract.UnitShell:    uShell,
			contract.UnitRuntimes: uRT,
		})
		if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RecordPoint(ctx, engine.PointSpec{
			ID:         "sp-shell-only",
			Stage:      contract.StageAgent,
			Stable:     true,
			KitVersion: "1.0.0-alpha.1",
		}); err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(ctx, uRT, uRT.plan()); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{}); err != nil {
			t.Fatal(err)
		}

		res, err := reopen().RevertTo(ctx, "sp-shell-only", resolver, engine.RevertOptions{})
		if err != nil {
			t.Fatalf("RevertTo sp-shell-only after unmanaging shell: %v", err)
		}
		if len(res.StepsUndone) != 1 || res.StepsUndone[0].Unit != contract.UnitRuntimes {
			t.Fatalf("expected only runtimes undone, got %+v", res.StepsUndone)
		}
	})
}

// TestAdoptDraftAndStopForRootUnitAndFleetConfig covers TSK-025 AC-3: adopt
// for a root unit or a fleet config drafts the change and stops (exit 3)
// without modifying the live config, unit index, tombstones or machine.
func TestAdoptDraftAndStopForRootUnitAndFleetConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("root unit drafts and stops, then completes only with root and ApprovePlan", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeRoot, true)
		const sshFile = "/etc/ssh/sshd_config.d/99-wskit.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "etc", "ssh", "sshd_config.d"), 0o750); err != nil {
			t.Fatal(err)
		}
		sshContent := []byte("PasswordAuthentication no\n")
		if err := os.WriteFile(filepath.Join(w.root, sshFile), sshContent, 0o600); err != nil {
			t.Fatal(err)
		}
		localCfg := filepath.Join(t.TempDir(), "machine.toml")
		origCfg := []byte("purpose = \"agent-host\"\n")
		if err := os.WriteFile(localCfg, origCfg, 0o600); err != nil {
			t.Fatal(err)
		}

		uSSH := &fixtureUnit{
			id:         contract.UnitSSH,
			scope:      contract.ScopeRoot,
			ownedPaths: []string{sshFile},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitSSH: uSSH})
		adoptOpts := engine.AdoptOptions{
			ConfigPath:   localCfg,
			ConfigValues: map[string]any{"password_auth": false},
		}

		// Preview shows draft-and-stop.
		plan, err := eng.PlanAdopt(ctx, contract.UnitSSH, resolver, adoptOpts)
		if err != nil {
			t.Fatalf("PlanAdopt root unit: %v", err)
		}
		if !plan.DraftOnly || plan.FleetConfig || len(plan.ApprovalPhrase) != 12 {
			t.Fatalf("unexpected root AdoptPlan: %+v", plan)
		}

		// Passing ApprovePlan before a draft exists is refused with ErrDraftNotFound.
		if _, err := eng.Adopt(ctx, contract.UnitSSH, resolver, engine.AdoptOptions{
			ConfigPath:   localCfg,
			ConfigValues: adoptOpts.ConfigValues,
			ApprovePlan:  plan.ApprovalPhrase,
		}); !errors.Is(err, engine.ErrDraftNotFound) || engine.ExitCode(err) != contract.ExitRefused {
			t.Fatalf("Adopt root with approval before draft err = %v (exit %d), want ErrDraftNotFound (2)", err, engine.ExitCode(err))
		}

		// Standard Adopt drafts and stops with ErrAdoptDrafted (exit 3).
		draftRes, err := eng.Adopt(ctx, contract.UnitSSH, resolver, adoptOpts)
		if !errors.Is(err, engine.ErrAdoptDrafted) || engine.ExitCode(err) != contract.ExitPersonMustAct {
			t.Fatalf("Adopt root unit err = %v (exit %d), want ErrAdoptDrafted (exit 3)", err, engine.ExitCode(err))
		}
		if !draftRes.Drafted || draftRes.Applied || draftRes.Draft == nil || draftRes.DraftPath == "" {
			t.Fatalf("unexpected draft AdoptResult: %+v", draftRes)
		}

		// Live config, unit index and machine files are untouched.
		gotCfg, err := os.ReadFile(localCfg) //nolint:gosec // test temp file
		if err != nil || !bytes.Equal(gotCfg, origCfg) {
			t.Fatalf("root adopt draft mutated live config: got=%q err=%v", string(gotCfg), err)
		}
		gotSSH, err := os.ReadFile(filepath.Join(w.root, sshFile)) //nolint:gosec // test temp root
		if err != nil || !bytes.Equal(gotSSH, sshContent) {
			t.Fatalf("root adopt draft mutated machine file")
		}

		// Fresh Engine sees persisted draft and zero active units.
		fresh := reopen()
		drafts, err := fresh.AdoptDrafts(ctx)
		if err != nil || len(drafts) != 1 || drafts[0].ID != draftRes.Draft.ID {
			t.Fatalf("fresh Engine AdoptDrafts = %+v, err=%v", drafts, err)
		}
		if applied, err := fresh.AppliedUnits(ctx); err != nil || len(applied) != 0 {
			t.Fatalf("root draft must not activate unit: %+v (err=%v)", applied, err)
		}

		// Wrong approval phrase blocks with ErrRootApprovalRequired (exit 3).
		if _, err := fresh.Adopt(ctx, contract.UnitSSH, resolver, engine.AdoptOptions{
			ConfigPath:   localCfg,
			ConfigValues: adoptOpts.ConfigValues,
			ApprovePlan:  "000000000000",
		}); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
			t.Fatalf("wrong approval phrase err = %v (exit %d), want ErrRootApprovalRequired (3)", err, engine.ExitCode(err))
		}

		// Non-root process with matching phrase blocks with ErrRootApprovalRequired (exit 3).
		nonRootOpts := engine.Options{
			JournalDir:      w.journal,
			HostLock:        w.hostLock,
			Root:            w.root,
			PublicExportDir: w.pubDir,
			Scope:           contract.ScopeRoot,
			Containment:     w.cont,
			Inspector:       w.table.Inspector(w.table.Spawn()),
		}
		engine.SetIsRootForTest(&nonRootOpts, false)
		nonRootEng, err := engine.New(nonRootOpts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := nonRootEng.Adopt(ctx, contract.UnitSSH, resolver, engine.AdoptOptions{
			ConfigPath:   localCfg,
			ConfigValues: adoptOpts.ConfigValues,
			ApprovePlan:  plan.ApprovalPhrase,
		}); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
			t.Fatalf("non-root approved adopt err = %v, want ErrRootApprovalRequired", err)
		}

		// Root process with exact matching phrase completes the staged draft.
		approvedRes, err := fresh.Adopt(ctx, contract.UnitSSH, resolver, engine.AdoptOptions{
			ConfigPath:   localCfg,
			ConfigValues: adoptOpts.ConfigValues,
			ApprovePlan:  plan.ApprovalPhrase,
		})
		if err != nil {
			t.Fatalf("approved root Adopt failed: %v", err)
		}
		if !approvedRes.Applied || approvedRes.Drafted || !approvedRes.ConfigUpdated {
			t.Fatalf("unexpected approved AdoptResult: %+v", approvedRes)
		}
		if draftsAfter, err := fresh.AdoptDrafts(ctx); err != nil || len(draftsAfter) != 0 {
			t.Fatalf("expected consumed draft removed, got %+v (err=%v)", draftsAfter, err)
		}
	})

	t.Run("fleet config always drafts and stops even for user unit and with ApprovePlan", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const shellFile = "/srv/accounts/agent/.config/shell.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.root, shellFile), []byte("shell-live\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Create a fleet checkout behind a symlinked temp dir (macOS /var -> /private/var).
		realFleet := t.TempDir()
		linkFleet := filepath.Join(t.TempDir(), "sym-fleet")
		if err := os.Symlink(realFleet, linkFleet); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(realFleet, "machines"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realFleet, "kit.lock"), []byte("1.0.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fleetProfile := filepath.Join(linkFleet, "machines", "acme-ws-001.toml")
		origFleetBytes := []byte("state = \"approved\"\n")
		if err := os.WriteFile(filepath.Join(realFleet, "machines", "acme-ws-001.toml"), origFleetBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if !engine.IsFleetConfigPath(fleetProfile) {
			t.Fatalf("IsFleetConfigPath(%q) = false, want true", fleetProfile)
		}

		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{shellFile},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})

		// Auto-detected via kit.lock (FleetConfig: false).
		plan, err := eng.PlanAdopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{
			ConfigPath:   fleetProfile,
			ConfigValues: map[string]any{"shell": "zsh"},
		})
		if err != nil {
			t.Fatalf("PlanAdopt fleet config: %v", err)
		}
		if !plan.FleetConfig || !plan.DraftOnly {
			t.Fatalf("expected FleetConfig=true DraftOnly=true, got %+v", plan)
		}

		// Even with ApprovePlan supplied, fleet config ALWAYS drafts and stops.
		res, err := eng.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{
			ConfigPath:   fleetProfile,
			ConfigValues: map[string]any{"shell": "zsh"},
			ApprovePlan:  plan.ApprovalPhrase,
		})
		if !errors.Is(err, engine.ErrAdoptDrafted) || engine.ExitCode(err) != contract.ExitPersonMustAct {
			t.Fatalf("fleet Adopt err = %v (exit %d), want ErrAdoptDrafted (3)", err, engine.ExitCode(err))
		}
		if !res.Drafted || res.Applied || res.Draft == nil || !res.Draft.FleetConfig {
			t.Fatalf("unexpected fleet AdoptResult: %+v", res)
		}
		gotFleet, err := os.ReadFile(fleetProfile) //nolint:gosec // test temp file
		if err != nil || !bytes.Equal(gotFleet, origFleetBytes) {
			t.Fatalf("fleet adopt modified fleet profile!")
		}
		if drafts, err := reopen().AdoptDrafts(ctx); err != nil || len(drafts) != 1 || !drafts[0].FleetConfig {
			t.Fatalf("fresh Engine fleet draft = %+v, err=%v", drafts, err)
		}
		if applied, err := reopen().AppliedUnits(ctx); err != nil || len(applied) != 0 {
			t.Fatalf("fleet draft must not activate unit: %+v", applied)
		}
	})
}

// TestUnmanageRootAdmissionAndRefusals verifies root admission / ApprovePlan
// for root unmanage, disk-stat fallback without CollectState, and all safety
// refusals (baseline immutability, not-managed, double-unmanage, unfinished
// journal).
func TestUnmanageRootAdmissionAndRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("root unmanage requires root privileges and matching ApprovePlan", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeRoot, true)
		const sshFile = "/etc/ssh/sshd_config.d/99-wskit.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "etc", "ssh", "sshd_config.d"), 0o750); err != nil {
			t.Fatal(err)
		}
		collect := makeDiskStatCollector(w.root, []string{sshFile})
		baseState, err := collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
			Record:     &contract.BaselineRecord{Label: contract.BaselineLabelPreKit, Scope: contract.ScopeRoot, State: baseState},
			KitVersion: "1.0.0-alpha.1",
		}); err != nil {
			t.Fatal(err)
		}

		uSSH := &rootFixtureUnit{fixtureUnit: &fixtureUnit{
			id:         contract.UnitSSH,
			scope:      contract.ScopeRoot,
			ownedPaths: []string{sshFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, sshFile, []byte("PermitRootLogin no\n"), 0o600, testOwner())
			},
		}}
		stagedPlan, err := eng.StageRootPlan(ctx, uSSH, contract.Inputs{Files: map[string][]byte{"cfg": []byte("ok")}}, "")
		if err != nil {
			t.Fatalf("StageRootPlan: %v", err)
		}
		if err := eng.ApplyRoot(ctx, uSSH, stagedPlan, engine.ApprovalPhrase(stagedPlan.Digest)); err != nil {
			t.Fatalf("ApplyRoot: %v", err)
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitSSH: uSSH.fixtureUnit})

		// Preview without CollectState (exercises disk-stat fallback against baseline.json).
		unmPlan, err := eng.PlanUnmanage(ctx, contract.UnitSSH, resolver, engine.UnmanageOptions{Reason: "hand-managed sshd"})
		if err != nil {
			t.Fatalf("PlanUnmanage root: %v", err)
		}
		if !unmPlan.RequiresApproval || len(unmPlan.AcceptedExceptions) != 1 {
			t.Fatalf("unexpected root UnmanagePlan: %+v", unmPlan)
		}

		// Missing phrase -> ErrRootApprovalRequired (exit 3), no tombstone written.
		if _, err := eng.Unmanage(ctx, contract.UnitSSH, resolver, engine.UnmanageOptions{Reason: "hand-managed sshd"}); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
			t.Fatalf("root Unmanage without phrase err = %v, want ErrRootApprovalRequired", err)
		}
		if tb, err := eng.Tombstone(ctx, contract.UnitSSH); err != nil || tb != nil {
			t.Fatalf("refused root Unmanage wrote tombstone: %+v", tb)
		}

		// Valid phrase as root -> succeeds and writes tombstone; revert to baseline passes!
		if _, err := eng.Unmanage(ctx, contract.UnitSSH, resolver, engine.UnmanageOptions{
			Reason:      "hand-managed sshd",
			ApprovePlan: engine.ApprovalPhrase(unmPlan.Digest),
		}); err != nil {
			t.Fatalf("approved root Unmanage failed: %v", err)
		}
		fresh := reopen()
		revRes, err := fresh.RevertTo(ctx, engine.PointBaseline, resolver, engine.RevertOptions{
			CollectState: collect,
		})
		if err != nil {
			t.Fatalf("RevertTo baseline after disk-stat unmanage: %v", err)
		}
		if revRes.MatchReport == nil || !revRes.MatchReport.Matched {
			t.Fatalf("baseline match failed after disk-stat unmanage: %+v", revRes.MatchReport)
		}
	})

	t.Run("safety refusals for baseline, unmanaged, repeat and unfinished journal", func(t *testing.T) {
		t.Parallel()
		w, eng, _ := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const shellFile = "/srv/accounts/agent/.config/shell.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{shellFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, shellFile, []byte("ok\n"), 0o600, testOwner())
			},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})

		// Baseline cannot be unmanaged or adopted.
		if _, err := eng.Unmanage(ctx, contract.UnitBaseline, resolver, engine.UnmanageOptions{}); !errors.Is(err, engine.ErrBaselineImmutable) {
			t.Fatalf("Unmanage baseline err = %v, want ErrBaselineImmutable", err)
		}
		if _, err := eng.Adopt(ctx, contract.UnitBaseline, resolver, engine.AdoptOptions{}); !errors.Is(err, engine.ErrBaselineImmutable) {
			t.Fatalf("Adopt baseline err = %v, want ErrBaselineImmutable", err)
		}

		// Unapplied unit cannot be unmanaged.
		if _, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{}); !errors.Is(err, engine.ErrUnitNotManaged) || engine.ExitCode(err) != contract.ExitRefused {
			t.Fatalf("Unmanage unapplied err = %v (exit %d), want ErrUnitNotManaged (2)", err, engine.ExitCode(err))
		}

		// Apply -> unmanage -> repeat unmanage is refused with ErrUnitAlreadyUnmanaged.
		if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{}); !errors.Is(err, engine.ErrUnitAlreadyUnmanaged) || engine.ExitCode(err) != contract.ExitRefused {
			t.Fatalf("repeat Unmanage err = %v (exit %d), want ErrUnitAlreadyUnmanaged (2)", err, engine.ExitCode(err))
		}

		// Unfinished journal record blocks both Unmanage and Adopt with exit 4.
		dead := w.table.Spawn()
		w.table.Kill(dead)
		writeRawRecord(t, w.journal, engine.Record{
			Version:  2,
			Op:       engine.OpApply,
			Status:   engine.StatusApplying,
			RunID:    "r0123456789abcdef",
			Unit:     contract.UnitRuntimes,
			Scope:    contract.ScopeUser,
			Executor: dead,
		})
		if _, err := eng.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{}); !errors.Is(err, engine.ErrRecoveryPending) || engine.ExitCode(err) != contract.ExitRecoveryBlocks {
			t.Fatalf("Adopt with unfinished record err = %v (exit %d), want ErrRecoveryPending (4)", err, engine.ExitCode(err))
		}
		if _, err := eng.Unmanage(ctx, contract.UnitRuntimes, resolver, engine.UnmanageOptions{}); !errors.Is(err, engine.ErrRecoveryPending) || engine.ExitCode(err) != contract.ExitRecoveryBlocks {
			t.Fatalf("Unmanage with unfinished record err = %v (exit %d), want ErrRecoveryPending (4)", err, engine.ExitCode(err))
		}
	})

	t.Run("root process refuses user-scope unmanage and adopt when Root is empty", func(t *testing.T) {
		t.Parallel()
		realBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(realBase, "shell.conf")
		if err := os.WriteFile(target, []byte("shell-v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		w := worldAt(realBase)
		seedPublicBaselineReceipt(t, w.pubDir)

		// First apply as non-root user so shell is managed.
		uOpts := engine.Options{
			JournalDir:      w.journal,
			HostLock:        w.hostLock,
			PublicExportDir: w.pubDir,
			Scope:           contract.ScopeUser,
			Containment:     w.cont,
			Inspector:       w.table.Inspector(w.table.Spawn()),
		}
		engine.SetIsRootForTest(&uOpts, false)
		engine.SetHostPackageDBPrefixesForTest(&uOpts, []string{})
		uEng, err := engine.New(uOpts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := uEng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
			Record:     &contract.BaselineRecord{Label: contract.BaselineLabelPreKit, Scope: contract.ScopeUser},
			KitVersion: "1.0.0-alpha.1",
		}); err != nil {
			t.Fatal(err)
		}
		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{target},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, target, []byte("applied\n"), 0o600, testOwner())
			},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})
		if err := uEng.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatal(err)
		}

		// Now open with isRoot=true and Root="" -> both Unmanage and Adopt refuse with exit 2.
		// With Root="" New scans the host package databases. A simulated root
		// scan fails closed on directories an unprivileged test cannot read
		// (Ubuntu's 0700 /var/lib/apt/lists/partial), so build the engine with
		// the process's real privileges and simulate root only for admission.
		rOpts := engine.Options{
			JournalDir:      w.journal,
			HostLock:        w.hostLock,
			PublicExportDir: w.pubDir,
			Scope:           contract.ScopeUser,
			Containment:     w.cont,
			Inspector:       w.table.Inspector(w.table.Spawn()),
		}
		engine.SetIsRootForTest(&rOpts, false)
		engine.SetHostPackageDBPrefixesForTest(&rOpts, []string{})
		rEng, err := engine.New(rOpts)
		if err != nil {
			t.Fatal(err)
		}
		engine.SetEngineIsRootForTest(rEng, true)
		if _, err := rEng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{}); err == nil || engine.ExitCode(err) != contract.ExitRefused {
			t.Fatalf("root Unmanage of user unit err = %v (exit %d), want exit 2", err, engine.ExitCode(err))
		}
		if _, err := rEng.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{}); err == nil || engine.ExitCode(err) != contract.ExitRefused {
			t.Fatalf("root Adopt of user unit err = %v (exit %d), want exit 2", err, engine.ExitCode(err))
		}
	})
}

func writeRawRecord(t *testing.T, journalDir string, rec engine.Record) {
	t.Helper()
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		t.Fatalf("marshal unfinished record: %v", err)
	}
	if err := os.WriteFile(filepath.Join(journalDir, "record.json"), append(data, '\n'), 0o600); err != nil {
		t.Fatalf("write unfinished record: %v", err)
	}
}

// TestApplyRefusedWhenUnmanagedAndSucceedsAfterAdopt covers M1: Engine.Apply
// (and ApplyRoot) must refuse tombstoned/unmanaged units before mutating state
// or writing receipts, leaving the tombstone and unit index intact, and after
// Adopt succeeds, Apply succeeds cleanly and the unit can be unmanaged again.
func TestApplyRefusedWhenUnmanagedAndSucceedsAfterAdopt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("apply after unmanage refused, then adopt-apply-unmanage cycle succeeds", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const shellFile = "/srv/accounts/agent/.config/shell.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		collect := makeFileStateCollector(w.root, []string{shellFile})
		baseState, err := collect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
			Record:     &contract.BaselineRecord{Label: contract.BaselineLabelPreKit, Scope: contract.ScopeUser, State: baseState},
			KitVersion: "1.0.0-alpha.1",
		}); err != nil {
			t.Fatal(err)
		}

		payload := []byte("shell-v1\n")
		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{shellFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, shellFile, payload, 0o600, testOwner())
			},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})

		if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatalf("initial Apply: %v", err)
		}
		unmRes, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{
			Reason:       "operator managed",
			CollectState: collect,
		})
		if err != nil {
			t.Fatalf("Unmanage: %v", err)
		}
		receiptsBefore, err := os.ReadDir(filepath.Join(w.journal, "receipts"))
		if err != nil {
			t.Fatal(err)
		}

		// Apply after Unmanage must be refused with ErrUnitUnmanaged pointing to adopt.
		payload = []byte("shell-v2-blocked\n")
		applyErr := eng.Apply(ctx, uShell, uShell.plan())
		if !errors.Is(applyErr, engine.ErrUnitUnmanaged) || engine.ExitCode(applyErr) != contract.ExitRefused {
			t.Fatalf("Apply after Unmanage err = %v (exit %d), want ErrUnitUnmanaged (exit 2)", applyErr, engine.ExitCode(applyErr))
		}
		if !strings.Contains(strings.ToLower(applyErr.Error()), "adopt") {
			t.Fatalf("Apply refusal error %q must point to adopt", applyErr.Error())
		}
		if uShell.applyCalls != 1 {
			t.Fatalf("refused Apply must not invoke unit.Apply: applyCalls=%d, want 1", uShell.applyCalls)
		}
		gotDisk, err := os.ReadFile(filepath.Join(w.root, shellFile)) //nolint:gosec // test temp root
		if err != nil || string(gotDisk) != "shell-v1\n" {
			t.Fatalf("refused Apply modified disk file: got=%q err=%v", string(gotDisk), err)
		}
		receiptsAfter, err := os.ReadDir(filepath.Join(w.journal, "receipts"))
		if err != nil {
			t.Fatal(err)
		}
		if len(receiptsAfter) != len(receiptsBefore) {
			t.Fatalf("refused Apply wrote a receipt: before=%d after=%d", len(receiptsBefore), len(receiptsAfter))
		}
		// Tombstone and unit index remain intact.
		fresh := reopen()
		tb, err := fresh.Tombstone(ctx, contract.UnitShell)
		if err != nil || tb == nil || !slices.Equal(tb.Receipts, unmRes.Tombstone.Receipts) {
			t.Fatalf("tombstone altered by refused Apply: tb=%+v err=%v", tb, err)
		}
		if applied, err := fresh.AppliedUnits(ctx); err != nil || len(applied) != 0 {
			t.Fatalf("unit index altered by refused Apply: applied=%+v err=%v", applied, err)
		}

		// Adopt brings unit back under management and clears the tombstone.
		if _, err := fresh.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{}); err != nil {
			t.Fatalf("Adopt after Unmanage: %v", err)
		}
		// Apply now succeeds cleanly.
		payload = []byte("shell-v2-after-adopt\n")
		if err := fresh.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatalf("Apply after Adopt failed: %v", err)
		}
		if uShell.applyCalls != 2 {
			t.Fatalf("Apply after Adopt applyCalls=%d, want 2", uShell.applyCalls)
		}
		gotDisk2, err := os.ReadFile(filepath.Join(w.root, shellFile)) //nolint:gosec // test temp root
		if err != nil || string(gotDisk2) != "shell-v2-after-adopt\n" {
			t.Fatalf("Apply after Adopt disk = %q (err=%v), want shell-v2-after-adopt", string(gotDisk2), err)
		}
		// Can be unmanaged again later without ErrUnitAlreadyUnmanaged.
		if _, err := fresh.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{
			Reason:       "unmanaged second time",
			CollectState: collect,
		}); err != nil {
			t.Fatalf("second Unmanage after Adopt+Apply failed: %v", err)
		}
		revRes, err := reopen().RevertTo(ctx, engine.PointBaseline, resolver, engine.RevertOptions{
			CollectState: collect,
		})
		if err != nil {
			t.Fatalf("RevertTo baseline after second Unmanage: %v", err)
		}
		if revRes.MatchReport == nil || !revRes.MatchReport.Matched {
			t.Fatalf("baseline match failed after second Unmanage: %+v", revRes.MatchReport)
		}
	})

	t.Run("apply refused when only tombstone exists on disk or only index flag is set", func(t *testing.T) {
		t.Parallel()
		w, eng, _ := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const shellFile = "/srv/accounts/agent/.config/shell.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{shellFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, shellFile, []byte("v1\n"), 0o600, testOwner())
			},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})
		if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatal(err)
		}
		idxPath := filepath.Join(w.journal, "unit-index.json")
		preUnmIndex, err := os.ReadFile(idxPath) //nolint:gosec // test temp journal
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{}); err != nil {
			t.Fatal(err)
		}
		postUnmIndex, err := os.ReadFile(idxPath) //nolint:gosec // test temp journal
		if err != nil {
			t.Fatal(err)
		}
		tbPath := filepath.Join(w.journal, "tombstones", string(contract.UnitShell)+".json")
		tbBytes, err := os.ReadFile(tbPath) //nolint:gosec // test temp journal
		if err != nil {
			t.Fatal(err)
		}

		// Case 1: Tombstone exists on disk, but index Unmanaged flag is false.
		if err := os.WriteFile(idxPath, preUnmIndex, 0o600); err != nil { //nolint:gosec // test temp journal
			t.Fatal(err)
		}
		if err := eng.Apply(ctx, uShell, uShell.plan()); !errors.Is(err, engine.ErrUnitUnmanaged) {
			t.Fatalf("Apply with tombstone-only err = %v, want ErrUnitUnmanaged", err)
		}

		// Case 2: Index Unmanaged flag is true, but tombstone file is absent.
		if err := os.WriteFile(idxPath, postUnmIndex, 0o600); err != nil { //nolint:gosec // test temp journal
			t.Fatal(err)
		}
		if err := os.Remove(tbPath); err != nil {
			t.Fatal(err)
		}
		if err := eng.Apply(ctx, uShell, uShell.plan()); !errors.Is(err, engine.ErrUnitUnmanaged) {
			t.Fatalf("Apply with index-flag-only err = %v, want ErrUnitUnmanaged", err)
		}
		if err := os.WriteFile(tbPath, tbBytes, 0o600); err != nil { //nolint:gosec // test temp journal
			t.Fatal(err)
		}
	})

	t.Run("ApplyRoot after root unmanage is refused with ErrUnitUnmanaged", func(t *testing.T) {
		t.Parallel()
		w, eng, _ := newSymlinkedFixtureWorld(t, contract.ScopeRoot, true)
		const sshFile = "/etc/ssh/sshd_config.d/99-wskit.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "etc", "ssh", "sshd_config.d"), 0o750); err != nil {
			t.Fatal(err)
		}
		uSSH := &rootFixtureUnit{fixtureUnit: &fixtureUnit{
			id:         contract.UnitSSH,
			scope:      contract.ScopeRoot,
			ownedPaths: []string{sshFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, sshFile, []byte("PermitRootLogin no\n"), 0o600, testOwner())
			},
		}}
		staged, err := eng.StageRootPlan(ctx, uSSH, contract.Inputs{Files: map[string][]byte{"cfg": []byte("ok")}}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.ApplyRoot(ctx, uSSH, staged, engine.ApprovalPhrase(staged.Digest)); err != nil {
			t.Fatal(err)
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitSSH: uSSH.fixtureUnit})
		unmPlan, err := eng.PlanUnmanage(ctx, contract.UnitSSH, resolver, engine.UnmanageOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Unmanage(ctx, contract.UnitSSH, resolver, engine.UnmanageOptions{
			ApprovePlan: engine.ApprovalPhrase(unmPlan.Digest),
		}); err != nil {
			t.Fatal(err)
		}
		if err := eng.ApplyRoot(ctx, uSSH, staged, engine.ApprovalPhrase(staged.Digest)); !errors.Is(err, engine.ErrUnitUnmanaged) || engine.ExitCode(err) != contract.ExitRefused {
			t.Fatalf("ApplyRoot after Unmanage err = %v (exit %d), want ErrUnitUnmanaged (2)", err, engine.ExitCode(err))
		}
		if uSSH.applyCalls != 1 {
			t.Fatalf("refused ApplyRoot invoked unit.Apply: applyCalls=%d", uSSH.applyCalls)
		}
	})
}

// TestUnmanageAndAdoptCrashRetryIdempotency covers L1: retrying Unmanage when
// a crash occurred between writing the tombstone and marking unit-index.json
// completes marking the index cleanly, and retrying Adopt when a crash
// occurred between clearing unit-index.json and removing the tombstone removes
// the leftover tombstone cleanly without duplicating receipts.
func TestUnmanageAndAdoptCrashRetryIdempotency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("Unmanage completes marking index when tombstone exists from prior crash", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const shellFile = "/srv/accounts/agent/.config/shell.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{shellFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, shellFile, []byte("shell-v1\n"), 0o600, testOwner())
			},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})
		if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatal(err)
		}

		idxPath := filepath.Join(w.journal, "unit-index.json")
		preUnmIndex, err := os.ReadFile(idxPath) //nolint:gosec // test temp journal
		if err != nil {
			t.Fatal(err)
		}
		origRes, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{
			Reason:   "initial unmanage",
			Operator: "ops",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Simulate crash after writing tombstones/shell.json and before updating unit-index.json.
		if err := os.WriteFile(idxPath, preUnmIndex, 0o600); err != nil { //nolint:gosec // test temp journal
			t.Fatal(err)
		}

		// Retry on a fresh Engine completes marking the index and preserves the original tombstone.
		fresh := reopen()
		retryRes, err := fresh.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{
			Reason: "retry unmanage",
		})
		if err != nil {
			t.Fatalf("Unmanage crash-retry failed: %v", err)
		}
		if retryRes.Tombstone.Reason != origRes.Tombstone.Reason || !retryRes.Tombstone.UnmanagedAt.Equal(origRes.Tombstone.UnmanagedAt) {
			t.Fatalf("Unmanage retry overwrote original tombstone: got=%+v want=%+v", retryRes.Tombstone, origRes.Tombstone)
		}
		if applied, err := fresh.AppliedUnits(ctx); err != nil || len(applied) != 0 {
			t.Fatalf("Unmanage retry did not clear active membership: applied=%+v err=%v", applied, err)
		}
		// Now that both tombstone and index are committed, another Unmanage is refused.
		if _, err := fresh.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{}); !errors.Is(err, engine.ErrUnitAlreadyUnmanaged) {
			t.Fatalf("subsequent Unmanage err = %v, want ErrUnitAlreadyUnmanaged", err)
		}
	})

	t.Run("Adopt removes leftover tombstone idempotently after crash between index write and tombstone unlink", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const shellFile = "/srv/accounts/agent/.config/shell.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{shellFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, shellFile, []byte("shell-v1\n"), 0o600, testOwner())
			},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})
		if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{}); err != nil {
			t.Fatal(err)
		}
		tbPath := filepath.Join(w.journal, "tombstones", string(contract.UnitShell)+".json")
		tbBytes, err := os.ReadFile(tbPath) //nolint:gosec // test temp journal
		if err != nil {
			t.Fatal(err)
		}

		// Run Adopt, then restore the tombstone file to simulate a crash right
		// after unit-index.json was written and before tombstones/shell.json was removed.
		adoptRes, err := eng.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{})
		if err != nil {
			t.Fatalf("initial Adopt: %v", err)
		}
		if err := os.WriteFile(tbPath, tbBytes, 0o600); err != nil { //nolint:gosec // test temp journal
			t.Fatal(err)
		}

		// Retry on a fresh Engine removes the leftover tombstone without duplicating the receipt.
		fresh := reopen()
		retryRes, err := fresh.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{})
		if err != nil {
			t.Fatalf("Adopt crash-retry failed: %v", err)
		}
		if !retryRes.Applied || !retryRes.WasTombstoned || retryRes.RunID != adoptRes.RunID {
			t.Fatalf("unexpected Adopt crash-retry result: got=%+v want RunID=%s", retryRes, adoptRes.RunID)
		}
		if tb, err := fresh.Tombstone(ctx, contract.UnitShell); err != nil || tb != nil {
			t.Fatalf("leftover tombstone still present after Adopt retry: tb=%+v err=%v", tb, err)
		}
		applied, err := fresh.AppliedUnits(ctx)
		if err != nil || len(applied) != 1 || len(applied[0].Receipts) != 2 {
			t.Fatalf("Adopt retry duplicated receipts: applied=%+v err=%v", applied, err)
		}
	})

	t.Run("Adopt cleans up leftover tombstone when index was cleared without new adopt receipt", func(t *testing.T) {
		t.Parallel()
		w, eng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeUser, false)
		const shellFile = "/srv/accounts/agent/.config/shell.conf"
		if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
			t.Fatal(err)
		}
		uShell := &fixtureUnit{
			id:         contract.UnitShell,
			scope:      contract.ScopeUser,
			ownedPaths: []string{shellFile},
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, shellFile, []byte("shell-v1\n"), 0o600, testOwner())
			},
		}
		resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})
		if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
			t.Fatal(err)
		}
		idxPath := filepath.Join(w.journal, "unit-index.json")
		preUnmIndex, err := os.ReadFile(idxPath) //nolint:gosec // test temp journal
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Unmanage(ctx, contract.UnitShell, resolver, engine.UnmanageOptions{}); err != nil {
			t.Fatal(err)
		}
		// Index already cleared (Unmanaged: false), tombstone file still on disk.
		if err := os.WriteFile(idxPath, preUnmIndex, 0o600); err != nil { //nolint:gosec // test temp journal
			t.Fatal(err)
		}

		fresh := reopen()
		res, err := fresh.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{})
		if err != nil {
			t.Fatalf("Adopt with leftover tombstone failed: %v", err)
		}
		if !res.Applied || !res.WasTombstoned {
			t.Fatalf("unexpected AdoptResult: %+v", res)
		}
		if tb, err := fresh.Tombstone(ctx, contract.UnitShell); err != nil || tb != nil {
			t.Fatalf("leftover tombstone still present: tb=%+v err=%v", tb, err)
		}
	})
}

// TestAdoptRefusesUserUnitOnRootEngineWithRootSet covers L2: a root-scope
// Engine with Root set must refuse adopting a user-scope unit via
// admitRootOperation, matching Unmanage's root-admission guard.
func TestAdoptRefusesUserUnitOnRootEngineWithRootSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	w, rootEng, reopen := newSymlinkedFixtureWorld(t, contract.ScopeRoot, true)
	const shellFile = "/srv/accounts/agent/.config/shell.conf"
	if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "agent", ".config"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.root, shellFile), []byte("shell-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	uShell := &fixtureUnit{
		id:         contract.UnitShell,
		scope:      contract.ScopeUser,
		ownedPaths: []string{shellFile},
	}
	resolver := mapResolver(map[contract.UnitID]*fixtureUnit{contract.UnitShell: uShell})

	// Non-fleet user-scope unit on a root-scope engine with Root set must be refused.
	if _, err := rootEng.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{}); !errors.Is(err, engine.ErrInvalidOptions) {
		t.Fatalf("root-engine Adopt of user unit err = %v, want ErrInvalidOptions", err)
	}

	// Fleet-flagged user-scope unit on a root-scope engine with Root set must also be refused (not drafted).
	if _, err := rootEng.Adopt(ctx, contract.UnitShell, resolver, engine.AdoptOptions{FleetConfig: true}); !errors.Is(err, engine.ErrInvalidOptions) {
		t.Fatalf("root-engine fleet Adopt of user unit err = %v, want ErrInvalidOptions", err)
	}

	fresh := reopen()
	if applied, err := fresh.AppliedUnits(ctx); err != nil || len(applied) != 0 {
		t.Fatalf("refused Adopt mutated applied units: %+v (err=%v)", applied, err)
	}
	if drafts, err := fresh.AdoptDrafts(ctx); err != nil || len(drafts) != 0 {
		t.Fatalf("refused Adopt wrote a draft: %+v (err=%v)", drafts, err)
	}
}
