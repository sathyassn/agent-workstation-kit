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
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/accounts"
)

var _ engine.RootUnit = (*accounts.Unit)(nil)

const testRootFleetCommit = "test-fleet-commit"

// rootedHost adapts *accounts.OSHost to an engine.Options.Root test root:
// StateDir returns the virtual state directory that the engine resolves under
// root, while ReadFile resolves virtual paths against root on disk.
type rootedHost struct {
	*accounts.OSHost
	root            string
	virtualStateDir string
}

func (h *rootedHost) StateDir() string { return h.virtualStateDir }

func (h *rootedHost) realPath(p string) string {
	if h.root == "" {
		return p
	}
	return filepath.Join(h.root, p)
}

func (h *rootedHost) ReadFile(ctx context.Context, path string) (accounts.FileState, error) {
	return h.OSHost.ReadFile(ctx, h.realPath(path))
}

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

// strictRemoveGroupManager simulates Linux `gpasswd -d` failing if asked to
// remove a group the account is no longer a member of.
type strictRemoveGroupManager struct {
	inner       *fakeAccountManager
	removeCalls int
}

func (s *strictRemoveGroupManager) Lookup(ctx context.Context, name string) (accounts.AccountState, error) {
	return s.inner.Lookup(ctx, name)
}

func (s *strictRemoveGroupManager) Create(ctx context.Context, name string, disabledPassword bool, groups []string) error {
	return s.inner.Create(ctx, name, disabledPassword, groups)
}

func (s *strictRemoveGroupManager) EnsureGroups(ctx context.Context, name string, groups []string) error {
	return s.inner.EnsureGroups(ctx, name, groups)
}

func (s *strictRemoveGroupManager) RemoveGroups(ctx context.Context, name string, groups []string) error {
	s.removeCalls++
	st, err := s.inner.Lookup(ctx, name)
	if err != nil {
		return err
	}
	for _, g := range groups {
		if !slices.Contains(st.Groups, g) {
			return fmt.Errorf("gpasswd: user %s is not a member of %s", name, g)
		}
	}
	return s.inner.RemoveGroups(ctx, name, groups)
}

func (s *strictRemoveGroupManager) Delete(ctx context.Context, name string) error {
	return s.inner.Delete(ctx, name)
}

type revertTx struct {
	root           string
	declared       map[string]bool
	backups        map[contract.BackupRef][]byte
	failWriteOnce  bool
	failRemoveOnce bool
	events         []contract.Event
	ranCmds        [][]string
}

var (
	_ contract.Tx           = (*revertTx)(nil)
	_ accounts.BackupReader = (*revertTx)(nil)
)

func (r *revertTx) realPath(path string) string {
	if r.root == "" {
		return path
	}
	return filepath.Join(r.root, path)
}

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
	if err := os.WriteFile(r.realPath(path), data, perm); err != nil {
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
	if err := os.Remove(r.realPath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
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
func (r *revertTx) Run(_ context.Context, cmd contract.Command) (contract.CommandResult, error) {
	r.ranCmds = append(r.ranCmds, slices.Clone(cmd.Argv))
	return contract.CommandResult{ExitCode: 0}, nil
}

func TestTopologiesHandoversAndKeyringWarnings(t *testing.T) {
	t.Parallel()

	// AC-6: Both separate and single topologies are accepted.
	sepCfg, _, err := accounts.ParseConfig(map[contract.ConfigKey]string{
		accounts.ConfigKeyTopology: string(accounts.TopologySeparate),
		accounts.ConfigKeyWorking:  "lab_agent",
		accounts.ConfigKeyAdmin:    "lab_admin",
		accounts.ConfigKeyGroups:   "staff,developers",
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

	// Security: privileged/root-equivalent groups MUST be refused for working account in separate topology.
	for _, privGrp := range []string{"root", "sudo", "wheel", "admin", "docker", "lxd"} {
		if _, _, err := accounts.ParseConfig(map[contract.ConfigKey]string{
			accounts.ConfigKeyTopology: string(accounts.TopologySeparate),
			accounts.ConfigKeyWorking:  "lab_agent",
			accounts.ConfigKeyAdmin:    "lab_admin",
			accounts.ConfigKeyGroups:   "staff," + privGrp,
		}); !errors.Is(err, accounts.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(separate, group=%s) = %v, want ErrInvalidConfig", privGrp, err)
		}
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
	if idxWarn, idxCmd := strings.Index(linuxHandoverPwd, "login keyring"), strings.Index(linuxHandoverPwd, "sudo passwd lab_agent"); idxWarn < 0 || idxCmd < 0 || idxWarn >= idxCmd {
		t.Fatalf("Linux PasswordSetHandover must show keyring warning BEFORE sudo passwd command: %q", linuxHandoverPwd)
	}
	if !strings.Contains(linuxHandoverPwd, "su -P lab_admin -c ") {
		t.Fatalf("Linux PasswordSetHandover missing su -P: %q", linuxHandoverPwd)
	}
	macHandoverPwd := accounts.PasswordSetHandover(accounts.OSMacOS, "lab_admin", "lab_agent")
	wantMacPwdCmd := "sudo dscl . -passwd /Users/" + "lab_agent"
	if idxWarn, idxCmd := strings.Index(macHandoverPwd, "login keychain"), strings.Index(macHandoverPwd, wantMacPwdCmd); idxWarn < 0 || idxCmd < 0 || idxWarn >= idxCmd {
		t.Fatalf("macOS PasswordSetHandover must show keychain warning BEFORE dscl -passwd command: %q", macHandoverPwd)
	}

	// AC-1: Native macOS disabled-password creation wired through default OSHost.CreateAccount,
	// setting disabled password BEFORE UniqueID/PrimaryGroupID/home, and cleaning up on failure.
	var nativeRan [][]string
	nativeMacHost := accounts.NewOSHost(accounts.OSMacOS, accounts.WithMacOSUID(560), accounts.WithCommandRunner(func(_ context.Context, argv []string) error {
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
	idxDisable := strings.Index(joinedMac, "AuthenticationAuthority ;DisabledUser;")
	idxUID := strings.Index(joinedMac, "UniqueID 560")
	if idxDisable < 0 || idxUID < 0 || idxDisable >= idxUID {
		t.Fatalf("macOS dscl must disable password BEFORE setting UniqueID:\n%s", joinedMac)
	}
	if !strings.Contains(joinedMac, "PrimaryGroupID 20") || !strings.Contains(joinedMac, "/usr/sbin/createhomedir -c -u lab_agent") {
		t.Fatalf("macOS account creation missing PrimaryGroupID or createhomedir:\n%s", joinedMac)
	}

	// Partial macOS creation failure MUST run dscl . -delete cleanup!
	var cleanupRan [][]string
	failStep := 0
	failMacHost := accounts.NewOSHost(accounts.OSMacOS, accounts.WithCommandRunner(func(_ context.Context, argv []string) error {
		cleanupRan = append(cleanupRan, slices.Clone(argv))
		failStep++
		if failStep == 4 { // fail on UniqueID after create + disable
			return errors.New("injected dscl failure")
		}
		return nil
	}))
	if err := failMacHost.CreateAccount(context.Background(), "lab_agent", true, nil); err == nil {
		t.Fatal("expected injected macOS CreateAccount failure")
	}
	lastCmd := strings.Join(cleanupRan[len(cleanupRan)-1], " ")
	wantCleanup := "/usr/bin/dscl . -delete /Users/" + "lab_agent"
	if lastCmd != wantCleanup {
		t.Fatalf("expected cleanup dscl -delete after partial macOS failure, last cmd = %q", lastCmd)
	}

	// Native OSHost group & delete commands work without custom AccountManager.
	nativeRan = nil
	if err := nativeMacHost.EnsureGroups(context.Background(), "lab_agent", []string{"staff"}); err != nil {
		t.Fatalf("OSHost.EnsureGroups: %v", err)
	}
	if err := nativeMacHost.RemoveGroups(context.Background(), "lab_agent", []string{"staff"}); err != nil {
		t.Fatalf("OSHost.RemoveGroups: %v", err)
	}
	if err := nativeMacHost.DeleteAccount(context.Background(), "lab_agent"); err != nil {
		t.Fatalf("OSHost.DeleteAccount: %v", err)
	}
	if len(nativeRan) != 3 {
		t.Fatalf("expected 3 native group/delete commands, got %d: %v", len(nativeRan), nativeRan)
	}
	if st, err := nativeMacHost.LookupAccount(context.Background(), "wskit_nonexistent_user_9999"); err != nil || st.Exists {
		t.Fatalf("native LookupAccount(nonexistent) = (%+v, %v), want Exists=false", st, err)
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
		accounts.WithActiveSignInUsers([]string{"lab_admin"}),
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

	// Hard-link file inside homeDir MUST be refused by ArchiveHome (Nlink > 1).
	hlTarget := filepath.Join(realTmp, "outside-secret.txt")
	if err := os.WriteFile(hlTarget, []byte("secret\n"), 0o600); err != nil {
		t.Fatalf("write hl target: %v", err)
	}
	hlPath := filepath.Join(homeDir, "hardlink-out")
	if err := os.Link(hlTarget, hlPath); err != nil {
		t.Fatalf("hardlink inside home: %v", err)
	}
	if _, err := accounts.ArchiveHome(ctx, "lab_agent", homeDir, archivePath); !errors.Is(err, accounts.ErrInvalidConfig) {
		t.Fatalf("ArchiveHome with hardlink = %v, want ErrInvalidConfig", err)
	}
	_ = os.Remove(hlPath)

	// Empty live HomeDir MUST fail closed in VerifyArchive!
	if err := accounts.VerifyArchive(rec, filepath.Join(realTmp, "archives"), "lab_agent", ""); !errors.Is(err, accounts.ErrArchiveRequired) {
		t.Fatalf("VerifyArchive with empty expectedHomeDir = %v, want ErrArchiveRequired", err)
	}

	// Active sign-in / SUDO_USER session MUST protect working account even when manifest.SignInAccount differs.
	activeHost := accounts.NewOSHost(accounts.OSLinux,
		accounts.WithStateDir(realTmp),
		accounts.WithArchiveDir(filepath.Join(realTmp, "archives")),
		accounts.WithAccountManager(mgr),
		accounts.WithActiveSignInUsers([]string{"lab_agent"}),
	)
	if err := accounts.New(activeHost).RemoveAccountSafely(ctx, validManifest, rec); !errors.Is(err, accounts.ErrSignInAccountProtected) {
		t.Fatalf("RemoveAccountSafely when WorkingUser is active SUDO_USER = %v, want ErrSignInAccountProtected", err)
	}

	// AC-2: Writing a file to live home AFTER archiving MUST fail with ErrArchiveRequired!
	afterArchiveFile := filepath.Join(homeDir, "post-archive-edit.txt")
	if err := os.WriteFile(afterArchiveFile, []byte("unsaved work\n"), 0o600); err != nil {
		t.Fatalf("write post-archive file: %v", err)
	}
	if err := u.RemoveAccountSafely(ctx, validManifest, rec); !errors.Is(err, accounts.ErrArchiveRequired) {
		t.Fatalf("RemoveAccountSafely after live home changed = %v, want ErrArchiveRequired", err)
	}
	if len(mgr.deleted) != 0 {
		t.Fatalf("account deleted despite post-archive home modification: %v", mgr.deleted)
	}
	_ = os.Remove(afterArchiveFile)

	// AC-2 + AC-5: Succeeds once verified archive matches live home for eligible non-sign-in account.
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
	fsRoot := filepath.Join(realTmp, "fsroot")
	virtualStateDir := accounts.DefaultStateDir
	realStateDir := filepath.Join(fsRoot, virtualStateDir)
	realManifestPath := filepath.Join(realStateDir, accounts.ManifestFilename)
	virtualManifestPath := filepath.Join(virtualStateDir, accounts.ManifestFilename)
	stateDir := filepath.Join(realTmp, "state")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	archiveDir := filepath.Join(realTmp, "archives")
	agentHome := filepath.Join(realTmp, "home-lab-agent")
	for _, d := range []string{realStateDir, stateDir, journalDir, archiveDir, agentHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(agentHome, "work.txt"), []byte("data\n"), 0o600); err != nil {
		t.Fatalf("write work.txt: %v", err)
	}

	mgr := newFakeAccountManager()
	mgr.onCreateManifest = realManifestPath
	host := &rootedHost{
		OSHost: accounts.NewOSHost(accounts.OSMacOS,
			accounts.WithStateDir(realStateDir),
			accounts.WithArchiveDir(archiveDir),
			accounts.WithAccountManager(mgr),
			accounts.WithActiveSignInUsers([]string{"lab_admin"}),
		),
		root:            fsRoot,
		virtualStateDir: virtualStateDir,
	}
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

	// AC-1 & AC-8: On macOS created working account (disabled password), Apply emits
	// EventOutput stating it cannot sign in with a password (never a passwd handover).
	evTx := &revertTx{root: fsRoot, declared: map[string]bool{virtualManifestPath: true}}
	mgr.failCreate = errors.New("stop after emit")
	if err := u.Apply(ctx, evTx, plan); err == nil {
		t.Fatal("expected injected CreateAccount error")
	}
	sawNote := false
	for _, ev := range evTx.events {
		if ev.Kind == contract.EventOutput && strings.Contains(ev.Text, "cannot sign in with a password") && strings.Contains(ev.Text, "login keychain") {
			sawNote = true
		}
		if ev.Kind == contract.EventHandover && strings.Contains(ev.Text, "passwd") {
			t.Fatalf("macOS disabled-password creation must NOT emit a passwd handover: %+v", ev)
		}
	}
	if !sawNote {
		t.Fatalf("expected EventOutput explaining disabled password + keychain warning, got %+v", evTx.events)
	}
	_ = os.Remove(realManifestPath)

	// Finding #2: macOS UID collision in Plan selects next free UID and changes plan digest.
	uidCollisionHost := accounts.NewOSHost(accounts.OSMacOS,
		accounts.WithStateDir(stateDir),
		accounts.WithArchiveDir(archiveDir),
		accounts.WithAccountManager(mgr),
		accounts.WithMacOSUID(550),
		accounts.WithUIDLookup(func(_ context.Context, uid int) (bool, error) {
			return uid == 550, nil
		}),
	)
	uidFreeHost := accounts.NewOSHost(accounts.OSMacOS,
		accounts.WithStateDir(stateDir),
		accounts.WithArchiveDir(archiveDir),
		accounts.WithAccountManager(mgr),
		accounts.WithMacOSUID(550),
		accounts.WithUIDLookup(func(_ context.Context, _ int) (bool, error) {
			return false, nil
		}),
	)
	plan551, err := accounts.New(uidCollisionHost).Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan(uid 550 taken): %v", err)
	}
	plan550, err := accounts.New(uidFreeHost).Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan(uid 550 free): %v", err)
	}
	if plan551.Digest == plan550.Digest {
		t.Fatalf("expected plan digest to include chosen macOS UID (both %s)", plan551.Digest)
	}
	uidAllTakenHost := accounts.NewOSHost(accounts.OSMacOS,
		accounts.WithStateDir(stateDir),
		accounts.WithArchiveDir(archiveDir),
		accounts.WithAccountManager(mgr),
		accounts.WithMacOSUID(550),
		accounts.WithUIDLookup(func(_ context.Context, _ int) (bool, error) {
			return true, nil
		}),
	)
	planBlockedUID, err := accounts.New(uidAllTakenHost).Plan(ctx, in)
	if err != nil || len(planBlockedUID.BlockedBy) == 0 {
		t.Fatalf("Plan(all UIDs taken) = (%+v, %v), want BlockedBy", planBlockedUID.BlockedBy, err)
	}

	// Nit 2 + Finding #3: Pre-existing account Apply emits NO passwd handover, and
	// interrupted Linux Revert filters out already-removed groups so gpasswd -d
	// is NOT re-run for a non-member on retry!
	existMgr := newFakeAccountManager()
	existMgr.accts["lab_agent"] = accounts.AccountState{Exists: true, Groups: []string{"users"}}
	existHost := accounts.NewOSHost(accounts.OSLinux,
		accounts.WithStateDir(stateDir),
		accounts.WithArchiveDir(archiveDir),
		accounts.WithAccountManager(existMgr),
		accounts.WithActiveSignInUsers([]string{"lab_admin"}),
	)
	existUnit := accounts.New(existHost)
	existPlan, err := existUnit.Plan(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: accounts.OSLinux},
		Config: map[contract.ConfigKey]string{
			accounts.ConfigKeyTopology: string(accounts.TopologySeparate),
			accounts.ConfigKeyWorking:  "lab_agent",
			accounts.ConfigKeyAdmin:    "lab_admin",
			accounts.ConfigKeyGroups:   "staff",
		},
	})
	if err != nil {
		t.Fatalf("existPlan: %v", err)
	}
	existTx := &revertTx{declared: map[string]bool{filepath.Join(stateDir, accounts.ManifestFilename): true}, failRemoveOnce: true}
	if err := existUnit.Apply(ctx, existTx, existPlan); err != nil {
		t.Fatalf("existUnit.Apply: %v", err)
	}
	for _, ev := range existTx.events {
		if ev.Kind == contract.EventHandover && strings.Contains(ev.Text, "passwd") {
			t.Fatalf("pre-existing account Apply must NOT emit passwd handover: %+v", ev)
		}
	}
	existReceipt := contract.Receipt{
		Unit:    contract.UnitAccounts,
		Outcome: contract.OutcomeVerified,
		Changes: []contract.AppliedChange{
			{Change: existPlan.Changes[0]},
		},
	}
	// First Revert removes "staff" then fails removing manifest.
	if err := existUnit.Revert(ctx, existTx, existReceipt); err == nil {
		t.Fatal("expected injected remove interruption on existUnit.Revert")
	}
	// Wrap AccountManager so any second RemoveGroups call on a non-member fails (simulating gpasswd -d).
	strictMgr := &strictRemoveGroupManager{inner: existMgr}
	strictHost := accounts.NewOSHost(accounts.OSLinux,
		accounts.WithStateDir(stateDir),
		accounts.WithArchiveDir(archiveDir),
		accounts.WithAccountManager(strictMgr),
		accounts.WithActiveSignInUsers([]string{"lab_admin"}),
	)
	if err := accounts.New(strictHost).Revert(ctx, existTx, existReceipt); err != nil {
		t.Fatalf("retry Revert after group already removed must skip gpasswd -d and succeed: %v", err)
	}
	if strictMgr.removeCalls != 0 {
		t.Fatalf("expected 0 RemoveGroups calls on retry when group already removed, got %d", strictMgr.removeCalls)
	}

	// AC-8 on Linux: Apply emits EventWarning (login keyring) BEFORE EventHandover (sudo passwd).
	linuxMgr := newFakeAccountManager()
	linuxMgr.failCreate = errors.New("stop after emit")
	linuxHost := accounts.NewOSHost(accounts.OSLinux,
		accounts.WithStateDir(stateDir),
		accounts.WithArchiveDir(archiveDir),
		accounts.WithAccountManager(linuxMgr),
		accounts.WithActiveSignInUsers([]string{"lab_admin"}),
	)
	linuxUnit := accounts.New(linuxHost)
	linuxPlan, err := linuxUnit.Plan(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: accounts.OSLinux},
		Config: map[contract.ConfigKey]string{
			accounts.ConfigKeyTopology: string(accounts.TopologySeparate),
			accounts.ConfigKeyWorking:  "lab_agent",
			accounts.ConfigKeyAdmin:    "lab_admin",
			accounts.ConfigKeyGroups:   "staff",
		},
	})
	if err != nil {
		t.Fatalf("linux Plan: %v", err)
	}
	linuxEvTx := &revertTx{declared: map[string]bool{filepath.Join(stateDir, accounts.ManifestFilename): true}}
	_ = linuxUnit.Apply(ctx, linuxEvTx, linuxPlan)
	warnIdx, handoverIdx := -1, -1
	for i, ev := range linuxEvTx.events {
		if ev.Kind == contract.EventWarning && strings.Contains(ev.Text, "login keyring") {
			warnIdx = i
		}
		if ev.Kind == contract.EventHandover && strings.Contains(ev.Text, "sudo passwd lab_agent") {
			handoverIdx = i
		}
	}
	if warnIdx < 0 || handoverIdx < 0 || warnIdx >= handoverIdx {
		t.Fatalf("expected Linux EventWarning before EventHandover, got %+v", linuxEvTx.events)
	}
	_ = os.Remove(filepath.Join(stateDir, accounts.ManifestFilename))

	// Finding #8: External group change between Plan and Apply MUST return ErrPlanDrifted.
	driftMgr := newFakeAccountManager()
	driftMgr.accts["lab_agent"] = accounts.AccountState{Exists: true, Groups: []string{"users"}}
	driftHost := accounts.NewOSHost(accounts.OSLinux,
		accounts.WithStateDir(stateDir),
		accounts.WithArchiveDir(archiveDir),
		accounts.WithAccountManager(driftMgr),
		accounts.WithActiveSignInUsers([]string{"lab_admin"}),
	)
	driftUnit := accounts.New(driftHost)
	driftPlan, err := driftUnit.Plan(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: accounts.OSLinux},
		Config: map[contract.ConfigKey]string{
			accounts.ConfigKeyTopology: string(accounts.TopologySeparate),
			accounts.ConfigKeyWorking:  "lab_agent",
			accounts.ConfigKeyAdmin:    "lab_admin",
			accounts.ConfigKeyGroups:   "staff",
		},
	})
	if err != nil {
		t.Fatalf("drift Plan: %v", err)
	}
	driftMgr.accts["lab_agent"] = accounts.AccountState{Exists: true, Groups: []string{"users", "staff"}}
	driftTx := &revertTx{declared: map[string]bool{filepath.Join(stateDir, accounts.ManifestFilename): true}}
	if err := driftUnit.Apply(ctx, driftTx, driftPlan); !errors.Is(err, accounts.ErrPlanDrifted) {
		t.Fatalf("Apply after external group grant = %v, want ErrPlanDrifted", err)
	}

	// Finding #7: Native OSHost (no custom AccountManager/CommandRunner) executes via tx.Run
	// and Describe declares OwnedStateKeys.
	descCheck, err := u.Describe(ctx)
	if err != nil || len(descCheck.OwnedStateKeys) == 0 {
		t.Fatalf("Describe OwnedStateKeys = (%v, %v), want non-empty", descCheck.OwnedStateKeys, err)
	}
	txRunHost := accounts.NewOSHost(accounts.OSLinux,
		accounts.WithStateDir(stateDir),
		accounts.WithArchiveDir(archiveDir),
		accounts.WithActiveSignInUsers([]string{"lab_admin"}),
	)
	txRunUnit := accounts.New(txRunHost)
	txRunPlan, err := txRunUnit.Plan(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: accounts.OSLinux},
		Config: map[contract.ConfigKey]string{
			accounts.ConfigKeyTopology: string(accounts.TopologySeparate),
			accounts.ConfigKeyWorking:  "wskit_txrun_nonexistent_9999",
			accounts.ConfigKeyAdmin:    "lab_admin",
			accounts.ConfigKeyGroups:   "staff",
		},
	})
	if err != nil {
		t.Fatalf("txRun Plan: %v", err)
	}
	recTx := &revertTx{declared: map[string]bool{filepath.Join(stateDir, accounts.ManifestFilename): true}}
	if err := txRunUnit.Apply(ctx, recTx, txRunPlan); err != nil {
		t.Fatalf("txRun Apply: %v", err)
	}
	if len(recTx.ranCmds) == 0 || recTx.ranCmds[0][0] != "/usr/sbin/useradd" {
		t.Fatalf("expected native Apply to execute /usr/sbin/useradd via tx.Run, got %v", recTx.ranCmds)
	}
	_ = os.Remove(filepath.Join(stateDir, accounts.ManifestFilename))

	// AC-2/AC-4: When CreateAccount fails inside real engine.Engine.ApplyRoot,
	// accounts-state.json was already written first and is rolled back by the engine.
	table := platformtest.NewProcessTable("boot-epc014-acct")
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(table),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc014-acct"}},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	stagedPlan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("engine.StageRootPlan: %v", err)
	}
	phrase := engine.ApprovalPhrase(stagedPlan.Digest)
	if err := eng.ApplyRoot(ctx, u, stagedPlan, phrase); err == nil {
		t.Fatal("expected engine.ApplyRoot to fail when CreateAccount fails")
	}
	if !mgr.manifestExisted {
		t.Fatal("expected accounts-state.json written BEFORE CreateAccount ran")
	}
	if _, err := os.Stat(realManifestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected real engine to roll back accounts-state.json on CreateAccount failure, got err=%v", err)
	}

	// Now succeed through the real engine and verify full ApplyRoot + Revert!
	mgr.failCreate = nil
	mgr.manifestExisted = false
	if err := eng.ApplyRoot(ctx, u, stagedPlan, phrase); err != nil {
		t.Fatalf("engine.ApplyRoot: %v", err)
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
	if receipt.Changes[0].After != stagedPlan.Changes[0].After {
		t.Fatalf("plan After %q != receipt After %q", stagedPlan.Changes[0].After, receipt.Changes[0].After)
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
	rtx := &revertTx{root: fsRoot, declared: map[string]bool{}, failRemoveOnce: true}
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

	// Receipt with empty After MUST fail closed with ErrPlanDrifted (never skip digest check).
	emptyAfterReceipt := receipt
	emptyAfterReceipt.Changes = slices.Clone(receipt.Changes)
	emptyAfterReceipt.Changes[0].After = ""
	if err := freshUnit.Revert(ctx, rtx, emptyAfterReceipt); !errors.Is(err, accounts.ErrPlanDrifted) {
		t.Fatalf("Revert with empty After digest = %v, want ErrPlanDrifted", err)
	}

	// Archive bound to the applied manifest digest via ArchiveWorkingHome unlocks Revert!
	var appliedM accounts.StateManifest
	rawManifest, err := os.ReadFile(realManifestPath) //nolint:gosec // temp manifest
	if err != nil {
		t.Fatalf("read applied manifest: %v", err)
	}
	if err := json.Unmarshal(rawManifest, &appliedM); err != nil {
		t.Fatalf("unmarshal applied manifest: %v", err)
	}
	if _, err := freshUnit.ArchiveWorkingHome(ctx, appliedM, receipt.Changes[0].After); err != nil {
		t.Fatalf("ArchiveWorkingHome: %v", err)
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
	if _, err := os.Stat(realManifestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected accounts-state.json removed on Revert, got err=%v", err)
	}
	if err := freshUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}

func TestRootApplyRequiresApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	virtualStateDir := accounts.DefaultStateDir
	realStateDir := filepath.Join(fsRoot, virtualStateDir)
	realManifestPath := filepath.Join(realStateDir, accounts.ManifestFilename)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	archiveDir := filepath.Join(realTmp, "archives")
	for _, d := range []string{realStateDir, journalDir, archiveDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	mgr := newFakeAccountManager()
	host := &rootedHost{
		OSHost: accounts.NewOSHost(accounts.OSLinux,
			accounts.WithStateDir(realStateDir),
			accounts.WithArchiveDir(archiveDir),
			accounts.WithAccountManager(mgr),
			accounts.WithActiveSignInUsers([]string{"lab_admin"}),
		),
		root:            fsRoot,
		virtualStateDir: virtualStateDir,
	}
	u := accounts.New(host)
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: accounts.OSLinux},
		Config: map[contract.ConfigKey]string{
			accounts.ConfigKeyTopology: string(accounts.TopologySeparate),
			accounts.ConfigKeyWorking:  "lab_agent",
			accounts.ConfigKeyAdmin:    "lab_admin",
			accounts.ConfigKeyGroups:   "staff",
		},
	}

	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-acct-approval")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-acct-approval"}},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// 1. Direct Apply without root approval must fail with ErrRootApprovalRequired
	// and mutate neither the manifest nor host accounts.
	if err := eng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Fatalf("eng.Apply(root accounts without approval) = %v, want ErrRootApprovalRequired", err)
	}
	if _, err := os.Stat(realManifestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifest created on unapproved Apply: err=%v", err)
	}
	if len(mgr.created) != 0 {
		t.Fatalf("account created on unapproved Apply: %v", mgr.created)
	}

	// 2. ApplyRoot with a wrong approval phrase must fail closed with ExitPersonMustAct.
	if err := eng.ApplyRoot(ctx, u, plan, "wrong-phrase"); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("eng.ApplyRoot(wrong phrase) = %v (exit %d), want ErrRootApprovalRequired (exit %d)", err, engine.ExitCode(err), contract.ExitPersonMustAct)
	}
	if _, err := os.Stat(realManifestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifest created on declined ApplyRoot: err=%v", err)
	}
	if len(mgr.created) != 0 {
		t.Fatalf("account created on declined ApplyRoot: %v", mgr.created)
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
			Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-acct-approval")),
			Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-acct-approval"}},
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
	mgr.accts["lab_agent"] = accounts.AccountState{Exists: true, Groups: []string{"users"}}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootInputsChanged) || !errors.Is(err, accounts.ErrPlanDrifted) {
		t.Fatalf("eng.ApplyRoot(drifted account) = %v, want ErrRootInputsChanged wrapping ErrPlanDrifted", err)
	}
	if _, err := os.Stat(realManifestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifest created on drifted precondition refusal: err=%v", err)
	}
	delete(mgr.accts, "lab_agent")

	// 5. Control: the exact same staged plan succeeds when supplied with the valid
	// approval phrase through ApplyRoot, proving step 1 failed solely because of
	// the root-approval gate.
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("eng.ApplyRoot(valid phrase) = %v, want nil", err)
	}
	if !mgr.created["lab_agent"] {
		t.Fatal("expected lab_agent created after approved ApplyRoot")
	}
}
