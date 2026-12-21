package ssh_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/ssh"
)

var _ engine.RootUnit = (*ssh.Unit)(nil)

const testRootFleetCommit = "test-fleet-commit"

// rootedHost adapts *ssh.OSHost to an engine.Options.Root test root: DropInPath
// returns the virtual target path (e.g. /etc/ssh/sshd_config.d/...) that the
// engine resolves under root, while ReadFile and ValidateSSHDConfig resolve
// virtual paths against root on disk. CheckRevertListenerPreserved delegates
// directly to the embedded OSHost configured with the real on-disk paths.
type rootedHost struct {
	*ssh.OSHost
	root        string
	virtualPath string
}

func (h *rootedHost) DropInPath() string { return h.virtualPath }

func (h *rootedHost) realPath(p string) string {
	if h.root == "" {
		return p
	}
	return filepath.Join(h.root, p)
}

func (h *rootedHost) ReadFile(ctx context.Context, path string) (ssh.FileState, error) {
	return h.OSHost.ReadFile(ctx, h.realPath(path))
}

func (h *rootedHost) ValidateSSHDConfig(ctx context.Context, dropInPath string) error {
	return h.OSHost.ValidateSSHDConfig(ctx, h.realPath(dropInPath))
}

type fakeInspector struct {
	id       platform.ProcessIdentity
	deadPIDs map[int]bool
}

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(_ context.Context, id platform.ProcessIdentity) (bool, error) {
	if f.deadPIDs != nil && f.deadPIDs[id.PID] {
		return false, nil
	}
	return true, nil
}

type fakeDeadMan struct {
	proof         ssh.DeadManArmProof
	bootID        string
	expectedRunID contract.RunID
	recoveryClaim ssh.DeadManRecoveryClaim
	earlierBoot   bool
	consoleOnly   bool
}

func (d *fakeDeadMan) ArmProof(context.Context) (ssh.DeadManArmProof, error) { return d.proof, nil }
func (d *fakeDeadMan) CurrentBootID(context.Context) (string, error)         { return d.bootID, nil }
func (d *fakeDeadMan) ExpectedRunID(context.Context) (contract.RunID, error) {
	if d.expectedRunID != "" {
		return d.expectedRunID, nil
	}
	return d.proof.RunID, nil
}
func (d *fakeDeadMan) RecoveryClaim(_ context.Context, _ contract.RunID) (ssh.DeadManRecoveryClaim, error) {
	return d.recoveryClaim, nil
}
func (d *fakeDeadMan) EarlierBootArmed(context.Context) (bool, error) { return d.earlierBoot, nil }
func (d *fakeDeadMan) ConsoleOnly(context.Context) (bool, error)      { return d.consoleOnly, nil }

type fakeService struct {
	masked          bool
	enabled         bool
	active          bool
	socketMasked    bool
	socketEnabled   bool
	socketActive    bool
	released        int
	restored        int
	reloaded        int
	started         int
	socketRestarts  int
	failReleaseOnce bool
	failReloadOnce  bool
	onRelease       func(context.Context) error
	dropInPath      string
	loadedConfig    []byte
}

func (s *fakeService) Release(ctx context.Context) error {
	s.released++
	s.masked = false
	s.active = true
	if s.onRelease != nil {
		return s.onRelease(ctx)
	}
	if s.failReleaseOnce {
		s.failReleaseOnce = false
		return errors.New("injected release failure after unmask")
	}
	return nil
}

func (s *fakeService) Restore(_ context.Context, snap ssh.ServiceSnapshot) error {
	s.restored++
	s.masked = snap.Masked
	s.enabled = snap.Enabled
	s.socketMasked = snap.SocketMasked
	s.socketEnabled = snap.SocketEnabled
	if snap.Masked {
		s.active = false
		s.socketActive = false
	} else if !snap.WantActiveOnRestore && !snap.SocketWantActive {
		// State 3: stop without starting; preserve recorded enablement.
		s.active = false
		s.socketActive = false
	}
	return nil
}

func (s *fakeService) Reload(context.Context) error {
	if s.failReloadOnce {
		s.failReloadOnce = false
		return errors.New("injected reload failure")
	}
	s.reloaded++
	if s.dropInPath != "" {
		if b, err := os.ReadFile(s.dropInPath); err == nil { //nolint:gosec // temp drop-in
			s.loadedConfig = b
		}
	}
	return nil
}

func (s *fakeService) StartOrReload(ctx context.Context, restartSocket bool) error {
	if restartSocket {
		s.socketRestarts++
		s.socketActive = true
	}
	if !s.active {
		s.started++
		s.active = true
		if s.dropInPath != "" {
			if b, err := os.ReadFile(s.dropInPath); err == nil { //nolint:gosec // temp drop-in
				s.loadedConfig = b
			}
		}
		return nil
	}
	return s.Reload(ctx)
}

func (s *fakeService) Active(context.Context) (bool, error)  { return s.active, nil }
func (s *fakeService) Masked(context.Context) (bool, error)  { return s.masked, nil }
func (s *fakeService) Enabled(context.Context) (bool, error) { return s.enabled, nil }
func (s *fakeService) SocketState(context.Context) (bool, bool, bool, error) {
	return s.socketMasked, s.socketEnabled, s.socketActive, nil
}

type revertTx struct {
	root     string
	declared map[string]bool
	backups  map[contract.BackupRef][]byte
	events   []contract.Event
}

var (
	_ contract.Tx      = (*revertTx)(nil)
	_ ssh.BackupReader = (*revertTx)(nil)
)

type runIDTx struct {
	*revertTx
	runID contract.RunID
}

func (r *runIDTx) RunID() contract.RunID { return r.runID }

var _ ssh.RunIDProvider = (*runIDTx)(nil)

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
	target := path
	if r.root != "" {
		target = filepath.Join(r.root, path)
	}
	if err := os.WriteFile(target, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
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
func (r *revertTx) SetState(ctx context.Context, p contract.StateProvider, k contract.StateKey, want contract.State) error {
	if err := p.Write(ctx, k, want); err != nil {
		return fmt.Errorf("set state %s: %w", k, err)
	}
	return nil
}
func (r *revertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

func goodEffectiveOutput(port int, users []string, listenAddr string) string {
	var b strings.Builder
	p := strconv.Itoa(port)
	b.WriteString("port " + p + "\n")
	if listenAddr != "" {
		b.WriteString("listenaddress " + listenAddr + ":" + p + "\n")
	}
	b.WriteString("permitrootlogin no\n")
	b.WriteString("passwordauthentication no\n")
	b.WriteString("kbdinteractiveauthentication no\n")
	b.WriteString("pubkeyauthentication yes\n")
	b.WriteString("permitemptypasswords no\n")
	b.WriteString("x11forwarding no\n")
	b.WriteString("allowusers " + strings.Join(users, " ") + "\n")
	return b.String()
}

func loadVerifiedReceiptAndBackups(t *testing.T, journalDir string, desc contract.Description) (contract.Receipt, *revertTx) {
	t.Helper()
	receiptEntries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(receiptEntries) == 0 {
		t.Fatalf("expected receipts, got %v err=%v", receiptEntries, err)
	}
	var receipt contract.Receipt
	found := false
	for _, ent := range receiptEntries {
		raw, err := os.ReadFile(filepath.Join(journalDir, "receipts", ent.Name())) //nolint:gosec // temp receipt
		if err != nil {
			t.Fatalf("read receipt: %v", err)
		}
		var cand contract.Receipt
		if err := json.Unmarshal(raw, &cand); err != nil {
			t.Fatalf("unmarshal receipt: %v", err)
		}
		if cand.Outcome == contract.OutcomeVerified {
			receipt = cand
			found = true
			break
		}
	}
	if !found {
		t.Fatal("no verified receipt found")
	}

	backupDir := filepath.Join(journalDir, "backups", string(receipt.RunID))
	rawManifest, err := os.ReadFile(filepath.Join(backupDir, "manifest.json")) //nolint:gosec // temp manifest
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest engine.Manifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	copyByPath := map[string]string{}
	for _, en := range manifest.Entries {
		if en.Kind == engine.KindFile && en.Data != "" {
			copyByPath[en.Path] = en.Data
		}
	}

	rtx := &revertTx{declared: map[string]bool{}, backups: map[contract.BackupRef][]byte{}}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	for _, ch := range receipt.Changes {
		switch ch.Action {
		case contract.ActionReplace:
			b, err := os.ReadFile(filepath.Join(backupDir, copyByPath[ch.Target])) //nolint:gosec // temp backup
			if err != nil {
				t.Fatalf("read backup: %v", err)
			}
			rtx.backups[ch.Backup] = b
		case contract.ActionSet:
			_, fileName, ok := strings.Cut(string(ch.Backup), ":")
			if !ok {
				t.Fatalf("unexpected state backup ref %q", ch.Backup)
			}
			b, err := os.ReadFile(filepath.Join(backupDir, fileName)) //nolint:gosec // temp state snapshot
			if err != nil {
				t.Fatalf("read state snapshot: %v", err)
			}
			rtx.backups[ch.Backup] = b
		}
	}
	return receipt, rtx
}

func TestConfigValidationIPv6ZoneAndMacOSCanonicalPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, bad := range []map[contract.ConfigKey]string{
		{},
		{ssh.ConfigKeyAllowUsers: "root"},
		{ssh.ConfigKeyAllowUsers: "lab_admin", ssh.ConfigKeyPort: "99999"},
		{ssh.ConfigKeyAllowUsers: "lab_admin", ssh.ConfigKeyListenAddress: "not-an-ip"},
		{ssh.ConfigKeyAllowUsers: "lab_admin", ssh.ConfigKeyListenAddress: "2001:db8::1%eth0"},
		{ssh.ConfigKeyAllowUsers: "lab_admin", ssh.ConfigKeyListenAddress: "2001:db8::1%eth0\nPermitRootLogin yes"},
		{ssh.ConfigKeyAllowUsers: "lab_admin", ssh.ConfigKeyListenAddress: "2001:db8::1%eth0\r\nPasswordAuthentication yes"},
		{ssh.ConfigKeyAllowUsers: "lab_admin", ssh.ConfigKeyRemoteAccess: "maybe"},
	} {
		if _, _, err := ssh.ParseConfig(ssh.OSLinux, bad); !errors.Is(err, ssh.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%v) = %v, want ErrInvalidConfig", bad, err)
		}
	}

	// Canonical macOS default path avoids /etc symlink refused by O_NOFOLLOW.
	if got := ssh.NewOSHost(ssh.OSMacOS).DropInPath(); got != ssh.DefaultMacOSDropInPath {
		t.Fatalf("macOS default DropInPath = %q, want %q", got, ssh.DefaultMacOSDropInPath)
	}
	if got := ssh.NewOSHost(ssh.OSLinux).DropInPath(); got != ssh.DefaultDropInPath {
		t.Fatalf("linux default DropInPath = %q, want %q", got, ssh.DefaultDropInPath)
	}

	// Prove through real engine.Engine that a symlinked /etc parent is refused
	// while the canonical /private/etc/... path succeeds.
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	privateDir := filepath.Join(fsRoot, "private", "etc", "ssh", "sshd_config.d")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{privateDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	symlinkEtc := filepath.Join(fsRoot, "etc")
	if err := os.Symlink(filepath.Join(fsRoot, "private", "etc"), symlinkEtc); err != nil {
		t.Fatalf("symlink etc: %v", err)
	}

	dm := &fakeDeadMan{
		proof:       ssh.DeadManArmProof{RunID: "run-mac", BootID: "boot-mac", Acknowledged: true},
		bootID:      "boot-mac",
		consoleOnly: true,
	}
	svc := &fakeService{masked: true}
	svcProv := ssh.NewServiceStateProvider(ssh.OSMacOS, svc)
	in := contract.Inputs{Config: map[contract.ConfigKey]string{
		ssh.ConfigKeyAllowUsers:   "lab_admin",
		ssh.ConfigKeyRemoteAccess: "off",
	}}
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, filepath.Dir(journalDir)),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-mac")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-mac"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderLaunchd: svcProv},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}

	// Symlinked /etc/... path fails inside real engine even with valid root approval.
	symVirtual := "/etc/ssh/sshd_config.d/00-agent-workstation-kit.conf"
	symHost := &rootedHost{
		OSHost: ssh.NewOSHost(ssh.OSMacOS,
			ssh.WithDropInPath(filepath.Join(symlinkEtc, "ssh", "sshd_config.d", "00-agent-workstation-kit.conf")),
			ssh.WithMainConfigPath(""),
			ssh.WithDeadManStatus(dm),
			ssh.WithServiceController(svc),
			ssh.WithServiceStateProvider(svcProv),
			ssh.WithConfigValidator(func(context.Context, string) error { return nil }),
			ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
				return goodEffectiveOutput(22, []string{"lab_admin"}, ""), nil
			}),
		),
		root:        fsRoot,
		virtualPath: symVirtual,
	}
	symUnit := ssh.New(symHost)
	symPlan, err := eng.StageRootPlan(ctx, symUnit, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan(symUnit): %v", err)
	}
	if err := eng.ApplyRoot(ctx, symUnit, symPlan, engine.ApprovalPhrase(symPlan.Digest)); err == nil {
		t.Fatal("expected engine.ApplyRoot to refuse symlinked /etc parent path")
	} else if errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Fatalf("expected symlink refusal, got root approval error: %v", err)
	}

	// Canonical /private/etc/... path succeeds through real engine with root approval.
	canonVirtual := ssh.DefaultMacOSDropInPath
	canonHost := &rootedHost{
		OSHost: ssh.NewOSHost(ssh.OSMacOS,
			ssh.WithDropInPath(filepath.Join(privateDir, "00-agent-workstation-kit.conf")),
			ssh.WithMainConfigPath(""),
			ssh.WithDeadManStatus(dm),
			ssh.WithServiceController(svc),
			ssh.WithServiceStateProvider(svcProv),
			ssh.WithConfigValidator(func(context.Context, string) error { return nil }),
			ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
				return goodEffectiveOutput(22, []string{"lab_admin"}, ""), nil
			}),
		),
		root:        fsRoot,
		virtualPath: canonVirtual,
	}
	canonUnit := ssh.New(canonHost)
	canonPlan, err := eng.StageRootPlan(ctx, canonUnit, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan(canonUnit): %v", err)
	}
	if err := eng.ApplyRoot(ctx, canonUnit, canonPlan, engine.ApprovalPhrase(canonPlan.Digest)); err != nil {
		t.Fatalf("canonUnit ApplyRoot through engine: %v", err)
	}
}

func TestEffectivePolicyAndMatchBlockScan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	sshDir := filepath.Join(realTmp, "ssh")
	dropInDir := filepath.Join(sshDir, "sshd_config.d")
	if err := os.MkdirAll(dropInDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	mainCfg := filepath.Join(sshDir, "sshd_config")
	incCfg := filepath.Join(dropInDir, "99-override.conf")
	if err := os.WriteFile(mainCfg, []byte("Include "+filepath.Join(dropInDir, "*.conf")+"\n"), 0o600); err != nil {
		t.Fatalf("write mainCfg: %v", err)
	}
	if err := os.WriteFile(incCfg, []byte("Match User lab_admin\n  PasswordAuthentication yes\n"), 0o600); err != nil {
		t.Fatalf("write incCfg: %v", err)
	}
	if err := ssh.ScanSSHDMatchBlocks(mainCfg); !errors.Is(err, ssh.ErrPolicyViolation) {
		t.Fatalf("ScanSSHDMatchBlocks(Match override) = %v, want ErrPolicyViolation", err)
	}

	// Quoted Include path with spaces AND optional '=' separator (OpenSSH misc.c)
	// is scanned for Match overrides.
	spacedDir := filepath.Join(sshDir, "extra configs")
	if err := os.MkdirAll(spacedDir, 0o700); err != nil {
		t.Fatalf("mkdir spacedDir: %v", err)
	}
	spacedInc := filepath.Join(spacedDir, "99-match.conf")
	if err := os.WriteFile(spacedInc, []byte("Match User lab_admin\n  PermitRootLogin yes\n"), 0o600); err != nil {
		t.Fatalf("write spacedInc: %v", err)
	}
	for _, includeLine := range []string{
		`Include "` + filepath.Join(spacedDir, "*.conf") + `"`,
		`Include '` + filepath.Join(spacedDir, "*.conf") + `'`,
		`Include ="` + filepath.Join(spacedDir, "*.conf") + `"`,
		`Include="` + filepath.Join(spacedDir, "*.conf") + `"`,
	} {
		spacedMain := filepath.Join(sshDir, "sshd_config_spaced")
		if err := os.WriteFile(spacedMain, []byte(includeLine+"\n"), 0o600); err != nil {
			t.Fatalf("write spacedMain: %v", err)
		}
		if err := ssh.ScanSSHDMatchBlocks(spacedMain); !errors.Is(err, ssh.ErrPolicyViolation) {
			t.Fatalf("ScanSSHDMatchBlocks(%s) = %v, want ErrPolicyViolation", includeLine, err)
		}
	}

	// ScanSSHDMatchBlocks restores caller Match state after Include: an included
	// file with a benign Match block must NOT flag a subsequent global directive.
	benignDir := filepath.Join(sshDir, "benign.d")
	if err := os.MkdirAll(benignDir, 0o700); err != nil {
		t.Fatalf("mkdir benignDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(benignDir, "10-match.conf"), []byte("Match User other\n  MaxSessions 2\n"), 0o600); err != nil {
		t.Fatalf("write benign match: %v", err)
	}
	benignMain := filepath.Join(sshDir, "sshd_config_benign")
	if err := os.WriteFile(benignMain, []byte("Include "+filepath.Join(benignDir, "*.conf")+"\nPermitRootLogin no\n"), 0o600); err != nil {
		t.Fatalf("write benignMain: %v", err)
	}
	if err := ssh.ScanSSHDMatchBlocks(benignMain); err != nil {
		t.Fatalf("ScanSSHDMatchBlocks leaked Match state across Include: %v", err)
	}

	// Effective policy parser rejects PasswordAuthentication yes, missing AllowUsers,
	// AND extra unexpected AllowUsers entries beyond the configured set.
	cfg, _, err := ssh.ParseConfig(ssh.OSLinux, map[contract.ConfigKey]string{
		ssh.ConfigKeyAllowUsers: "lab_admin",
	})
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	weak := strings.Replace(goodEffectiveOutput(22, []string{"lab_admin"}, ""), "passwordauthentication no", "passwordauthentication yes", 1)
	if err := ssh.CheckEffectivePolicy(weak, cfg); !errors.Is(err, ssh.ErrPolicyViolation) {
		t.Fatalf("CheckEffectivePolicy(weak) = %v, want ErrPolicyViolation", err)
	}
	extraUser := goodEffectiveOutput(22, []string{"lab_admin", "intruder"}, "")
	if err := ssh.CheckEffectivePolicy(extraUser, cfg); !errors.Is(err, ssh.ErrPolicyViolation) {
		t.Fatalf("CheckEffectivePolicy(extra user) = %v, want ErrPolicyViolation", err)
	}

	// Apply refuses when Match block weakens policy without releasing SSH.
	dropInPath := filepath.Join(dropInDir, "00-agent-workstation-kit.conf")
	svc := &fakeService{masked: true}
	dm := &fakeDeadMan{
		proof:  ssh.DeadManArmProof{RunID: "run-pol", BootID: "boot-pol", Acknowledged: true},
		bootID: "boot-pol",
	}
	host := ssh.NewOSHost(ssh.OSLinux,
		ssh.WithDropInPath(dropInPath),
		ssh.WithMainConfigPath(mainCfg),
		ssh.WithDeadManStatus(dm),
		ssh.WithServiceController(svc),
		ssh.WithConfigValidator(func(context.Context, string) error { return nil }),
		ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
			return goodEffectiveOutput(22, []string{"lab_admin"}, ""), nil
		}),
	)
	u := ssh.New(host)
	plan, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{ssh.ConfigKeyAllowUsers: "lab_admin"}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := u.Apply(ctx, &runIDTx{revertTx: &revertTx{declared: map[string]bool{dropInPath: true}}, runID: "run-pol"}, plan); !errors.Is(err, ssh.ErrPolicyViolation) {
		t.Fatalf("Apply with Match override = %v, want ErrPolicyViolation", err)
	}
	if svc.released != 0 || svc.reloaded != 0 {
		t.Fatalf("SSH released/reloaded despite Match policy violation: released=%d reloaded=%d", svc.released, svc.reloaded)
	}
}

func TestDeadManRunBootBindingAndRecoveryClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	dropInDir := filepath.Join(realTmp, "sshd_config.d")
	if err := os.MkdirAll(dropInDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	dropInPath := filepath.Join(dropInDir, "00-agent-workstation-kit.conf")
	in := contract.Inputs{Config: map[contract.ConfigKey]string{ssh.ConfigKeyAllowUsers: "lab_admin"}}

	// 1. Unacknowledged arm or wrong-boot arm is refused on Apply and Revert.
	for _, tc := range []struct {
		name string
		dm   *fakeDeadMan
	}{
		{"unacknowledged", &fakeDeadMan{proof: ssh.DeadManArmProof{RunID: "r1", BootID: "b1", Acknowledged: false}, bootID: "b1", expectedRunID: "r1"}},
		{"wrong_boot", &fakeDeadMan{proof: ssh.DeadManArmProof{RunID: "r1", BootID: "old-boot", Acknowledged: true}, bootID: "new-boot", expectedRunID: "r1"}},
		{"another_run_same_boot", &fakeDeadMan{proof: ssh.DeadManArmProof{RunID: "run-other", BootID: "b1", Acknowledged: true}, bootID: "b1", expectedRunID: "run-current"}},
		{"missing_run", &fakeDeadMan{proof: ssh.DeadManArmProof{RunID: "", BootID: "b1", Acknowledged: true}, bootID: "b1", expectedRunID: "r1"}},
		{"earlier_boot_without_claim", &fakeDeadMan{earlierBoot: true, bootID: "b2"}},
	} {
		host := ssh.NewOSHost(ssh.OSLinux,
			ssh.WithDropInPath(dropInPath),
			ssh.WithMainConfigPath(""),
			ssh.WithDeadManStatus(tc.dm),
			ssh.WithServiceController(&fakeService{masked: true}),
			ssh.WithConfigValidator(func(context.Context, string) error { return nil }),
			ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
				return goodEffectiveOutput(22, []string{"lab_admin"}, ""), nil
			}),
		)
		u := ssh.New(host)
		plan, err := u.Plan(ctx, in)
		if err != nil {
			t.Fatalf("%s Plan: %v", tc.name, err)
		}
		if len(plan.BlockedBy) == 0 {
			t.Fatalf("%s expected blocker, got none", tc.name)
		}
		if err := u.Apply(ctx, &runIDTx{revertTx: &revertTx{declared: map[string]bool{dropInPath: true}}, runID: tc.dm.expectedRunID}, plan); !errors.Is(err, ssh.ErrDeadManRequired) {
			t.Fatalf("%s Apply = %v, want ErrDeadManRequired", tc.name, err)
		}
		if err := u.Revert(ctx, &revertTx{declared: map[string]bool{dropInPath: true}}, contract.Receipt{Unit: contract.UnitSSH, RunID: "r-old"}); !errors.Is(err, ssh.ErrDeadManRequired) {
			t.Fatalf("%s Revert = %v, want ErrDeadManRequired", tc.name, err)
		}
	}

	// 1b. Blocking 1: When tx does NOT implement RunIDProvider, Apply MUST fail closed
	// with ErrDeadManRequired even if timer ExpectedRunID matches ArmProof.RunID!
	dmMatch := &fakeDeadMan{
		proof:         ssh.DeadManArmProof{RunID: "run-1", BootID: "b1", Acknowledged: true},
		bootID:        "b1",
		expectedRunID: "run-1",
	}
	svcNoRun := &fakeService{masked: true}
	hostNoRun := ssh.NewOSHost(ssh.OSLinux,
		ssh.WithDropInPath(dropInPath),
		ssh.WithMainConfigPath(""),
		ssh.WithDeadManStatus(dmMatch),
		ssh.WithServiceController(svcNoRun),
		ssh.WithConfigValidator(func(context.Context, string) error { return nil }),
		ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
			return goodEffectiveOutput(22, []string{"lab_admin"}, ""), nil
		}),
	)
	uNoRun := ssh.New(hostNoRun)
	planNoRun, err := uNoRun.Plan(ctx, in)
	if err != nil {
		t.Fatalf("Plan(no-run-tx): %v", err)
	}
	if err := uNoRun.Apply(ctx, &revertTx{declared: map[string]bool{dropInPath: true}}, planNoRun); !errors.Is(err, ssh.ErrDeadManRequired) {
		t.Fatalf("Apply without tx.RunID() = %v, want ErrDeadManRequired", err)
	}
	if svcNoRun.released != 0 || svcNoRun.reloaded != 0 {
		t.Fatalf("service mutated despite missing tx.RunID(): %+v", svcNoRun)
	}

	// 1c. Blocking 2: Engine-level refusal for Rev 6 (c) "another run, same boot"
	// leaves drop-in unchanged, service unchanged, and zero reloads!
	fsRootDM := filepath.Join(realTmp, "fsroot-dm")
	dmVirtualDropIn := ssh.DefaultDropInPath
	dmRealDropIn := filepath.Join(fsRootDM, dmVirtualDropIn)
	journalDir := filepath.Join(realTmp, "journal-dm")
	lockPath := filepath.Join(realTmp, "host-dm.lock")
	for _, d := range []string{filepath.Dir(dmRealDropIn), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	origBytes := []byte("# untouched drop-in\nPort 22\n")
	if err := os.WriteFile(dmRealDropIn, origBytes, 0o600); err != nil {
		t.Fatalf("write orig drop-in: %v", err)
	}
	if err := os.WriteFile(dropInPath, origBytes, 0o600); err != nil {
		t.Fatalf("write orig drop-in (local): %v", err)
	}
	svcEng := &fakeService{masked: false, enabled: true, active: true, dropInPath: dmRealDropIn, loadedConfig: bytes.Clone(origBytes)}
	svcEngProv := ssh.NewServiceStateProvider(ssh.OSLinux, svcEng)
	dmOtherRun := &fakeDeadMan{
		proof:         ssh.DeadManArmProof{RunID: "run-other-same-boot", BootID: "boot-same", Acknowledged: true},
		bootID:        "boot-same",
		expectedRunID: "run-other-same-boot",
	}
	hostEng := &rootedHost{
		OSHost: ssh.NewOSHost(ssh.OSLinux,
			ssh.WithDropInPath(dmRealDropIn),
			ssh.WithMainConfigPath(""),
			ssh.WithDeadManStatus(dmOtherRun),
			ssh.WithServiceController(svcEng),
			ssh.WithServiceStateProvider(svcEngProv),
			ssh.WithConfigValidator(func(context.Context, string) error { return nil }),
			ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
				return goodEffectiveOutput(22, []string{"lab_admin"}, ""), nil
			}),
		),
		root:        fsRootDM,
		virtualPath: dmVirtualDropIn,
	}
	uEng := ssh.New(hostEng)
	engDM, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRootDM,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, filepath.Dir(journalDir)),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-same")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-same"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcEngProv},
		Validators:      []engine.RestoreValidator{ssh.NewRollbackReloadValidator(hostEng)},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine(dm): %v", err)
	}
	planDM, err := engDM.StageRootPlan(ctx, uEng, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("engDM.StageRootPlan: %v", err)
	}
	if err := engDM.ApplyRoot(ctx, uEng, planDM, engine.ApprovalPhrase(planDM.Digest)); !errors.Is(err, ssh.ErrDeadManRequired) {
		t.Fatalf("engDM.ApplyRoot(another run, same boot) = %v, want ErrDeadManRequired", err)
	}
	if gotBytes, _ := os.ReadFile(dmRealDropIn); !bytes.Equal(gotBytes, origBytes) { //nolint:gosec // temp file
		t.Fatalf("drop-in modified on refused ApplyRoot: %q", gotBytes)
	}
	if svcEng.released != 0 || svcEng.reloaded != 0 || svcEng.started != 0 || !svcEng.active || svcEng.masked {
		t.Fatalf("service mutated or reloaded on refused ApplyRoot: %+v", svcEng)
	}

	// 1d. Blocking 3: remote_access=off requires DeadManConsoleOnly() in Plan & Apply!
	inConsole := contract.Inputs{Config: map[contract.ConfigKey]string{
		ssh.ConfigKeyAllowUsers:   "lab_admin",
		ssh.ConfigKeyRemoteAccess: "off",
	}}
	dmNoConsole := &fakeDeadMan{bootID: "b1", consoleOnly: false}
	hostNoConsole := ssh.NewOSHost(ssh.OSLinux,
		ssh.WithDropInPath(dropInPath),
		ssh.WithMainConfigPath(""),
		ssh.WithDeadManStatus(dmNoConsole),
		ssh.WithServiceController(&fakeService{masked: true}),
	)
	uNoConsole := ssh.New(hostNoConsole)
	planNoConsole, err := uNoConsole.Plan(ctx, inConsole)
	if err != nil {
		t.Fatalf("Plan(remote_access=off without consoleOnly): %v", err)
	}
	if len(planNoConsole.BlockedBy) == 0 {
		t.Fatal("expected Plan blocker when remote_access=off without DeadManConsoleOnly()")
	}
	if err := uNoConsole.Apply(ctx, &revertTx{declared: map[string]bool{dropInPath: true}}, planNoConsole); !errors.Is(err, ssh.ErrDeadManRequired) {
		t.Fatalf("Apply(remote_access=off without consoleOnly) = %v, want ErrDeadManRequired", err)
	}

	// 1e. Low-fix 14: pre-apply file mode change triggers ErrPlanDrifted!
	dmConsoleOK := &fakeDeadMan{bootID: "b1", consoleOnly: true}
	hostModeDrift := ssh.NewOSHost(ssh.OSLinux,
		ssh.WithDropInPath(dropInPath),
		ssh.WithMainConfigPath(""),
		ssh.WithDeadManStatus(dmConsoleOK),
		ssh.WithServiceController(&fakeService{masked: true}),
	)
	uModeDrift := ssh.New(hostModeDrift)
	planMode, err := uModeDrift.Plan(ctx, inConsole)
	if err != nil {
		t.Fatalf("Plan(mode-drift): %v", err)
	}
	if err := os.Chmod(dropInPath, 0o644); err != nil { //nolint:gosec // intentional mode drift test
		t.Fatalf("chmod dropInPath: %v", err)
	}
	if err := uModeDrift.Apply(ctx, &revertTx{declared: map[string]bool{dropInPath: true}}, planMode); !errors.Is(err, ssh.ErrPlanDrifted) {
		t.Fatalf("Apply after file mode drift = %v, want ErrPlanDrifted", err)
	}

	// 2. Separate run-bound RecoveryClaim authorises Revert for THAT runID only,
	// while still refusing Apply. Also Low-fix 13: wrong r.Unit is refused.
	dmRecovery := &fakeDeadMan{
		earlierBoot:   true,
		bootID:        "boot-2",
		recoveryClaim: ssh.DeadManRecoveryClaim{RunID: "run-earlier", EarlierBoot: true, Authorized: true},
	}
	recHost := ssh.NewOSHost(ssh.OSMacOS,
		ssh.WithDropInPath(dropInPath),
		ssh.WithMainConfigPath(""),
		ssh.WithDeadManStatus(dmRecovery),
		ssh.WithServiceController(&fakeService{}),
	)
	recUnit := ssh.New(recHost)
	if err := recUnit.Revert(ctx, &revertTx{}, contract.Receipt{Unit: contract.UnitFirewall, RunID: "run-earlier"}); !errors.Is(err, ssh.ErrInvalidConfig) {
		t.Fatalf("Revert(wrong r.Unit) = %v, want ErrInvalidConfig", err)
	}
	if err := recUnit.Revert(ctx, &revertTx{}, contract.Receipt{Unit: contract.UnitSSH, RunID: "run-other"}); !errors.Is(err, ssh.ErrDeadManRequired) {
		t.Fatalf("Revert(wrong RunID for recovery claim) = %v, want ErrDeadManRequired", err)
	}
	if err := recUnit.Revert(ctx, &revertTx{}, contract.Receipt{Unit: contract.UnitSSH, RunID: "run-earlier"}); err != nil {
		t.Fatalf("Revert(matching recovery claim) = %v, want nil", err)
	}
}

func TestApplyRollbackAfterReleaseAndReloadAndInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	virtualDropIn := ssh.DefaultDropInPath
	dropInPath := filepath.Join(fsRoot, virtualDropIn)
	dropInDir := filepath.Dir(dropInPath)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{dropInDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	origDropIn := []byte("# prior sshd drop-in\nPort 22\n")
	if err := os.WriteFile(dropInPath, origDropIn, 0o600); err != nil {
		t.Fatalf("write orig drop-in: %v", err)
	}

	var failValidate atomic.Bool
	failValidate.Store(true)
	dm := &fakeDeadMan{
		proof:       ssh.DeadManArmProof{RunID: "run-ssh-1", BootID: "boot-epc015-ssh", Acknowledged: true},
		bootID:      "boot-epc015-ssh",
		consoleOnly: true,
	}
	svc := &fakeService{masked: true, active: false}
	svcProv := ssh.NewServiceStateProvider(ssh.OSLinux, svc)

	host := &rootedHost{
		OSHost: ssh.NewOSHost(ssh.OSLinux,
			ssh.WithDropInPath(dropInPath),
			ssh.WithMainConfigPath(""),
			ssh.WithDeadManStatus(dm),
			ssh.WithServiceController(svc),
			ssh.WithServiceStateProvider(svcProv),
			ssh.WithConfigValidator(func(context.Context, string) error {
				if failValidate.Load() {
					return errors.New("syntax error on line 1")
				}
				return nil
			}),
			ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
				return goodEffectiveOutput(22, []string{"lab_admin", "lab_agent"}, ""), nil
			}),
		),
		root:        fsRoot,
		virtualPath: virtualDropIn,
	}
	u := ssh.New(host)
	in := contract.Inputs{Config: map[contract.ConfigKey]string{
		ssh.ConfigKeyAllowUsers:   "lab_admin,lab_agent",
		ssh.ConfigKeyRemoteAccess: "off",
	}}

	table := platformtest.NewProcessTable("boot-epc015-ssh")
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, filepath.Dir(journalDir)),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(table),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc015-ssh"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcProv},
		Validators:      []engine.RestoreValidator{ssh.NewRollbackReloadValidator(host)},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}

	// Stage through real eng.StageRootPlan (which replaces Plan.Digest with
	// canonical engine digest and snapshots inputs) followed by real eng.ApplyRoot.
	plan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("engine.StageRootPlan: %v", err)
	}
	phrase := engine.ApprovalPhrase(plan.Digest)

	// 1. Failing sshd -t rolls back drop-in without releasing or reloading SSH.
	if err := eng.ApplyRoot(ctx, u, plan, phrase); !errors.Is(err, ssh.ErrValidationFailed) {
		t.Fatalf("engine.ApplyRoot(bad sshd -t) = %v, want ErrValidationFailed", err)
	}
	if svc.released != 0 || !svc.masked || svc.active {
		t.Fatalf("service mutated on validation failure: %+v", svc)
	}

	// 2. Failing ReleaseSSH rolls back BOTH drop-in AND service mask/running state!
	failValidate.Store(false)
	svc.failReleaseOnce = true
	if err := eng.ApplyRoot(ctx, u, plan, phrase); err == nil {
		t.Fatal("expected ReleaseSSH failure")
	}
	if !svc.masked || svc.active {
		t.Fatalf("service not rolled back after ReleaseSSH failure: %+v", svc)
	}
	if b, _ := os.ReadFile(dropInPath); !bytes.Equal(b, origDropIn) { //nolint:gosec // temp file
		t.Fatalf("drop-in not rolled back after ReleaseSSH failure: %q", b)
	}

	// 3. Failing ReloadSSH AFTER ReleaseSSH succeeded rolls back BOTH drop-in AND service state!
	svc.failReloadOnce = true
	if err := eng.ApplyRoot(ctx, u, plan, phrase); err == nil {
		t.Fatal("expected ReloadSSH failure")
	}
	if !svc.masked || svc.active {
		t.Fatalf("service not rolled back after ReloadSSH failure: %+v", svc)
	}
	if b, _ := os.ReadFile(dropInPath); !bytes.Equal(b, origDropIn) { //nolint:gosec // temp file
		t.Fatalf("drop-in not rolled back after ReloadSSH failure: %q", b)
	}

	// 4. Clean ApplyRoot succeeds, releases & reloads SSH, and Verify passes all 4 checks.
	if err := eng.ApplyRoot(ctx, u, plan, phrase); err != nil {
		t.Fatalf("engine.ApplyRoot valid: %v", err)
	}
	if svc.masked || !svc.active || svc.reloaded != 1 {
		t.Fatalf("unexpected service state after valid ApplyRoot: %+v", svc)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// 5. AC-4 Interrupted Revert AFTER file restore succeeds and BEFORE reload completes!
	desc, _ := u.Describe(ctx)
	receipt, rtx := loadVerifiedReceiptAndBackups(t, journalDir, desc)
	rtx.root = fsRoot
	// Bind arm proof RunID to the receipt's RunID for Revert.
	dm.proof.RunID = receipt.RunID
	dm.expectedRunID = receipt.RunID
	// Simulate SSH originally active (so Revert reloads SSH after restoring drop-in).
	activeSnap, _ := json.Marshal(ssh.ServiceSnapshot{Version: 2, Masked: false, Enabled: true, WantActiveOnRestore: true})
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionSet {
			rtx.backups[ch.Backup] = activeSnap
		}
	}

	svc.failReloadOnce = true
	reloadsBefore := svc.reloaded
	freshUnit := ssh.New(host)
	if err := freshUnit.Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected ReloadSSH interruption after file restore")
	}
	// File bytes are ALREADY restored on disk, while reload has NOT succeeded yet!
	midFile, err := os.ReadFile(dropInPath) //nolint:gosec // temp file
	if err != nil || !bytes.Equal(midFile, origDropIn) {
		t.Fatalf("expected drop-in already restored before reload interruption: err=%v got=%q", err, midFile)
	}
	if svc.reloaded != reloadsBefore {
		t.Fatalf("reload should not have incremented on failed attempt: got %d want %d", svc.reloaded, reloadsBefore)
	}

	// Retry Revert with a fresh Unit: file bytes already match, YET ReloadSSH MUST run!
	resumedUnit := ssh.New(host)
	if err := resumedUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("retry Revert: %v", err)
	}
	if svc.reloaded != reloadsBefore+1 {
		t.Fatalf("retry Revert skipped ReloadSSH when file already matched: reloaded=%d want %d", svc.reloaded, reloadsBefore+1)
	}

	// 6. AC-4 Active SSH + rollback after reload: when SSH was already active and
	// Verify fails after ReloadSSH, engine rollback restores the drop-in AND
	// ServiceStateProvider.Restore reloads sshd so the daemon's loaded config
	// returns to origDropIn!
	svc.masked = false
	svc.active = true
	svc.dropInPath = dropInPath
	svc.loadedConfig = bytes.Clone(origDropIn)
	failValidate.Store(false)
	dm.proof.RunID = "run-verify-fail"
	dm.expectedRunID = "run-verify-fail"
	var failVerifyOnce atomic.Bool
	failVerifyOnce.Store(false)
	hostVerifyFail := &rootedHost{
		OSHost: ssh.NewOSHost(ssh.OSLinux,
			ssh.WithDropInPath(dropInPath),
			ssh.WithMainConfigPath(""),
			ssh.WithDeadManStatus(dm),
			ssh.WithServiceController(svc),
			ssh.WithServiceStateProvider(svcProv),
			ssh.WithConfigValidator(func(context.Context, string) error {
				// Pass during Apply, fail during Verify (2nd call) to trigger engine rollback after Reload!
				if failVerifyOnce.Swap(true) {
					return errors.New("injected verify failure after reload")
				}
				return nil
			}),
			ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
				return goodEffectiveOutput(22, []string{"lab_admin", "lab_agent"}, ""), nil
			}),
		),
		root:        fsRoot,
		virtualPath: virtualDropIn,
	}
	uVerifyFail := ssh.New(hostVerifyFail)
	planVF, err := eng.StageRootPlan(ctx, uVerifyFail, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan(verify-fail): %v", err)
	}
	if err := eng.ApplyRoot(ctx, uVerifyFail, planVF, engine.ApprovalPhrase(planVF.Digest)); err == nil {
		t.Fatal("expected engine.ApplyRoot to fail on post-reload Verify and roll back")
	}
	if b, _ := os.ReadFile(dropInPath); !bytes.Equal(b, origDropIn) { //nolint:gosec // temp file
		t.Fatalf("drop-in not restored on verify-failure rollback: %q", b)
	}
	if !bytes.Equal(svc.loadedConfig, origDropIn) {
		t.Fatalf("sshd daemon did not reload restored config on rollback: loaded=%q want=%q", svc.loadedConfig, origDropIn)
	}
}

func TestRevertRefusesSeveringProvenMeshVPNListener(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	virtualDropIn := ssh.DefaultDropInPath
	dropInPath := filepath.Join(fsRoot, virtualDropIn)
	dropInDir := filepath.Dir(dropInPath)
	sshDir := filepath.Dir(dropInDir)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{dropInDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	mainCfg := filepath.Join(sshDir, "sshd_config")
	includeLine := "Include " + filepath.Join(dropInDir, "*.conf") + "\n"
	if err := os.WriteFile(mainCfg, []byte(includeLine+"Port 2222\nListenAddress 127.0.0.1\n"), 0o600); err != nil {
		t.Fatalf("write mainCfg: %v", err)
	}

	dm := &fakeDeadMan{
		proof:       ssh.DeadManArmProof{RunID: "run-mesh", BootID: "boot-mesh", Acknowledged: true},
		bootID:      "boot-mesh",
		consoleOnly: true,
	}
	svc := &fakeService{masked: false, active: true}
	svcProv := ssh.NewServiceStateProvider(ssh.OSLinux, svc)

	// Exercise the DEFAULT CheckRevertListenerPreserved path (no custom revertChecker)
	// against mainCfg + dropInPath for BOTH removal and replacement!
	host := &rootedHost{
		OSHost: ssh.NewOSHost(ssh.OSLinux,
			ssh.WithDropInPath(dropInPath),
			ssh.WithMainConfigPath(mainCfg),
			ssh.WithDeadManStatus(dm),
			ssh.WithServiceController(svc),
			ssh.WithServiceStateProvider(svcProv),
			ssh.WithMeshVPNProof(ssh.MeshVPNListenerProof{
				Proven:            true,
				Address:           "198.51.100.10",
				Port:              2222,
				Account:           "lab_admin",
				ClientAddr:        "198.51.100.50",
				RequirePubkey:     true,
				KeyAlgorithm:      "ssh-ed25519",
				CompletedMethods:  []string{"publickey"},
				AuthorizedKeyFile: ".ssh/authorized_keys",
			}),
			ssh.WithGroupLookup(func(context.Context, string) ([]string, error) {
				return []string{"lab_admin", "wheel"}, nil
			}),
			ssh.WithConfigValidator(func(context.Context, string) error { return nil }),
			ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
				return goodEffectiveOutput(2222, []string{"lab_admin"}, "198.51.100.10"), nil
			}),
		),
		root:        fsRoot,
		virtualPath: virtualDropIn,
	}
	u := ssh.New(host)
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, filepath.Dir(journalDir)),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-mesh")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-mesh"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcProv},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		ssh.ConfigKeyAllowUsers:    "lab_admin",
		ssh.ConfigKeyPort:          "2222",
		ssh.ConfigKeyListenAddress: "198.51.100.10",
		ssh.ConfigKeyRemoteAccess:  "off",
	}}, testRootFleetCommit)
	if err != nil {
		t.Fatalf("engine.StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("engine.ApplyRoot: %v", err)
	}

	desc, _ := u.Describe(ctx)
	receipt, rtx := loadVerifiedReceiptAndBackups(t, journalDir, desc)
	rtx.root = fsRoot
	dm.consoleOnly = false
	dm.proof.RunID = receipt.RunID
	dm.expectedRunID = receipt.RunID

	// 1. Restoring an inactive/masked service snapshot under a proven mesh-VPN
	// listener MUST fail closed BEFORE mutating drop-in or service!
	inactiveSnap, _ := json.Marshal(ssh.ServiceSnapshot{Version: 2, Masked: true, WantActiveOnRestore: false})
	savedSnaps := map[contract.BackupRef][]byte{}
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionSet {
			savedSnaps[ch.Backup] = rtx.backups[ch.Backup]
			rtx.backups[ch.Backup] = inactiveSnap
		}
	}
	if err := u.Revert(ctx, rtx, receipt); !errors.Is(err, ssh.ErrMeshListenerSevered) {
		t.Fatalf("Revert restoring inactive service under mesh proof = %v, want ErrMeshListenerSevered", err)
	}
	if _, err := os.Stat(dropInPath); err != nil {
		t.Fatalf("drop-in was deleted despite inactive-service mesh guard: %v", err)
	}
	if svc.masked || !svc.active {
		t.Fatalf("service was stopped/masked despite mesh guard: %+v", svc)
	}
	for k, v := range savedSnaps {
		rtx.backups[k] = v
	}

	// 2. Removal default path: mainCfg only listens on 127.0.0.1 -> MUST refuse BEFORE deleting drop-in!
	if err := u.Revert(ctx, rtx, receipt); !errors.Is(err, ssh.ErrMeshListenerSevered) {
		t.Fatalf("Revert(removal) severing mesh listener = %v, want ErrMeshListenerSevered", err)
	}
	if _, err := os.Stat(dropInPath); err != nil {
		t.Fatalf("drop-in was deleted despite ErrMeshListenerSevered: %v", err)
	}

	// 3. Removal default path: mainCfg listens on 0.0.0.0:2222 -> Revert succeeds and removes drop-in!
	if err := os.WriteFile(mainCfg, []byte(includeLine+"Port 2222\nListenAddress 0.0.0.0\n"), 0o600); err != nil {
		t.Fatalf("update mainCfg: %v", err)
	}
	if err := u.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("Revert(removal) preserving mesh listener: %v", err)
	}
	if _, err := os.Stat(dropInPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected drop-in removed after safe Revert, got err=%v", err)
	}

	// 4. Replacement default path: dropInPath currently holds applied config on disk;
	// mainCfg sets Port 2222, so candidate mainCfg + prior drop-in preserves 198.51.100.10:2222
	// while a loopback-only prior drop-in is refused!
	if err := os.WriteFile(mainCfg, []byte(includeLine+"Port 2222\n"), 0o600); err != nil {
		t.Fatalf("write mainCfg for replacement: %v", err)
	}
	if err := os.WriteFile(dropInPath, []byte("ListenAddress 198.51.100.10\n"), 0o600); err != nil {
		t.Fatalf("write applied drop-in for replacement: %v", err)
	}
	fullProofV4 := ssh.MeshVPNListenerProof{
		Proven:            true,
		Address:           "198.51.100.10",
		Port:              2222,
		Account:           "lab_admin",
		ClientAddr:        "198.51.100.50",
		RequirePubkey:     true,
		KeyAlgorithm:      "ssh-ed25519",
		CompletedMethods:  []string{"publickey"},
		AuthorizedKeyFile: ".ssh/authorized_keys",
	}
	fullProofV6 := fullProofV4
	fullProofV6.Address = "2001:db8::1"
	priorLoopback := []byte("ListenAddress 127.0.0.1\n")
	if err := host.CheckRevertListenerPreserved(ctx, fullProofV4, priorLoopback); !errors.Is(err, ssh.ErrMeshListenerSevered) {
		t.Fatalf("CheckRevertListenerPreserved(replacement loopback) = %v, want ErrMeshListenerSevered", err)
	}
	priorMesh := []byte("ListenAddress 198.51.100.10\n")
	if err := host.CheckRevertListenerPreserved(ctx, fullProofV4, priorMesh); err != nil {
		t.Fatalf("CheckRevertListenerPreserved(replacement main+dropin) = %v, want nil", err)
	}

	// 5. AddressFamily inet must reject a proven IPv6 mesh listener even when
	// ListenAddress is unset, and AddressFamily inet6 must reject IPv4.
	if err := os.WriteFile(mainCfg, []byte(includeLine+"AddressFamily inet\nPort 2222\n"), 0o600); err != nil {
		t.Fatalf("write mainCfg AddressFamily inet: %v", err)
	}
	if err := host.CheckRevertListenerPreserved(ctx, fullProofV6, nil); !errors.Is(err, ssh.ErrMeshListenerSevered) {
		t.Fatalf("AddressFamily inet with IPv6 mesh proof = %v, want ErrMeshListenerSevered", err)
	}
	if err := host.CheckRevertListenerPreserved(ctx, fullProofV4, nil); err != nil {
		t.Fatalf("AddressFamily inet with IPv4 mesh proof = %v, want nil", err)
	}

	// 6. Symlinked Include path (macOS /etc/ssh -> /private/etc/ssh) must match
	// canonical dropInPath so the drop-in is excluded on removal instead of
	// falsely passing via the still-on-disk applied drop-in!
	privDir := filepath.Join(realTmp, "private", "etc", "ssh", "sshd_config.d")
	if err := os.MkdirAll(privDir, 0o700); err != nil {
		t.Fatalf("mkdir privDir: %v", err)
	}
	symEtc := filepath.Join(realTmp, "symetc")
	if err := os.Symlink(filepath.Join(realTmp, "private", "etc"), symEtc); err != nil {
		t.Fatalf("symlink symEtc: %v", err)
	}
	canonDropIn := filepath.Join(privDir, "00-agent-workstation-kit.conf")
	if err := os.WriteFile(canonDropIn, []byte("Port 2222\nListenAddress 198.51.100.10\n"), 0o600); err != nil {
		t.Fatalf("write canonDropIn: %v", err)
	}
	symMainCfg := filepath.Join(realTmp, "private", "etc", "ssh", "sshd_config")
	symInclude := "Include " + filepath.Join(symEtc, "ssh", "sshd_config.d", "*.conf") + "\n"
	if err := os.WriteFile(symMainCfg, []byte(symInclude+"Port 2222\nListenAddress 127.0.0.1\n"), 0o600); err != nil {
		t.Fatalf("write symMainCfg: %v", err)
	}
	macMeshHost := ssh.NewOSHost(ssh.OSMacOS,
		ssh.WithDropInPath(canonDropIn),
		ssh.WithMainConfigPath(symMainCfg),
		ssh.WithGroupLookup(func(context.Context, string) ([]string, error) {
			return []string{"lab_admin", "wheel"}, nil
		}),
	)
	if err := macMeshHost.CheckRevertListenerPreserved(ctx, fullProofV4, nil); !errors.Is(err, ssh.ErrMeshListenerSevered) {
		t.Fatalf("symlinked Include vs canonical dropInPath removal = %v, want ErrMeshListenerSevered", err)
	}

	// 7. An earlier included file ending inside a Match block must NOT leak
	// insideMatch into subsequent included files or the caller (OpenSSH restores
	// caller Match state after Include); replacement drop-in setting loopback-only
	// ListenAddress must still be evaluated and refused with ErrMeshListenerSevered!
	earlierMatchDropIn := filepath.Join(privDir, "10-match.conf")
	if err := os.WriteFile(earlierMatchDropIn, []byte("Match User other\n  X11Forwarding no\n"), 0o600); err != nil {
		t.Fatalf("write earlierMatchDropIn: %v", err)
	}
	if err := os.WriteFile(symMainCfg, []byte(symInclude+"Port 2222\n"), 0o600); err != nil {
		t.Fatalf("write symMainCfg for match-scope test: %v", err)
	}
	if err := macMeshHost.CheckRevertListenerPreserved(ctx, fullProofV4, []byte("ListenAddress 127.0.0.1\n")); !errors.Is(err, ssh.ErrMeshListenerSevered) {
		t.Fatalf("replacement after earlier included Match block = %v, want ErrMeshListenerSevered", err)
	}
}

func TestOpenSSHConfigParserWholeClass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hasRealSSHD := false
	if st, err := os.Stat("/usr/sbin/sshd"); err == nil && !st.IsDir() {
		hasRealSSHD = true
	}

	type testCase struct {
		name              string
		mainContent       func(dir, dropInDir, symDropInDir string) string
		extraFiles        map[string]string // relative to dropInDir
		appliedDropIn     string
		postRevertDropIn  []byte // nil => removal
		proof             ssh.MeshVPNListenerProof
		wantSevered       bool
		crossCheckRealSSH bool // true when Include paths are absolute so /usr/sbin/sshd -G can read temp dir
	}

	cases := []testCase{
		{
			name: "nested_include_inside_match_invalid_listenaddress_rejected_by_sshd_G",
			mainContent: func(_, dropInDir, _ string) string {
				return "Port 2222\n" +
					"Match User other\n" +
					"  Include " + filepath.Join(dropInDir, "10-nested.conf") + "\n" +
					"  X11Forwarding no\n"
			},
			extraFiles: map[string]string{
				"10-nested.conf": "ListenAddress 198.51.100.10\n",
			},
			appliedDropIn:     "ListenAddress 198.51.100.10\n",
			postRevertDropIn:  nil,
			proof:             ssh.MeshVPNListenerProof{Proven: true, Address: "198.51.100.10", Port: 2222},
			wantSevered:       true, // native sshd -G rejects invalid ListenAddress inside Match include
			crossCheckRealSSH: false,
		},
		{
			name: "proven_account_dropped_from_allowusers_refused",
			mainContent: func(_, dropInDir, _ string) string {
				return "Include " + filepath.Join(dropInDir, "*.conf") + "\nPort 2222\nAllowUsers other_user\n"
			},
			extraFiles:        map[string]string{},
			appliedDropIn:     "AllowUsers lab_admin\n",
			postRevertDropIn:  nil,
			proof:             ssh.MeshVPNListenerProof{Proven: true, Address: "198.51.100.10", Port: 2222, Account: "lab_admin", RequirePubkey: true},
			wantSevered:       true, // post-revert AllowUsers drops proven account lab_admin
			crossCheckRealSSH: false,
		},
		{
			name: "proven_pubkey_disabled_refused",
			mainContent: func(_, dropInDir, _ string) string {
				return "Include " + filepath.Join(dropInDir, "*.conf") + "\nPort 2222\nPubkeyAuthentication no\nAllowUsers lab_admin\n"
			},
			extraFiles:        map[string]string{},
			appliedDropIn:     "PubkeyAuthentication yes\n",
			postRevertDropIn:  nil,
			proof:             ssh.MeshVPNListenerProof{Proven: true, Address: "198.51.100.10", Port: 2222, Account: "lab_admin", RequirePubkey: true},
			wantSevered:       true, // post-revert disables PubkeyAuthentication for proven account
			crossCheckRealSSH: false,
		},
		{
			name: "match_after_include_does_not_affect_earlier_global_and_included_match_does_not_leak",
			mainContent: func(_, dropInDir, _ string) string {
				return "Include " + filepath.Join(dropInDir, "*.conf") + "\n" +
					"Port 2222\n" +
					"ListenAddress 127.0.0.1\n" +
					"Match User other\n" +
					"  X11Forwarding no\n"
			},
			extraFiles: map[string]string{
				"10-match.conf": "Match User someone\n  X11Forwarding no\n",
			},
			appliedDropIn:     "ListenAddress 198.51.100.10\n",
			postRevertDropIn:  nil,
			proof:             ssh.MeshVPNListenerProof{Proven: true, Address: "198.51.100.10", Port: 2222},
			wantSevered:       true, // caller ListenAddress 127.0.0.1 is global -> severs 198.51.100.10
			crossCheckRealSSH: true,
		},
		{
			name: "relative_glob_include_path",
			mainContent: func(_, _, _ string) string {
				return "Include sshd_config.d/*.conf\nPort 2222\n"
			},
			extraFiles: map[string]string{
				"20-loopback.conf": "ListenAddress 127.0.0.1\n",
			},
			appliedDropIn:     "ListenAddress 198.51.100.10\n",
			postRevertDropIn:  nil,
			proof:             ssh.MeshVPNListenerProof{Proven: true, Address: "198.51.100.10", Port: 2222},
			wantSevered:       true,
			crossCheckRealSSH: false, // sshd -G resolves relative Include against /etc/ssh
		},
		{
			name: "include_equals_quoted_path_with_spaces",
			mainContent: func(dir, _, _ string) string {
				return `Include ="` + filepath.Join(dir, "extra configs", "*.conf") + `"` + "\nPort 2222\n"
			},
			extraFiles:        map[string]string{},
			appliedDropIn:     "ListenAddress 198.51.100.10\n",
			postRevertDropIn:  nil,
			proof:             ssh.MeshVPNListenerProof{Proven: true, Address: "198.51.100.10", Port: 2222},
			wantSevered:       true, // extra configs/10-lo.conf sets ListenAddress 127.0.0.1
			crossCheckRealSSH: true,
		},
		{
			name: "addressfamily_first_value_wins_inet_rejects_ipv6",
			mainContent: func(_, dropInDir, _ string) string {
				return "AddressFamily inet\n" +
					"AddressFamily inet6\n" +
					"Include " + filepath.Join(dropInDir, "*.conf") + "\n" +
					"Port 2222\n"
			},
			extraFiles:        map[string]string{},
			appliedDropIn:     "ListenAddress 2001:db8::1\n",
			postRevertDropIn:  nil,
			proof:             ssh.MeshVPNListenerProof{Proven: true, Address: "2001:db8::1", Port: 2222},
			wantSevered:       true, // first-value-wins AddressFamily inet rejects IPv6
			crossCheckRealSSH: true,
		},
		{
			name: "addressfamily_inet6_allows_ipv6_and_rejects_ipv4",
			mainContent: func(_, dropInDir, _ string) string {
				return "AddressFamily inet6\n" +
					"Include " + filepath.Join(dropInDir, "*.conf") + "\n" +
					"Port 2222\n"
			},
			extraFiles:        map[string]string{},
			appliedDropIn:     "ListenAddress 198.51.100.10\n",
			postRevertDropIn:  nil,
			proof:             ssh.MeshVPNListenerProof{Proven: true, Address: "198.51.100.10", Port: 2222},
			wantSevered:       true, // AddressFamily inet6 rejects IPv4
			crossCheckRealSSH: true,
		},
		{
			name: "symlink_canonicalisation_excludes_dropin_on_removal",
			mainContent: func(_, _, symDropInDir string) string {
				return "Include " + filepath.Join(symDropInDir, "*.conf") + "\nPort 2222\nListenAddress 127.0.0.1\n"
			},
			extraFiles:        map[string]string{},
			appliedDropIn:     "ListenAddress 198.51.100.10\n",
			postRevertDropIn:  nil,
			proof:             ssh.MeshVPNListenerProof{Proven: true, Address: "198.51.100.10", Port: 2222},
			wantSevered:       true,
			crossCheckRealSSH: true,
		},
		{
			name: "replacement_dropin_preserves_mesh_listener_with_main_port",
			mainContent: func(_, dropInDir, _ string) string {
				return "Include " + filepath.Join(dropInDir, "*.conf") + "\nPort 2222\n"
			},
			extraFiles:        map[string]string{},
			appliedDropIn:     "ListenAddress 127.0.0.1\n",
			postRevertDropIn:  []byte("ListenAddress 198.51.100.10\n"),
			proof:             ssh.MeshVPNListenerProof{Proven: true, Address: "198.51.100.10", Port: 2222},
			wantSevered:       false,
			crossCheckRealSSH: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			realTmp, err := filepath.EvalSymlinks(tmp)
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			sshDir := filepath.Join(realTmp, "private", "etc", "ssh")
			dropInDir := filepath.Join(sshDir, "sshd_config.d")
			spacedDir := filepath.Join(sshDir, "extra configs")
			for _, d := range []string{dropInDir, spacedDir} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatalf("mkdir %s: %v", d, err)
				}
			}
			if err := os.WriteFile(filepath.Join(spacedDir, "10-lo.conf"), []byte("ListenAddress 127.0.0.1\n"), 0o600); err != nil {
				t.Fatalf("write spaced conf: %v", err)
			}
			symEtc := filepath.Join(realTmp, "etc")
			if err := os.Symlink(filepath.Join(realTmp, "private", "etc"), symEtc); err != nil {
				t.Fatalf("symlink etc: %v", err)
			}
			symDropInDir := filepath.Join(symEtc, "ssh", "sshd_config.d")

			for name, body := range tc.extraFiles {
				if err := os.WriteFile(filepath.Join(dropInDir, name), []byte(body), 0o600); err != nil {
					t.Fatalf("write extra %s: %v", name, err)
				}
			}
			dropInPath := filepath.Join(dropInDir, "00-agent-workstation-kit.conf")
			if err := os.WriteFile(dropInPath, []byte(tc.appliedDropIn), 0o600); err != nil {
				t.Fatalf("write applied drop-in: %v", err)
			}
			mainCfg := filepath.Join(sshDir, "sshd_config")
			if err := os.WriteFile(mainCfg, []byte(tc.mainContent(sshDir, dropInDir, symDropInDir)), 0o600); err != nil {
				t.Fatalf("write mainCfg: %v", err)
			}

			if tc.proof.Account == "" {
				tc.proof.Account = "lab_admin"
			}
			if tc.proof.ClientAddr == "" {
				tc.proof.ClientAddr = "198.51.100.50"
			}
			if tc.proof.RequirePubkey {
				if tc.proof.KeyAlgorithm == "" {
					tc.proof.KeyAlgorithm = "ssh-ed25519"
				}
				if len(tc.proof.CompletedMethods) == 0 {
					tc.proof.CompletedMethods = []string{"publickey"}
				}
				if tc.proof.AuthorizedKeyFile == "" {
					tc.proof.AuthorizedKeyFile = ".ssh/authorized_keys"
				}
			}

			host := ssh.NewOSHost(ssh.OSMacOS,
				ssh.WithDropInPath(dropInPath),
				ssh.WithMainConfigPath(mainCfg),
				ssh.WithGroupLookup(func(context.Context, string) ([]string, error) {
					return []string{"lab_admin", "wheel"}, nil
				}),
			)
			gotErr := host.CheckRevertListenerPreserved(ctx, tc.proof, tc.postRevertDropIn)
			if tc.wantSevered && !errors.Is(gotErr, ssh.ErrMeshListenerSevered) {
				t.Fatalf("CheckRevertListenerPreserved = %v, want ErrMeshListenerSevered", gotErr)
			}
			if !tc.wantSevered && gotErr != nil {
				t.Fatalf("CheckRevertListenerPreserved = %v, want nil", gotErr)
			}

			// Cross-check against real /usr/sbin/sshd -G on this host after applying
			// the candidate drop-in mutation in the temp dir.
			if hasRealSSHD && tc.crossCheckRealSSH {
				if tc.postRevertDropIn == nil {
					_ = os.Remove(dropInPath)
				} else if err := os.WriteFile(dropInPath, tc.postRevertDropIn, 0o600); err != nil {
					t.Fatalf("stage candidate drop-in for sshd -G: %v", err)
				}
				out, err := exec.CommandContext(ctx, "/usr/sbin/sshd", "-G", "-f", mainCfg).CombinedOutput() //nolint:gosec // temp sshd_config cross-check against fixed /usr/sbin/sshd
				if err != nil {
					t.Fatalf("real /usr/sbin/sshd -G -f %s failed: %v\n%s", mainCfg, err, out)
				}
				realErr := ssh.CheckEffectiveListener(string(out), tc.proof.Address, tc.proof.Port)
				if tc.wantSevered && realErr == nil {
					t.Fatalf("parser/sshd -G mismatch: parser refused, real sshd -G allowed:\n%s", out)
				}
				if !tc.wantSevered && realErr != nil {
					t.Fatalf("parser/sshd -G mismatch: parser allowed, real sshd -G refused (%v):\n%s", realErr, out)
				}
			}
		})
	}
}

func TestRev6NativeMatchAndLockoutAcceptance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if st, err := os.Stat("/usr/sbin/sshd"); err != nil || st.IsDir() {
		t.Skip("/usr/sbin/sshd not available on host")
	}

	baseProof := func() ssh.MeshVPNListenerProof {
		return ssh.MeshVPNListenerProof{
			Proven:            true,
			Address:           "198.51.100.10",
			Port:              2222,
			Account:           "lab_admin",
			ClientAddr:        "198.51.100.50",
			RequirePubkey:     true,
			KeyAlgorithm:      "ssh-ed25519",
			CompletedMethods:  []string{"publickey"},
			AuthorizedKeyFile: ".ssh/authorized_keys",
			LiveUsePAM:        "no",
		}
	}

	type nativeCase struct {
		name          string
		mainCfg       string
		proofMod      func(*ssh.MeshVPNListenerProof)
		groups        []string
		wantSubstr    string // expected substring in native sshd -T -C output
		wantErrSubstr string // expected substring in ErrMeshListenerSevered error
		wantAllowed   bool
	}

	const certEd25519 = "ssh-ed25519-cert-v01" + "@" + "openssh.com"
	cases := []nativeCase{
		{
			name:          "match_user_disables_pubkey",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nMatch User lab_admin\n  PubkeyAuthentication no\n",
			wantSubstr:    "pubkeyauthentication no",
			wantErrSubstr: "pubkeyauthentication",
		},
		{
			name:          "match_address_restricts_allowusers",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nMatch Address 198.51.100.50\n  AllowUsers other_user\n",
			wantSubstr:    "allowusers other_user",
			wantErrSubstr: "allowusers",
		},
		{
			name:          "match_host_numeric_ip_with_usedns_no",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nMatch Host 198.51.100.50\n  DenyUsers lab_admin\n",
			wantSubstr:    "denyusers lab_admin",
			wantErrSubstr: "denyusers",
		},
		{
			name:          "match_localaddress_denies_user",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nMatch LocalAddress 198.51.100.10\n  DenyUsers lab_admin\n",
			wantSubstr:    "denyusers lab_admin",
			wantErrSubstr: "denyusers",
		},
		{
			name:          "match_localport_disables_pubkey",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nMatch LocalPort 2222\n  PubkeyAuthentication no\n",
			wantSubstr:    "pubkeyauthentication no",
			wantErrSubstr: "pubkeyauthentication",
		},
		{
			name:          "usedns_yes_refused",
			mainCfg:       "UseDNS yes\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\n",
			wantSubstr:    "usedns yes",
			wantErrSubstr: "usedns",
		},
		{
			name:          "wrong_port_listener_refused",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 22\nListenAddress 198.51.100.10\n",
			wantSubstr:    "port 22",
			wantErrSubstr: "198.51.100.10:2222",
		},
		{
			name:          "denyusers_wildcard_host_cidr",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nDenyUsers lab_*@198.51.100.0/24\n",
			wantSubstr:    "denyusers lab_*@198.51.100.0/24",
			wantErrSubstr: "denyusers",
		},
		{
			name:          "allowusers_negated_host_refused",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nAllowUsers lab_admin@!198.51.100.0/24\n",
			wantSubstr:    "allowusers lab_admin@!198.51.100.0/24",
			wantErrSubstr: "allowusers",
		},
		{
			name:          "denygroups_matches_live_primary_or_supp_group",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nDenyGroups locked_grp\n",
			groups:        []string{"lab_admin", "locked_grp"},
			wantSubstr:    "denygroups locked_grp",
			wantErrSubstr: "denygroups",
		},
		{
			name:          "allowgroups_misses_live_groups",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nAllowGroups ops_only\n",
			groups:        []string{"lab_admin", "wheel"},
			wantSubstr:    "allowgroups ops_only",
			wantErrSubstr: "allowgroups",
		},
		{
			name:          "authmethods_repeated_publickey_multiset_fails_single",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nAuthenticationMethods publickey,publickey\n",
			wantSubstr:    "authenticationmethods publickey,publickey",
			wantErrSubstr: "authenticationmethods",
		},
		{
			name:        "authmethods_repeated_publickey_multiset_passes_double",
			mainCfg:     "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nAuthenticationMethods publickey,publickey\n",
			proofMod:    func(p *ssh.MeshVPNListenerProof) { p.CompletedMethods = []string{"publickey", "publickey"} },
			wantSubstr:  "authenticationmethods publickey,publickey",
			wantAllowed: true,
		},
		{
			name:          "authmethods_kbdint_missing_from_completed_refused",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nKbdInteractiveAuthentication yes\nAuthenticationMethods publickey,keyboard-interactive\n",
			wantSubstr:    "authenticationmethods publickey,keyboard-interactive",
			wantErrSubstr: "authenticationmethods",
		},
		{
			name:          "authorizedkeysfile_none_refused",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nAuthorizedKeysFile none\n",
			wantSubstr:    "usedns no",
			wantErrSubstr: "authorizedkeysfile",
		},
		{
			name:          "authorizedkeysfile_mismatch_refused",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nAuthorizedKeysFile .ssh/other_keys\n",
			wantSubstr:    "authorizedkeysfile .ssh/other_keys",
			wantErrSubstr: "authorizedkeysfile",
		},
		{
			name:          "usepam_mismatch_refused",
			mainCfg:       "UseDNS no\nUsePAM yes\nPort 2222\nListenAddress 198.51.100.10\n",
			wantSubstr:    "usepam yes",
			wantErrSubstr: "usepam",
		},
		{
			name:          "empty_key_algorithm_refused",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\n",
			proofMod:      func(p *ssh.MeshVPNListenerProof) { p.KeyAlgorithm = "" },
			wantSubstr:    "usedns no",
			wantErrSubstr: "key algorithm",
		},
		{
			name:          "empty_authorized_key_file_refused",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\n",
			proofMod:      func(p *ssh.MeshVPNListenerProof) { p.AuthorizedKeyFile = "" },
			wantSubstr:    "usedns no",
			wantErrSubstr: "authorized_keys",
		},
		{
			name:        "cert_key_algorithm_accepted",
			mainCfg:     "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nPubkeyAcceptedAlgorithms ssh-ed25519," + certEd25519 + "\n",
			proofMod:    func(p *ssh.MeshVPNListenerProof) { p.KeyAlgorithm = certEd25519 },
			wantSubstr:  "pubkeyacceptedalgorithms",
			wantAllowed: true,
		},
		{
			name:          "cert_key_algorithm_excluded_refused",
			mainCfg:       "UseDNS no\nUsePAM no\nPort 2222\nListenAddress 198.51.100.10\nPubkeyAcceptedAlgorithms ssh-ed25519\n",
			proofMod:      func(p *ssh.MeshVPNListenerProof) { p.KeyAlgorithm = certEd25519 },
			wantSubstr:    "pubkeyacceptedalgorithms ssh-ed25519",
			wantErrSubstr: "pubkeyacceptedalgorithms",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			realTmp, err := filepath.EvalSymlinks(tmp)
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			dropInDir := filepath.Join(realTmp, "sshd_config.d")
			if err := os.MkdirAll(dropInDir, 0o700); err != nil {
				t.Fatalf("mkdir dropInDir: %v", err)
			}
			dropInPath := filepath.Join(dropInDir, "00-agent-workstation-kit.conf")
			if err := os.WriteFile(dropInPath, []byte("ListenAddress 198.51.100.10\n"), 0o600); err != nil {
				t.Fatalf("write dropIn: %v", err)
			}
			mainCfg := filepath.Join(realTmp, "sshd_config")
			if err := os.WriteFile(mainCfg, []byte("Include "+filepath.Join(dropInDir, "*.conf")+"\n"+tc.mainCfg), 0o600); err != nil {
				t.Fatalf("write mainCfg: %v", err)
			}

			proof := baseProof()
			if tc.proofMod != nil {
				tc.proofMod(&proof)
			}
			groups := tc.groups
			if groups == nil {
				groups = []string{"lab_admin", "wheel"}
			}

			// First assert native sshd -T -C exited 0 and resolved the exact directive
			// so host-key/staging errors cannot masquerade as policy refusal!
			raw, err := ssh.EvaluateCandidateSSHDConfig(ctx, mainCfg, dropInPath, nil, proof)
			if err != nil {
				t.Fatalf("native EvaluateCandidateSSHDConfig failed unexpectedly: %v", err)
			}
			if tc.wantSubstr != "" && !strings.Contains(strings.ToLower(raw), tc.wantSubstr) {
				t.Fatalf("native sshd -T -C output missing %q:\n%s", tc.wantSubstr, raw)
			}

			host := ssh.NewOSHost(ssh.OSLinux,
				ssh.WithDropInPath(dropInPath),
				ssh.WithMainConfigPath(mainCfg),
				ssh.WithGroupLookup(func(context.Context, string) ([]string, error) {
					return groups, nil
				}),
			)
			gotErr := host.CheckRevertListenerPreserved(ctx, proof, nil)
			if tc.wantAllowed {
				if gotErr != nil {
					t.Fatalf("CheckRevertListenerPreserved = %v, want nil", gotErr)
				}
				return
			}
			if !errors.Is(gotErr, ssh.ErrMeshListenerSevered) {
				t.Fatalf("CheckRevertListenerPreserved = %v, want ErrMeshListenerSevered", gotErr)
			}
			if tc.wantErrSubstr != "" && !strings.Contains(strings.ToLower(gotErr.Error()), tc.wantErrSubstr) {
				t.Fatalf("error %q missing expected reason %q", gotErr.Error(), tc.wantErrSubstr)
			}
		})
	}
}

func TestRev6AccessListInvalidCIDRAndLiteralBangInUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	proof := ssh.MeshVPNListenerProof{
		Proven:            true,
		Address:           "198.51.100.10",
		Port:              2222,
		Account:           "lab_admin",
		HomeDir:           "/srv/homes/lab_admin",
		ClientAddr:        "198.51.100.50",
		RequirePubkey:     true,
		KeyAlgorithm:      "ssh-ed25519",
		CompletedMethods:  []string{"publickey"},
		AuthorizedKeyFile: ".ssh/authorized_keys",
	}

	// Build note (d): invalid CIDR in host part of access list must fail closed.
	rawBadCIDR := "usedns no\npubkeyauthentication yes\npubkeyacceptedalgorithms ssh-ed25519\nauthorizedkeysfile .ssh/authorized_keys\nallowusers lab_admin@198.51.100.0/99\n"
	if err := ssh.CheckEffectiveAccountAndAuth(rawBadCIDR, proof, []string{"lab_admin"}); err == nil {
		t.Fatal("expected invalid CIDR in allowusers host part to fail closed")
	}

	// OpenSSH auth.c/groupaccess.c: '!' in user or group pattern is literal, NOT negation.
	rawBangUser := "usedns no\npubkeyauthentication yes\npubkeyacceptedalgorithms ssh-ed25519\nauthorizedkeysfile .ssh/authorized_keys\nallowusers !other_user\n"
	if err := ssh.CheckEffectiveAccountAndAuth(rawBangUser, proof, []string{"lab_admin"}); err == nil {
		t.Fatal("expected literal '!other_user' in allowusers NOT to match lab_admin")
	}

	// KbdInteractiveAuthentication no + AuthenticationMethods publickey,keyboard-interactive must refuse
	// even if proof.CompletedMethods contains both.
	proofBoth := proof
	proofBoth.CompletedMethods = []string{"publickey", "keyboard-interactive"}
	rawKbdDisabled := "usedns no\npubkeyauthentication yes\npubkeyacceptedalgorithms ssh-ed25519\nkbdinteractiveauthentication no\nauthorizedkeysfile .ssh/authorized_keys\nauthenticationmethods publickey,keyboard-interactive\n"
	if err := ssh.CheckEffectiveAccountAndAuth(rawKbdDisabled, proofBoth, []string{"lab_admin"}); err == nil {
		t.Fatal("expected disabled keyboard-interactive in authenticationmethods to fail closed")
	}

	// Low-fix 11: missing pubkeyacceptedalgorithms line fails closed.
	rawNoAlgs := "usedns no\npubkeyauthentication yes\nauthorizedkeysfile .ssh/authorized_keys\n"
	if err := ssh.CheckEffectiveAccountAndAuth(rawNoAlgs, proof, []string{"lab_admin"}); err == nil {
		t.Fatal("expected missing pubkeyacceptedalgorithms to fail closed")
	}

	// Blocking 4: CompletedMethods containing "publickey" requires pubkey/KeyAlgorithm/AuthorizedKeysFile
	// checks even when RequirePubkey is false.
	proofImplicitPubkey := ssh.MeshVPNListenerProof{
		Proven:           true,
		Address:          "198.51.100.10",
		Port:             2222,
		Account:          "lab_admin",
		HomeDir:          "/srv/homes/lab_admin",
		ClientAddr:       "198.51.100.50",
		RequirePubkey:    false,
		CompletedMethods: []string{"publickey"},
	}
	rawOK := "usedns no\npubkeyauthentication yes\npubkeyacceptedalgorithms ssh-ed25519\nauthorizedkeysfile .ssh/authorized_keys\n"
	if err := ssh.CheckEffectiveAccountAndAuth(rawOK, proofImplicitPubkey, []string{"lab_admin"}); err == nil {
		t.Fatal("expected CompletedMethods=[publickey] with RequirePubkey=false and missing KeyAlgorithm/AuthorizedKeyFile to fail closed")
	}

	// Should-fix 5: AuthorizedKeysFile expands %h, %u, and home-relative paths.
	rawPathH := "usedns no\npubkeyauthentication yes\npubkeyacceptedalgorithms ssh-ed25519\nauthorizedkeysfile %h/.ssh/authorized_keys\n"
	if err := ssh.CheckEffectiveAccountAndAuth(rawPathH, proof, []string{"lab_admin"}); err != nil {
		t.Fatalf("expected %%h/.ssh/authorized_keys to match relative .ssh/authorized_keys: %v", err)
	}
	proofAbs := proof
	proofAbs.AuthorizedKeyFile = "/etc/ssh/authorized_keys/lab_admin"
	rawPathU := "usedns no\npubkeyauthentication yes\npubkeyacceptedalgorithms ssh-ed25519\nauthorizedkeysfile /etc/ssh/authorized_keys/%u\n"
	if err := ssh.CheckEffectiveAccountAndAuth(rawPathU, proofAbs, []string{"lab_admin"}); err != nil {
		t.Fatalf("expected /etc/ssh/authorized_keys/%%u to match /etc/ssh/authorized_keys/lab_admin: %v", err)
	}

	// Low-fix 10: EvaluateCandidateSSHDConfig rejects commas/whitespace in Account and invalid Address before -C.
	badAcct := proof
	badAcct.Account = "lab_admin,host=evil"
	if _, err := ssh.EvaluateCandidateSSHDConfig(ctx, "/tmp/nonexistent", "/tmp/dropin", nil, badAcct); err == nil {
		t.Fatal("expected comma in proof.Account to be rejected")
	}
	badAddr := proof
	badAddr.Address = "198.51.100.10,user=root"
	if _, err := ssh.EvaluateCandidateSSHDConfig(ctx, "/tmp/nonexistent", "/tmp/dropin", nil, badAddr); err == nil {
		t.Fatal("expected invalid proof.Address to be rejected")
	}
}

func TestRev6PlatformListeners(t *testing.T) {
	t.Parallel()
	candidateRaw := "port 2222\nlistenaddress 198.51.100.10\n"

	// Ubuntu 24.04 ssh.socket override missing mesh listener -> refused.
	if err := ssh.CheckPlatformListener(ssh.OSLinux, ssh.PlatformListener{
		SocketActivated:         true,
		SocketOverrideListeners: []string{"127.0.0.1:2222"},
	}, candidateRaw, "198.51.100.10", 2222); err == nil {
		t.Fatal("expected Ubuntu ssh.socket loopback override to fail")
	}
	// Ubuntu 24.04 ssh.socket override covering mesh listener -> allowed.
	if err := ssh.CheckPlatformListener(ssh.OSLinux, ssh.PlatformListener{
		SocketActivated:         true,
		SocketOverrideListeners: []string{"0.0.0.0:2222"},
	}, "port 22\nlistenaddress 127.0.0.1\n", "198.51.100.10", 2222); err != nil {
		t.Fatalf("expected Ubuntu ssh.socket wildcard override to pass: %v", err)
	}
	// Should-fix 6: bare port ListenStream=22 (systemd) and SockServiceName=ssh (macOS launchd).
	if err := ssh.CheckPlatformListener(ssh.OSLinux, ssh.PlatformListener{
		SocketActivated:         true,
		SocketOverrideListeners: []string{"22"},
	}, "port 2222\nlistenaddress 127.0.0.1\n", "198.51.100.10", 22); err != nil {
		t.Fatalf("expected bare ListenStream=22 to pass for port 22: %v", err)
	}
	if err := ssh.CheckPlatformListener(ssh.OSMacOS, ssh.PlatformListener{
		MacOSLaunchdListeners: []string{"ssh"},
	}, "port 2222\nlistenaddress 127.0.0.1\n", "198.51.100.10", 22); err != nil {
		t.Fatalf("expected macOS SockServiceName=ssh to pass for port 22: %v", err)
	}
	if err := ssh.CheckPlatformListener(ssh.OSMacOS, ssh.PlatformListener{
		MacOSLaunchdListeners: []string{"ssh"},
	}, candidateRaw, "198.51.100.10", 2222); err == nil {
		t.Fatal("expected macOS SockServiceName=ssh to fail for port 2222")
	}
	// Ubuntu 24.04 sshd-socket-generator (no override) -> evaluates candidate sshd -T.
	if err := ssh.CheckPlatformListener(ssh.OSLinux, ssh.PlatformListener{
		SocketActivated: true,
	}, candidateRaw, "198.51.100.10", 2222); err != nil {
		t.Fatalf("expected sshd-socket-generator candidate to pass: %v", err)
	}
	// macOS launchd ssh.plist mismatch -> refused.
	if err := ssh.CheckPlatformListener(ssh.OSMacOS, ssh.PlatformListener{
		MacOSLaunchdListeners: []string{"127.0.0.1:22"},
	}, candidateRaw, "198.51.100.10", 2222); err == nil {
		t.Fatal("expected macOS launchd loopback listener to fail")
	}
	// macOS launchd ssh.plist wildcard matching port -> allowed.
	if err := ssh.CheckPlatformListener(ssh.OSMacOS, ssh.PlatformListener{
		MacOSLaunchdListeners: []string{"*:2222"},
	}, "port 22\nlistenaddress 127.0.0.1\n", "198.51.100.10", 2222); err != nil {
		t.Fatalf("expected macOS launchd wildcard listener to pass: %v", err)
	}
}

func TestRev6ServiceStateThreeStatesAndResume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Should-fix 9: State 2 stopped-daemon Resume through REAL eng.Resume!
	// Interrupt Apply via cancelled context during Release (leaving daemon stopped
	// and an unfinished intent record), then call eng2.Resume(RestoreOnly: true):
	// backup.go:675 re-snapshots WantActiveOnRestore == true byte-for-byte,
	// restoreOne restores dropInPath, and RollbackReloadValidator starts sshd!
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	virtualDropIn := ssh.DefaultDropInPath
	dropInPath := filepath.Join(fsRoot, virtualDropIn)
	dropInDir := filepath.Dir(dropInPath)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{dropInDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	origDropIn := []byte("# pre-crash sshd drop-in\nPort 22\n")
	if err := os.WriteFile(dropInPath, origDropIn, 0o600); err != nil {
		t.Fatalf("write dropIn: %v", err)
	}

	applyCtx, cancelApply := context.WithCancel(ctx)
	svc := &fakeService{masked: false, enabled: true, active: true, dropInPath: dropInPath}
	svc.onRelease = func(rctx context.Context) error {
		// Simulate crash during Release: daemon stops and caller context cancels
		// past engine Grace so Apply exits ErrCancelled leaving an unfinished intent.
		svc.active = false
		cancelApply()
		<-rctx.Done()
		return rctx.Err()
	}
	svcProv := ssh.NewServiceStateProvider(ssh.OSLinux, svc)
	dm := &fakeDeadMan{bootID: "boot-resume", consoleOnly: true}
	host := &rootedHost{
		OSHost: ssh.NewOSHost(ssh.OSLinux,
			ssh.WithDropInPath(dropInPath),
			ssh.WithMainConfigPath(""),
			ssh.WithDeadManStatus(dm),
			ssh.WithServiceController(svc),
			ssh.WithServiceStateProvider(svcProv),
			ssh.WithConfigValidator(func(context.Context, string) error { return nil }),
			ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
				return goodEffectiveOutput(22, []string{"lab_admin"}, ""), nil
			}),
		),
		root:        fsRoot,
		virtualPath: virtualDropIn,
	}
	u := ssh.New(host)
	deadPID := 999991
	eng1, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, filepath.Dir(journalDir)),
		Scope:           contract.ScopeRoot,
		Grace:           15 * time.Millisecond,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-resume")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: deadPID, BootID: "boot-resume"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcProv},
		Validators:      []engine.RestoreValidator{ssh.NewRollbackReloadValidator(host)},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine(1): %v", err)
	}
	plan, err := eng1.StageRootPlan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		ssh.ConfigKeyAllowUsers:   "lab_admin",
		ssh.ConfigKeyRemoteAccess: "off",
	}}, testRootFleetCommit)
	if err != nil {
		t.Fatalf("eng1.StageRootPlan: %v", err)
	}
	if err := eng1.ApplyRoot(applyCtx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrCancelled) {
		t.Fatalf("eng1.ApplyRoot(cancelled) = %v, want engine.ErrCancelled", err)
	}
	if svc.active {
		t.Fatal("expected daemon stopped after simulated crash before Resume")
	}

	// Second engine instance recovers the unfinished intent via real eng.Resume!
	eng2, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, filepath.Dir(journalDir)),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-resume")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-resume"}, deadPIDs: map[int]bool{deadPID: true}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcProv},
		Validators:      []engine.RestoreValidator{ssh.NewRollbackReloadValidator(host)},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine(2): %v", err)
	}
	res, err := eng2.Resume(ctx, nil, engine.ResumeOptions{RestoreOnly: true})
	if err != nil {
		t.Fatalf("eng2.Resume: %v", err)
	}
	if res.Action != engine.ResumeRestored {
		t.Fatalf("eng2.Resume Action = %q, want %q", res.Action, engine.ResumeRestored)
	}
	if gotBytes, _ := os.ReadFile(dropInPath); !bytes.Equal(gotBytes, origDropIn) { //nolint:gosec // temp file
		t.Fatalf("drop-in not restored by eng.Resume: got %q want %q", gotBytes, origDropIn)
	}
	if !svc.active || svc.started != 1 || !bytes.Equal(svc.loadedConfig, origDropIn) {
		t.Fatalf("expected eng.Resume validator to start stopped daemon with restored config: active=%v started=%d loaded=%q",
			svc.active, svc.started, svc.loadedConfig)
	}

	// Unrelated unit rollback: pending flags are now cleared, so Validate is a no-op!
	val := ssh.NewRollbackReloadValidator(host)
	if err := val.Validate(ctx); err != nil {
		t.Fatalf("unrelated RollbackReloadValidator.Validate: %v", err)
	}
	if svc.started != 1 || svc.reloaded != 0 {
		t.Fatalf("unrelated rollback mutated daemon: started=%d reloaded=%d", svc.started, svc.reloaded)
	}

	// 2. State 3 (!Masked && !WantActiveOnRestore && Enabled: true):
	// rollback stops daemon, preserves Enabled=true, and validator is a no-op!
	svc3 := &fakeService{masked: false, enabled: true, active: false}
	svcProv3 := ssh.NewServiceStateProvider(ssh.OSLinux, svc3)
	snap3, err := svcProv3.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot State 3: %v", err)
	}
	// Simulate Apply having started the daemon and changed enablement.
	svc3.active = true
	svc3.enabled = false
	if err := svcProv3.Restore(ctx, snap3); err != nil {
		t.Fatalf("Restore State 3: %v", err)
	}
	if svc3.active || svc3.masked || !svc3.enabled {
		t.Fatalf("State 3 restore mismatch: active=%v masked=%v enabled=%v (want false, false, true)",
			svc3.active, svc3.masked, svc3.enabled)
	}
	host3 := ssh.NewOSHost(ssh.OSLinux,
		ssh.WithDropInPath(dropInPath),
		ssh.WithServiceController(svc3),
		ssh.WithServiceStateProvider(svcProv3),
		ssh.WithConfigValidator(func(context.Context, string) error { return nil }),
	)
	val3 := ssh.NewRollbackReloadValidator(host3)
	if err := val3.Validate(ctx); err != nil {
		t.Fatalf("State 3 RollbackReloadValidator.Validate: %v", err)
	}
	if svc3.active || svc3.started != 0 || svc3.reloaded != 0 {
		t.Fatalf("State 3 validator must be no-op: active=%v started=%d reloaded=%d", svc3.active, svc3.started, svc3.reloaded)
	}
}

func TestRootSSHRequiresApprovalAndRejectsUnapprovedApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	virtualDropIn := ssh.DefaultDropInPath
	realDropIn := filepath.Join(fsRoot, virtualDropIn)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Dir(realDropIn), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	origDropIn := []byte("# prior sshd drop-in\nPort 22\n")
	if err := os.WriteFile(realDropIn, origDropIn, 0o600); err != nil {
		t.Fatalf("write orig drop-in: %v", err)
	}

	dm := &fakeDeadMan{bootID: "boot-approval-gate", consoleOnly: true}
	svc := &fakeService{masked: true, active: false, dropInPath: realDropIn}
	svcProv := ssh.NewServiceStateProvider(ssh.OSLinux, svc)
	host := &rootedHost{
		OSHost: ssh.NewOSHost(ssh.OSLinux,
			ssh.WithDropInPath(realDropIn),
			ssh.WithMainConfigPath(""),
			ssh.WithDeadManStatus(dm),
			ssh.WithServiceController(svc),
			ssh.WithServiceStateProvider(svcProv),
			ssh.WithConfigValidator(func(context.Context, string) error { return nil }),
			ssh.WithEffectivePolicyRunner(func(context.Context, string, string) (string, error) {
				return goodEffectiveOutput(22, []string{"lab_admin"}, ""), nil
			}),
		),
		root:        fsRoot,
		virtualPath: virtualDropIn,
	}
	u := ssh.New(host)
	in := contract.Inputs{Config: map[contract.ConfigKey]string{
		ssh.ConfigKeyAllowUsers:   "lab_admin",
		ssh.ConfigKeyRemoteAccess: "off",
	}}

	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, filepath.Dir(journalDir)),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-approval-gate")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-approval-gate"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcProv},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, in, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// 1. Direct Apply without root approval must fail with ErrRootApprovalRequired
	// and mutate neither the drop-in nor the SSH service.
	if err := eng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Fatalf("eng.Apply(root ssh without approval) = %v, want ErrRootApprovalRequired", err)
	}
	if got, _ := os.ReadFile(realDropIn); !bytes.Equal(got, origDropIn) { //nolint:gosec // temp file
		t.Fatalf("drop-in modified on unapproved Apply: %q", got)
	}
	if svc.released != 0 || svc.reloaded != 0 || !svc.masked || svc.active {
		t.Fatalf("service mutated on unapproved Apply: %+v", svc)
	}

	// 2. ApplyRoot with a wrong approval phrase must fail closed with ExitPersonMustAct.
	if err := eng.ApplyRoot(ctx, u, plan, "wrong-phrase"); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("eng.ApplyRoot(wrong phrase) = %v (exit %d), want ErrRootApprovalRequired (exit %d)", err, engine.ExitCode(err), contract.ExitPersonMustAct)
	}
	if got, _ := os.ReadFile(realDropIn); !bytes.Equal(got, origDropIn) { //nolint:gosec // temp file
		t.Fatalf("drop-in modified on declined ApplyRoot: %q", got)
	}
	if svc.released != 0 || svc.reloaded != 0 || !svc.masked || svc.active {
		t.Fatalf("service mutated on declined ApplyRoot: %+v", svc)
	}

	// 3. Real non-root engine (os.Geteuid() != 0) refuses StageRootPlan, Apply, and ApplyRoot.
	if os.Geteuid() != 0 {
		nonRootJournal := filepath.Join(realTmp, "journal-nonroot")
		if err := os.MkdirAll(nonRootJournal, 0o700); err != nil {
			t.Fatalf("mkdir nonRootJournal: %v", err)
		}
		nonRootEng, err := engine.New(engine.Options{
			JournalDir:  nonRootJournal,
			HostLock:    filepath.Join(realTmp, "host-nonroot.lock"),
			Root:        fsRoot,
			Scope:       contract.ScopeRoot,
			Containment: platformtest.NewContainment(platformtest.NewProcessTable("boot-approval-gate")),
			Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-approval-gate"}},
			Providers:   map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcProv},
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
	driftedDropIn := []byte("# drifted after staging\nPort 2222\n")
	if err := os.WriteFile(realDropIn, driftedDropIn, 0o600); err != nil {
		t.Fatalf("write drifted drop-in: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootInputsChanged) || !errors.Is(err, ssh.ErrPlanDrifted) {
		t.Fatalf("eng.ApplyRoot(drifted target) = %v, want ErrRootInputsChanged wrapping ErrPlanDrifted", err)
	}
	if svc.released != 0 || svc.reloaded != 0 || !svc.masked || svc.active {
		t.Fatalf("service mutated on drifted precondition refusal: %+v", svc)
	}
	if err := os.WriteFile(realDropIn, origDropIn, 0o600); err != nil {
		t.Fatalf("restore orig drop-in: %v", err)
	}

	// 5. Control: the exact same staged plan succeeds when supplied with the valid
	// approval phrase through ApplyRoot, proving step 1 failed solely because of
	// the root-approval gate.
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("eng.ApplyRoot(valid phrase) = %v, want nil", err)
	}
	if svc.masked || !svc.active || svc.reloaded != 1 {
		t.Fatalf("unexpected service state after approved ApplyRoot: %+v", svc)
	}
}
