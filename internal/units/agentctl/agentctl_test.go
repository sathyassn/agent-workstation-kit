package agentctl_test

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
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentctl"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type fakeHost struct {
	*agentctl.OSHost
	verifyErr      error
	visudoErr      error
	visudoCalls    int
	lastVisudoData []byte
}

func (f *fakeHost) VerifyBinary(_ context.Context, path string) (string, error) {
	if f.verifyErr != nil {
		return "", f.verifyErr
	}
	return path, nil
}

func (f *fakeHost) ValidateSudoers(_ context.Context, data []byte) error {
	f.visudoCalls++
	f.lastVisudoData = bytes.Clone(data)
	if f.visudoErr != nil {
		return f.visudoErr
	}
	return nil
}

type revertTx struct {
	declared   map[string]bool
	backups    map[contract.BackupRef][]byte
	backupMeta map[contract.BackupRef]agentctl.FileMetadata
	failPath   string
	failedOnce map[string]bool
	events     []contract.Event
}

var (
	_ contract.Tx               = (*revertTx)(nil)
	_ agentctl.BackupReader     = (*revertTx)(nil)
	_ agentctl.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMeta(ref contract.BackupRef) (agentctl.FileMetadata, bool) {
	m, ok := r.backupMeta[ref]
	return m, ok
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
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return os.Chmod(path, perm)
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

func TestAC1SudoersNeverNamesWskitExactSubcommandsAndTrustedBinaryGuards(t *testing.T) {
	t.Parallel()

	// Reject unknown keys, root/ask accounts, wskit binary, wildcards, and unknown subcommands.
	for _, tc := range []struct {
		name    string
		in      map[contract.ConfigKey]string
		wantErr error
	}{
		{"unknown_key", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "agent-01", contract.ConfigKey("agentctl.extra"): "1"}, agentctl.ErrInvalidConfig},
		{"root_account", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "root"}, agentctl.ErrInvalidConfig},
		{"ask_account", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "ask"}, agentctl.ErrInvalidConfig},
		{"wskit_binary", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "agent-01", agentctl.ConfigKeyBinaryPath: "/opt/bin/wskit"}, agentctl.ErrUntrustedBinary},
		{"wildcard_subcommand", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "agent-01", agentctl.ConfigKeySubcommands: "*"}, agentctl.ErrInvalidConfig},
		{"shell_subcommand", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "agent-01", agentctl.ConfigKeySubcommands: "sh"}, agentctl.ErrInvalidConfig},
	} {
		if _, _, err := agentctl.ParseConfig(tc.in); !errors.Is(err, tc.wantErr) {
			t.Fatalf("ParseConfig(%s) = %v, want %v", tc.name, err, tc.wantErr)
		}
	}

	cfg, _, err := agentctl.ParseConfig(map[contract.ConfigKey]string{
		agentctl.ConfigKeyAgentAccount: "agent-01",
		agentctl.ConfigKeySubcommands:  "version,status",
	})
	if err != nil {
		t.Fatalf("ParseConfig(valid): %v", err)
	}
	sudoers, err := agentctl.RenderSudoers(cfg)
	if err != nil {
		t.Fatalf("RenderSudoers: %v", err)
	}
	for _, line := range strings.Split(string(sudoers), "\n") {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		if strings.Contains(strings.ToLower(line), "wskit") || strings.Contains(line, "*") {
			t.Fatalf("AC-1 violated: sudoers rule line %q", line)
		}
	}
	// ValidateSudoersRule MUST reject any rule naming wskit or wildcards.
	for _, badRule := range []string{
		"agent-01 ALL=(root) NOPASSWD: /opt/agent-workstation-kit/bin/wskit apply\n",
		"agent-01 ALL=(root) NOPASSWD: /opt/agent-workstation-kit/bin/agentctl *\n",
		"agent-01 ALL=(root) NOPASSWD: /opt/agent-workstation-kit/bin/agentctl sh\n",
	} {
		if err := agentctl.ValidateSudoersRule([]byte(badRule), cfg); !errors.Is(err, agentctl.ErrInvalidSudoers) {
			t.Fatalf("ValidateSudoersRule(%q) = %v, want ErrInvalidSudoers", badRule, err)
		}
	}

	// VerifyTrustedExecutable MUST reject non-root binary AND symlink in non-root dir.
	tmpDir := t.TempDir()
	fakeBin := filepath.Join(tmpDir, "agentctl")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // temp test binary
		t.Fatalf("write fakeBin: %v", err)
	}
	if _, err := agentctl.VerifyTrustedExecutable(fakeBin, "agentctl"); !errors.Is(err, agentctl.ErrUntrustedBinary) {
		t.Fatalf("VerifyTrustedExecutable(non-root) = %v, want ErrUntrustedBinary", err)
	}
	linkBin := filepath.Join(tmpDir, "agentctl-link")
	if err := os.Symlink("/bin/sh", linkBin); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := agentctl.VerifyTrustedExecutable(linkBin, "agentctl"); !errors.Is(err, agentctl.ErrUntrustedBinary) {
		t.Fatalf("VerifyTrustedExecutable(symlink in non-root dir) = %v, want ErrUntrustedBinary", err)
	}

	// Non-Linux OS MUST be refused cleanly in Plan.
	macHost := agentctl.NewOSHost(agentctl.WithOS("darwin"))
	if _, err := agentctl.New(macHost).Plan(context.Background(), contract.Inputs{
		Config: map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "agent-01"},
	}); !errors.Is(err, agentctl.ErrUnsupportedOS) {
		t.Fatalf("Plan(darwin) = %v, want ErrUnsupportedOS", err)
	}
}

func TestApplyVisudoRollbackVerifyAndEveryBoundaryInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	cfgDir := filepath.Join(realTmp, "etc-agentctl")
	sudDir := filepath.Join(realTmp, "etc-sudoers-d")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{cfgDir, sudDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	configPath := filepath.Join(cfgDir, "config.toml")
	sudoersPath := filepath.Join(sudDir, "agentctl")

	fh := &fakeHost{
		OSHost: agentctl.NewOSHost(
			agentctl.WithOS("linux"),
			agentctl.WithConfigPath(configPath),
			agentctl.WithSudoersPath(sudoersPath),
		),
	}
	u := agentctl.New(fh)
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Scope:       contract.ScopeRoot,
		Containment: platformtest.NewContainment(platformtest.NewProcessTable("boot-epc019-ac")),
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc019-ac"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	plan, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		agentctl.ConfigKeyAgentAccount: "agent-01",
		agentctl.ConfigKeySubcommands:  "version,status",
	}})
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}

	// 1. visudo failure MUST abort Apply BEFORE writing either file!
	fh.visudoErr = fmt.Errorf("%w: syntax error", agentctl.ErrInvalidSudoers)
	if err := eng.Apply(ctx, u, plan); !errors.Is(err, agentctl.ErrInvalidSudoers) {
		t.Fatalf("Apply(visudo fail) = %v, want ErrInvalidSudoers", err)
	}
	for _, absent := range []string{configPath, sudoersPath} {
		if _, err := os.Stat(absent); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("file %s must not exist when visudo rejects rule: %v", absent, err)
		}
	}

	// 2. Clean Apply writes config (0600) and sudoers (0440) and passes Verify!
	fh.visudoErr = nil
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}
	if info, err := os.Stat(sudoersPath); err != nil || info.Mode().Perm() != 0o440 {
		t.Fatalf("sudoers mode = %o (err=%v), want 0440", info.Mode().Perm(), err)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// 3. Interrupted Revert at EVERY undo boundary (sudoersPath first, then configPath)!
	entries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected receipts, got %v err=%v", entries, err)
	}
	var receipt contract.Receipt
	for _, en := range entries {
		rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", en.Name())) //nolint:gosec // temp receipt
		if err != nil {
			t.Fatalf("read receipt: %v", err)
		}
		var cand contract.Receipt
		if err := json.Unmarshal(rawReceipt, &cand); err != nil {
			t.Fatalf("unmarshal receipt: %v", err)
		}
		if cand.Outcome == contract.OutcomeVerified {
			receipt = cand
		}
	}
	if receipt.RunID == "" {
		t.Fatalf("did not find verified receipt")
	}
	desc, _ := u.Describe(ctx)
	rtx := &revertTx{declared: map[string]bool{}}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}

	for _, failTarget := range []string{sudoersPath, configPath} {
		rtx.failPath = failTarget
		if err := agentctl.New(fh).Revert(ctx, rtx, receipt); err == nil {
			t.Fatalf("expected injected revert interruption on %s", failTarget)
		}
	}
	rtx.failPath = ""
	if err := agentctl.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("final resumed Revert: %v", err)
	}
	for _, gone := range []string{sudoersPath, configPath} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s removed on Revert, got err=%v", gone, err)
		}
	}
	// Repeat Revert MUST be idempotent.
	if err := agentctl.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}
