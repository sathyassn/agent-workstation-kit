package baseline_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
)

type fakeCollector struct {
	view           contract.StateView
	alreadyManaged bool
	reasons        []string
	collectErr     error
}

func (c *fakeCollector) Collect(context.Context, contract.Inputs) (contract.StateView, error) {
	return c.view, c.collectErr
}

func (c *fakeCollector) AlreadyManaged(context.Context) (bool, []string, error) {
	return c.alreadyManaged, c.reasons, nil
}

type fakeTx struct {
	root   string
	writes map[string][]byte
	events []contract.Event
}

func newFakeTx(root string) *fakeTx {
	return &fakeTx{root: root, writes: make(map[string][]byte)}
}

func (f *fakeTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	full := path
	if f.root != "" {
		full = filepath.Join(f.root, path)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(full, data, perm); err != nil {
		return err
	}
	f.writes[path] = append([]byte(nil), data...)
	return nil
}

func (f *fakeTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return nil
}
func (f *fakeTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error { return nil }
func (f *fakeTx) RemoveBlock(context.Context, string, contract.BlockID) error      { return nil }
func (f *fakeTx) Remove(context.Context, string) error                             { return nil }
func (f *fakeTx) Package(context.Context, contract.PackageState) error             { return nil }
func (f *fakeTx) Service(context.Context, contract.ServiceState) error             { return nil }
func (f *fakeTx) UserGroup(context.Context, contract.UserGroupState) error         { return nil }
func (f *fakeTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{OK: true}, nil
}
func (f *fakeTx) Emit(e contract.Event) { f.events = append(f.events, e) }
func (f *fakeTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return nil
}
func (f *fakeTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, nil
}

func sampleView() contract.StateView {
	ts := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	return contract.StateView{
		CapturedAt: &ts,
		Packages: []contract.PackageEntry{
			{Manager: contract.PackageManagerAPT, Name: "openssl", Version: "3.0.13-1", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerAPT, Name: "curl", Version: "8.5.0-1", Mark: contract.PackageMarkManual},
			{Manager: contract.PackageManagerAPT, Name: "libcurl4", Version: "8.5.0-1", Mark: contract.PackageMarkAuto},
		},
		Accounts: []contract.AccountEntry{
			{Name: "admin", UID: 1000, GID: 1000, Home: "/home/admin", Shell: "/bin/bash", Groups: []string{"sudo", "adm"}},
		},
		Groups: []contract.GroupEntry{
			{Name: "sudo", GID: 27, Members: []string{"admin"}},
		},
		Hostname: contract.HostnameView{Static: "lab-host", Pretty: "Lab Host"},
		Services: []contract.ServiceEntry{
			{Manager: contract.ServiceManagerSystemd, Name: "systemd-journald", Enabled: true, Running: true},
		},
		Firewall: contract.FirewallView{
			Provider: contract.ProviderUFW,
			Enabled:  false,
		},
		SSH: contract.SSHView{Enabled: false},
		Files: []contract.FileEntry{
			{Path: "/etc/hosts", Kind: contract.StateFileRegular, Mode: 0o644, Digest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			{Path: "/etc/sudoers.d/admin", Kind: contract.StateFileRegular, Mode: 0o440, Digest: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		},
	}
}

func TestBaselineRootCaptureVerifyAndIdempotency(t *testing.T) {
	t.Parallel()

	// Use raw t.TempDir() directly (on macOS /var -> /private/var) to prove
	// OSHost canonicalises ancestors cleanly with O_NOFOLLOW.
	root := t.TempDir()
	host, err := baseline.NewOSHost(root)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	fixedNow := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	col := &fakeCollector{view: sampleView()}
	basePath := "/var/backups/agent-workstation-kit/baseline.json"
	pubPath := "/var/lib/agent-workstation-kit/public/baseline-receipt.json"

	u, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         col,
		Host:              host,
		Now:               func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("baseline.New: %v", err)
	}

	ctx := t.Context()
	desc, err := u.Describe(ctx)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if desc.Unit != contract.UnitBaseline || desc.Scope != contract.ScopeRoot {
		t.Fatalf("Describe = %+v, want baseline/root", desc)
	}
	if len(desc.OwnedPaths) != 2 {
		t.Fatalf("OwnedPaths = %v, want 2 paths", desc.OwnedPaths)
	}

	stBefore, err := u.Status(ctx)
	if err != nil {
		t.Fatalf("Status before: %v", err)
	}
	if stBefore.Applied {
		t.Fatal("Status before apply should be Applied=false")
	}

	in := contract.Inputs{Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"}}
	p, err := u.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(p.Changes) != 2 || p.Changes[0].Action != contract.ActionCreate || p.Changes[1].Action != contract.ActionCreate {
		t.Fatalf("Plan changes = %+v, want two ActionCreate entries", p.Changes)
	}
	if err := u.CheckPreconditions(ctx, p); err != nil {
		t.Fatalf("CheckPreconditions: %v", err)
	}

	tx := newFakeTx(root)
	if err := u.Apply(ctx, tx, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(tx.events) == 0 {
		t.Fatal("Apply emitted no events")
	}

	res, err := u.Verify(ctx, p)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify outcome = %q, checks = %+v", res.Outcome, res.Checks)
	}

	stAfter, err := u.Status(ctx)
	if err != nil {
		t.Fatalf("Status after: %v", err)
	}
	if !stAfter.Applied || len(stAfter.Drift) != 0 {
		t.Fatalf("Status after = %+v, want applied with no drift", stAfter)
	}

	// Verify immutable baseline bytes stay identical and a second Plan produces ActionNone.
	origBaselineBytes := append([]byte(nil), tx.writes[basePath]...)
	col.view.Hostname.Static = "changed-later"
	p2, err := u.Plan(ctx, in)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	for _, ch := range p2.Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("second Plan wanted %q on %s, want ActionNone (baseline must never be overwritten)", ch.Action, ch.Target)
		}
	}
	tx2 := newFakeTx(root)
	if err := u.Apply(ctx, tx2, p2); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if len(tx2.writes) != 0 {
		t.Fatalf("second Apply wrote files %v, want zero writes", tx2.writes)
	}
	gotBytes, err := os.ReadFile(filepath.Join(root, basePath)) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatalf("read baseline: %v", err)
	}
	if !bytes.Equal(gotBytes, origBaselineBytes) {
		t.Fatal("baseline file changed on second apply")
	}

	// Removing public receipt re-exports receipt without modifying baseline.
	if err := os.Remove(filepath.Join(root, pubPath)); err != nil {
		t.Fatalf("remove public receipt: %v", err)
	}
	p3, err := u.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan after public receipt removal: %v", err)
	}
	if p3.Changes[0].Action != contract.ActionNone || p3.Changes[1].Action != contract.ActionCreate {
		t.Fatalf("Plan after public receipt removal = %+v, want ActionNone for baseline and ActionCreate for public receipt", p3.Changes)
	}
	tx3 := newFakeTx(root)
	if err := u.Apply(ctx, tx3, p3); err != nil {
		t.Fatalf("Apply re-export: %v", err)
	}
	if _, wroteBase := tx3.writes[basePath]; wroteBase {
		t.Fatal("re-exporting public receipt must never rewrite baseline.json")
	}
	if _, wrotePub := tx3.writes[pubPath]; !wrotePub {
		t.Fatal("expected public receipt to be re-exported")
	}

	// Revert refuses: baseline is immutable.
	if err := u.Revert(ctx, tx3, contract.Receipt{Unit: contract.UnitBaseline}); !errors.Is(err, baseline.ErrBaselineImmutable) {
		t.Fatalf("Revert err = %v, want ErrBaselineImmutable", err)
	}
}

func TestBaselineNeverOverwritesConcurrentAppearance(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	host, err := baseline.NewOSHost(root)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	basePath := "/var/backups/agent-workstation-kit/baseline.json"
	pubPath := "/var/lib/agent-workstation-kit/public/baseline-receipt.json"
	u, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         &fakeCollector{view: sampleView()},
		Host:              host,
	})
	if err != nil {
		t.Fatalf("baseline.New: %v", err)
	}

	ctx := t.Context()
	p, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// Simulate another process writing baseline.json before Apply runs.
	fullBase := filepath.Join(root, basePath)
	if err := os.MkdirAll(filepath.Dir(fullBase), 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := []byte("{\"existing\":true}\n")
	if err := os.WriteFile(fullBase, sentinel, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := u.CheckPreconditions(ctx, p); !errors.Is(err, baseline.ErrBaselineExists) {
		t.Fatalf("CheckPreconditions err = %v, want ErrBaselineExists", err)
	}
	tx := newFakeTx(root)
	err = u.Apply(ctx, tx, p)
	if !errors.Is(err, baseline.ErrBaselineExists) || !errors.Is(err, contract.ErrApplyPreflight) {
		t.Fatalf("Apply err = %v, want ErrApplyPreflight wrapping ErrBaselineExists", err)
	}
	got, err := os.ReadFile(fullBase) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, sentinel) {
		t.Fatal("Apply modified existing baseline file")
	}
}

func TestBaselineAsFoundLabelOnAlreadyManagedHost(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	host, err := baseline.NewOSHost(root)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	basePath := "/var/backups/agent-workstation-kit/baseline.json"
	pubPath := "/var/lib/agent-workstation-kit/public/baseline-receipt.json"
	col := &fakeCollector{
		view:           sampleView(),
		alreadyManaged: true,
		reasons:        []string{"existing /etc/ssh/sshd_config.d/50-wskit.conf drop-in"},
	}
	u, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         col,
		Host:              host,
	})
	if err != nil {
		t.Fatalf("baseline.New: %v", err)
	}

	ctx := t.Context()
	p, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	foundNotice := false
	for _, note := range p.CannotUndo {
		if strings.Contains(note, "as-found") && strings.Contains(note, "not the pre-kit state") {
			foundNotice = true
		}
	}
	if !foundNotice {
		t.Fatalf("Plan.CannotUndo = %v, want as-found notice", p.CannotUndo)
	}

	tx := newFakeTx(root)
	if err := u.Apply(ctx, tx, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	var rec contract.BaselineRecord
	if err := json.Unmarshal(tx.writes[basePath], &rec); err != nil {
		t.Fatalf("unmarshal baseline: %v", err)
	}
	if rec.Label != contract.BaselineLabelAsFound {
		t.Fatalf("rec.Label = %q, want %q", rec.Label, contract.BaselineLabelAsFound)
	}
	if len(rec.AsFoundReasons) != 1 {
		t.Fatalf("rec.AsFoundReasons = %v, want 1 reason", rec.AsFoundReasons)
	}

	var pub contract.BaselineReceiptExport
	if err := json.Unmarshal(tx.writes[pubPath], &pub); err != nil {
		t.Fatalf("unmarshal public receipt: %v", err)
	}
	if pub.Label != contract.BaselineLabelAsFound || pub.StateDigest != rec.StateDigest {
		t.Fatalf("public receipt = %+v, want label=as-found and matching digest", pub)
	}
}

func TestBaselineUserScopeAccountLocal(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	host, err := baseline.NewOSHost(root)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	// User scope must reject PublicReceiptPath.
	if _, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeUser,
		BaselinePath:      "/srv/accounts/operator/.local/state/agent-workstation-kit/baseline.json",
		PublicReceiptPath: "/var/lib/agent-workstation-kit/public/baseline-receipt.json",
		Collector:         &fakeCollector{view: sampleView()},
		Host:              host,
	}); !errors.Is(err, baseline.ErrConfig) {
		t.Fatalf("user scope with public receipt err = %v, want ErrConfig", err)
	}

	userBasePath := "/srv/accounts/operator/.local/state/agent-workstation-kit/baseline.json"
	u, err := baseline.New(baseline.Options{
		Scope:        contract.ScopeUser,
		BaselinePath: userBasePath,
		Collector:    &fakeCollector{view: sampleView()},
		Host:         host,
	})
	if err != nil {
		t.Fatalf("baseline.New user: %v", err)
	}

	ctx := t.Context()
	p, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{baseline.ConfigKeyAsFound: "true"}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(p.Changes) != 1 || p.Changes[0].Target != userBasePath {
		t.Fatalf("user baseline Plan changes = %+v", p.Changes)
	}
	tx := newFakeTx(root)
	if err := u.Apply(ctx, tx, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	res, err := u.Verify(ctx, p)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify = %+v, err = %v", res, err)
	}
}

func TestBaselineRefusesSymlinkAndCorruptRecord(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	host, err := baseline.NewOSHost(root)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	basePath := "/var/backups/agent-workstation-kit/baseline.json"
	pubPath := "/var/lib/agent-workstation-kit/public/baseline-receipt.json"
	fullBase := filepath.Join(root, basePath)
	if err := os.MkdirAll(filepath.Dir(fullBase), 0o700); err != nil {
		t.Fatal(err)
	}

	// Symlink at baseline.json is refused.
	target := filepath.Join(root, "decoy.json")
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, fullBase); err != nil {
		t.Fatal(err)
	}
	u, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         &fakeCollector{view: sampleView()},
		Host:              host,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.Plan(t.Context(), contract.Inputs{}); !errors.Is(err, baseline.ErrCorruptBaseline) {
		t.Fatalf("Plan on symlink baseline err = %v, want ErrCorruptBaseline", err)
	}

	// Corrupt JSON / tampered digest is refused.
	if err := os.Remove(fullBase); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullBase, []byte(`{"version":1,"label":"pre-kit","scope":"root","captured_at":"2026-11-21T10:00:00Z","coverage":["packages"],"state_digest":"0000000000000000000000000000000000000000000000000000000000000000","state":{"packages":[],"accounts":[],"groups":[],"hostname":{},"services":[],"firewall":{"enabled":false},"ssh":{"enabled":false},"files":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Plan(t.Context(), contract.Inputs{}); !errors.Is(err, baseline.ErrCorruptBaseline) {
		t.Fatalf("Plan on tampered digest err = %v, want ErrCorruptBaseline", err)
	}
}

func TestStateDigestOrderIndependentAndCanonical(t *testing.T) {
	t.Parallel()

	v1 := sampleView()
	v2 := sampleView()
	// Reverse slices and include an explicit StateFileAbsent entry.
	v2.Packages = []contract.PackageEntry{v1.Packages[2], v1.Packages[1], v1.Packages[0]}
	v2.Accounts[0].Groups = []string{"adm", "sudo"}
	v2.Files = []contract.FileEntry{
		v1.Files[1],
		{Path: "/etc/absent.conf", Kind: contract.StateFileAbsent},
		v1.Files[0],
	}

	d1, err := baseline.StateDigest(v1)
	if err != nil {
		t.Fatalf("StateDigest(v1): %v", err)
	}
	d2, err := baseline.StateDigest(v2)
	if err != nil {
		t.Fatalf("StateDigest(v2): %v", err)
	}
	if d1 != d2 {
		t.Fatalf("StateDigest not order-independent: %s != %s", d1, d2)
	}
}

func TestBaselineFreshUnitInstanceApplyVerifyAndRevert(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	host, err := baseline.NewOSHost(root)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}
	basePath := "/var/backups/agent-workstation-kit/baseline.json"
	pubPath := "/var/lib/agent-workstation-kit/public/baseline-receipt.json"
	col := &fakeCollector{view: sampleView()}
	t1 := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(15 * time.Minute)
	t3 := t2.Add(30 * time.Minute)

	u1, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         col,
		Host:              host,
		Now:               func() time.Time { return t1 },
	})
	if err != nil {
		t.Fatalf("baseline.New u1: %v", err)
	}

	ctx := t.Context()
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"}}
	p1, err := u1.Plan(ctx, in)
	if err != nil {
		t.Fatalf("u1.Plan: %v", err)
	}

	// Brand-new unit with a later clock produces the exact same Plan.ID and Digest.
	u2, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         col,
		Host:              host,
		Now:               func() time.Time { return t2 },
	})
	if err != nil {
		t.Fatalf("baseline.New u2: %v", err)
	}
	p2Check, err := u2.Plan(ctx, in)
	if err != nil {
		t.Fatalf("u2.Plan: %v", err)
	}
	if p1.ID != p2Check.ID || p1.Digest != p2Check.Digest {
		t.Fatalf("Plan ID/Digest depended on clock: (%s, %s) != (%s, %s)", p1.ID, p1.Digest, p2Check.ID, p2Check.Digest)
	}

	// Brand-new unit with EMPTY in-memory plan cache executes CheckPreconditions,
	// Apply (receiving StagedInputs as Engine.ApplyRoot provides) and Verify cleanly.
	freshApplyUnit, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         col,
		Host:              host,
		Now:               func() time.Time { return t2 },
	})
	if err != nil {
		t.Fatalf("baseline.New freshApplyUnit: %v", err)
	}
	stagedPlan := p1
	inCopy := in
	stagedPlan.StagedInputs = &inCopy

	if err := freshApplyUnit.CheckPreconditions(ctx, stagedPlan); err != nil {
		t.Fatalf("fresh unit CheckPreconditions: %v", err)
	}
	tx := newFakeTx(root)
	if err := freshApplyUnit.Apply(ctx, tx, stagedPlan); err != nil {
		t.Fatalf("fresh unit Apply: %v", err)
	}
	res, err := freshApplyUnit.Verify(ctx, stagedPlan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("fresh unit Verify = (%+v, %v), want verified", res, err)
	}

	// Third brand-new unit with empty cache and nil StagedInputs verifies and refuses Revert.
	freshVerifyUnit, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         col,
		Host:              host,
		Now:               func() time.Time { return t3 },
	})
	if err != nil {
		t.Fatalf("baseline.New freshVerifyUnit: %v", err)
	}
	res3, err := freshVerifyUnit.Verify(ctx, p1)
	if err != nil || res3.Outcome != contract.OutcomeVerified {
		t.Fatalf("freshVerifyUnit.Verify = (%+v, %v), want verified", res3, err)
	}
	if err := freshVerifyUnit.Revert(ctx, tx, contract.Receipt{Unit: contract.UnitBaseline}); !errors.Is(err, baseline.ErrBaselineImmutable) {
		t.Fatalf("freshVerifyUnit.Revert = %v, want ErrBaselineImmutable", err)
	}

	// Forged/unknown plan ID is still rejected with ErrPlanUnknown.
	forged := p1
	forged.ID = "baseline-0000000000000000"
	if err := freshVerifyUnit.CheckPreconditions(ctx, forged); !errors.Is(err, baseline.ErrPlanUnknown) {
		t.Fatalf("forged plan CheckPreconditions = %v, want ErrPlanUnknown", err)
	}
	if _, err := freshVerifyUnit.Verify(ctx, forged); !errors.Is(err, baseline.ErrPlanUnknown) {
		t.Fatalf("forged plan Verify = %v, want ErrPlanUnknown", err)
	}

	// Re-exporting a deleted public receipt also works in a brand-new unit with empty cache.
	if err := os.Remove(filepath.Join(root, pubPath)); err != nil {
		t.Fatalf("remove public receipt: %v", err)
	}
	reexportPlan, err := u1.Plan(ctx, in)
	if err != nil {
		t.Fatalf("u1.Plan reexport: %v", err)
	}
	freshReexportUnit, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         col,
		Host:              host,
		Now:               func() time.Time { return t3 },
	})
	if err != nil {
		t.Fatalf("baseline.New freshReexportUnit: %v", err)
	}
	if err := freshReexportUnit.CheckPreconditions(ctx, reexportPlan); err != nil {
		t.Fatalf("freshReexportUnit.CheckPreconditions: %v", err)
	}
	txRe := newFakeTx(root)
	if err := freshReexportUnit.Apply(ctx, txRe, reexportPlan); err != nil {
		t.Fatalf("freshReexportUnit.Apply: %v", err)
	}
	if _, wroteBase := txRe.writes[basePath]; wroteBase {
		t.Fatal("fresh re-export must not overwrite baseline.json")
	}
	resRe, err := freshReexportUnit.Verify(ctx, reexportPlan)
	if err != nil || resRe.Outcome != contract.OutcomeVerified {
		t.Fatalf("freshReexportUnit.Verify = (%+v, %v), want verified", resRe, err)
	}

	// Live host drift between Plan and fresh-unit CheckPreconditions fails with ErrPlanDrifted.
	driftRoot := t.TempDir()
	driftHost, err := baseline.NewOSHost(driftRoot)
	if err != nil {
		t.Fatalf("NewOSHost drift: %v", err)
	}
	driftCol := &fakeCollector{view: sampleView()}
	du1, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         driftCol,
		Host:              driftHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	dp, err := du1.Plan(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	driftCol.view.Hostname.Static = "drifted-host"
	du2, err := baseline.New(baseline.Options{
		Scope:             contract.ScopeRoot,
		BaselinePath:      basePath,
		PublicReceiptPath: pubPath,
		Collector:         driftCol,
		Host:              driftHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	dpStaged := dp
	dpStaged.StagedInputs = &inCopy
	if err := du2.CheckPreconditions(ctx, dpStaged); !errors.Is(err, baseline.ErrPlanDrifted) {
		t.Fatalf("drifted fresh unit CheckPreconditions = %v, want ErrPlanDrifted", err)
	}
}
