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
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentctl"
)

var _ engine.RootUnit = (*agentctl.Unit)(nil)

const testRootFleetCommit = "test-fleet-commit"

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type fakeHost struct {
	*agentctl.OSHost
	root           string
	verifyErr      error
	dirErr         error
	visudoErr      error
	visudoCalls    int
	lastVisudoData []byte
}

func (f *fakeHost) realPath(p string) string {
	if f.root == "" {
		return p
	}
	return filepath.Join(f.root, p)
}

func (f *fakeHost) ReadFile(ctx context.Context, path string) (agentctl.FileState, error) {
	return f.OSHost.ReadFile(ctx, f.realPath(path))
}

func (f *fakeHost) Owner(context.Context) (contract.Owner, error) {
	return contract.Owner{UID: os.Getuid(), GID: os.Getgid()}, nil
}

func (f *fakeHost) VerifyTargetDir(context.Context, string) error {
	return f.dirErr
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

type backupMetaEntry struct {
	mode  fs.FileMode
	owner contract.Owner
}

type revertTx struct {
	root       string
	declared   map[string]bool
	backups    map[contract.BackupRef][]byte
	backupMeta map[contract.BackupRef]backupMetaEntry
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
	target := path
	if r.root != "" {
		target = filepath.Join(r.root, path)
	}
	tmp := target + ".revert-tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return os.Rename(tmp, target)
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert remove interruption")
	}
	target := path
	if r.root != "" {
		target = filepath.Join(r.root, path)
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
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
		{"comma_in_binary", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "agent-01", agentctl.ConfigKeyBinaryPath: "/opt/a,b/agentctl"}, agentctl.ErrInvalidConfig},
		{"colon_in_binary", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "agent-01", agentctl.ConfigKeyBinaryPath: "/opt/a:b/agentctl"}, agentctl.ErrInvalidConfig},
		{"equals_in_binary", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "agent-01", agentctl.ConfigKeyBinaryPath: "/opt/a=b/agentctl"}, agentctl.ErrInvalidConfig},
		{"bang_in_binary", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "agent-01", agentctl.ConfigKeyBinaryPath: "/opt/!a/agentctl"}, agentctl.ErrInvalidConfig},
		{"parens_in_binary", map[contract.ConfigKey]string{agentctl.ConfigKeyAgentAccount: "agent-01", agentctl.ConfigKeyBinaryPath: "/opt/(a)/agentctl"}, agentctl.ErrInvalidConfig},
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

	// OSHost.Owner MUST always return fixed root UID 0 / GID 0.
	if owner, err := agentctl.NewOSHost().Owner(context.Background()); err != nil || owner != (contract.Owner{UID: 0, GID: 0}) {
		t.Fatalf("OSHost.Owner = (%+v, %v), want {UID:0 GID:0}", owner, err)
	}

	// VerifyTrustedExecutable MUST reject non-root binary, 1-hop symlink, AND
	// 2-hop symlink through a writable intermediate directory!
	tmpDir := t.TempDir()
	fakeBin := filepath.Join(tmpDir, "agentctl")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // temp test binary
		t.Fatalf("write fakeBin: %v", err)
	}
	if _, err := agentctl.VerifyTrustedExecutable(fakeBin, "agentctl"); !errors.Is(err, agentctl.ErrUntrustedBinary) {
		t.Fatalf("VerifyTrustedExecutable(non-root) = %v, want ErrUntrustedBinary", err)
	}
	writableMid := filepath.Join(tmpDir, "writable-mid")
	if err := os.MkdirAll(writableMid, 0o777); err != nil { //nolint:gosec // intentionally writable test dir
		t.Fatalf("mkdir writableMid: %v", err)
	}
	hop2 := filepath.Join(writableMid, "agentctl")
	if err := os.Symlink("/bin/sh", hop2); err != nil {
		t.Fatalf("symlink hop2: %v", err)
	}
	hop1 := filepath.Join(tmpDir, "agentctl-hop1")
	if err := os.Symlink(hop2, hop1); err != nil {
		t.Fatalf("symlink hop1: %v", err)
	}
	if _, err := agentctl.VerifyTrustedExecutable(hop1, "agentctl"); !errors.Is(err, agentctl.ErrUntrustedBinary) {
		t.Fatalf("VerifyTrustedExecutable(2-hop writable dir) = %v, want ErrUntrustedBinary", err)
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
	fsRoot := filepath.Join(realTmp, "fsroot")
	configPath := "/etc/agentctl/config.toml"
	sudoersPath := "/etc/sudoers.d/agentctl"
	realConfigPath := filepath.Join(fsRoot, configPath)
	realSudoersPath := filepath.Join(fsRoot, sudoersPath)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Dir(realConfigPath), filepath.Dir(realSudoersPath), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	fh := &fakeHost{
		OSHost: agentctl.NewOSHost(
			agentctl.WithOS("linux"),
			agentctl.WithConfigPath(configPath),
			agentctl.WithSudoersPath(sudoersPath),
		),
		root: fsRoot,
	}
	u := agentctl.New(fh)
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc019-ac")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc019-ac"}},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}

	plan, err := eng.StageRootPlan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		agentctl.ConfigKeyAgentAccount: "agent-01",
		agentctl.ConfigKeySubcommands:  "version,status",
	}}, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// 1. visudo failure MUST abort Apply BEFORE writing either file!
	fh.visudoErr = fmt.Errorf("%w: syntax error", agentctl.ErrInvalidSudoers)
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, agentctl.ErrInvalidSudoers) {
		t.Fatalf("ApplyRoot(visudo fail) = %v, want ErrInvalidSudoers", err)
	}
	for _, absent := range []string{realConfigPath, realSudoersPath} {
		if _, err := os.Stat(absent); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("file %s must not exist when visudo rejects rule: %v", absent, err)
		}
	}

	// 2. Clean ApplyRoot writes config (0600) and sudoers (0440) and passes Verify!
	fh.visudoErr = nil
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("engine.ApplyRoot: %v", err)
	}
	if info, err := os.Stat(realSudoersPath); err != nil || info.Mode().Perm() != 0o440 {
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
	rtx := &revertTx{root: fsRoot, declared: map[string]bool{}}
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
	for _, gone := range []string{realSudoersPath, realConfigPath} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s removed on Revert, got err=%v", gone, err)
		}
	}
	// Repeat Revert MUST be idempotent.
	if err := agentctl.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}

func TestReplaceRevertValidatesBackupSudoersAndRestoresMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	configPath := "/etc/agentctl/config.toml"
	sudoersPath := "/etc/sudoers.d/agentctl"
	realConfigPath := filepath.Join(fsRoot, configPath)
	realSudoersPath := filepath.Join(fsRoot, sudoersPath)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Dir(realConfigPath), filepath.Dir(realSudoersPath), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	origCfg := []byte("# prior config\nschema_version = 1\n")
	origSud := []byte("# prior sudoers\nagent-01 ALL=(root) NOPASSWD: /opt/agent-workstation-kit/bin/agentctl version\n")
	if err := os.WriteFile(realConfigPath, origCfg, 0o600); err != nil {
		t.Fatalf("write origCfg: %v", err)
	}
	if err := os.WriteFile(realSudoersPath, origSud, 0o600); err != nil {
		t.Fatalf("write origSud: %v", err)
	}
	if err := os.Chmod(realSudoersPath, 0o440); err != nil { //nolint:gosec // standard 0440 sudoers file mode
		t.Fatalf("chmod origSud: %v", err)
	}

	fh := &fakeHost{
		OSHost: agentctl.NewOSHost(
			agentctl.WithOS("linux"),
			agentctl.WithConfigPath(configPath),
			agentctl.WithSudoersPath(sudoersPath),
		),
		root: fsRoot,
	}
	u := agentctl.New(fh)
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc019-rep")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc019-rep"}},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}

	plan, err := eng.StageRootPlan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		agentctl.ConfigKeyAgentAccount: "agent-01",
		agentctl.ConfigKeySubcommands:  "version,status",
	}}, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("ApplyRoot: %v", err)
	}

	entries, _ := os.ReadDir(filepath.Join(journalDir, "receipts"))
	rawReceipt, _ := os.ReadFile(filepath.Join(journalDir, "receipts", entries[0].Name())) //nolint:gosec // temp receipt
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	backupDir := filepath.Join(journalDir, "backups", string(receipt.RunID))
	rawMan, _ := os.ReadFile(filepath.Join(backupDir, "manifest.json")) //nolint:gosec // temp manifest
	var engMan engine.Manifest
	_ = json.Unmarshal(rawMan, &engMan)

	rtx := &revertTx{
		root:       fsRoot,
		declared:   map[string]bool{configPath: true, sudoersPath: true},
		backups:    map[contract.BackupRef][]byte{},
		backupMeta: map[contract.BackupRef]backupMetaEntry{},
	}
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionReplace {
			for _, en := range engMan.Entries {
				if en.Kind == engine.KindFile && en.Path == ch.Target {
					b, _ := os.ReadFile(filepath.Join(backupDir, en.Data)) //nolint:gosec // temp backup
					rtx.backups[ch.Backup] = b
					rtx.backupMeta[ch.Backup] = backupMetaEntry{
						mode:  en.Mode,
						owner: contract.Owner{UID: en.UID, GID: en.GID},
					}
				}
			}
		}
	}

	// Backup sudoers failing visudo MUST abort Revert BEFORE mutating either file!
	fh.visudoErr = fmt.Errorf("%w: bad backup", agentctl.ErrInvalidSudoers)
	if err := agentctl.New(fh).Revert(ctx, rtx, receipt); !errors.Is(err, agentctl.ErrInvalidSudoers) {
		t.Fatalf("Revert(invalid backup sudoers) = %v, want ErrInvalidSudoers", err)
	}

	// Valid backup restores both files byte-for-byte with recorded 0440/0600 modes!
	fh.visudoErr = nil
	if err := agentctl.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("Revert(replace): %v", err)
	}
	if got, _ := os.ReadFile(realConfigPath); !bytes.Equal(got, origCfg) { //nolint:gosec // temp file
		t.Fatalf("configPath not restored byte-for-byte")
	}
	if got, _ := os.ReadFile(realSudoersPath); !bytes.Equal(got, origSud) { //nolint:gosec // temp file
		t.Fatalf("sudoersPath not restored byte-for-byte")
	}
	if info, err := os.Stat(realSudoersPath); err != nil || info.Mode().Perm() != 0o440 {
		t.Fatalf("restored sudoers mode = %o (err=%v), want 0440", info.Mode().Perm(), err)
	}
}

func TestRootApprovalGateRefusesUnapprovedApplyAndDriftedPreconditions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	configPath := "/etc/agentctl/config.toml"
	sudoersPath := "/etc/sudoers.d/agentctl"
	realConfigPath := filepath.Join(fsRoot, configPath)
	realSudoersPath := filepath.Join(fsRoot, sudoersPath)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Dir(realConfigPath), filepath.Dir(realSudoersPath), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	origCfg := []byte("# prior config\nschema_version = 1\n")
	origSud := []byte("# prior sudoers\nagent-01 ALL=(root) NOPASSWD: /opt/agent-workstation-kit/bin/agentctl version\n")
	if err := os.WriteFile(realConfigPath, origCfg, 0o600); err != nil {
		t.Fatalf("write origCfg: %v", err)
	}
	if err := os.WriteFile(realSudoersPath, origSud, 0o600); err != nil {
		t.Fatalf("write origSud: %v", err)
	}
	if err := os.Chmod(realSudoersPath, 0o440); err != nil { //nolint:gosec // standard 0440 sudoers file mode
		t.Fatalf("chmod origSud: %v", err)
	}

	fh := &fakeHost{
		OSHost: agentctl.NewOSHost(
			agentctl.WithOS("linux"),
			agentctl.WithConfigPath(configPath),
			agentctl.WithSudoersPath(sudoersPath),
		),
		root: fsRoot,
	}
	u := agentctl.New(fh)
	in := contract.Inputs{Config: map[contract.ConfigKey]string{
		agentctl.ConfigKeyAgentAccount: "agent-01",
		agentctl.ConfigKeySubcommands:  "version,status",
	}}
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-approval-gate")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-approval-gate"}},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// 1. Direct Apply without root approval must fail with ErrRootApprovalRequired
	// and mutate neither config nor sudoers.
	if err := eng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Fatalf("eng.Apply(root agentctl without approval) = %v, want ErrRootApprovalRequired", err)
	}
	if got, _ := os.ReadFile(realConfigPath); !bytes.Equal(got, origCfg) { //nolint:gosec // temp file
		t.Fatalf("config modified on unapproved Apply: %q", got)
	}
	if got, _ := os.ReadFile(realSudoersPath); !bytes.Equal(got, origSud) { //nolint:gosec // temp file
		t.Fatalf("sudoers modified on unapproved Apply: %q", got)
	}

	// 2. ApplyRoot with a wrong approval phrase must fail closed with ExitPersonMustAct.
	if err := eng.ApplyRoot(ctx, u, plan, "wrong-phrase"); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("eng.ApplyRoot(wrong phrase) = %v (exit %d), want ErrRootApprovalRequired (exit %d)", err, engine.ExitCode(err), contract.ExitPersonMustAct)
	}
	if got, _ := os.ReadFile(realConfigPath); !bytes.Equal(got, origCfg) { //nolint:gosec // temp file
		t.Fatalf("config modified on declined ApplyRoot: %q", got)
	}
	if got, _ := os.ReadFile(realSudoersPath); !bytes.Equal(got, origSud) { //nolint:gosec // temp file
		t.Fatalf("sudoers modified on declined ApplyRoot: %q", got)
	}

	// 3. Real non-root engine (os.Geteuid() != 0) refuses StageRootPlan, Apply, and ApplyRoot.
	if os.Geteuid() != 0 {
		nonRootJournal := filepath.Join(realTmp, "journal-nonroot")
		if err := os.MkdirAll(nonRootJournal, 0o700); err != nil {
			t.Fatalf("mkdir nonRootJournal: %v", err)
		}
		nonRootEng, err := engine.New(engine.Options{
			JournalDir:      nonRootJournal,
			HostLock:        filepath.Join(realTmp, "host-nonroot.lock"),
			Root:            fsRoot,
			PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
			Scope:           contract.ScopeRoot,
			Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-approval-gate")),
			Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-approval-gate"}},
		})
		if err != nil {
			t.Fatalf("engine.New(non-root): %v", err)
		}
		if _, err := nonRootEng.StageRootPlan(ctx, u, in, testRootFleetCommit); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.StageRootPlan = %v, want ErrRootApprovalRequired", err)
		}
		if err := nonRootEng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.Apply = %v, want ErrRootApprovalRequired", err)
		}
		if err := nonRootEng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootApprovalRequired) {
			t.Fatalf("nonRootEng.ApplyRoot = %v, want ErrRootApprovalRequired", err)
		}
	}

	// 4. Live drift between StageRootPlan and ApplyRoot is caught by
	// CheckPreconditions under both locks and refused with ErrRootInputsChanged.
	driftedCfg := []byte("# drifted after staging\nschema_version = 2\n")
	if err := os.WriteFile(realConfigPath, driftedCfg, 0o600); err != nil {
		t.Fatalf("write drifted config: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootInputsChanged) || !errors.Is(err, agentctl.ErrPlanDrifted) {
		t.Fatalf("eng.ApplyRoot(drifted target) = %v, want ErrRootInputsChanged wrapping ErrPlanDrifted", err)
	}
	if err := os.WriteFile(realConfigPath, origCfg, 0o600); err != nil {
		t.Fatalf("restore orig config: %v", err)
	}

	// 5. Control: the exact same staged plan succeeds when supplied with the valid
	// approval phrase through ApplyRoot, proving step 1 failed solely because of
	// the root-approval gate.
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("eng.ApplyRoot(valid phrase) = %v, want nil", err)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify after approved ApplyRoot: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}
}
