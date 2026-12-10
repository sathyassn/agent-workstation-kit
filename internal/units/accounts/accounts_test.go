package accounts_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type fakeAccountManager struct {
	mu       sync.Mutex
	accts    map[string]accounts.AccountState
	deleted  []string
	created  map[string]bool
	disabled map[string]bool
}

func newFakeAccountManager() *fakeAccountManager {
	return &fakeAccountManager{
		accts:    map[string]accounts.AccountState{},
		created:  map[string]bool{},
		disabled: map[string]bool{},
	}
}

func (m *fakeAccountManager) Lookup(_ context.Context, name string) (accounts.AccountState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.accts[name]
	if !ok {
		return accounts.AccountState{Exists: false}, nil
	}
	st.Groups = slices.Clone(st.Groups)
	return st, nil
}

func (m *fakeAccountManager) Create(_ context.Context, name string, disabledPassword bool, groups []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.accts[name] = accounts.AccountState{
		Exists:           true,
		PasswordDisabled: disabledPassword,
		Groups:           slices.Clone(groups),
	}
	m.created[name] = true
	m.disabled[name] = disabledPassword
	return nil
}

func (m *fakeAccountManager) EnsureGroups(_ context.Context, name string, groups []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.accts[name]
	for _, g := range groups {
		if !slices.Contains(st.Groups, g) {
			st.Groups = append(st.Groups, g)
		}
	}
	m.accts[name] = st
	return nil
}

func (m *fakeAccountManager) Delete(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.accts, name)
	m.deleted = append(m.deleted, name)
	return nil
}

type revertTx struct {
	declared       map[string]bool
	backups        map[contract.BackupRef][]byte
	failWriteOnce  bool
	failRemoveOnce bool
}

var (
	_ contract.Tx           = (*revertTx)(nil)
	_ accounts.BackupReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.failWriteOnce {
		r.failWriteOnce = false
		return errors.New("injected write interruption")
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.failRemoveOnce {
		r.failRemoveOnce = false
		return errors.New("injected remove interruption")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Emit(contract.Event) {}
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

func TestTopologiesHandoversAndKeyringWarnings(t *testing.T) {
	t.Parallel()

	// AC-6: Both separate and single topologies are accepted.
	sepCfg, _, err := accounts.ParseConfig(map[contract.ConfigKey]string{
		accounts.ConfigKeyTopology: string(accounts.TopologySeparate),
		accounts.ConfigKeyWorking:  "lab_agent",
		accounts.ConfigKeyAdmin:    "lab_admin",
		accounts.ConfigKeyGroups:   "docker,staff",
	})
	if err != nil || sepCfg.WorkingUser != "lab_agent" || sepCfg.AdminUser != "lab_admin" {
		t.Fatalf("separate ParseConfig = (%+v, %v)", sepCfg, err)
	}
	singleCfg, _, err := accounts.ParseConfig(map[contract.ConfigKey]string{
		accounts.ConfigKeyTopology: string(accounts.TopologySingle),
		accounts.ConfigKeyWorking:  "lab_user",
	})
	if err != nil || singleCfg.AdminUser != "lab_user" || singleCfg.SignInAccount != "lab_user" {
		t.Fatalf("single ParseConfig = (%+v, %v)", singleCfg, err)
	}

	// Invalid topologies & reserved accounts rejected.
	for _, bad := range []map[contract.ConfigKey]string{
		{accounts.ConfigKeyTopology: "separate", accounts.ConfigKeyWorking: "same", accounts.ConfigKeyAdmin: "same"},
		{accounts.ConfigKeyTopology: "single", accounts.ConfigKeyWorking: "a", accounts.ConfigKeyAdmin: "b"},
		{accounts.ConfigKeyTopology: "single", accounts.ConfigKeyWorking: "root"},
	} {
		if _, _, err := accounts.ParseConfig(bad); !errors.Is(err, accounts.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%v) = %v, want ErrInvalidConfig", bad, err)
		}
	}

	// AC-3: Linux admin hand-over uses `su -P`.
	linuxHandover := accounts.AdminHandover(accounts.OSLinux, "lab_admin", "wskit accounts verify")
	if !strings.HasPrefix(linuxHandover, "su -P lab_admin -c ") {
		t.Fatalf("Linux AdminHandover = %q, want prefix 'su -P lab_admin -c '", linuxHandover)
	}

	// AC-8: Keyring (Linux) and keychain (macOS) password-change warnings.
	linuxWarn := accounts.PasswordChangeWarning(accounts.OSLinux, "lab_agent")
	if !strings.Contains(linuxWarn, "login keyring") || !strings.Contains(linuxWarn, "seahorse") {
		t.Fatalf("Linux PasswordChangeWarning missing keyring guidance: %q", linuxWarn)
	}
	macWarn := accounts.PasswordChangeWarning(accounts.OSMacOS, "lab_agent")
	if !strings.Contains(macWarn, "login keychain") || !strings.Contains(macWarn, "Keychain Access") {
		t.Fatalf("macOS PasswordChangeWarning missing keychain guidance: %q", macWarn)
	}
}

func TestHomeArchiveRequiredAndSignInAccountProtected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	homeDir := filepath.Join(realTmp, "home-lab-agent")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "notes.txt"), []byte("keep me\n"), 0o600); err != nil {
		t.Fatalf("write home file: %v", err)
	}
	archivePath := filepath.Join(realTmp, "archives", "lab_agent.tar.gz")

	mgr := newFakeAccountManager()
	mgr.accts["lab_agent"] = accounts.AccountState{Exists: true, HomeDir: homeDir}
	mgr.accts["lab_admin"] = accounts.AccountState{Exists: true}
	host := accounts.NewOSHost(accounts.OSLinux,
		accounts.WithStateDir(realTmp),
		accounts.WithArchiveDir(filepath.Join(realTmp, "archives")),
		accounts.WithAccountManager(mgr),
	)
	u := accounts.New(host)

	// AC-5: Refused BEFORE archive exists.
	if err := u.RemoveAccountSafely(ctx, "lab_agent", "lab_admin", accounts.ArchiveRecord{
		Account:     "lab_agent",
		HomeDir:     homeDir,
		ArchivePath: archivePath,
		SHA256:      strings.Repeat("a", 64),
	}); !errors.Is(err, accounts.ErrArchiveRequired) {
		t.Fatalf("RemoveAccountSafely without archive = %v, want ErrArchiveRequired", err)
	}
	if len(mgr.deleted) != 0 {
		t.Fatalf("account was deleted without archive: %v", mgr.deleted)
	}

	// Create real .tar.gz archive of homeDir.
	rec, err := accounts.ArchiveHome(ctx, "lab_agent", homeDir, archivePath)
	if err != nil {
		t.Fatalf("ArchiveHome: %v", err)
	}

	// AC-6: Refused for the active sign-in account even WITH a valid archive!
	if err := u.RemoveAccountSafely(ctx, "lab_admin", "lab_admin", rec); !errors.Is(err, accounts.ErrSignInAccountProtected) {
		t.Fatalf("RemoveAccountSafely on sign-in account = %v, want ErrSignInAccountProtected", err)
	}

	// Tampered archive SHA-256 is refused.
	badRec := rec
	badRec.SHA256 = strings.Repeat("0", 64)
	if err := u.RemoveAccountSafely(ctx, "lab_agent", "lab_admin", badRec); !errors.Is(err, accounts.ErrArchiveRequired) {
		t.Fatalf("RemoveAccountSafely with bad archive digest = %v, want ErrArchiveRequired", err)
	}

	// AC-2 + AC-5: Succeeds once verified archive exists for non-sign-in account.
	if err := u.RemoveAccountSafely(ctx, "lab_agent", "lab_admin", rec); err != nil {
		t.Fatalf("RemoveAccountSafely with verified archive: %v", err)
	}
	if !slices.Equal(mgr.deleted, []string{"lab_agent"}) {
		t.Fatalf("deleted = %v, want [lab_agent]", mgr.deleted)
	}
}

func TestMacOSDisabledPasswordAndRealEngineApplyVerifyRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	stateDir := filepath.Join(realTmp, "state")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{stateDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	mgr := newFakeAccountManager()
	host := accounts.NewOSHost(accounts.OSMacOS,
		accounts.WithStateDir(stateDir),
		accounts.WithAccountManager(mgr),
	)
	u := accounts.New(host)
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: accounts.OSMacOS},
		Config: map[contract.ConfigKey]string{
			accounts.ConfigKeyTopology: string(accounts.TopologySeparate),
			accounts.ConfigKeyWorking:  "lab_agent",
			accounts.ConfigKeyAdmin:    "lab_admin",
			accounts.ConfigKeyGroups:   "staff",
		},
	}

	plan, err := u.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.BlockedBy) != 0 {
		t.Fatalf("unexpected blockers: %v", plan.BlockedBy)
	}
	if len(plan.CannotUndo) == 0 {
		t.Fatal("expected CannotUndo note for created account")
	}

	table := platformtest.NewProcessTable("boot-epc014-acct")
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Scope:       contract.ScopeRoot,
		Containment: platformtest.NewContainment(table),
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc014-acct"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}

	// AC-1: Verify macOS working account was created with disabled password.
	if !mgr.disabled["lab_agent"] {
		t.Fatal("expected macOS working account created with disabled password")
	}

	// Load receipt and verify Plan After == receipt After + fresh-state interrupted Revert.
	receiptEntries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(receiptEntries) != 1 {
		t.Fatalf("expected 1 receipt, got %v err=%v", receiptEntries, err)
	}
	rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", receiptEntries[0].Name())) //nolint:gosec // temp receipt
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	if receipt.Changes[0].After != plan.Changes[0].After {
		t.Fatalf("plan After %q != receipt After %q", plan.Changes[0].After, receipt.Changes[0].After)
	}

	desc, _ := u.Describe(ctx)
	rtx := &revertTx{declared: map[string]bool{}, failRemoveOnce: true}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	freshUnit := accounts.New(host)
	if err := freshUnit.Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected remove interruption on first Revert")
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("retry Revert: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, accounts.ManifestFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected accounts-state.json removed on Revert, got err=%v", err)
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}
