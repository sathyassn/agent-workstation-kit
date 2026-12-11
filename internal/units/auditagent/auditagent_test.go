package auditagent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/auditagent"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type fakeVerifier struct {
	results map[contract.UnitID]contract.CheckResult
}

func (v *fakeVerifier) VerifyUnit(_ context.Context, unit contract.UnitID) (contract.CheckResult, error) {
	if res, ok := v.results[unit]; ok {
		return res, nil
	}
	return contract.CheckResult{Name: contract.CheckName(unit), OK: false, Detail: "missing"}, nil
}

type fakeHost struct {
	*auditagent.OSHost
	username   string
	uid        int
	gid        int
	checkCalls int
}

func (f *fakeHost) CurrentUser(context.Context) (string, contract.Owner, error) {
	return f.username, contract.Owner{UID: f.uid, GID: f.gid}, nil
}

func (f *fakeHost) RunAgentChecks(ctx context.Context, cfg auditagent.Config) ([]contract.CheckResult, error) {
	f.checkCalls++
	return f.OSHost.RunAgentChecks(ctx, cfg)
}

type backupMetaEntry struct {
	mode  fs.FileMode
	owner contract.Owner
}

// revertTx is a unit-local revert harness exercising Unit.Revert directly until
// EPC-005 wires full engine-driven revert transactions.
type revertTx struct {
	declared   map[string]bool
	backups    map[contract.BackupRef][]byte
	backupMeta map[contract.BackupRef]backupMetaEntry
	failPath   string
	failedOnce map[string]bool
	events     []contract.Event
}

var (
	_ contract.Tx                 = (*revertTx)(nil)
	_ auditagent.BackupReader     = (*revertTx)(nil)
	_ auditagent.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMeta(ref contract.BackupRef) (fs.FileMode, contract.Owner, bool) {
	m, ok := r.backupMeta[ref]
	return m.mode, m.owner, ok
}

func (r *revertTx) shouldFail(path string) bool {
	if r.failPath == "" || r.failPath != path {
		return false
	}
	if r.failedOnce == nil {
		r.failedOnce = map[string]bool{}
	}
	if r.failedOnce[path] {
		return false
	}
	r.failedOnce[path] = true
	return true
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert write interruption")
	}
	tmp := path + ".revert-tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return os.Rename(tmp, path)
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert remove interruption")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Emit(e contract.Event) { r.events = append(r.events, e) }
func (r *revertTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return errors.New("not implemented")
}
func (r *revertTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error {
	return errors.New("not implemented")
}
func (r *revertTx) RemoveBlock(context.Context, string, contract.BlockID) error {
	return errors.New("not implemented")
}
func (r *revertTx) Package(context.Context, contract.PackageState) error {
	return errors.New("not implemented")
}
func (r *revertTx) Service(context.Context, contract.ServiceState) error {
	return errors.New("not implemented")
}
func (r *revertTx) UserGroup(context.Context, contract.UserGroupState) error {
	return errors.New("not implemented")
}
func (r *revertTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, errors.New("not implemented")
}
func (r *revertTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return errors.New("not implemented")
}
func (r *revertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

func TestConfigValidationAccountGuardPathTrustDefaultFailClosedAndRedaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const defaultExport = "/tmp/wskit-audit-agent/latest.json"

	for _, tc := range []struct {
		name string
		def  string
		in   map[contract.ConfigKey]string
	}{
		{"unknown_key", defaultExport, map[contract.ConfigKey]string{contract.ConfigKey("audit_agent.extra"): "1"}},
		{"removed_export_path_key", defaultExport, map[contract.ConfigKey]string{contract.ConfigKey("audit_agent.export_path"): "/tmp/other.json"}},
		{"root_account", defaultExport, map[contract.ConfigKey]string{auditagent.ConfigKeyAgentAccount: "root"}},
		{"ask_account", defaultExport, map[contract.ConfigKey]string{auditagent.ConfigKeyAgentAccount: "ask"}},
		{"relative_default_export", "rel/latest.json", nil},
		{"traversal_default_export", "/tmp/../etc/latest.json", nil},
		{"unknown_check", defaultExport, map[contract.ConfigKey]string{auditagent.ConfigKeyRequireChecks: "shell,unknown"}},
	} {
		if _, _, err := auditagent.ParseConfig(tc.def, tc.in); !errors.Is(err, auditagent.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	// Redaction MUST mask bearer and vendor tokens.
	redacted := auditagent.RedactDetail("auth header Bearer abc12345 and tskey-synthetic-99")
	if strings.Contains(redacted, "abc12345") || strings.Contains(redacted, "tskey-synthetic-99") {
		t.Fatalf("RedactDetail leaked token: %q", redacted)
	}

	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	exportPath := filepath.Join(realTmp, "latest.json")
	osHost, err := auditagent.NewOSHost(auditagent.WithOS("linux"), auditagent.WithDefaultExportPath(exportPath))
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}

	// Default OSHost with NO DependencyVerifier wired MUST fail closed for all S8b checks
	// (never passing on bare file existence).
	cfg, _, err := auditagent.ParseConfig(exportPath, nil)
	if err != nil {
		t.Fatalf("ParseConfig(default): %v", err)
	}
	unwiredChecks, err := osHost.RunAgentChecks(ctx, cfg)
	if err != nil {
		t.Fatalf("RunAgentChecks(unwired): %v", err)
	}
	if len(unwiredChecks) != 4 {
		t.Fatalf("RunAgentChecks(unwired) len=%d, want 4", len(unwiredChecks))
	}
	for _, c := range unwiredChecks {
		if c.OK || !strings.Contains(c.Detail, "unverified") {
			t.Fatalf("unwired check %+v must fail closed with unverified detail", c)
		}
	}

	// Running as root OR wrong account MUST fail closed with ErrWrongAccount.
	rootHost := &fakeHost{OSHost: osHost, username: "root", uid: 0, gid: 0}
	if _, err := auditagent.New(rootHost).Plan(ctx, contract.Inputs{}); !errors.Is(err, auditagent.ErrWrongAccount) {
		t.Fatalf("Plan(root) = %v, want ErrWrongAccount", err)
	}
	wrongHost := &fakeHost{OSHost: osHost, username: "other-user", uid: os.Getuid(), gid: os.Getgid()}
	if _, err := auditagent.New(wrongHost).Plan(ctx, contract.Inputs{
		Config: map[contract.ConfigKey]string{auditagent.ConfigKeyAgentAccount: "agent-01"},
	}); !errors.Is(err, auditagent.ErrWrongAccount) {
		t.Fatalf("Plan(wrong account) = %v, want ErrWrongAccount", err)
	}

	// Group/world-writable export directory MUST fail closed with ErrUntrustedPath.
	writableDir := filepath.Join(realTmp, "writable")
	if err := os.MkdirAll(writableDir, 0o777); err != nil { //nolint:gosec // intentionally writable test dir
		t.Fatalf("mkdir writableDir: %v", err)
	}
	_ = os.Chmod(writableDir, 0o777) //nolint:gosec // intentionally writable test dir
	if err := osHost.VerifyPathTrust(ctx, filepath.Join(writableDir, "latest.json")); !errors.Is(err, auditagent.ErrUntrustedPath) {
		t.Fatalf("VerifyPathTrust(0777 dir) = %v, want ErrUntrustedPath", err)
	}
	// Fresh account: Plan MUST NOT block when exportDir does not exist yet,
	// and Apply MUST safely create the missing parent dir (0700) before writing.
	freshDir := filepath.Join(realTmp, "fresh-home", ".local", "share", "wskit", "audit-agent")
	freshExport := filepath.Join(freshDir, "latest.json")
	freshVerifier := &fakeVerifier{
		results: map[contract.UnitID]contract.CheckResult{
			contract.UnitShell:         {Name: "shell", OK: true, Detail: "ok"},
			contract.UnitTools:         {Name: "tools", OK: true, Detail: "ok"},
			contract.UnitAgentSettings: {Name: "agent-settings", OK: true, Detail: "ok"},
			contract.UnitMCP:           {Name: "mcp", OK: true, Detail: "ok"},
		},
	}
	freshOSHost, err := auditagent.NewOSHost(
		auditagent.WithOS("linux"),
		auditagent.WithDefaultExportPath(freshExport),
		auditagent.WithDependencyVerifier(freshVerifier),
	)
	if err != nil {
		t.Fatalf("NewOSHost(fresh): %v", err)
	}
	freshHost := &fakeHost{OSHost: freshOSHost, username: "agent-01", uid: os.Getuid(), gid: os.Getgid()}
	freshUnit := auditagent.New(freshHost)
	freshPlan, err := freshUnit.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{
		auditagent.ConfigKeyAgentAccount: "agent-01",
	}})
	if err != nil {
		t.Fatalf("Plan(fresh account): %v", err)
	}
	if len(freshPlan.BlockedBy) != 0 {
		t.Fatalf("Plan(fresh account) blocked unexpectedly: %v", freshPlan.BlockedBy)
	}
	freshTx := &revertTx{declared: map[string]bool{freshExport: true}}
	if err := freshUnit.Apply(ctx, freshTx, freshPlan); err != nil {
		t.Fatalf("Apply(fresh account): %v", err)
	}
	dirInfo, err := os.Stat(freshDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("freshDir stat = (%v, %v), want mode 0700", dirInfo, err)
	}
	if verRes, err := freshUnit.Verify(ctx, freshPlan); err != nil || verRes.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify(fresh account) = (%+v, %v), want OutcomeVerified", verRes, err)
	}
}

func TestFreshAccountSummaryRollbackAndInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	// Note: engine.Engine.Apply currently backs up OwnedPaths before invoking Unit.Apply,
	// so exportDir exists here while fresh-account parent creation is tested above.
	exportDir := filepath.Join(realTmp, "export")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{exportDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	exportPath := filepath.Join(exportDir, "latest.json")
	verifier := &fakeVerifier{
		results: map[contract.UnitID]contract.CheckResult{
			contract.UnitShell:         {Name: "shell", OK: true, Detail: "ok"},
			contract.UnitTools:         {Name: "tools", OK: true, Detail: "ok"},
			contract.UnitAgentSettings: {Name: "agent-settings", OK: true, Detail: "ok"},
			contract.UnitMCP:           {Name: "mcp", OK: false, Detail: "mcp receipt missing"},
		},
	}
	osHost, err := auditagent.NewOSHost(
		auditagent.WithOS("linux"),
		auditagent.WithDefaultExportPath(exportPath),
		auditagent.WithDependencyVerifier(verifier),
	)
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}

	fh := &fakeHost{
		OSHost:   osHost,
		username: "agent-01",
		uid:      os.Getuid(),
		gid:      os.Getgid(),
	}
	u := auditagent.New(fh)
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(platformtest.NewProcessTable("boot-epc022-aa")),
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc022-aa"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// Before Apply, non-authoritative summary MUST be absent.
	if _, ok, err := auditagent.ReadAgentAuditSummary(ctx, fh, exportPath); err != nil || ok {
		t.Fatalf("ReadAgentAuditSummary(before) = (%v, %v), want absent", ok, err)
	}

	// Plan on a fresh account with missing parent dirs MUST succeed with zero blockers.
	plan, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		auditagent.ConfigKeyAgentAccount: "agent-01",
	}})
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}
	if len(plan.BlockedBy) != 0 {
		t.Fatalf("Plan on fresh account blocked unexpectedly: %v", plan.BlockedBy)
	}
	if fh.checkCalls != 0 {
		t.Fatalf("Plan must be side-effect-free; checkCalls=%d", fh.checkCalls)
	}

	// 1. Failing S8b dependency check MUST fail Apply, roll back exportPath, and leave summary absent!
	if err := eng.Apply(ctx, u, plan); !errors.Is(err, auditagent.ErrAuditFailed) {
		t.Fatalf("Apply(failing mcp check) = %v, want ErrAuditFailed", err)
	}
	if _, err := os.Stat(exportPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exportPath must be rolled back on failed audit: %v", err)
	}
	if _, ok, err := auditagent.ReadAgentAuditSummary(ctx, fh, exportPath); err != nil || ok {
		t.Fatalf("ReadAgentAuditSummary(after failed audit) = (%v, %v), want absent", ok, err)
	}

	// 2. Passing all S8b dependency checks creates parent dirs (0700), commits redacted export (0600), and passes Verify!
	verifier.results[contract.UnitMCP] = contract.CheckResult{Name: "mcp", OK: true, Detail: "ok Bearer secret123"}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("Apply(all passing): %v", err)
	}
	dirInfo, err := os.Stat(exportDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("exportDir stat = (%v, %v), want mode 0700", dirInfo, err)
	}
	rawExport, err := os.ReadFile(exportPath) //nolint:gosec // temp export
	if err != nil {
		t.Fatalf("read export: %v", err)
	}
	if strings.Contains(string(rawExport), "secret123") {
		t.Fatalf("summary export leaked token:\n%s", rawExport)
	}
	rec, ok, err := auditagent.ReadAgentAuditSummary(ctx, fh, exportPath)
	if err != nil || !ok || !rec.Passed {
		t.Fatalf("ReadAgentAuditSummary(after passing audit) = (%+v, %v, %v), want passing", rec, ok, err)
	}

	// 3. Interrupted Revert on exportPath + idempotent repeat Revert.
	entries, _ := os.ReadDir(filepath.Join(journalDir, "receipts"))
	var receipt contract.Receipt
	for _, en := range entries {
		raw, _ := os.ReadFile(filepath.Join(journalDir, "receipts", en.Name())) //nolint:gosec // temp receipt
		var cand contract.Receipt
		if err := json.Unmarshal(raw, &cand); err == nil && cand.Outcome == contract.OutcomeVerified {
			receipt = cand
		}
	}
	if receipt.RunID == "" {
		t.Fatalf("did not find verified receipt")
	}
	rtx := &revertTx{declared: map[string]bool{exportPath: true}, failPath: exportPath}
	if err := auditagent.New(fh).Revert(ctx, rtx, receipt); err == nil {
		t.Fatalf("expected injected revert interruption")
	}
	rtx.failPath = ""
	if err := auditagent.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("resumed Revert: %v", err)
	}
	if _, err := os.Stat(exportPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected exportPath removed on Revert, got err=%v", err)
	}
	if err := auditagent.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}
