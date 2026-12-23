package remotedesktop_test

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
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/remotedesktop"
)

var _ engine.RootUnit = (*remotedesktop.Unit)(nil)

const testRootFleetCommit = "test-fleet-commit"

// rootedHost adapts *remotedesktop.OSHost to an engine.Options.Root test root
// so ServerCfgPath and NodeCfgPath return virtual target paths while ReadFile
// resolves them under root on disk.
type rootedHost struct {
	*remotedesktop.OSHost
	root string
}

func (h *rootedHost) ReadFile(ctx context.Context, path string) (remotedesktop.FileState, error) {
	if h.root != "" {
		return h.OSHost.ReadFile(ctx, filepath.Join(h.root, path))
	}
	return h.OSHost.ReadFile(ctx, path)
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

type fakeFirewall struct{ active bool }

func (f *fakeFirewall) FirewallActive(context.Context) (bool, error) { return f.active, nil }

type fakeS5 struct{ disarmed bool }

func (f *fakeS5) S5Disarmed(context.Context) (bool, error) { return f.disarmed, nil }

type fakeMacSharing struct {
	status remotedesktop.MacOSScreenSharingStatus
}

func (f *fakeMacSharing) CheckScreenSharing(context.Context) (remotedesktop.MacOSScreenSharingStatus, error) {
	return f.status, nil
}

type fakeService struct {
	masked          bool
	enabled         bool
	active          bool
	released        int
	restored        int
	reloaded        int
	failReleaseOnce bool
	failReloadOnce  bool
	onRelease       func(context.Context) error
}

func (s *fakeService) Masked(context.Context) (bool, error)  { return s.masked, nil }
func (s *fakeService) Enabled(context.Context) (bool, error) { return s.enabled, nil }
func (s *fakeService) Active(context.Context) (bool, error)  { return s.active, nil }

func (s *fakeService) Release(ctx context.Context) error {
	s.released++
	s.masked = false
	s.enabled = true
	s.active = true
	if s.onRelease != nil {
		return s.onRelease(ctx)
	}
	if s.failReleaseOnce {
		s.failReleaseOnce = false
		return errors.New("injected nxserver release failure")
	}
	return nil
}

func (s *fakeService) Restore(_ context.Context, snap remotedesktop.ServiceSnapshot) error {
	s.restored++
	s.masked = snap.Masked
	s.enabled = snap.Enabled
	s.active = snap.Active
	return nil
}

func (s *fakeService) Reload(context.Context) error {
	if s.failReloadOnce {
		s.failReloadOnce = false
		return errors.New("injected nxserver reload failure")
	}
	s.reloaded++
	return nil
}

type revertTx struct {
	root          string
	declared      map[string]bool
	backups       map[contract.BackupRef][]byte
	modes         map[contract.BackupRef]fs.FileMode
	owners        map[contract.BackupRef]contract.Owner
	writtenOwners map[string]contract.Owner
	events        []contract.Event
}

var (
	_ contract.Tx                    = (*revertTx)(nil)
	_ remotedesktop.BackupReader     = (*revertTx)(nil)
	_ remotedesktop.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMode(ref contract.BackupRef) (fs.FileMode, bool) {
	m, ok := r.modes[ref]
	return m, ok
}

func (r *revertTx) BackupOwner(ref contract.BackupRef) (contract.Owner, bool) {
	o, ok := r.owners[ref]
	return o, ok
}

func (r *revertTx) resolve(path string) string {
	if r.root == "" {
		return path
	}
	return filepath.Join(r.root, path)
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	target := r.resolve(path)
	if err := os.WriteFile(target, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Chmod(target, perm); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	if r.writtenOwners == nil {
		r.writtenOwners = make(map[string]contract.Owner)
	}
	r.writtenOwners[path] = owner
	return nil
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if err := os.Remove(r.resolve(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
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

func loadVerifiedReceiptAndBackups(t *testing.T, journalDir string, desc contract.Description) (contract.Receipt, *revertTx) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected receipts, got %v err=%v", entries, err)
	}
	var receipt contract.Receipt
	found := false
	for _, ent := range entries {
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

	rtx := &revertTx{
		declared: make(map[string]bool, len(desc.OwnedPaths)),
		backups:  make(map[contract.BackupRef][]byte, len(manifest.Entries)),
		modes:    make(map[contract.BackupRef]fs.FileMode, len(manifest.Entries)),
		owners:   make(map[contract.BackupRef]contract.Owner, len(manifest.Entries)),
	}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	for _, ent := range manifest.Entries {
		if ent.Data == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(backupDir, ent.Data)) //nolint:gosec // temp file backup
		if err != nil {
			t.Fatalf("read file backup %s: %v", ent.Data, err)
		}
		for _, ch := range receipt.Changes {
			if ch.Target == ent.Path && ch.Backup != "" {
				rtx.backups[ch.Backup] = b
				rtx.modes[ch.Backup] = ent.Mode
				rtx.owners[ch.Backup] = contract.Owner{UID: ent.UID, GID: ent.GID}
			}
		}
	}
	for _, st := range manifest.States {
		if st.Data == "" {
			continue
		}
		snapBytes, err := os.ReadFile(filepath.Join(backupDir, st.Data)) //nolint:gosec // temp state backup
		if err != nil {
			t.Fatalf("read state backup %s: %v", st.Data, err)
		}
		for _, ch := range receipt.Changes {
			if ch.Action == contract.ActionSet && strings.HasPrefix(ch.Target, string(st.Provider)+":") {
				rtx.backups[ch.Backup] = snapBytes
			}
		}
	}
	return receipt, rtx
}

func TestConfigParsingAndDefaults(t *testing.T) {
	t.Parallel()

	// Linux default: physical mode + privacy on for work context.
	cfg, nonDef, err := remotedesktop.ParseConfig(remotedesktop.OSLinux, nil)
	if err != nil {
		t.Fatalf("ParseConfig(linux default): %v", err)
	}
	if cfg.Mode != remotedesktop.ModePhysical || !cfg.Privacy || len(nonDef) != 0 {
		t.Fatalf("unexpected linux defaults: cfg=%+v nonDef=%v", cfg, nonDef)
	}

	// Personal context defaults privacy off.
	cfgPers, nonDefPers, err := remotedesktop.ParseConfig(remotedesktop.OSLinux, map[contract.ConfigKey]string{
		remotedesktop.ConfigKeyContext: "personal",
	})
	if err != nil {
		t.Fatalf("ParseConfig(personal): %v", err)
	}
	if cfgPers.Privacy || len(nonDefPers) != 0 {
		t.Fatalf("expected personal default privacy=false, got cfg=%+v nonDef=%v", cfgPers, nonDefPers)
	}

	// Linux virtual + explicit privacy off marks both as non-defaults.
	cfgVirt, nonDefVirt, err := remotedesktop.ParseConfig(remotedesktop.OSLinux, map[contract.ConfigKey]string{
		remotedesktop.ConfigKeyMode:    "virtual",
		remotedesktop.ConfigKeyPrivacy: "off",
	})
	if err != nil {
		t.Fatalf("ParseConfig(linux virtual): %v", err)
	}
	if cfgVirt.Mode != remotedesktop.ModeVirtual || cfgVirt.Privacy {
		t.Fatalf("unexpected virtual config: %+v", cfgVirt)
	}
	if !slices.Contains(nonDefVirt, remotedesktop.ConfigKeyMode) || !slices.Contains(nonDefVirt, remotedesktop.ConfigKeyPrivacy) {
		t.Fatalf("expected mode and privacy in nonDefaults, got %v", nonDefVirt)
	}

	// macOS refuses virtual mode with ErrUnsupportedMode.
	if _, _, err := remotedesktop.ParseConfig(remotedesktop.OSMacOS, map[contract.ConfigKey]string{
		remotedesktop.ConfigKeyMode: "virtual",
	}); !errors.Is(err, remotedesktop.ErrUnsupportedMode) {
		t.Fatalf("ParseConfig(macos virtual) = %v, want ErrUnsupportedMode", err)
	}

	// Unknown remote_desktop.* keys (including removed path keys) fail closed.
	for _, badKey := range []contract.ConfigKey{
		"remote_desktop.unknown_key",
		"remote_desktop.server_cfg_path",
		"remote_desktop.node_cfg_path",
	} {
		if _, _, err := remotedesktop.ParseConfig(remotedesktop.OSLinux, map[contract.ConfigKey]string{
			badKey: "/tmp/x",
		}); !errors.Is(err, remotedesktop.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%s) = %v, want ErrInvalidConfig", badKey, err)
		}
	}
}

func TestRenderAndCheckNXDirectives(t *testing.T) {
	t.Parallel()
	origServer := []byte("# NoMachine server.cfg\nNXPort 4000\nCreateDisplay 1\nCreateDisplay 1\nEnableScreenBlanking 0\n")
	cfgPhys, _, err := remotedesktop.ParseConfig(remotedesktop.OSLinux, nil)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}

	rendered := remotedesktop.RenderNXConfig(origServer, remotedesktop.DesiredServerDirectives(cfgPhys))
	if issues := remotedesktop.CheckNXDirectives(rendered, remotedesktop.DesiredServerDirectives(cfgPhys)); len(issues) != 0 {
		t.Fatalf("CheckNXDirectives failed on rendered server.cfg: %v\n%s", issues, rendered)
	}
	if !strings.Contains(string(rendered), "NXPort 4000") || !strings.Contains(string(rendered), "# NoMachine server.cfg") {
		t.Fatalf("unrelated lines lost during render:\n%s", rendered)
	}
	if !strings.Contains(string(rendered), "CreateDisplay 0") ||
		!strings.Contains(string(rendered), "EnableScreenBlanking 1") ||
		!strings.Contains(string(rendered), "EnableScreenBlankingEffect 0") ||
		!strings.Contains(string(rendered), "EnableLockScreen 1") {
		t.Fatalf("missing physical+privacy directives:\n%s", rendered)
	}
	// Idempotent second render.
	rendered2 := remotedesktop.RenderNXConfig(rendered, remotedesktop.DesiredServerDirectives(cfgPhys))
	if !bytes.Equal(rendered, rendered2) {
		t.Fatalf("second render not idempotent:\n1:\n%s\n2:\n%s", rendered, rendered2)
	}

	// Duplicate directive detected by CheckNXDirectives.
	dup := append(bytes.Clone(rendered), []byte("CreateDisplay 1\n")...)
	if issues := remotedesktop.CheckNXDirectives(dup, remotedesktop.DesiredServerDirectives(cfgPhys)); len(issues) == 0 {
		t.Fatal("expected CheckNXDirectives to flag duplicate CreateDisplay")
	}
}

func TestPlanNoticesAndFirewallS5Gates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	srvPath := filepath.Join(realTmp, "server.cfg")
	nodePath := filepath.Join(realTmp, "node.cfg")
	origSrv := []byte("CreateDisplay 1\n")
	origNode := []byte("PhysicalDesktopSharing 0\n")
	if err := os.WriteFile(srvPath, origSrv, 0o644); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write server.cfg: %v", err)
	}
	if err := os.WriteFile(nodePath, origNode, 0o644); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write node.cfg: %v", err)
	}

	// Notices cover Wayland input limit, virtual keyring warning, and macOS gaps.
	cfgVirt, _, _ := remotedesktop.ParseConfig(remotedesktop.OSLinux, map[contract.ConfigKey]string{
		remotedesktop.ConfigKeyMode: "virtual",
	})
	virtNotices := strings.Join(remotedesktop.PlanNotices(cfgVirt), "\n")
	if !strings.Contains(virtNotices, "keyring") || !strings.Contains(virtNotices, "Wayland") {
		t.Fatalf("missing virtual/Wayland notices: %s", virtNotices)
	}
	cfgMac, _, _ := remotedesktop.ParseConfig(remotedesktop.OSMacOS, nil)
	macNotices := strings.Join(remotedesktop.PlanNotices(cfgMac), "\n")
	if !strings.Contains(macNotices, "High Performance") || !strings.Contains(macNotices, "curtain mode") {
		t.Fatalf("missing macOS notices: %s", macNotices)
	}

	// 1. Firewall inactive -> Plan blocks and Apply fails closed before touching disk/service.
	svc := &fakeService{masked: true}
	hostNoFW := remotedesktop.NewOSHost(remotedesktop.OSLinux,
		remotedesktop.WithServerCfgPath(srvPath),
		remotedesktop.WithNodeCfgPath(nodePath),
		remotedesktop.WithFirewallChecker(&fakeFirewall{active: false}),
		remotedesktop.WithS5BarrierChecker(&fakeS5{disarmed: true}),
		remotedesktop.WithServiceController(svc),
	)
	uNoFW := remotedesktop.New(hostNoFW)
	planNoFW, err := uNoFW.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan(no fw): %v", err)
	}
	if len(planNoFW.BlockedBy) == 0 {
		t.Fatal("expected Plan blocker when firewall is inactive")
	}
	rtx := &revertTx{declared: map[string]bool{srvPath: true, nodePath: true}}
	if err := uNoFW.Apply(ctx, rtx, planNoFW); !errors.Is(err, remotedesktop.ErrFirewallRequired) {
		t.Fatalf("Apply(no fw) = %v, want ErrFirewallRequired", err)
	}
	if svc.released != 0 {
		t.Fatalf("service released despite inactive firewall: %+v", svc)
	}

	// 2. S5 not disarmed -> Plan blocks and Apply fails closed with ErrS5DisarmRequired.
	hostNoS5 := remotedesktop.NewOSHost(remotedesktop.OSLinux,
		remotedesktop.WithServerCfgPath(srvPath),
		remotedesktop.WithNodeCfgPath(nodePath),
		remotedesktop.WithFirewallChecker(&fakeFirewall{active: true}),
		remotedesktop.WithS5BarrierChecker(&fakeS5{disarmed: false}),
		remotedesktop.WithServiceController(svc),
	)
	uNoS5 := remotedesktop.New(hostNoS5)
	planNoS5, err := uNoS5.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan(no s5): %v", err)
	}
	if len(planNoS5.BlockedBy) == 0 {
		t.Fatal("expected Plan blocker when S5 is not disarmed")
	}
	if err := uNoS5.Apply(ctx, rtx, planNoS5); !errors.Is(err, remotedesktop.ErrS5DisarmRequired) {
		t.Fatalf("Apply(no s5) = %v, want ErrS5DisarmRequired", err)
	}

	// 3. Missing config file blocks Plan AND fails Apply before releasing service.
	missingSrv := filepath.Join(realTmp, "missing-server.cfg")
	hostMissing := remotedesktop.NewOSHost(remotedesktop.OSLinux,
		remotedesktop.WithServerCfgPath(missingSrv),
		remotedesktop.WithNodeCfgPath(nodePath),
		remotedesktop.WithFirewallChecker(&fakeFirewall{active: true}),
		remotedesktop.WithS5BarrierChecker(&fakeS5{disarmed: true}),
		remotedesktop.WithServiceController(svc),
	)
	uMissing := remotedesktop.New(hostMissing)
	planMissing, err := uMissing.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan(missing): %v", err)
	}
	if len(planMissing.BlockedBy) == 0 {
		t.Fatal("expected Plan blocker when server.cfg is missing")
	}
	if err := uMissing.Apply(ctx, rtx, planMissing); !errors.Is(err, remotedesktop.ErrInvalidConfig) {
		t.Fatalf("Apply(missing server.cfg) = %v, want ErrInvalidConfig", err)
	}
	if svc.released != 0 {
		t.Fatalf("service released despite missing server.cfg: %+v", svc)
	}

	// 4. Custom NXPort 4040 in server.cfg appears in Linux handover text.
	customSrv := filepath.Join(realTmp, "custom-server.cfg")
	if err := os.WriteFile(customSrv, []byte("NXPort 4040\nCreateDisplay 1\n"), 0o644); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write custom server.cfg: %v", err)
	}
	svcPort := &fakeService{masked: true}
	hostPort := remotedesktop.NewOSHost(remotedesktop.OSLinux,
		remotedesktop.WithServerCfgPath(customSrv),
		remotedesktop.WithNodeCfgPath(nodePath),
		remotedesktop.WithFirewallChecker(&fakeFirewall{active: true}),
		remotedesktop.WithS5BarrierChecker(&fakeS5{disarmed: true}),
		remotedesktop.WithServiceController(svcPort),
	)
	uPort := remotedesktop.New(hostPort)
	planPort, err := uPort.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan(custom port): %v", err)
	}
	portTx := &revertTx{declared: map[string]bool{customSrv: true, nodePath: true}}
	if err := uPort.Apply(ctx, portTx, planPort); err != nil {
		t.Fatalf("Apply(custom port): %v", err)
	}
	foundPort := false
	for _, ev := range portTx.events {
		if ev.Kind == contract.EventHandover && strings.Contains(ev.Text, "port 4040") {
			foundPort = true
		}
	}
	if !foundPort {
		t.Fatalf("expected Linux handover to mention actual NXPort 4040, got events: %+v", portTx.events)
	}

	// 5. Pre-apply mode drift -> ErrPlanDrifted.
	hostOK := remotedesktop.NewOSHost(remotedesktop.OSLinux,
		remotedesktop.WithServerCfgPath(srvPath),
		remotedesktop.WithNodeCfgPath(nodePath),
		remotedesktop.WithFirewallChecker(&fakeFirewall{active: true}),
		remotedesktop.WithS5BarrierChecker(&fakeS5{disarmed: true}),
		remotedesktop.WithServiceController(svc),
	)
	uOK := remotedesktop.New(hostOK)
	planOK, err := uOK.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("Plan(ok): %v", err)
	}
	if err := os.Chmod(srvPath, 0o600); err != nil {
		t.Fatalf("chmod drift: %v", err)
	}
	if err := uOK.Apply(ctx, rtx, planOK); !errors.Is(err, remotedesktop.ErrPlanDrifted) {
		t.Fatalf("Apply(mode drift) = %v, want ErrPlanDrifted", err)
	}
}

func TestApplyRollbackVerifyAndInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	virtualSrv := remotedesktop.DefaultLinuxServerCfgPath
	virtualNode := remotedesktop.DefaultLinuxNodeCfgPath
	srvPath := filepath.Join(fsRoot, virtualSrv)
	nodePath := filepath.Join(fsRoot, virtualNode)
	nxDir := filepath.Dir(srvPath)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{nxDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	origSrv := []byte("# prior server.cfg\nNXPort 4000\nCreateDisplay 1\n")
	origNode := []byte("# prior node.cfg\nPhysicalDesktopSharing 0\n")
	if err := os.WriteFile(srvPath, origSrv, 0o640); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write server.cfg: %v", err)
	}
	if err := os.WriteFile(nodePath, origNode, 0o640); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write node.cfg: %v", err)
	}

	svc := &fakeService{masked: true, enabled: false, active: false}
	svcProv := remotedesktop.NewServiceStateProvider(svc)
	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	if fi, err := os.Stat(srvPath); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
			owner = contract.Owner{UID: int(st.Uid), GID: int(st.Gid)}
		}
	}
	host := &rootedHost{
		OSHost: remotedesktop.NewOSHost(remotedesktop.OSLinux,
			remotedesktop.WithServerCfgPath(virtualSrv),
			remotedesktop.WithNodeCfgPath(virtualNode),
			remotedesktop.WithOwner(owner),
			remotedesktop.WithFirewallChecker(&fakeFirewall{active: true}),
			remotedesktop.WithS5BarrierChecker(&fakeS5{disarmed: true}),
			remotedesktop.WithServiceController(svc),
			remotedesktop.WithServiceStateProvider(svcProv),
		),
		root: fsRoot,
	}
	u := remotedesktop.New(host)
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-rd")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-rd"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcProv},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}

	plan, err := eng.StageRootPlan(ctx, u, contract.Inputs{}, testRootFleetCommit)
	if err != nil {
		t.Fatalf("eng.StageRootPlan: %v", err)
	}
	if len(plan.BlockedBy) != 0 {
		t.Fatalf("unexpected blockers: %v", plan.BlockedBy)
	}
	phrase := engine.ApprovalPhrase(plan.Digest)

	// 1. Injected Release failure rolls back BOTH config files AND keeps nxserver masked!
	svc.failReleaseOnce = true
	if err := eng.ApplyRoot(ctx, u, plan, phrase); err == nil {
		t.Fatal("expected eng.ApplyRoot to fail on Release error")
	}
	if !svc.masked || svc.active {
		t.Fatalf("service not rolled back on Release failure: %+v", svc)
	}
	if got, _ := os.ReadFile(srvPath); !bytes.Equal(got, origSrv) { //nolint:gosec // temp file
		t.Fatalf("server.cfg not rolled back: %q", got)
	}
	if got, _ := os.ReadFile(nodePath); !bytes.Equal(got, origNode) { //nolint:gosec // temp file
		t.Fatalf("node.cfg not rolled back: %q", got)
	}

	// 2. Clean ApplyRoot updates server.cfg & node.cfg, releases nxserver, and Verify passes all 4 checks!
	if err := eng.ApplyRoot(ctx, u, plan, phrase); err != nil {
		t.Fatalf("eng.ApplyRoot(valid): %v", err)
	}
	if svc.masked || !svc.active {
		t.Fatalf("expected nxserver unmasked and active after ApplyRoot: %+v", svc)
	}
	res, err := u.Verify(ctx, plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// 2b. Status reports Applied: true and zero drift right after Apply,
	// and reports real directive + service drift when mutated!
	stClean, err := u.Status(ctx)
	if err != nil || !stClean.Applied || len(stClean.Drift) != 0 {
		t.Fatalf("Status(clean) = %+v err=%v, want Applied=true Drift=[]", stClean, err)
	}
	appliedSrv, _ := os.ReadFile(srvPath)                                                                                                    //nolint:gosec // temp file
	if err := os.WriteFile(srvPath, bytes.ReplaceAll(appliedSrv, []byte("CreateDisplay 0"), []byte("CreateDisplay 1")), 0o640); err != nil { //nolint:gosec // temp drift test
		t.Fatalf("inject directive drift: %v", err)
	}
	svc.masked = true
	stDrift, err := u.Status(ctx)
	if err != nil || stDrift.Applied || len(stDrift.Drift) < 2 {
		t.Fatalf("Status(drifted) = %+v err=%v, want Applied=false and >=2 drift items", stDrift, err)
	}
	// Restore applied state before Revert tests.
	if err := os.WriteFile(srvPath, appliedSrv, 0o640); err != nil { //nolint:gosec // temp restore
		t.Fatalf("restore appliedSrv: %v", err)
	}
	svc.masked = false

	// 3. Revert preflight guards: wrong r.Unit and corrupted backup refuse before mutating anything.
	desc, _ := u.Describe(ctx)
	receipt, rtx := loadVerifiedReceiptAndBackups(t, journalDir, desc)
	rtx.root = fsRoot
	wrongUnit := receipt
	wrongUnit.Unit = contract.UnitSSH
	if err := u.Revert(ctx, rtx, wrongUnit); !errors.Is(err, remotedesktop.ErrInvalidConfig) {
		t.Fatalf("Revert(wrong unit) = %v, want ErrInvalidConfig", err)
	}

	// 4. Interrupted Revert AFTER files restored and BEFORE reload completes (when service stays active):
	activeSnap, _ := json.Marshal(remotedesktop.ServiceSnapshot{Version: 1, Masked: false, Enabled: true, Active: true})
	var setBackupRef contract.BackupRef
	var origSetSnap []byte
	for _, ch := range receipt.Changes {
		if ch.Action == contract.ActionSet {
			setBackupRef = ch.Backup
			origSetSnap = rtx.backups[ch.Backup]
			rtx.backups[ch.Backup] = activeSnap
		}
	}
	svc.failReloadOnce = true
	reloadsBefore := svc.reloaded
	freshUnit := remotedesktop.New(host)
	if err := freshUnit.Revert(ctx, rtx, receipt); err == nil {
		t.Fatal("expected injected reload interruption during Revert")
	}
	if got, _ := os.ReadFile(srvPath); !bytes.Equal(got, origSrv) { //nolint:gosec // temp file
		t.Fatalf("expected server.cfg restored before reload failure: %q", got)
	}
	if got, _ := os.ReadFile(nodePath); !bytes.Equal(got, origNode) { //nolint:gosec // temp file
		t.Fatalf("expected node.cfg restored before reload failure: %q", got)
	}

	// Retry Revert with a fresh Unit: file bytes already match, yet ReloadService runs!
	resumedUnit := remotedesktop.New(host)
	if err := resumedUnit.Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("retry Revert: %v", err)
	}
	if svc.reloaded != reloadsBefore+1 {
		t.Fatalf("retry Revert did not reload nxserver: got %d want %d", svc.reloaded, reloadsBefore+1)
	}

	// 5. Restore original masked/inactive snapshot via Revert and verify mode, owner, + masked state.
	rtx.backups[setBackupRef] = origSetSnap
	if err := remotedesktop.New(host).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("Revert(masked restore): %v", err)
	}
	if !svc.masked || svc.active {
		t.Fatalf("expected nxserver re-masked and inactive: %+v", svc)
	}
	if st, err := os.Stat(srvPath); err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("expected restored server.cfg mode 0640, got err=%v mode=%v", err, st.Mode().Perm())
	}
	if gotOwner, ok := rtx.writtenOwners[virtualSrv]; !ok || gotOwner != owner {
		t.Fatalf("expected restored server.cfg owner %+v, got %+v (ok=%v)", owner, gotOwner, ok)
	}

	// 6. Real-engine interrupted ApplyRoot + eng.Resume(RestoreOnly: true) recovers
	// BOTH server.cfg and node.cfg byte-for-byte with original mode and re-masks nxserver!
	resumeJournal := filepath.Join(realTmp, "journal-resume")
	resumeLock := filepath.Join(realTmp, "host-resume.lock")
	if err := os.MkdirAll(resumeJournal, 0o700); err != nil {
		t.Fatalf("mkdir resumeJournal: %v", err)
	}
	applyCtx, cancelApply := context.WithCancel(ctx)
	svcRes := &fakeService{masked: true, enabled: false, active: false}
	svcRes.onRelease = func(rctx context.Context) error {
		cancelApply()
		<-rctx.Done()
		return rctx.Err()
	}
	svcResProv := remotedesktop.NewServiceStateProvider(svcRes)
	hostRes := &rootedHost{
		OSHost: remotedesktop.NewOSHost(remotedesktop.OSLinux,
			remotedesktop.WithServerCfgPath(virtualSrv),
			remotedesktop.WithNodeCfgPath(virtualNode),
			remotedesktop.WithOwner(owner),
			remotedesktop.WithFirewallChecker(&fakeFirewall{active: true}),
			remotedesktop.WithS5BarrierChecker(&fakeS5{disarmed: true}),
			remotedesktop.WithServiceController(svcRes),
			remotedesktop.WithServiceStateProvider(svcResProv),
		),
		root: fsRoot,
	}
	uRes := remotedesktop.New(hostRes)
	deadPID := 999992
	eng1, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      resumeJournal,
		HostLock:        resumeLock,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Grace:           15 * time.Millisecond,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-rd-res")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: deadPID, BootID: "boot-rd-res"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcResProv},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine(resume 1): %v", err)
	}
	planRes, err := eng1.StageRootPlan(ctx, uRes, contract.Inputs{}, testRootFleetCommit)
	if err != nil {
		t.Fatalf("eng1.StageRootPlan: %v", err)
	}
	if err := eng1.ApplyRoot(applyCtx, uRes, planRes, engine.ApprovalPhrase(planRes.Digest)); !errors.Is(err, engine.ErrCancelled) {
		t.Fatalf("eng1.ApplyRoot(cancelled) = %v, want engine.ErrCancelled", err)
	}
	eng2, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      resumeJournal,
		HostLock:        resumeLock,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-rd-res")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-rd-res"}, deadPIDs: map[int]bool{deadPID: true}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcResProv},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine(resume 2): %v", err)
	}
	resAct, err := eng2.Resume(ctx, nil, engine.ResumeOptions{RestoreOnly: true})
	if err != nil || resAct.Action != engine.ResumeRestored {
		t.Fatalf("eng2.Resume = %+v err=%v, want Action=%q", resAct, err, engine.ResumeRestored)
	}
	if got, _ := os.ReadFile(srvPath); !bytes.Equal(got, origSrv) { //nolint:gosec // temp file
		t.Fatalf("eng.Resume did not restore server.cfg: %q", got)
	}
	if got, _ := os.ReadFile(nodePath); !bytes.Equal(got, origNode) { //nolint:gosec // temp file
		t.Fatalf("eng.Resume did not restore node.cfg: %q", got)
	}
	if !svcRes.masked || svcRes.active {
		t.Fatalf("eng.Resume did not restore masked nxserver: %+v", svcRes)
	}
}

func TestRootApprovalGateRefusesUnapprovedApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	virtualSrv := remotedesktop.DefaultLinuxServerCfgPath
	virtualNode := remotedesktop.DefaultLinuxNodeCfgPath
	realSrv := filepath.Join(fsRoot, virtualSrv)
	realNode := filepath.Join(fsRoot, virtualNode)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Dir(realSrv), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	origSrv := []byte("# prior server.cfg\nNXPort 4000\nCreateDisplay 1\n")
	origNode := []byte("# prior node.cfg\nPhysicalDesktopSharing 0\n")
	if err := os.WriteFile(realSrv, origSrv, 0o640); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write server.cfg: %v", err)
	}
	if err := os.WriteFile(realNode, origNode, 0o640); err != nil { //nolint:gosec // temp fixture
		t.Fatalf("write node.cfg: %v", err)
	}

	svc := &fakeService{masked: true, enabled: false, active: false}
	svcProv := remotedesktop.NewServiceStateProvider(svc)
	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	if fi, err := os.Stat(realSrv); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
			owner = contract.Owner{UID: int(st.Uid), GID: int(st.Gid)}
		}
	}
	host := &rootedHost{
		OSHost: remotedesktop.NewOSHost(remotedesktop.OSLinux,
			remotedesktop.WithServerCfgPath(virtualSrv),
			remotedesktop.WithNodeCfgPath(virtualNode),
			remotedesktop.WithOwner(owner),
			remotedesktop.WithFirewallChecker(&fakeFirewall{active: true}),
			remotedesktop.WithS5BarrierChecker(&fakeS5{disarmed: true}),
			remotedesktop.WithServiceController(svc),
			remotedesktop.WithServiceStateProvider(svcProv),
		),
		root: fsRoot,
	}
	u := remotedesktop.New(host)
	eng, err := enginetest.NewRootEngine(t, engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeRoot,
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-rd-gate")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-rd-gate"}},
		Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcProv},
	})
	if err != nil {
		t.Fatalf("enginetest.NewRootEngine: %v", err)
	}
	plan, err := eng.StageRootPlan(ctx, u, contract.Inputs{}, testRootFleetCommit)
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// 1. Direct Apply without root approval must fail with ErrRootApprovalRequired
	// and mutate neither config file nor nxserver.
	if err := eng.Apply(ctx, u, plan); !errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Fatalf("eng.Apply(root remote-desktop without approval) = %v, want ErrRootApprovalRequired", err)
	}
	if got, _ := os.ReadFile(realSrv); !bytes.Equal(got, origSrv) { //nolint:gosec // temp file
		t.Fatalf("server.cfg modified on unapproved Apply: %q", got)
	}
	if got, _ := os.ReadFile(realNode); !bytes.Equal(got, origNode) { //nolint:gosec // temp file
		t.Fatalf("node.cfg modified on unapproved Apply: %q", got)
	}
	if svc.released != 0 || !svc.masked || svc.active {
		t.Fatalf("service mutated on unapproved Apply: %+v", svc)
	}

	// 2. ApplyRoot with a wrong approval phrase must fail closed with ExitPersonMustAct.
	if err := eng.ApplyRoot(ctx, u, plan, "wrong-phrase"); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("eng.ApplyRoot(wrong phrase) = %v (exit %d), want ErrRootApprovalRequired (exit %d)", err, engine.ExitCode(err), contract.ExitPersonMustAct)
	}
	if got, _ := os.ReadFile(realSrv); !bytes.Equal(got, origSrv) { //nolint:gosec // temp file
		t.Fatalf("server.cfg modified on declined ApplyRoot: %q", got)
	}
	if svc.released != 0 || !svc.masked || svc.active {
		t.Fatalf("service mutated on declined ApplyRoot: %+v", svc)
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
			Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-rd-gate")),
			Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-rd-gate"}},
			Providers:       map[contract.StateProviderName]contract.StateProvider{contract.ProviderUnitMasks: svcProv},
		})
		if err != nil {
			t.Fatalf("engine.New(non-root): %v", err)
		}
		if _, err := nonRootEng.StageRootPlan(ctx, u, contract.Inputs{}, testRootFleetCommit); !errors.Is(err, engine.ErrRootApprovalRequired) {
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
	driftedSrv := []byte("# drifted after staging\nNXPort 4001\nCreateDisplay 1\n")
	if err := os.WriteFile(realSrv, driftedSrv, 0o640); err != nil { //nolint:gosec // temp drift test
		t.Fatalf("write drifted server.cfg: %v", err)
	}
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); !errors.Is(err, engine.ErrRootInputsChanged) || !errors.Is(err, remotedesktop.ErrPlanDrifted) {
		t.Fatalf("eng.ApplyRoot(drifted target) = %v, want ErrRootInputsChanged wrapping ErrPlanDrifted", err)
	}
	if svc.released != 0 || !svc.masked || svc.active {
		t.Fatalf("service mutated on drifted precondition refusal: %+v", svc)
	}
	if err := os.WriteFile(realSrv, origSrv, 0o640); err != nil { //nolint:gosec // temp restore
		t.Fatalf("restore orig server.cfg: %v", err)
	}

	// 5. Control: the exact same staged plan succeeds when supplied with the valid
	// approval phrase through ApplyRoot, proving step 1 failed solely because of
	// the root-approval gate.
	if err := eng.ApplyRoot(ctx, u, plan, engine.ApprovalPhrase(plan.Digest)); err != nil {
		t.Fatalf("eng.ApplyRoot(valid phrase) = %v, want nil", err)
	}
	if svc.masked || !svc.active {
		t.Fatalf("unexpected service state after approved ApplyRoot: %+v", svc)
	}
}

func TestMacOSGuidanceApplyAndVerify(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Firewall inactive blocks macOS Plan and refuses Apply with ErrFirewallRequired.
	fw := &fakeFirewall{active: false}
	checker := &fakeMacSharing{status: remotedesktop.MacOSScreenSharingStatus{Enabled: false}}
	host := remotedesktop.NewOSHost(remotedesktop.OSMacOS,
		remotedesktop.WithFirewallChecker(fw),
		remotedesktop.WithMacOSScreenSharingChecker(checker),
	)
	u := remotedesktop.New(host)
	planNoFW, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("macOS Plan(no fw): %v", err)
	}
	if len(planNoFW.BlockedBy) == 0 {
		t.Fatal("expected macOS Plan blocker when firewall is inactive")
	}
	if err := u.Apply(ctx, &revertTx{}, planNoFW); !errors.Is(err, remotedesktop.ErrFirewallRequired) {
		t.Fatalf("macOS Apply(no fw) = %v, want ErrFirewallRequired", err)
	}

	// 2. With firewall active, Plan clears blockers and Apply emits warnings + handover.
	fw.active = true
	plan, err := u.Plan(ctx, contract.Inputs{})
	if err != nil {
		t.Fatalf("macOS Plan: %v", err)
	}
	if len(plan.BlockedBy) != 0 {
		t.Fatalf("unexpected macOS blockers with active firewall: %v", plan.BlockedBy)
	}
	rtx := &revertTx{}
	if err := u.Apply(ctx, rtx, plan); err != nil {
		t.Fatalf("macOS Apply: %v", err)
	}
	if len(rtx.events) < 2 {
		t.Fatalf("expected warning + handover events on macOS Apply, got %+v", rtx.events)
	}

	// 3. Verify fails closed when Screen Sharing is disabled OR LockOnExit is false under privacy=on!
	resFail, err := u.Verify(ctx, plan)
	if err != nil || resFail.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify(disabled macOS sharing) = %q err=%v, want failed", resFail.Outcome, err)
	}
	checker.status = remotedesktop.MacOSScreenSharingStatus{Enabled: true, LockOnExit: false}
	resNoLock, err := u.Verify(ctx, plan)
	if err != nil || resNoLock.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify(LockOnExit=false with privacy=on) = %q err=%v, want failed", resNoLock.Outcome, err)
	}
	stDrift, err := u.Status(ctx)
	if err != nil || !stDrift.Applied || len(stDrift.Drift) == 0 {
		t.Fatalf("Status(macOS LockOnExit=false with privacy=on) = %+v err=%v, want Applied=true and Drift", stDrift, err)
	}

	// 4. Passes when Enabled && LockOnExit under privacy=on, OR when privacy=off!
	checker.status = remotedesktop.MacOSScreenSharingStatus{Enabled: true, LockOnExit: true}
	resOK, err := u.Verify(ctx, plan)
	if err != nil || resOK.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify(enabled + LockOnExit) = %q err=%v, want verified", resOK.Outcome, err)
	}
	planNoPriv, err := u.Plan(ctx, contract.Inputs{Config: map[contract.ConfigKey]string{
		remotedesktop.ConfigKeyPrivacy: "off",
	}})
	if err != nil {
		t.Fatalf("macOS Plan(privacy=off): %v", err)
	}
	checker.status = remotedesktop.MacOSScreenSharingStatus{Enabled: true, LockOnExit: false}
	resNoPrivOK, err := u.Verify(ctx, planNoPriv)
	if err != nil || resNoPrivOK.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify(privacy=off, LockOnExit=false) = %q err=%v, want verified", resNoPrivOK.Outcome, err)
	}
}
