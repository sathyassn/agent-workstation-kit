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

type fakeHost struct {
	*auditagent.OSHost
	username   string
	uid        int
	gid        int
	checks     []contract.CheckResult
	checkCalls int
}

func (f *fakeHost) CurrentUser(context.Context) (string, contract.Owner, error) {
	return f.username, contract.Owner{UID: f.uid, GID: f.gid}, nil
}

func (f *fakeHost) RunAgentChecks(context.Context, auditagent.Config) ([]contract.CheckResult, error) {
	f.checkCalls++
	return f.checks, nil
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

func TestConfigValidationAccountGuardPathTrustAndRedaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const defaultExport = "/tmp/wskit-audit-agent/latest.json"

	for _, tc := range []struct {
		name string
		in   map[contract.ConfigKey]string
	}{
		{"unknown_key", map[contract.ConfigKey]string{contract.ConfigKey("audit_agent.extra"): "1"}},
		{"root_account", map[contract.ConfigKey]string{auditagent.ConfigKeyAgentAccount: "root"}},
		{"ask_account", map[contract.ConfigKey]string{auditagent.ConfigKeyAgentAccount: "ask"}},
		{"relative_export", map[contract.ConfigKey]string{auditagent.ConfigKeyExportPath: "rel/latest.json"}},
		{"traversal_export", map[contract.ConfigKey]string{auditagent.ConfigKeyExportPath: "/tmp/../etc/latest.json"}},
		{"unknown_check", map[contract.ConfigKey]string{auditagent.ConfigKeyRequireChecks: "shell,unknown"}},
	} {
		if _, _, err := auditagent.ParseConfig(defaultExport, tc.in); !errors.Is(err, auditagent.ErrInvalidConfig) {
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
}

func TestAC4StableGateRollbackAndInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	exportDir := filepath.Join(realTmp, "export")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{exportDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	exportPath := filepath.Join(exportDir, "latest.json")
	osHost, err := auditagent.NewOSHost(auditagent.WithOS("linux"), auditagent.WithDefaultExportPath(exportPath))
	if err != nil {
		t.Fatalf("NewOSHost: %v", err)
	}

	fh := &fakeHost{
		OSHost:   osHost,
		username: "agent-01",
		uid:      os.Getuid(),
		gid:      os.Getgid(),
		checks: []contract.CheckResult{
			{Name: "shell", OK: true, Detail: "ok"},
			{Name: "tools", OK: true, Detail: "ok"},
			{Name: "agent-settings", OK: true, Detail: "ok"},
			{Name: "mcp", OK: false, Detail: "mcp manifest missing"},
		},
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

	// Before Apply, AC-4 stable gate MUST be false.
	if ready, err := auditagent.StableGateReady(ctx, fh, exportPath); err != nil || ready {
		t.Fatalf("StableGateReady(before) = (%v, %v), want false", ready, err)
	}

	plan, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		auditagent.ConfigKeyAgentAccount: "agent-01",
	}})
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}
	if fh.checkCalls != 0 {
		t.Fatalf("Plan must be side-effect-free; checkCalls=%d", fh.checkCalls)
	}

	// 1. Failing S8b check MUST fail Apply, roll back exportPath, and keep StableGateReady == false!
	if err := eng.Apply(ctx, u, plan); !errors.Is(err, auditagent.ErrAuditFailed) {
		t.Fatalf("Apply(failing mcp check) = %v, want ErrAuditFailed", err)
	}
	if _, err := os.Stat(exportPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exportPath must be rolled back on failed audit: %v", err)
	}
	if ready, err := auditagent.StableGateReady(ctx, fh, exportPath); err != nil || ready {
		t.Fatalf("StableGateReady(after failed audit) = (%v, %v), want false", ready, err)
	}

	// 2. Passing all S8b checks commits redacted export, passes Verify, and opens AC-4 stable gate!
	fh.checks[3] = contract.CheckResult{Name: "mcp", OK: true, Detail: "ok Bearer secret123"}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("Apply(all passing): %v", err)
	}
	rawExport, err := os.ReadFile(exportPath) //nolint:gosec // temp export
	if err != nil {
		t.Fatalf("read export: %v", err)
	}
	if strings.Contains(string(rawExport), "secret123") {
		t.Fatalf("public export leaked token:\n%s", rawExport)
	}
	if ready, err := auditagent.StableGateReady(ctx, fh, exportPath); err != nil || !ready {
		t.Fatalf("StableGateReady(after passing audit) = (%v, %v), want true", ready, err)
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
