package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
)

type staticCollector struct {
	view           contract.StateView
	alreadyManaged bool
	reasons        []string
}

func (c staticCollector) Collect(context.Context, contract.Inputs) (contract.StateView, error) {
	return c.view, nil
}

func (c staticCollector) AlreadyManaged(context.Context) (bool, []string, error) {
	return c.alreadyManaged, c.reasons, nil
}

type noopScopedUnit struct {
	id    contract.UnitID
	scope contract.Scope
}

func (u noopScopedUnit) ID() contract.UnitID { return u.id }
func (u noopScopedUnit) Describe(context.Context) (contract.Description, error) {
	return contract.Description{Unit: u.id, Scope: u.scope}, nil
}
func (u noopScopedUnit) Plan(context.Context, contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: contract.PlanID("p-" + string(u.id)), Unit: u.id}, nil
}
func (u noopScopedUnit) CheckPreconditions(context.Context, contract.Plan) error { return nil }
func (u noopScopedUnit) Apply(context.Context, contract.Tx, contract.Plan) error { return nil }
func (u noopScopedUnit) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: u.id, Outcome: contract.OutcomeVerified}, nil
}
func (u noopScopedUnit) Revert(context.Context, contract.Tx, contract.Receipt) error { return nil }
func (u noopScopedUnit) Status(context.Context) (contract.Status, error) {
	return contract.Status{Unit: u.id}, nil
}

func sampleLinuxStateView() contract.StateView {
	ts := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	return contract.StateView{
		CapturedAt: &ts,
		Packages: []contract.PackageEntry{
			{Manager: contract.PackageManagerAPT, Name: "curl", Version: "8.5.0-2ubuntu10.1", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerAPT, Name: "openssl", Version: "3.0.13-0ubuntu3.4", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerAPT, Name: "libssl3t64", Version: "3.0.13-0ubuntu3.4", Mark: contract.PackageMarkAuto},
		},
		Accounts: []contract.AccountEntry{
			{Name: "admin", UID: 1000, GID: 1000, Home: "/home/admin", Shell: "/bin/bash", Groups: []string{"adm", "sudo"}},
		},
		Groups: []contract.GroupEntry{
			{Name: "sudo", GID: 27, Members: []string{"admin"}},
		},
		Hostname: contract.HostnameView{Static: "lab-01", Pretty: "Lab 01"},
		Services: []contract.ServiceEntry{
			{Manager: contract.ServiceManagerSystemd, Name: "systemd-timesyncd", Enabled: true, Running: true},
		},
		Firewall: contract.FirewallView{
			Provider:        contract.ProviderUFW,
			Enabled:         false,
			DefaultIncoming: "allow",
			DefaultOutgoing: "allow",
			DefaultForward:  "disabled",
		},
		SSH: contract.SSHView{Enabled: false},
		Files: []contract.FileEntry{
			{Path: "/etc/hosts", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "1111111111111111111111111111111111111111111111111111111111111111", ModTime: &ts},
			{Path: "/etc/sudoers.d/admin", Kind: contract.StateFileRegular, Mode: 0o440, Digest: "2222222222222222222222222222222222222222222222222222222222222222", ModTime: &ts},
		},
	}
}

func TestStateDigestParityBetweenEngineAndBaselineUnit(t *testing.T) {
	t.Parallel()

	view := sampleLinuxStateView()
	engDig, err := engine.StateDigest(view)
	if err != nil {
		t.Fatalf("engine.StateDigest: %v", err)
	}
	unitDig, err := baseline.StateDigest(view)
	if err != nil {
		t.Fatalf("baseline.StateDigest: %v", err)
	}
	if engDig != unitDig {
		t.Fatalf("StateDigest mismatch: engine=%s baseline=%s", engDig, unitDig)
	}
}

func TestBaselineScopeGateBlocksUntilRootBaselineReceiptExported(t *testing.T) {
	t.Parallel()

	// Use raw t.TempDir() so macOS symlinked /var -> /private/var is exercised.
	w := newWorld(t)
	pubDir := filepath.Join(w.root, "var", "lib", "agent-workstation-kit", "public")
	backupDir := filepath.Join(w.root, "var", "backups", "agent-workstation-kit")
	userStateRel := "/srv/accounts/operator/.local/state/agent-workstation-kit"
	userJournalDir := filepath.Join(w.root, userStateRel)
	for _, d := range []string{pubDir, backupDir, userJournalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	rootEng, _ := w.engine(t, func(o *engine.Options) {
		o.Scope = contract.ScopeRoot
		o.PublicExportDir = pubDir
		engine.SetIsRootForTest(o, true)
	})
	userEng, _ := w.engine(t, func(o *engine.Options) {
		o.Scope = contract.ScopeUser
		o.PublicExportDir = pubDir
		o.JournalDir = userJournalDir
	})

	ctx := t.Context()

	// 1. Before baseline runs: root packages unit is refused (exit 2).
	pkgRootUnit := noopScopedUnit{id: contract.UnitPackages, scope: contract.ScopeRoot}
	pkgPlan, err := rootEng.StageRootPlan(ctx, pkgRootUnit, contract.Inputs{}, "")
	if err != nil {
		t.Fatalf("StageRootPlan packages: %v", err)
	}
	err = rootEng.ApplyRoot(ctx, pkgRootUnit, pkgPlan, engine.ApprovalPhrase(pkgPlan.Digest))
	if !errors.Is(err, engine.ErrBaselineRequired) {
		t.Fatalf("ApplyRoot packages before baseline err = %v, want ErrBaselineRequired", err)
	}
	if code := engine.ExitCode(err); code != contract.ExitRefused {
		t.Fatalf("ExitCode(ErrBaselineRequired) = %d, want %d", code, contract.ExitRefused)
	}

	// 2. Before baseline runs: macOS packages-user (ScopeUser) is ALSO refused!
	pkgUserUnit := noopScopedUnit{id: contract.UnitPackagesUser, scope: contract.ScopeUser}
	pkgUserPlan, err := userEng.Plan(ctx, pkgUserUnit, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan packages-user: %v", err)
	}
	if err := userEng.Apply(ctx, pkgUserUnit, pkgUserPlan); !errors.Is(err, engine.ErrBaselineRequired) {
		t.Fatalf("Apply packages-user before baseline err = %v, want ErrBaselineRequired", err)
	}

	// 3. Standalone user-scope unit (shell) MUST be refused until an account-local
	// baseline exists in the account state (SPC-001 "Baselines").
	shellUnit := noopScopedUnit{id: contract.UnitShell, scope: contract.ScopeUser}
	shellPlan, err := userEng.Plan(ctx, shellUnit, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan shell: %v", err)
	}
	if err := userEng.Apply(ctx, shellUnit, shellPlan); !errors.Is(err, engine.ErrBaselineRequired) {
		t.Fatalf("Apply standalone user unit before account-local baseline err = %v, want ErrBaselineRequired", err)
	} else if code := engine.ExitCode(err); code != contract.ExitRefused {
		t.Fatalf("ExitCode(ErrBaselineRequired) for standalone user unit = %d, want %d", code, contract.ExitRefused)
	}

	// 4. Capture the account-local baseline through the user-scope baseline unit.
	host, err := baseline.NewOSHost(w.root)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	acctBaseUnit, err := baseline.New(baseline.Options{
		Scope:        contract.ScopeUser,
		BaselinePath: filepath.Join(userStateRel, engine.BaselineRecordFile),
		Collector:    staticCollector{view: sampleLinuxStateView()},
		Host:         host,
	})
	if err != nil {
		t.Fatalf("baseline.New user: %v", err)
	}
	acctBasePlan, err := userEng.Plan(ctx, acctBaseUnit, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan account-local baseline: %v", err)
	}
	if err := userEng.Apply(ctx, acctBaseUnit, acctBasePlan); err != nil {
		t.Fatalf("Apply account-local baseline: %v", err)
	}

	// Now the standalone user-scope unit (shell) succeeds WITHOUT a root baseline,
	// while root packages and macOS packages-user remain refused!
	if err := userEng.Apply(ctx, shellUnit, shellPlan); err != nil {
		t.Fatalf("Apply standalone user unit after account-local baseline failed: %v", err)
	}
	if err := userEng.Apply(ctx, pkgUserUnit, pkgUserPlan); !errors.Is(err, engine.ErrBaselineRequired) {
		t.Fatalf("Apply packages-user with only account-local baseline err = %v, want ErrBaselineRequired", err)
	}
	if err := rootEng.ApplyRoot(ctx, pkgRootUnit, pkgPlan, engine.ApprovalPhrase(pkgPlan.Digest)); !errors.Is(err, engine.ErrBaselineRequired) {
		t.Fatalf("ApplyRoot packages with only account-local baseline err = %v, want ErrBaselineRequired", err)
	}

	// 5. Run root baseline unit through StageRootPlan + ApplyRoot.
	baseRelPath := "/var/backups/agent-workstation-kit/baseline.json"
	pubRelPath := "/var/lib/agent-workstation-kit/public/baseline-receipt.json"
	baseUnit, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      baseRelPath,
		PublicReceiptPath: pubRelPath,
		Collector:         staticCollector{view: sampleLinuxStateView()},
		Host:              host,
	})
	if err != nil {
		t.Fatalf("baseline.New: %v", err)
	}
	basePlan, err := rootEng.StageRootPlan(ctx, baseUnit, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	}, "")
	if err != nil {
		t.Fatalf("StageRootPlan baseline: %v", err)
	}
	if err := rootEng.ApplyRoot(ctx, baseUnit, basePlan, engine.ApprovalPhrase(basePlan.Digest)); err != nil {
		t.Fatalf("ApplyRoot baseline: %v", err)
	}

	// Engine reads and verifies the written baseline record and public receipt.
	rec, err := engine.ReadBaselineRecord(filepath.Join(w.root, baseRelPath))
	if err != nil {
		t.Fatalf("ReadBaselineRecord: %v", err)
	}
	pubRec, err := rootEng.ReadPublicBaselineReceipt()
	if err != nil || pubRec == nil {
		t.Fatalf("ReadPublicBaselineReceipt = (%+v, %v), want verified receipt", pubRec, err)
	}
	if pubRec.StateDigest != rec.StateDigest || pubRec.Outcome != contract.OutcomeVerified {
		t.Fatalf("public receipt mismatch: %+v vs %s", pubRec, rec.StateDigest)
	}

	// 6. Now BOTH packages (root) and packages-user (package-owner) succeed!
	if err := rootEng.ApplyRoot(ctx, pkgRootUnit, pkgPlan, engine.ApprovalPhrase(pkgPlan.Digest)); err != nil {
		t.Fatalf("ApplyRoot packages after baseline failed: %v", err)
	}
	if err := userEng.Apply(ctx, pkgUserUnit, pkgUserPlan); err != nil {
		t.Fatalf("Apply packages-user after baseline failed: %v", err)
	}

	// 7. A fresh user engine in full-setup mode (no account-local baseline yet,
	// but PublicExportDir has the verified root baseline receipt) can run shell.
	fullSetupUserEng, _ := w.engine(t, func(o *engine.Options) {
		o.Scope = contract.ScopeUser
		o.PublicExportDir = pubDir
		o.JournalDir = filepath.Join(w.dir, "agent-journal")
	})
	if err := fullSetupUserEng.Apply(ctx, shellUnit, shellPlan); err != nil {
		t.Fatalf("Apply user unit with verified root baseline receipt failed: %v", err)
	}
}

func TestCheckBaselineGateFailsClosedWhenPublicExportDirEmpty(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	rootEng, _ := w.engine(t, func(o *engine.Options) {
		o.Scope = contract.ScopeRoot
		o.PublicExportDir = ""
		engine.SetIsRootForTest(o, true)
	})
	userEng, _ := w.engine(t, func(o *engine.Options) {
		o.Scope = contract.ScopeUser
		o.PublicExportDir = ""
	})

	ctx := t.Context()

	// Root unit requiring root baseline MUST fail closed when PublicExportDir is empty.
	pkgRootUnit := noopScopedUnit{id: contract.UnitPackages, scope: contract.ScopeRoot}
	pkgPlan, err := rootEng.StageRootPlan(ctx, pkgRootUnit, contract.Inputs{}, "")
	if err != nil {
		t.Fatalf("StageRootPlan packages: %v", err)
	}
	err = rootEng.ApplyRoot(ctx, pkgRootUnit, pkgPlan, engine.ApprovalPhrase(pkgPlan.Digest))
	if !errors.Is(err, engine.ErrBaselineRequired) {
		t.Fatalf("ApplyRoot packages with empty PublicExportDir err = %v, want ErrBaselineRequired", err)
	}
	if code := engine.ExitCode(err); code != contract.ExitRefused {
		t.Fatalf("ExitCode = %d, want %d", code, contract.ExitRefused)
	}

	// macOS packages-user MUST ALSO fail closed when PublicExportDir is empty,
	// even when an account-local baseline is present.
	pkgUserUnit := noopScopedUnit{id: contract.UnitPackagesUser, scope: contract.ScopeUser}
	pkgUserPlan, err := userEng.Plan(ctx, pkgUserUnit, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan packages-user: %v", err)
	}
	err = userEng.Apply(ctx, pkgUserUnit, pkgUserPlan)
	if !errors.Is(err, engine.ErrBaselineRequired) {
		t.Fatalf("Apply packages-user with empty PublicExportDir err = %v, want ErrBaselineRequired", err)
	}
	if code := engine.ExitCode(err); code != contract.ExitRefused {
		t.Fatalf("ExitCode = %d, want %d", code, contract.ExitRefused)
	}
}

func TestBaselineApplyRootAndVerifyInFreshUnitInstance(t *testing.T) {
	t.Parallel()

	w := newWorld(t)
	pubDir := filepath.Join(w.root, "var", "lib", "agent-workstation-kit", "public")
	backupDir := filepath.Join(w.root, "var", "backups", "agent-workstation-kit")
	for _, d := range []string{pubDir, backupDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	rootEng1, _ := w.engine(t, func(o *engine.Options) {
		o.Scope = contract.ScopeRoot
		o.PublicExportDir = pubDir
		engine.SetIsRootForTest(o, true)
	})

	host, err := baseline.NewOSHost(w.root)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	baseRelPath := "/var/backups/agent-workstation-kit/baseline.json"
	pubRelPath := "/var/lib/agent-workstation-kit/public/baseline-receipt.json"
	t1 := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(20 * time.Minute)

	planUnit, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      baseRelPath,
		PublicReceiptPath: pubRelPath,
		Collector:         staticCollector{view: sampleLinuxStateView()},
		Host:              host,
		Now:               func() time.Time { return t1 },
	})
	if err != nil {
		t.Fatalf("baseline.New planUnit: %v", err)
	}

	ctx := t.Context()
	plan, err := rootEng1.StageRootPlan(ctx, planUnit, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	}, "commit-abc123")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// Simulate a separate process: brand-new Engine and brand-new baseline.Unit
	// with an EMPTY in-memory plan cache and a later wall-clock time.
	rootEng2, _ := w.engine(t, func(o *engine.Options) {
		o.Scope = contract.ScopeRoot
		o.PublicExportDir = pubDir
		engine.SetIsRootForTest(o, true)
	})
	freshApplyUnit, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      baseRelPath,
		PublicReceiptPath: pubRelPath,
		Collector:         staticCollector{view: sampleLinuxStateView()},
		Host:              host,
		Now:               func() time.Time { return t2 },
	})
	if err != nil {
		t.Fatalf("baseline.New freshApplyUnit: %v", err)
	}

	if err := rootEng2.ApplyRoot(ctx, freshApplyUnit, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("ApplyRoot on fresh Unit instance failed: %v", err)
	}

	// Verify in yet another brand-new Unit instance with empty cache.
	freshVerifyUnit, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      baseRelPath,
		PublicReceiptPath: pubRelPath,
		Collector:         staticCollector{view: sampleLinuxStateView()},
		Host:              host,
		Now:               func() time.Time { return t2.Add(time.Minute) },
	})
	if err != nil {
		t.Fatalf("baseline.New freshVerifyUnit: %v", err)
	}
	res, err := freshVerifyUnit.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify on fresh Unit instance = (%+v, %v), want verified", res, err)
	}
	pubRec, err := rootEng2.ReadPublicBaselineReceipt()
	if err != nil || pubRec == nil || pubRec.Outcome != contract.OutcomeVerified {
		t.Fatalf("ReadPublicBaselineReceipt = (%+v, %v), want verified", pubRec, err)
	}
}

func TestOwnershipLedgerFromBeforeAndAfterViews(t *testing.T) {
	t.Parallel()

	before := sampleLinuxStateView()
	after := sampleLinuxStateView()
	later := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

	// Touch /etc/hosts mtime only — must NOT appear in ownership ledger!
	after.Files[0].ModTime = &later
	// Remove legacy sudoers drop-in -> removed.
	after.Files = after.Files[:1]
	// Add a new kit config file -> created.
	after.Files = append(after.Files, contract.FileEntry{
		Path:   "/etc/ssh/sshd_config.d/50-wskit.conf",
		Kind:   contract.StateFileRegular,
		Mode:   0o644,
		Digest: "3333333333333333333333333333333333333333333333333333333333333333",
	})
	// Upgrade baseline curl -> changed.
	after.Packages[0].Version = "8.5.0-2ubuntu10.2"
	// Install manual package tailscale -> created; auto dep iptables-nft -> created-auto.
	after.Packages = append(after.Packages,
		contract.PackageEntry{Manager: contract.PackageManagerAPT, Name: "tailscale", Version: "1.76.1", Mark: contract.PackageMarkManual},
		contract.PackageEntry{Manager: contract.PackageManagerAPT, Name: "iptables-nft", Version: "1.8.10", Mark: contract.PackageMarkAuto},
	)
	// Add account, group, hostname change, service, firewall rule, SSH setting.
	after.Accounts = append(after.Accounts, contract.AccountEntry{
		Name: "agent", UID: 1001, GID: 1001, Home: "/home/agent", Shell: "/bin/zsh",
	})
	after.Groups = append(after.Groups, contract.GroupEntry{Name: "agent", GID: 1001, Members: []string{"agent"}})
	after.Hostname.Static = "lab-01-prod"
	after.Services = append(after.Services, contract.ServiceEntry{
		Manager: contract.ServiceManagerSystemd, Name: "tailscaled", Enabled: true, Running: true,
	})
	after.Firewall.Enabled = true
	after.Firewall.Rules = []contract.FirewallRule{{Spec: "allow in on tailscale0 to any port 22 proto tcp"}}
	after.SSH.Enabled = true
	after.SSH.Settings = map[string]string{"PasswordAuthentication": "no"}

	ledger, err := engine.ComputeLedger(contract.UnitPackages, "run-001", before, after)
	if err != nil {
		t.Fatalf("ComputeLedger: %v", err)
	}

	// /etc/hosts had only ModTime changed -> must NOT be in ledger.
	if _, found := ledger.Lookup(engine.ItemFile, "/etc/hosts"); found {
		t.Fatal("timestamp-only change to /etc/hosts must not be recorded in ownership ledger")
	}
	// Check every expected ownership classification.
	checkEntry := func(kind engine.LedgerItemKind, target string, wantOwn engine.OwnershipKind) engine.LedgerEntry {
		t.Helper()
		en, ok := ledger.Lookup(kind, target)
		if !ok {
			t.Fatalf("missing ledger entry (%s, %s)", kind, target)
		}
		if en.Ownership != wantOwn {
			t.Fatalf("ledger (%s, %s) ownership = %q, want %q", kind, target, en.Ownership, wantOwn)
		}
		return en
	}

	checkEntry(engine.ItemPackage, "apt:tailscale", engine.OwnershipCreated)
	autoEn := checkEntry(engine.ItemPackage, "apt:iptables-nft", engine.OwnershipCreatedAuto)
	if len(autoEn.PulledBy) != 1 || autoEn.PulledBy[0] != "apt:tailscale" {
		t.Fatalf("created-auto PulledBy = %v, want [apt:tailscale]", autoEn.PulledBy)
	}
	upEn := checkEntry(engine.ItemPackage, "apt:curl", engine.OwnershipChanged)
	if upEn.BeforeVersion != "8.5.0-2ubuntu10.1" || upEn.AfterVersion != "8.5.0-2ubuntu10.2" {
		t.Fatalf("package upgrade versions = %q -> %q", upEn.BeforeVersion, upEn.AfterVersion)
	}
	checkEntry(engine.ItemFile, "/etc/sudoers.d/admin", engine.OwnershipRemoved)
	checkEntry(engine.ItemFile, "/etc/ssh/sshd_config.d/50-wskit.conf", engine.OwnershipCreated)
	checkEntry(engine.ItemAccount, "agent", engine.OwnershipCreated)
	checkEntry(engine.ItemGroup, "agent", engine.OwnershipCreated)
	checkEntry(engine.ItemHostname, "hostname.static", engine.OwnershipChanged)
	checkEntry(engine.ItemService, "systemd:tailscaled", engine.OwnershipCreated)
	checkEntry(engine.ItemFirewall, "firewall:rule:allow in on tailscale0 to any port 22 proto tcp", engine.OwnershipCreated)
	checkEntry(engine.ItemSSH, "ssh:setting:PasswordAuthentication", engine.OwnershipCreated)

	// Retained created-auto package check: external dependant vs kit-only dependant.
	if ext, retain := ledger.ShouldRetainAutoPackage(contract.PackageManagerAPT, "iptables-nft", map[string][]string{
		"iptables-nft": {"tailscale"},
	}); retain || len(ext) != 0 {
		t.Fatalf("ShouldRetainAutoPackage with only ledger-owned dependant = (%v, %v), want false", ext, retain)
	}
	ext, retain := ledger.ShouldRetainAutoPackage(contract.PackageManagerAPT, "iptables-nft", map[string][]string{
		"iptables-nft": {"tailscale", "docker-ce"},
	})
	if !retain || len(ext) != 1 || ext[0] != "docker-ce" {
		t.Fatalf("ShouldRetainAutoPackage with external dependant = (%v, %v), want ([docker-ce], true)", ext, retain)
	}

	// MergeLedgers: step 2 edits /etc/ssh/sshd_config.d/50-wskit.conf and removes tailscale.
	after2 := after
	after2.Files = append([]contract.FileEntry(nil), after.Files...)
	after2.Files[1].Digest = "4444444444444444444444444444444444444444444444444444444444444444"
	after2.Packages = []contract.PackageEntry{after.Packages[0], after.Packages[1], after.Packages[2], after.Packages[4]} // remove tailscale

	step2, err := engine.ComputeLedger(contract.UnitSSH, "run-002", after, after2)
	if err != nil {
		t.Fatalf("ComputeLedger step 2: %v", err)
	}
	merged, err := engine.MergeLedgers(ledger, step2)
	if err != nil {
		t.Fatalf("MergeLedgers: %v", err)
	}
	if _, exists := merged.Lookup(engine.ItemPackage, "apt:tailscale"); exists {
		t.Fatal("created then removed package should collapse out of cumulative ledger")
	}
	if en, ok := merged.Lookup(engine.ItemFile, "/etc/ssh/sshd_config.d/50-wskit.conf"); !ok || en.Ownership != engine.OwnershipCreated {
		t.Fatalf("created then changed file should stay created, got (%+v, %v)", en, ok)
	}

	// Durable write/read through Engine journal.
	w := newWorld(t)
	eng, _ := w.engine(t)
	if err := eng.WriteLedger(t.Context(), merged); err != nil {
		t.Fatalf("WriteLedger: %v", err)
	}
	got, err := eng.ReadLedger()
	if err != nil || got == nil {
		t.Fatalf("ReadLedger = (%+v, %v)", got, err)
	}
	if len(got.Entries) != len(merged.Entries) {
		t.Fatalf("ReadLedger entries = %d, want %d", len(got.Entries), len(merged.Entries))
	}
}

func TestBaselineAndLedgerEnumsRejectInvalidJSON(t *testing.T) {
	t.Parallel()

	badValues := []string{`null`, `""`, `"UNKNOWN"`}
	decoders := map[string]func([]byte) error{
		"BaselineLabel":    func(b []byte) error { var v contract.BaselineLabel; return json.Unmarshal(b, &v) },
		"PackageMark":      func(b []byte) error { var v contract.PackageMark; return json.Unmarshal(b, &v) },
		"PackageManager":   func(b []byte) error { var v contract.PackageManager; return json.Unmarshal(b, &v) },
		"ServiceManager":   func(b []byte) error { var v contract.ServiceManager; return json.Unmarshal(b, &v) },
		"StateFileKind":    func(b []byte) error { var v contract.StateFileKind; return json.Unmarshal(b, &v) },
		"OwnershipKind":    func(b []byte) error { var v engine.OwnershipKind; return json.Unmarshal(b, &v) },
		"LedgerItemKind":   func(b []byte) error { var v engine.LedgerItemKind; return json.Unmarshal(b, &v) },
		"DifferenceOrigin": func(b []byte) error { var v engine.DifferenceOrigin; return json.Unmarshal(b, &v) },
	}
	for name, fn := range decoders {
		for _, bad := range badValues {
			if err := fn([]byte(bad)); !errors.Is(err, contract.ErrUnknownValue) {
				t.Errorf("%s accepted or wrong error for %s: %v", name, bad, err)
			}
		}
	}
}
