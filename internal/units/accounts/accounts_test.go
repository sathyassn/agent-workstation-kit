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
	mu               sync.Mutex
	accts            map[string]accounts.AccountState
	deleted          []string
	created          map[string]bool
	disabled         map[string]bool
	failCreate       error
	onCreateManifest string
	manifestExisted  bool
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
	if m.onCreateManifest != "" {
		if _, err := os.Stat(m.onCreateManifest); err == nil {
			m.manifestExisted = true
		}
	}
	if m.failCreate != nil {
		return m.failCreate
	}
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

func (m *fakeAccountManager) RemoveGroups(_ context.Context, name string, groups []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.accts[name]
	kept := st.Groups[:0]
	for _, g := range st.Groups {
		if !slices.Contains(groups, g) {
			kept = append(kept, g)
		}
	}
	st.Groups = kept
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
	events         []contract.Event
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

	// AC-8: Keyring (Linux) and keychain (macOS) password-change warnings appear
	// BEFORE the password command in PasswordSetHandover.
	linuxHandoverPwd := accounts.PasswordSetHandover(accounts.OSLinux, "lab_admin", "lab_agent")
	if idxWarn, idxCmd := strings.Index(linuxHandoverPwd, "login keyring"), strings.Index(linuxHandoverPwd, "passwd lab_agent"); idxWarn < 0 || idxCmd < 0 || idxWarn >= idxCmd {
		t.Fatalf("Linux PasswordSetHandover must show keyring warning BEFORE passwd command: %q", linuxHandoverPwd)
	}
	if !strings.Contains(linuxHandoverPwd, "su -P lab_admin -c ") {
		t.Fatalf("Linux PasswordSetHandover missing su -P: %q", linuxHandoverPwd)
	}
	macHandoverPwd := accounts.PasswordSetHandover(accounts.OSMacOS, "lab_admin", "lab_agent")
	if idxWarn, idxCmd := strings.Index(macHandoverPwd, "login keychain"), strings.Index(macHandoverPwd, "passwd lab_agent"); idxWarn < 0 || idxCmd < 0 || idxWarn >= idxCmd {
		t.Fatalf("macOS PasswordSetHandover must show keychain warning BEFORE passwd command: %q", macHandoverPwd)
	}

	// AC-1: Native macOS disabled-password creation wired through default OSHost.CreateAccount.
	var nativeRan [][]string
	nativeMacHost := accounts.NewOSHost(accounts.OSMacOS, accounts.WithCommandRunner(func(_ context.Context, argv []string) error {
		nativeRan = append(nativeRan, slices.Clone(argv))
		return nil
	}))
	if err := nativeMacHost.CreateAccount(context.Background(), "lab_agent", true, []string{"staff"}); err != nil {
		t.Fatalf("OSHost.CreateAccount(macos native): %v", err)
	}
	joinedMac := ""
	for _, c := range nativeRan {
		line := strings.Join(c, " ")
		if strings.Contains(line, "-password") || strings.Contains(line, "sysadminctl") {
			t.Fatalf("macOS disabled-password command must not pass -password or prompt via sysadminctl: %q", line)
		}
		joinedMac += line + "\n"
	}
	if !strings.Contains(joinedMac, "AuthenticationAuthority ;DisabledUser;") || !strings.Contains(joinedMac, "Password *") {
		t.Fatalf("macOS dscl commands missing disabled-password markers:\n%s", joinedMac)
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

	validManifest := accounts.StateManifest{
		Topology:       accounts.TopologySeparate,
		WorkingUser:    "lab_agent",
		AdminUser:      "lab_admin",
		SignInAccount:  "lab_admin",
		CreatedWorking: true,
	}

	// AC-5: Refused BEFORE archive exists.
	if err := u.RemoveAccountSafely(ctx, validManifest, accounts.ArchiveRecord{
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

	// Create real .tar.gz archive of homeDir (including a symlink to test no-follow handling).
	if err := os.Symlink("/etc/hosts", filepath.Join(homeDir, "link-out")); err != nil {
		t.Fatalf("symlink inside home: %v", err)
	}
	rec, err := accounts.ArchiveHome(ctx, "lab_agent", homeDir, archivePath)
	if err != nil {
		t.Fatalf("ArchiveHome: %v", err)
	}

	// AC-6: Single topology ALWAYS forbids account removal even with a valid archive!
	singleManifest := validManifest
	singleManifest.Topology = accounts.TopologySingle
	if err := u.RemoveAccountSafely(ctx, singleManifest, rec); !errors.Is(err, accounts.ErrSignInAccountProtected) {
		t.Fatalf("RemoveAccountSafely on single topology = %v, want ErrSignInAccountProtected", err)
	}

	// Archive bound to a different homeDir is refused.
	wrongHomeRec := rec
	wrongHomeRec.HomeDir = filepath.Join(realTmp, "other-home")
	if err := u.RemoveAccountSafely(ctx, validManifest, wrongHomeRec); !errors.Is(err, accounts.ErrArchiveRequired) {
		t.Fatalf("RemoveAccountSafely with wrong home binding = %v, want ErrArchiveRequired", err)
	}

	// Symlinked archive path is refused via O_NOFOLLOW.
	symArchive := filepath.Join(realTmp, "archives", "sym.tar.gz")
	if err := os.Symlink(archivePath, symArchive); err != nil {
		t.Fatalf("symlink archive: %v", err)
	}
	symRec := rec
	symRec.ArchivePath = symArchive
	if err := u.RemoveAccountSafely(ctx, validManifest, symRec); !errors.Is(err, accounts.ErrArchiveRequired) {
		t.Fatalf("RemoveAccountSafely with symlinked archive = %v, want ErrArchiveRequired", err)
	}

	// Symlinked homeDir MUST be rejected by ArchiveHome via O_DIRECTORY|O_NOFOLLOW.
	symHome := filepath.Join(realTmp, "sym-home")
	if err := os.Symlink(homeDir, symHome); err != nil {
		t.Fatalf("symlink home: %v", err)
	}
	if _, err := accounts.ArchiveHome(ctx, "lab_agent", symHome, archivePath); !errors.Is(err, accounts.ErrInvalidConfig) {
		t.Fatalf("ArchiveHome on symlinked homeDir = %v, want ErrInvalidConfig", err)
	}

	// Archive outside trusted ArchiveDir MUST be refused by RemoveAccountSafely.
	outsidePath := filepath.Join(realTmp, "outside", "lab_agent.tar.gz")
	outsideRec, err := accounts.ArchiveHome(ctx, "lab_agent", homeDir, outsidePath)
	if err != nil {
		t.Fatalf("ArchiveHome outside: %v", err)
	}
	if err := u.RemoveAccountSafely(ctx, validManifest, outsideRec); !errors.Is(err, accounts.ErrArchiveRequired) {
		t.Fatalf("RemoveAccountSafely with archive outside ArchiveDir = %v, want ErrArchiveRequired", err)
	}

	// AC-2 + AC-5: Succeeds once verified archive exists for eligible non-sign-in account.
	if err := u.RemoveAccountSafely(ctx, validManifest, rec); err != nil {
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
	archiveDir := filepath.Join(realTmp, "archives")
	agentHome := filepath.Join(realTmp, "home-lab-agent")
	for _, d := range []string{stateDir, journalDir, archiveDir, agentHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(agentHome, "work.txt"), []byte("data\n"), 0o600); err != nil {
		t.Fatalf("write work.txt: %v", err)
	}

	mgr := newFakeAccountManager()
	mgr.onCreateManifest = filepath.Join(stateDir, accounts.ManifestFilename)
	host := accounts.NewOSHost(accounts.OSMacOS,
		accounts.WithStateDir(stateDir),
		accounts.WithArchiveDir(archiveDir),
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

	// AC-8: Prove EventWarning (keychain warning) is emitted BEFORE EventHandover (passwd).
	evTx := &revertTx{declared: map[string]bool{filepath.Join(stateDir, accounts.ManifestFilename): true}}
	mgr.failCreate = errors.New("stop after emit")
	if err := u.Apply(ctx, evTx, plan); err == nil {
		t.Fatal("expected injected CreateAccount error")
	}
	warnIdx, handoverIdx := -1, -1
	for i, ev := range evTx.events {
		if ev.Kind == contract.EventWarning && strings.Contains(ev.Text, "login keychain") {
			warnIdx = i
		}
		if ev.Kind == contract.EventHandover && strings.Contains(ev.Text, "passwd lab_agent") {
			handoverIdx = i
		}
	}
	if warnIdx < 0 || handoverIdx < 0 || warnIdx >= handoverIdx {
		t.Fatalf("expected EventWarning before EventHandover in Apply events, got %+v", evTx.events)
	}
	_ = os.Remove(filepath.Join(stateDir, accounts.ManifestFilename))

	// AC-2/AC-4: When CreateAccount fails inside real engine.Engine.Apply,
	// accounts-state.json was already written first and is rolled back by the engine.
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
	if err := eng.Apply(ctx, u, plan); err == nil {
		t.Fatal("expected engine.Apply to fail when CreateAccount fails")
	}
	if !mgr.manifestExisted {
		t.Fatal("expected accounts-state.json written BEFORE CreateAccount ran")
	}
	if _, err := os.Stat(filepath.Join(stateDir, accounts.ManifestFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected real engine to roll back accounts-state.json on CreateAccount failure, got err=%v", err)
	}

	// Now succeed through the real engine and verify full Apply + Revert!
	mgr.failCreate = nil
	mgr.manifestExisted = false
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}
	if !mgr.manifestExisted {
		t.Fatal("expected accounts-state.json written BEFORE CreateAccount ran on success")
	}

	// AC-1: Verify macOS working account was created with disabled password.
	if !mgr.disabled["lab_agent"] {
		t.Fatal("expected macOS working account created with disabled password")
	}

	// Load the verified receipt (the earlier failed run also wrote a restored receipt).
	receiptEntries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(receiptEntries) == 0 {
		t.Fatalf("expected receipts, got %v err=%v", receiptEntries, err)
	}
	var receipt contract.Receipt
	foundVerified := false
	for _, ent := range receiptEntries {
		rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", ent.Name())) //nolint:gosec // temp receipt
		if err != nil {
			t.Fatalf("read receipt: %v", err)
		}
		var cand contract.Receipt
		if err := json.Unmarshal(rawReceipt, &cand); err != nil {
			t.Fatalf("unmarshal receipt: %v", err)
		}
		if cand.Outcome == contract.OutcomeVerified {
			receipt = cand
			foundVerified = true
			break
		}
	}
	if !foundVerified {
		t.Fatalf("no verified receipt found in %v", receiptEntries)
	}
	if receipt.Changes[0].After != plan.Changes[0].After {
		t.Fatalf("plan After %q != receipt After %q", plan.Changes[0].After, receipt.Changes[0].After)
	}

	// Attach created homeDir on fake account, then prove Revert:
	// 1) Refuses with ErrArchiveRequired before ArchiveHome runs (leaving account + manifest intact);
	// 2) After ArchiveHome, deletes the account, survives mid-revert removal interruption, and finishes cleanly!
	mgr.mu.Lock()
	st := mgr.accts["lab_agent"]
	st.HomeDir = agentHome
	mgr.accts["lab_agent"] = st
	mgr.mu.Unlock()

	desc, _ := u.Describe(ctx)
	rtx := &revertTx{declared: map[string]bool{}, failRemoveOnce: true}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	freshUnit := accounts.New(host)
	if err := freshUnit.Revert(ctx, rtx, receipt); !errors.Is(err, accounts.ErrArchiveRequired) {
		t.Fatalf("Revert before archiving home = %v, want ErrArchiveRequired", err)
	}
	if len(mgr.deleted) != 0 {
		t.Fatalf("account deleted before home archive existed: %v", mgr.deleted)
	}

	if _, err := accounts.ArchiveHome(ctx, "lab_agent", agentHome, filepath.Join(archiveDir, "lab_agent.tar.gz")); err != nil {
		t.Fatalf("ArchiveHome: %v", err)
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected remove interruption on first Revert after archive")
	}
	if !slices.Equal(mgr.deleted, []string{"lab_agent"}) {
		t.Fatalf("expected lab_agent deleted on Revert once archive verified, got %v", mgr.deleted)
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("retry Revert after account deletion: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, accounts.ManifestFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected accounts-state.json removed on Revert, got err=%v", err)
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}
