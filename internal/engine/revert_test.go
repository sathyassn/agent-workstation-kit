package engine_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// fixtureUnit is a flexible multi-unit test double that applies file writes,
// managed blocks and optional state-provider updates, tracks Revert calls,
// and respects ProtectedAccessFromContext when reverting.
type fixtureUnit struct {
	id           contract.UnitID
	scope        contract.Scope
	deps         []contract.UnitID
	ownedPaths   []string
	ownedKeys    []contract.StateKey
	applyFn      func(ctx context.Context, tx contract.Tx, p contract.Plan) error
	verifyFn     func(ctx context.Context, p contract.Plan) (contract.Result, error)
	revertFn     func(ctx context.Context, tx contract.Tx, r contract.Receipt) error
	applyCalls   int
	verifyCalls  int
	revertCalls  int
	revertOrder  *[]contract.UnitID
	applyOrder   *[]contract.UnitID
	verifyFailed bool
}

func (u *fixtureUnit) ID() contract.UnitID { return u.id }

func (u *fixtureUnit) Describe(_ context.Context) (contract.Description, error) {
	sc := u.scope
	if sc == "" {
		sc = contract.ScopeUser
	}
	return contract.Description{
		Unit:           u.id,
		Scope:          sc,
		DependsOn:      slices.Clone(u.deps),
		OwnedPaths:     slices.Clone(u.ownedPaths),
		OwnedStateKeys: slices.Clone(u.ownedKeys),
	}, nil
}

func (u *fixtureUnit) Plan(_ context.Context, _ contract.Inputs) (contract.Plan, error) {
	return u.plan(), nil
}

func (u *fixtureUnit) plan() contract.Plan {
	return contract.Plan{
		ID:     contract.PlanID("plan-" + string(u.id)),
		Unit:   u.id,
		Digest: contract.Digest("digest-" + string(u.id)),
	}
}

func (u *fixtureUnit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	u.applyCalls++
	if u.applyOrder != nil {
		*u.applyOrder = append(*u.applyOrder, u.id)
	}
	if u.applyFn != nil {
		return u.applyFn(ctx, tx, p)
	}
	return nil
}

func (u *fixtureUnit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	u.verifyCalls++
	if u.verifyFn != nil {
		return u.verifyFn(ctx, p)
	}
	if u.verifyFailed {
		return contract.Result{Unit: u.id, Outcome: contract.OutcomeFailed}, nil
	}
	return contract.Result{Unit: u.id, Outcome: contract.OutcomeVerified}, nil
}

func (u *fixtureUnit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	u.revertCalls++
	if u.revertOrder != nil {
		*u.revertOrder = append(*u.revertOrder, u.id)
	}
	if u.revertFn != nil {
		return u.revertFn(ctx, tx, r)
	}
	return nil
}

func (u *fixtureUnit) Status(_ context.Context) (contract.Status, error) {
	return contract.Status{Unit: u.id}, nil
}

func mapResolver(units map[contract.UnitID]*fixtureUnit) engine.Resolver {
	return func(_ context.Context, id contract.UnitID) (contract.Unit, contract.Plan, error) {
		u, ok := units[id]
		if !ok {
			return nil, contract.Plan{}, errors.New("unknown test unit: " + string(id))
		}
		return u, u.plan(), nil
	}
}

func testOwner() contract.Owner {
	return contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
}

// TestRevertToBaselinePassesMatchDigestAndKeepsProtectedAccess covers TSK-020
// AC-1: reverting to baseline on a multi-stage fixture runs in reverse stage
// and dependency order, keeps the protected-access closure, leaves foreign
// content outside managed blocks byte-identical, passes the baseline match
// digest, and survives fresh-Engine persistence across symlinked temp paths.
func TestRevertToBaselinePassesMatchDigestAndKeepsProtectedAccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Exercise macOS-style symlinked root paths (like /var -> /private/var).
	realBase := t.TempDir()
	linkBase := filepath.Join(t.TempDir(), "sym-base")
	if err := os.Symlink(realBase, linkBase); err != nil {
		t.Fatalf("symlink temp base: %v", err)
	}

	w := worldAt(linkBase)
	const (
		pkgFile     = "/etc/wskit-fixture/packages.conf"
		acctFile    = "/etc/wskit-fixture/accounts.conf"
		fwFile      = "/etc/wskit-fixture/firewall.conf"
		sshFile     = "/etc/wskit-fixture/sshd.conf"
		keyPath     = "/srv/accounts/ops/.ssh/authorized_keys"
		sharedFile  = "/etc/wskit-fixture/shared.conf"
		runtimeFile = "/etc/wskit-fixture/runtimes.conf"
		toolsFile   = "/etc/wskit-fixture/tools.conf"
	)

	// Pre-kit baseline files on disk.
	foreignShared := "header line 1\nkeep-me=true\n"
	if err := os.MkdirAll(filepath.Join(w.root, "etc", "wskit-fixture"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "ops", ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.root, sharedFile), []byte(foreignShared), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build engine without pre-seeding account baseline so RecordBaselinePoint writes it.
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	advance := func() time.Time {
		now = now.Add(time.Minute)
		return now
	}
	self := w.table.Spawn()
	seedPublicBaselineReceipt(t, w.pubDir)
	eng, err := engine.New(engine.Options{
		JournalDir:      w.journal,
		HostLock:        w.hostLock,
		Root:            w.root,
		PublicExportDir: w.pubDir,
		Scope:           contract.ScopeUser,
		Containment:     w.cont,
		Inspector:       w.table.Inspector(self),
		Now:             advance,
		LookupEnv:       func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Track simulated host state for StateView collection.
	livePkgs := []contract.PackageEntry{
		{Manager: contract.PackageManagerAPT, Name: "base-files", Version: "13", Mark: contract.PackageMarkManual},
	}
	liveAccts := []contract.AccountEntry{
		{Name: "bootstrap", UID: 1000, GID: 1000, Home: "/srv/accounts/bootstrap", Shell: "/bin/bash"},
	}
	liveGroups := []contract.GroupEntry{
		{Name: "sudo", GID: 27, Members: []string{"bootstrap"}},
	}
	liveServices := []contract.ServiceEntry{}
	liveFW := contract.FirewallView{Provider: contract.ProviderUFW, Enabled: false}
	liveSSH := contract.SSHView{Enabled: false, Settings: map[string]string{}}

	collectState := func(_ context.Context) (contract.StateView, error) {
		var files []contract.FileEntry
		for _, p := range []string{pkgFile, acctFile, fwFile, sshFile, keyPath, sharedFile, runtimeFile, toolsFile} {
			full := filepath.Join(w.root, p)
			data, rerr := os.ReadFile(full) //nolint:gosec // test temp root
			if errors.Is(rerr, os.ErrNotExist) {
				files = append(files, contract.FileEntry{Path: p, Kind: contract.StateFileAbsent})
				continue
			}
			if rerr != nil {
				return contract.StateView{}, rerr
			}
			sum := sha256Hex(data)
			files = append(files, contract.FileEntry{
				Path:   p,
				Kind:   contract.StateFileRegular,
				Mode:   0o600,
				Digest: sum,
			})
		}
		return contract.StateView{
			Packages: slices.Clone(livePkgs),
			Accounts: slices.Clone(liveAccts),
			Groups:   slices.Clone(liveGroups),
			Hostname: contract.HostnameView{Static: "lab-node-01"},
			Services: slices.Clone(liveServices),
			Firewall: contract.FirewallView{
				Provider:        liveFW.Provider,
				Enabled:         liveFW.Enabled,
				DefaultIncoming: liveFW.DefaultIncoming,
				Rules:           slices.Clone(liveFW.Rules),
			},
			SSH: contract.SSHView{
				Enabled:  liveSSH.Enabled,
				Settings: cloneStringMap(liveSSH.Settings),
			},
			Files: files,
		}, nil
	}

	// Capture immutable baseline point.
	baseState, err := collectState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	basePt, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
		Record: &contract.BaselineRecord{
			Label: contract.BaselineLabelPreKit,
			Scope: contract.ScopeUser,
			State: baseState,
		},
		KitVersion:    "1.0.0-alpha.1",
		ReleaseBinary: "/opt/agent-workstation-kit/releases/1.0.0-alpha.1/bin/wskit",
	})
	if err != nil {
		t.Fatalf("RecordBaselinePoint: %v", err)
	}
	if basePt.ID != engine.PointBaseline || basePt.BaselineLabel != contract.BaselineLabelPreKit {
		t.Fatalf("unexpected baseline point: %+v", basePt)
	}
	// Overwriting baseline is refused.
	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{KitVersion: "1.0.0"}); !errors.Is(err, engine.ErrBaselineExists) {
		t.Fatalf("duplicate baseline err = %v, want ErrBaselineExists", err)
	}

	const pubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKeyForFixture ops@lab"
	closure := &engine.ProtectedAccessClosure{
		ProofRunID:      contract.RunID("r1122334455667788"),
		ProvenAt:        now,
		Path:            "mesh-vpn ssh ops@lab-node-01",
		Packages:        []string{"tailscale", "openssh-server"},
		Account:         "ops",
		Groups:          []string{"ssh-users"},
		KeyPaths:        []string{keyPath},
		AuthorizedKeys:  []string{pubKey},
		FirewallRules:   []string{"allow in on tailscale0 to any port 22 proto tcp"},
		FirewallEnabled: true,
		Services:        []string{"tailscaled", "ssh"},
		SSHEnabled:      true,
		SSHSettings:     []string{"AllowGroups", "PasswordAuthentication"},
	}

	var revertOrder []contract.UnitID
	owner := testOwner()
	units := map[contract.UnitID]*fixtureUnit{
		contract.UnitPackages: {
			id: contract.UnitPackages, ownedPaths: []string{pkgFile}, revertOrder: &revertOrder,
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				livePkgs = append(livePkgs,
					contract.PackageEntry{Manager: contract.PackageManagerAPT, Name: "tailscale", Version: "1.78.0", Mark: contract.PackageMarkManual},
					contract.PackageEntry{Manager: contract.PackageManagerAPT, Name: "openssh-server", Version: "9.6", Mark: contract.PackageMarkManual},
					contract.PackageEntry{Manager: contract.PackageManagerAPT, Name: "ripgrep", Version: "14.1.0", Mark: contract.PackageMarkManual},
				)
				return tx.WriteFile(ctx, pkgFile, []byte("pkgs=installed\n"), 0o600, owner)
			},
			revertFn: func(ctx context.Context, _ contract.Tx, _ contract.Receipt) error {
				pc := engine.ProtectedAccessFromContext(ctx)
				kept := make([]contract.PackageEntry, 0, len(livePkgs))
				for _, p := range livePkgs {
					if p.Name == "base-files" || (pc != nil && slices.Contains(pc.Packages, p.Name)) {
						kept = append(kept, p)
					}
				}
				livePkgs = kept
				return nil
			},
		},
		contract.UnitAccounts: {
			id: contract.UnitAccounts, deps: []contract.UnitID{contract.UnitPackages}, ownedPaths: []string{acctFile, keyPath}, revertOrder: &revertOrder,
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				liveAccts = append(liveAccts,
					contract.AccountEntry{Name: "ops", UID: 1001, GID: 1001, Home: "/srv/accounts/ops", Shell: "/bin/bash", Groups: []string{"ssh-users"}, AuthorizedKeys: []string{pubKey}},
					contract.AccountEntry{Name: "agent", UID: 1002, GID: 1002, Home: "/srv/accounts/agent", Shell: "/bin/bash"},
				)
				liveGroups = append(liveGroups, contract.GroupEntry{Name: "ssh-users", GID: 2001, Members: []string{"ops"}})
				if err := tx.WriteFile(ctx, acctFile, []byte("accounts=configured\n"), 0o600, owner); err != nil {
					return err
				}
				return tx.WriteFile(ctx, keyPath, []byte(pubKey+"\n"), 0o600, owner)
			},
			revertFn: func(ctx context.Context, _ contract.Tx, _ contract.Receipt) error {
				pc := engine.ProtectedAccessFromContext(ctx)
				var keptAccts []contract.AccountEntry
				for _, a := range liveAccts {
					if a.Name == "bootstrap" || (pc != nil && a.Name == pc.Account) {
						keptAccts = append(keptAccts, a)
					}
				}
				liveAccts = keptAccts
				var keptGroups []contract.GroupEntry
				for _, g := range liveGroups {
					if g.Name == "sudo" || (pc != nil && slices.Contains(pc.Groups, g.Name)) {
						keptGroups = append(keptGroups, g)
					}
				}
				liveGroups = keptGroups
				return nil
			},
		},
		contract.UnitFirewall: {
			id: contract.UnitFirewall, deps: []contract.UnitID{contract.UnitPackages}, ownedPaths: []string{fwFile}, revertOrder: &revertOrder,
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				liveFW = contract.FirewallView{
					Provider: contract.ProviderUFW,
					Enabled:  true,
					Rules: []contract.FirewallRule{
						{Spec: "allow in on tailscale0 to any port 22 proto tcp"},
						{Spec: "allow in on eth0 to any port 443 proto tcp"},
					},
				}
				return tx.WriteFile(ctx, fwFile, []byte("fw=hardened\n"), 0o600, owner)
			},
			revertFn: func(ctx context.Context, _ contract.Tx, _ contract.Receipt) error {
				pc := engine.ProtectedAccessFromContext(ctx)
				var keptRules []contract.FirewallRule
				for _, r := range liveFW.Rules {
					if pc != nil && slices.Contains(pc.FirewallRules, r.Spec) {
						keptRules = append(keptRules, r)
					}
				}
				liveFW.Rules = keptRules
				if pc == nil || !pc.FirewallEnabled {
					liveFW.Enabled = false
				}
				return nil
			},
		},
		contract.UnitSSH: {
			id: contract.UnitSSH, deps: []contract.UnitID{contract.UnitAccounts, contract.UnitFirewall}, ownedPaths: []string{sshFile}, revertOrder: &revertOrder,
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				liveServices = append(liveServices,
					contract.ServiceEntry{Manager: contract.ServiceManagerSystemd, Name: "tailscaled", Enabled: true, Running: true},
					contract.ServiceEntry{Manager: contract.ServiceManagerSystemd, Name: "ssh", Enabled: true, Running: true},
					contract.ServiceEntry{Manager: contract.ServiceManagerSystemd, Name: "extra-daemon", Enabled: true, Running: true},
				)
				liveSSH = contract.SSHView{
					Enabled: true,
					Settings: map[string]string{
						"AllowGroups":            "ssh-users",
						"PasswordAuthentication": "no",
						"X11Forwarding":          "no",
					},
				}
				return tx.WriteFile(ctx, sshFile, []byte("ssh=hardened\n"), 0o600, owner)
			},
			revertFn: func(ctx context.Context, _ contract.Tx, _ contract.Receipt) error {
				pc := engine.ProtectedAccessFromContext(ctx)
				var keptSvc []contract.ServiceEntry
				for _, s := range liveServices {
					if pc != nil && slices.Contains(pc.Services, s.Name) {
						keptSvc = append(keptSvc, s)
					}
				}
				liveServices = keptSvc
				keptSettings := map[string]string{}
				for k, v := range liveSSH.Settings {
					if pc != nil && slices.Contains(pc.SSHSettings, k) {
						keptSettings[k] = v
					}
				}
				liveSSH.Settings = keptSettings
				if pc == nil || !pc.SSHEnabled {
					liveSSH.Enabled = false
				}
				return nil
			},
		},
		contract.UnitShell: {
			id: contract.UnitShell, deps: []contract.UnitID{contract.UnitAccounts}, ownedPaths: []string{sharedFile}, revertOrder: &revertOrder,
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.EnsureBlock(ctx, sharedFile, contract.ManagedBlock{
					ID: "wskit-shell", Begin: "# BEGIN wskit-shell", End: "# END wskit-shell", Body: "export EDITOR=vim",
				})
			},
		},
		contract.UnitRuntimes: {
			id: contract.UnitRuntimes, deps: []contract.UnitID{contract.UnitShell}, ownedPaths: []string{runtimeFile}, revertOrder: &revertOrder,
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, runtimeFile, []byte("go=1.26\n"), 0o600, owner)
			},
		},
		contract.UnitTools: {
			id: contract.UnitTools, deps: []contract.UnitID{contract.UnitRuntimes}, ownedPaths: []string{toolsFile}, revertOrder: &revertOrder,
			applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
				return tx.WriteFile(ctx, toolsFile, []byte("tools=installed\n"), 0o600, owner)
			},
		},
	}

	// Apply all units in forward stage and dependency order.
	applySeq := []contract.UnitID{
		contract.UnitPackages,
		contract.UnitAccounts,
		contract.UnitFirewall,
		contract.UnitSSH,
		contract.UnitShell,
		contract.UnitRuntimes,
		contract.UnitTools,
	}
	for _, id := range applySeq {
		u := units[id]
		if err := eng.Apply(ctx, u, u.plan()); err != nil {
			t.Fatalf("Apply %s: %v", id, err)
		}
	}

	// Record a stable point after S6 agent stage.
	curState, err := collectState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stablePt, err := eng.RecordPoint(ctx, engine.PointSpec{
		ID:            "sp-agent-deadbeef",
		Stage:         contract.StageAgent,
		Stable:        true,
		KitVersion:    "1.0.0-alpha.1",
		ReleaseBinary: "/opt/agent-workstation-kit/releases/1.0.0-alpha.1/bin/wskit",
		State:         &curState,
	})
	if err != nil {
		t.Fatalf("RecordPoint: %v", err)
	}

	// Fresh Engine instance (zero in-memory cache) reads points and executes revert.
	self2 := w.table.Spawn()
	freshEng, err := engine.New(engine.Options{
		JournalDir:      w.journal,
		HostLock:        w.hostLock,
		Root:            w.root,
		PublicExportDir: w.pubDir,
		Scope:           contract.ScopeUser,
		Containment:     w.cont,
		Inspector:       w.table.Inspector(self2),
		Now:             advance,
		LookupEnv:       func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatal(err)
	}

	pts, err := freshEng.RestorePoints(ctx)
	if err != nil {
		t.Fatalf("RestorePoints: %v", err)
	}
	if len(pts) != 2 || pts[0].ID != engine.PointBaseline || pts[1].ID != stablePt.ID {
		t.Fatalf("RestorePoints = %+v, want [baseline, %s]", pts, stablePt.ID)
	}
	resolvedStable, err := freshEng.ResolvePoint(ctx, engine.PointStable)
	if err != nil || resolvedStable.ID != stablePt.ID {
		t.Fatalf("ResolvePoint(stable) = (%+v, %v), want %s", resolvedStable, err, stablePt.ID)
	}

	revOpts := engine.RevertOptions{
		ProtectedAccess: closure,
		Safeguards:      engine.SafeguardStatus{DeadManReady: true, HomeArchiveReady: true},
		PlatformOS:      "linux",
		CollectState:    collectState,
	}

	// Preview first: verify reverse stage and dependency order.
	plan, err := freshEng.PlanRevert(ctx, engine.PointBaseline, revOpts)
	if err != nil {
		t.Fatalf("PlanRevert: %v", err)
	}
	if len(plan.Steps) != len(applySeq) {
		t.Fatalf("PlanRevert steps = %d, want %d", len(plan.Steps), len(applySeq))
	}
	pos := map[contract.UnitID]int{}
	for i, st := range plan.Steps {
		pos[st.Unit] = i
	}
	// Agent stage (tools -> runtimes -> shell) MUST come before remote (ssh -> firewall)
	// which MUST come before identity (accounts) which MUST come before packages.
	mustPrecedes := [][2]contract.UnitID{
		{contract.UnitTools, contract.UnitRuntimes},
		{contract.UnitRuntimes, contract.UnitShell},
		{contract.UnitShell, contract.UnitSSH},
		{contract.UnitSSH, contract.UnitFirewall},
		{contract.UnitSSH, contract.UnitAccounts},
		{contract.UnitFirewall, contract.UnitPackages},
		{contract.UnitAccounts, contract.UnitPackages},
	}
	for _, pair := range mustPrecedes {
		if pos[pair[0]] >= pos[pair[1]] {
			t.Errorf("revert order violated: %s (pos %d) must precede %s (pos %d); steps=%+v",
				pair[0], pos[pair[0]], pair[1], pos[pair[1]], plan.Steps)
		}
	}

	// Execute revert --to baseline.
	res, err := freshEng.RevertTo(ctx, engine.PointBaseline, mapResolver(units), revOpts)
	if err != nil {
		t.Fatalf("RevertTo baseline: %v", err)
	}
	if res.MatchReport == nil || !res.MatchReport.Matched {
		t.Fatalf("MatchReport failed: %+v", res.MatchReport)
	}
	if len(res.MatchReport.Unexplained) != 0 {
		t.Fatalf("unexpected unexplained diffs: %+v", res.MatchReport.Unexplained)
	}
	// Verify protected-access closure exemptions are listed with OriginProtectedAccess.
	sawProtected := false
	for _, d := range res.MatchReport.Exempted {
		if d.Origin == engine.OriginProtectedAccess {
			sawProtected = true
			break
		}
	}
	if !sawProtected {
		t.Fatalf("expected OriginProtectedAccess exemptions in MatchReport: %+v", res.MatchReport.Exempted)
	}
	// Protected key file MUST survive revert untouched.
	gotKey, err := os.ReadFile(filepath.Join(w.root, keyPath))
	if err != nil || string(gotKey) != pubKey+"\n" {
		t.Fatalf("protected key file = (%q, %v), want %q", string(gotKey), err, pubKey+"\n")
	}
	// Foreign content in shared.conf MUST be byte-identical to pre-kit baseline.
	gotShared, err := os.ReadFile(filepath.Join(w.root, sharedFile))
	if err != nil || string(gotShared) != foreignShared {
		t.Fatalf("shared.conf = (%q, %v), want exact pre-kit bytes %q", string(gotShared), err, foreignShared)
	}
	// Non-protected created files MUST be removed.
	for _, removed := range []string{pkgFile, acctFile, fwFile, sshFile, runtimeFile, toolsFile} {
		if _, err := os.Stat(filepath.Join(w.root, removed)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("file %s still exists after revert to baseline: err=%v", removed, err)
		}
	}
	// Revert report prints protected-access closure and match result.
	formatted := res.Format()
	if !strings.Contains(formatted, "Protected-access closure") || !strings.Contains(formatted, "Baseline match digest: PASS") {
		t.Fatalf("formatted revert report missing closure or match pass:\n%s", formatted)
	}

	// Fresh Engine confirms applied units are empty and RevertReceipt is persisted.
	self3 := w.table.Spawn()
	verifyEng, err := engine.New(engine.Options{
		JournalDir: w.journal, HostLock: w.hostLock, Root: w.root, PublicExportDir: w.pubDir,
		Scope: contract.ScopeUser, Containment: w.cont, Inspector: w.table.Inspector(self3),
	})
	if err != nil {
		t.Fatal(err)
	}
	applied, err := verifyEng.AppliedUnits(ctx)
	if err != nil || len(applied) != 0 {
		t.Fatalf("AppliedUnits after baseline revert = (%+v, %v), want empty", applied, err)
	}
	rcpt, err := verifyEng.ReadRevertReceipt(res.RunID)
	if err != nil || rcpt == nil || rcpt.Outcome != contract.OutcomeVerified {
		t.Fatalf("ReadRevertReceipt = (%+v, %v), want verified", rcpt, err)
	}
}

// TestRevertRefusesUnitMutatingProtectedPath verifies that tx refuses a unit's
// Revert if it tries to remove a file inside ProtectedAccess.KeyPaths.
func TestRevertRefusesUnitMutatingProtectedPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	eng, _ := w.engine(t)

	const keyPath = "/srv/accounts/ops/.ssh/authorized_keys"
	if err := os.MkdirAll(filepath.Join(w.root, "srv", "accounts", "ops", ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{KitVersion: "1.0.0"}); err != nil {
		t.Fatalf("RecordBaselinePoint: %v", err)
	}
	owner := testOwner()
	u := &fixtureUnit{
		id:         contract.UnitShell,
		ownedPaths: []string{keyPath},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, keyPath, []byte("ssh-ed25519 AAAA ops@lab\n"), 0o600, owner)
		},
		revertFn: func(ctx context.Context, tx contract.Tx, _ contract.Receipt) error {
			return tx.Remove(ctx, keyPath)
		},
	}
	if err := eng.Apply(ctx, u, u.plan()); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	closure := &engine.ProtectedAccessClosure{
		ProofRunID: contract.RunID("r1122334455667788"),
		Path:       "mesh-vpn ssh ops@lab",
		KeyPaths:   []string{keyPath},
	}
	_, err := eng.RevertTo(ctx, engine.PointBaseline, mapResolver(map[contract.UnitID]*fixtureUnit{u.id: u}), engine.RevertOptions{
		ProtectedAccess: closure,
	})
	if !errors.Is(err, engine.ErrProtectedAccessBroken) {
		t.Fatalf("RevertTo err = %v, want ErrProtectedAccessBroken", err)
	}
	if engine.ExitCode(err) != contract.ExitRecoveryBlocks {
		t.Fatalf("ExitCode = %d, want %d", engine.ExitCode(err), contract.ExitRecoveryBlocks)
	}
	if _, statErr := os.Stat(filepath.Join(w.root, keyPath)); statErr != nil {
		t.Fatalf("protected key path was deleted despite refusal: %v", statErr)
	}
}

// TestRetentionNeverPrunesPointReferencesAndKeptDebs verifies EPC-005 AC-4 and
// TSK-020 retention: receipts, backups, kept .deb files and staged release
// binaries referenced by an advertised point are NEVER pruned until the point
// is explicitly retired first, and kept .deb digests are verified on downgrade.
func TestRetentionNeverPrunesPointReferencesAndKeptDebs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Use symlinked temp base to verify macOS temp-dir canonicalisation.
	realBase := t.TempDir()
	linkBase := filepath.Join(t.TempDir(), "sym-ret")
	if err := os.Symlink(realBase, linkBase); err != nil {
		t.Fatal(err)
	}
	w := worldAt(linkBase)
	const file1 = "/etc/wskit-test/pkg1.conf"
	const file2 = "/etc/wskit-test/pkg2.conf"
	if err := os.MkdirAll(filepath.Join(w.root, "etc", "wskit-test"), 0o750); err != nil {
		t.Fatal(err)
	}
	eng, _ := w.engine(t)

	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{KitVersion: "1.0.0"}); err != nil {
		t.Fatalf("RecordBaselinePoint: %v", err)
	}
	owner := testOwner()
	uPkg := &fixtureUnit{
		id:         contract.UnitPackages,
		ownedPaths: []string{file1},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, file1, []byte("v1\n"), 0o600, owner)
		},
	}
	uShell := &fixtureUnit{
		id:         contract.UnitShell,
		deps:       []contract.UnitID{contract.UnitPackages},
		ownedPaths: []string{file2},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, file2, []byte("s1\n"), 0o600, owner)
		},
	}
	units := map[contract.UnitID]*fixtureUnit{uPkg.id: uPkg, uShell.id: uShell}

	if err := eng.Apply(ctx, uPkg, uPkg.plan()); err != nil {
		t.Fatalf("Apply packages: %v", err)
	}
	applied1, err := eng.AppliedUnits(ctx)
	if err != nil || len(applied1) != 1 {
		t.Fatalf("AppliedUnits = (%+v, %v)", applied1, err)
	}
	run1 := applied1[0].Receipts[0]

	// Keep deb1 via symlinked SourcePath linked to run1.
	debSrcDir := filepath.Join(linkBase, "deb-src")
	if err := os.MkdirAll(debSrcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	debSrc := filepath.Join(debSrcDir, "demo_1.0_amd64.deb")
	deb1Bytes := []byte("fake-deb-archive-v1.0")
	if err := os.WriteFile(debSrc, deb1Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	deb1, err := eng.KeepDeb(ctx, engine.KeepDebInput{
		Package:    "demo",
		Version:    "1.0-1",
		Arch:       "amd64",
		RunID:      run1,
		SourcePath: debSrc,
	})
	if err != nil {
		t.Fatalf("KeepDeb(SourcePath): %v", err)
	}

	// Stage two release folders under a symlinked releases root.
	relRoot := filepath.Join(linkBase, "releases")
	relKeep := filepath.Join(relRoot, "1.0.0", "bin", "wskit")
	relUnused := filepath.Join(relRoot, "0.9.0", "bin", "wskit")
	for _, p := range []string{relKeep, relUnused} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("bin"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Record point sp-packages-1 referencing run1, deb1, release 1.0.0, and a cross-account ref.
	pt1, err := eng.RecordPoint(ctx, engine.PointSpec{
		ID:            "sp-packages-1",
		Stage:         contract.StagePackages,
		Stable:        true,
		KitVersion:    "1.0.0",
		ReleaseBinary: relKeep,
		AccountRefs: []engine.CrossAccountRef{
			{Account: "agent", Scope: contract.ScopeUser, Receipts: []contract.RunID{"r9988776655443322"}},
		},
	})
	if err != nil {
		t.Fatalf("RecordPoint: %v", err)
	}
	if len(pt1.KeptDebs) != 1 || pt1.KeptDebs[0].Filename != deb1.Filename {
		t.Fatalf("point kept_debs = %+v, want [%s]", pt1.KeptDebs, deb1.Filename)
	}

	// Apply shell (run2) and keep an unreferenced deb2, then revert shell back to sp-packages-1.
	if err := eng.Apply(ctx, uShell, uShell.plan()); err != nil {
		t.Fatalf("Apply shell: %v", err)
	}
	applied2, err := eng.AppliedUnits(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var run2 contract.RunID
	for _, a := range applied2 {
		if a.Unit == contract.UnitShell {
			run2 = a.Receipts[0]
		}
	}
	deb2, err := eng.KeepDeb(ctx, engine.KeepDebInput{
		Package: "extra",
		Version: "2.0-1",
		Arch:    "amd64",
		RunID:   run2,
		Data:    []byte("fake-deb-archive-v2.0"),
	})
	if err != nil {
		t.Fatalf("KeepDeb(Data): %v", err)
	}

	var downgraded []string
	if _, err := eng.RevertTo(ctx, engine.PointStable, mapResolver(units), engine.RevertOptions{
		DowngradeDeb: func(_ context.Context, d engine.KeptDeb, debPath string) error {
			if _, statErr := os.Stat(debPath); statErr != nil {
				return statErr
			}
			downgraded = append(downgraded, d.Filename)
			return nil
		},
	}); err != nil {
		t.Fatalf("RevertTo stable: %v", err)
	}
	if !slices.Contains(downgraded, deb2.Filename) {
		t.Fatalf("expected deb2 downgrade callback, got %v", downgraded)
	}

	// Dry-run Prune must preview keeping run1, deb1 and relKeep while marking run2, deb2 and relUnused removable.
	preview, err := eng.Prune(ctx, engine.PruneOptions{
		DryRun:            true,
		StagedReleasesDir: relRoot,
		PruneReleases:     true,
	})
	if err != nil {
		t.Fatalf("Prune dry-run: %v", err)
	}
	if !slices.Contains(preview.KeptRuns, run1) || !slices.Contains(preview.RemovedRuns, run2) {
		t.Fatalf("Prune preview runs = kept:%v removed:%v", preview.KeptRuns, preview.RemovedRuns)
	}
	if !slices.Contains(preview.KeptDebs, deb1.Filename) || !slices.Contains(preview.RemovedDebs, deb2.Filename) {
		t.Fatalf("Prune preview debs = kept:%v removed:%v", preview.KeptDebs, preview.RemovedDebs)
	}
	// Dry-run must not delete anything.
	if _, err := os.Stat(filepath.Join(w.journal, "debs", deb2.Filename)); err != nil {
		t.Fatalf("DryRun deleted deb2: %v", err)
	}

	// Real Prune removes run2, deb2 and unused release 0.9.0, while keeping everything sp-packages-1 references.
	rep, err := eng.Prune(ctx, engine.PruneOptions{
		DryRun:            false,
		StagedReleasesDir: relRoot,
		PruneReleases:     true,
	})
	if err != nil {
		t.Fatalf("Prune apply: %v", err)
	}
	if !slices.Contains(rep.KeptRuns, run1) || !slices.Contains(rep.KeptDebs, deb1.Filename) {
		t.Fatalf("Prune failed to keep point references: %+v", rep)
	}
	if _, err := os.Stat(filepath.Join(w.journal, "receipts", string(run1)+".json")); err != nil {
		t.Fatalf("run1 receipt missing after prune: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.journal, "backups", string(run1), "manifest.json")); err != nil {
		t.Fatalf("run1 backup missing after prune: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.journal, "debs", deb1.Filename)); err != nil {
		t.Fatalf("deb1 missing after prune: %v", err)
	}
	if _, err := os.Stat(relKeep); err != nil {
		t.Fatalf("referenced release 1.0.0 pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(filepath.Dir(relUnused))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreferenced release 0.9.0 still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.journal, "debs", deb2.Filename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreferenced deb2 still exists: %v", err)
	}

	// Retiring baseline or stable alias is refused.
	if err := eng.RetirePoint(ctx, engine.PointBaseline); !errors.Is(err, engine.ErrBaselineImmutable) {
		t.Fatalf("RetirePoint(baseline) = %v, want ErrBaselineImmutable", err)
	}
	if err := eng.RetirePoint(ctx, engine.PointStable); !errors.Is(err, engine.ErrInvalidPoint) {
		t.Fatalf("RetirePoint(stable) = %v, want ErrInvalidPoint", err)
	}

	// Tampering with deb1 fails VerifyKeptDeb and RevertTo closed with ErrDebMismatch.
	deb1Path := filepath.Join(w.journal, "debs", deb1.Filename)
	if err := os.WriteFile(deb1Path, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RevertTo(ctx, engine.PointBaseline, mapResolver(units), engine.RevertOptions{}); !errors.Is(err, engine.ErrDebMismatch) {
		t.Fatalf("RevertTo with tampered deb = %v, want ErrDebMismatch", err)
	}
	// Restore valid deb1 bytes and revert to baseline cleanly.
	if err := os.WriteFile(deb1Path, deb1Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RevertTo(ctx, engine.PointBaseline, mapResolver(units), engine.RevertOptions{}); err != nil {
		t.Fatalf("RevertTo baseline after deb restore: %v", err)
	}

	// Even though packages is now reverted, sp-packages-1 STILL advertises run1 & deb1,
	// so Prune MUST keep them until sp-packages-1 is retired first!
	repStillKept, err := eng.Prune(ctx, engine.PruneOptions{DryRun: false, StagedReleasesDir: relRoot, PruneReleases: true})
	if err != nil {
		t.Fatalf("Prune before retire: %v", err)
	}
	if !slices.Contains(repStillKept.KeptRuns, run1) || !slices.Contains(repStillKept.KeptDebs, deb1.Filename) {
		t.Fatalf("Prune pruned items still referenced by advertised point: %+v", repStillKept)
	}

	// Retire sp-packages-1 -> removed from advertised points and public export FIRST.
	if err := eng.RetirePoint(ctx, pt1.ID); err != nil {
		t.Fatalf("RetirePoint(%s): %v", pt1.ID, err)
	}
	ptsAfterRetire, err := eng.RestorePoints(ctx)
	if err != nil || len(ptsAfterRetire) != 1 || ptsAfterRetire[0].ID != engine.PointBaseline {
		t.Fatalf("RestorePoints after retire = (%+v, %v), want [baseline]", ptsAfterRetire, err)
	}
	// Public export also reflects retirement.
	rawExp, err := os.ReadFile(filepath.Join(w.pubDir, "restore-points.json"))
	if err != nil {
		t.Fatalf("read public restore-points.json: %v", err)
	}
	var pubExp engine.RestorePointsExport
	if err := json.Unmarshal(rawExp, &pubExp); err != nil || len(pubExp.Points) != 1 {
		t.Fatalf("public export after retire = (%+v, %v), want 1 point", pubExp, err)
	}

	// Now Prune removes run1, deb1 and release 1.0.0.
	repAfterRetire, err := eng.Prune(ctx, engine.PruneOptions{DryRun: false, StagedReleasesDir: relRoot, PruneReleases: true})
	if err != nil {
		t.Fatalf("Prune after retire: %v", err)
	}
	if !slices.Contains(repAfterRetire.RemovedRuns, run1) || !slices.Contains(repAfterRetire.RemovedDebs, deb1.Filename) {
		t.Fatalf("Prune after retire did not remove retired artefacts: %+v", repAfterRetire)
	}
}

// TestRevertSafeguardsDriftAndSingleUnit checks T3/T4 safeguard refusals,
// drift policies (stop/keep/overwrite), as-found warnings, and single-unit
// revert dependant refusal.
func TestRevertSafeguardsDriftAndSingleUnit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	eng, _ := w.engine(t)

	// Record an as-found baseline.
	if err := os.Remove(filepath.Join(w.journal, engine.BaselineRecordFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
		Record:     &contract.BaselineRecord{Label: contract.BaselineLabelAsFound, Scope: contract.ScopeUser},
		KitVersion: "1.0.0",
	}); err != nil {
		t.Fatalf("RecordBaselinePoint(as-found): %v", err)
	}

	const (
		sshPath   = "/etc/wskit-test/ssh-safe.conf"
		acctPath  = "/etc/wskit-test/acct-safe.conf"
		shellPath = "/etc/wskit-test/shell-drift.conf"
		rtPath    = "/etc/wskit-test/rt-leaf.conf"
	)
	owner := testOwner()
	uAcct := &fixtureUnit{
		id: contract.UnitAccounts, ownedPaths: []string{acctPath},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, acctPath, []byte("acct\n"), 0o600, owner)
		},
	}
	uSSH := &fixtureUnit{
		id: contract.UnitSSH, deps: []contract.UnitID{contract.UnitAccounts}, ownedPaths: []string{sshPath},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, sshPath, []byte("ssh\n"), 0o600, owner)
		},
	}
	uShell := &fixtureUnit{
		id: contract.UnitShell, deps: []contract.UnitID{contract.UnitAccounts}, ownedPaths: []string{shellPath},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, shellPath, []byte("shell-v1\n"), 0o600, owner)
		},
	}
	uRT := &fixtureUnit{
		id: contract.UnitRuntimes, deps: []contract.UnitID{contract.UnitShell}, ownedPaths: []string{rtPath},
		applyFn: func(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
			return tx.WriteFile(ctx, rtPath, []byte("rt-v1\n"), 0o600, owner)
		},
	}
	units := map[contract.UnitID]*fixtureUnit{
		uAcct.id: uAcct, uSSH.id: uSSH, uShell.id: uShell, uRT.id: uRT,
	}
	for _, u := range []*fixtureUnit{uAcct, uSSH, uShell, uRT} {
		if err := eng.Apply(ctx, u, u.plan()); err != nil {
			t.Fatalf("Apply %s: %v", u.id, err)
		}
	}

	// Single-unit revert of shell is refused because runtimes depends on it.
	if _, err := eng.RevertUnit(ctx, contract.UnitShell, mapResolver(units), engine.RevertOptions{}); !errors.Is(err, engine.ErrHasDependants) {
		t.Fatalf("RevertUnit(shell) = %v, want ErrHasDependants", err)
	}
	// Leaf single-unit revert of runtimes succeeds.
	if _, err := eng.RevertUnit(ctx, contract.UnitRuntimes, mapResolver(units), engine.RevertOptions{}); err != nil {
		t.Fatalf("RevertUnit(runtimes): %v", err)
	}

	// PlanRevert reports as-found warning and safeguard blocks.
	plan, err := eng.PlanRevert(ctx, engine.PointBaseline, engine.RevertOptions{})
	if err != nil {
		t.Fatalf("PlanRevert: %v", err)
	}
	if plan.AsFoundWarning == "" {
		t.Error("expected AsFoundWarning for as-found baseline")
	}
	if len(plan.SafeguardBlocks) != 2 {
		t.Fatalf("SafeguardBlocks = %v, want 2 (ssh + accounts)", plan.SafeguardBlocks)
	}
	// RevertTo without safeguards refuses with ErrSafeguardRequired (exit 2).
	if _, err := eng.RevertTo(ctx, engine.PointBaseline, mapResolver(units), engine.RevertOptions{}); !errors.Is(err, engine.ErrSafeguardRequired) {
		t.Fatalf("RevertTo without safeguards = %v, want ErrSafeguardRequired", err)
	} else if engine.ExitCode(err) != contract.ExitRefused {
		t.Fatalf("ExitCode = %d, want %d", engine.ExitCode(err), contract.ExitRefused)
	}

	// Introduce drift on shellPath.
	if err := os.WriteFile(filepath.Join(w.root, shellPath), []byte("human-edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	safe := engine.SafeguardStatus{DeadManReady: true, HomeArchiveReady: true}
	// DriftStop (default) refuses with ErrDriftFound (exit 6).
	if _, err := eng.RevertTo(ctx, engine.PointBaseline, mapResolver(units), engine.RevertOptions{Safeguards: safe}); !errors.Is(err, engine.ErrDriftFound) {
		t.Fatalf("RevertTo with drift = %v, want ErrDriftFound", err)
	} else if engine.ExitCode(err) != contract.ExitDriftFound {
		t.Fatalf("ExitCode = %d, want %d", engine.ExitCode(err), contract.ExitDriftFound)
	}

	// DriftKeep preserves the drifted shell file while reverting ssh and accounts.
	res, err := eng.RevertTo(ctx, engine.PointBaseline, mapResolver(units), engine.RevertOptions{
		Safeguards:  safe,
		DriftPolicy: engine.DriftKeep,
	})
	if err != nil {
		t.Fatalf("RevertTo(DriftKeep): %v", err)
	}
	if !slices.Contains(res.KeptPaths, shellPath) {
		t.Fatalf("KeptPaths = %v, want %s", res.KeptPaths, shellPath)
	}
	got, err := os.ReadFile(filepath.Join(w.root, shellPath))
	if err != nil || string(got) != "human-edit\n" {
		t.Fatalf("drifted shell file = (%q, %v), want human-edit", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(w.root, sshPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sshPath should have been removed: %v", err)
	}
}

func sha256Hex(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
