package meshvpn_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
)

type fakeInspector struct{ id platform.ProcessIdentity }

func (f fakeInspector) Self(context.Context) (platform.ProcessIdentity, error) { return f.id, nil }
func (f fakeInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

type recordingSink struct {
	events []contract.Event
}

func (s *recordingSink) Deliver(e contract.Event) { s.events = append(s.events, e) }

type fakeHost struct {
	*meshvpn.OSHost
	root           string
	daemonActive   bool
	status         meshvpn.TailscaleStatus
	prefsApplied   int
	failStart      bool
	failStopOnce   bool
	stopFailedOnce bool
}

// ReadFile reads declared paths under the test root, as the engine does.
func (f *fakeHost) ReadFile(ctx context.Context, path string) (meshvpn.FileState, error) {
	if f.root != "" {
		path = filepath.Join(f.root, path)
	}
	return f.OSHost.ReadFile(ctx, path)
}

func (f *fakeHost) DaemonActive(context.Context) (bool, error) { return f.daemonActive, nil }
func (f *fakeHost) StartDaemon(context.Context) error {
	if f.failStart {
		return errors.New("injected daemon start failure")
	}
	f.daemonActive = true
	return nil
}
func (f *fakeHost) StopDaemon(context.Context) error {
	if f.failStopOnce && !f.stopFailedOnce {
		f.stopFailedOnce = true
		return errors.New("injected mid-revert daemon stop interruption")
	}
	f.daemonActive = false
	return nil
}
func (f *fakeHost) QueryStatus(context.Context) (meshvpn.TailscaleStatus, error) {
	if !f.daemonActive {
		return meshvpn.TailscaleStatus{}, errors.New("daemon inactive")
	}
	return f.status, nil
}
func (f *fakeHost) ApplyPrefs(_ context.Context, _ meshvpn.Config) error {
	f.prefsApplied++
	return nil
}

type revertTx struct {
	root          string
	declared      map[string]bool
	declaredKeys  map[contract.StateKey]bool
	backups       map[contract.BackupRef][]byte
	backupMeta    map[contract.BackupRef]meshvpn.FileMetadata
	failPath      string
	failedOnce    map[string]bool
	events        []contract.Event
	setStateCalls int
}

var (
	_ contract.Tx              = (*revertTx)(nil)
	_ meshvpn.BackupReader     = (*revertTx)(nil)
	_ meshvpn.BackupMetaReader = (*revertTx)(nil)
)

func (r *revertTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	b, ok := r.backups[ref]
	if !ok {
		return nil, false
	}
	return bytes.Clone(b), true
}

func (r *revertTx) BackupMeta(ref contract.BackupRef) (meshvpn.FileMetadata, bool) {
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

func (r *revertTx) resolve(path string) string {
	if r.root == "" {
		return path
	}
	return filepath.Join(r.root, path)
}

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert write interruption")
	}
	realPath := r.resolve(path)
	if err := os.WriteFile(realPath, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return os.Chmod(realPath, perm)
}

func (r *revertTx) Remove(_ context.Context, path string) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert remove interruption")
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
func (r *revertTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	if !r.declaredKeys[key] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	r.setStateCalls++
	return p.Write(ctx, key, want)
}
func (r *revertTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, errors.New("not implemented")
}

func TestConfigValidationAndStatusJSONParsing(t *testing.T) {
	t.Parallel()
	const syntheticTailnet = "acme-lab.example.invalid"

	// Reject unresolved "ask", tskey- prefix, unknown keys, missing tags, bad tag prefix, bad/ask hostname, and bad boolean.
	for _, tc := range []struct {
		name string
		in   map[contract.ConfigKey]string
	}{
		{"ask_tailnet", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: "ask", meshvpn.ConfigKeyTags: "tag:acme-ws"}},
		{"tskey_in_tailnet", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: "tskey-auth-synthetic-001", meshvpn.ConfigKeyTags: "tag:acme-ws"}},
		{"unknown_key", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: syntheticTailnet, meshvpn.ConfigKeyTags: "tag:acme-ws", contract.ConfigKey("mesh_vpn.auth_key"): "unused"}},
		{"missing_tags", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: syntheticTailnet}},
		{"bad_tag_prefix", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: syntheticTailnet, meshvpn.ConfigKeyTags: "acme-ws"}},
		{"ask_hostname", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: syntheticTailnet, meshvpn.ConfigKeyTags: "tag:acme-ws", meshvpn.ConfigKeyHostname: "ask"}},
		{"bad_hostname", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: syntheticTailnet, meshvpn.ConfigKeyTags: "tag:acme-ws", meshvpn.ConfigKeyHostname: "-bad"}},
		{"bad_accept_dns", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: syntheticTailnet, meshvpn.ConfigKeyTags: "tag:acme-ws", meshvpn.ConfigKeyAcceptDNS: "maybe"}},
	} {
		if _, _, err := meshvpn.ParseConfig(tc.in); !errors.Is(err, meshvpn.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	// VerifyTrustedBinary MUST reject non-root-owned executable files AND
	// symlinks inside non-root-owned dirs even when pointing to a root binary!
	tmpDir := t.TempDir()
	tmpBin := filepath.Join(tmpDir, "fake-tailscale")
	if err := os.WriteFile(tmpBin, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // temp test binary
		t.Fatalf("write tmpBin: %v", err)
	}
	if _, err := meshvpn.VerifyTrustedBinary(tmpBin); err == nil {
		t.Fatalf("VerifyTrustedBinary(%s) unexpectedly accepted non-root binary", tmpBin)
	}
	linkInUserDir := filepath.Join(tmpDir, "link-to-sh")
	if err := os.Symlink("/bin/sh", linkInUserDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := meshvpn.VerifyTrustedBinary(linkInUserDir); err == nil {
		t.Fatalf("VerifyTrustedBinary(%s) unexpectedly accepted symlink in non-root dir", linkInUserDir)
	}

	cfg, _, err := meshvpn.ParseConfig(map[contract.ConfigKey]string{
		meshvpn.ConfigKeyTailnet:  syntheticTailnet,
		meshvpn.ConfigKeyTags:     "tag:acme-workstation,tag:acme-dev",
		meshvpn.ConfigKeyHostname: "acme-ws-001",
	})
	if err != nil {
		t.Fatalf("ParseConfig(valid): %v", err)
	}
	cmd := meshvpn.HandoverCommand(cfg)
	if !strings.Contains(cmd, "--advertise-tags=tag:acme-dev,tag:acme-workstation") || strings.Contains(cmd, "--authkey") {
		t.Fatalf("unexpected HandoverCommand: %q", cmd)
	}

	syntheticIP := netip.AddrFrom4([4]byte{198, 51, 100, 10}).String()
	rawStatus := fmt.Sprintf(`{"BackendState":"Running","TailscaleIPs":[%q],"CurrentTailnet":{"Name":%q},"Self":{"HostName":"acme-ws-001","Tags":["tag:acme-workstation"]}}`, syntheticIP, syntheticTailnet)
	parsed, err := meshvpn.ParseTailscaleStatusJSON([]byte(rawStatus))
	if err != nil {
		t.Fatalf("ParseTailscaleStatusJSON: %v", err)
	}
	if parsed.BackendState != "Running" || parsed.CurrentTailnet != syntheticTailnet || len(parsed.MeshIPs) != 1 || parsed.MeshIPs[0] != syntheticIP {
		t.Fatalf("unexpected parsed status: %+v", parsed)
	}
}

func TestApplyHandoverVerifyAndEveryBoundaryInterruptedRevertThroughRealEngine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	configRel := "/etc/wskit/mesh-vpn.toml"
	configPath := filepath.Join(fsRoot, configRel)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Dir(configPath), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	const syntheticTailnet = "acme-lab.example.invalid"
	syntheticIP := netip.AddrFrom4([4]byte{198, 51, 100, 10}).String()

	fh := &fakeHost{
		OSHost:       meshvpn.NewOSHost(meshvpn.WithConfigPath(configRel), meshvpn.WithOS("linux")),
		root:         fsRoot,
		daemonActive: false,
		status:       meshvpn.TailscaleStatus{BackendState: "NeedsLogin"},
	}
	u := meshvpn.New(fh)
	sink := &recordingSink{}
	// A test Root with ScopeUser passes the Wave 1 root admission check; the
	// unit still describes its own scope.
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeUser,
		Sink:            sink,
		Providers:       map[contract.StateProviderName]contract.StateProvider{meshvpn.ProviderName: u.Provider()},
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc016-mv")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc016-mv"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	plan, err := eng.Plan(ctx, u, contract.Inputs{Config: map[contract.ConfigKey]string{
		meshvpn.ConfigKeyTailnet:  syntheticTailnet,
		meshvpn.ConfigKeyTags:     "tag:acme-workstation",
		meshvpn.ConfigKeyHostname: "acme-ws-001",
	}})
	if err != nil {
		t.Fatalf("engine.Plan: %v", err)
	}
	if err := eng.Apply(ctx, u, plan); err != nil {
		t.Fatalf("engine.Apply: %v", err)
	}
	if !fh.daemonActive {
		t.Fatalf("expected daemon active after Apply")
	}

	// Assert interactive sign-in hand-over event includes Account, Command, and Verify!
	sawHandover := false
	for _, ev := range sink.events {
		if ev.Kind == contract.EventHandover && ev.Unit == contract.UnitMeshVPN &&
			strings.Contains(ev.Text, "Account:") &&
			strings.Contains(ev.Text, "sudo tailscale up") &&
			strings.Contains(ev.Text, "Verify:") {
			sawHandover = true
		}
	}
	if !sawHandover {
		t.Fatalf("expected structured EventHandover with Account/Command/Verify, got events=%+v", sink.events)
	}

	// Before human sign-in, VerifyConnected MUST report OutcomeFailed on mesh_vpn.connection.
	resBeforeSignIn, err := u.VerifyConnected(ctx, plan)
	if err != nil || resBeforeSignIn.Outcome != contract.OutcomeFailed {
		t.Fatalf("VerifyConnected(before sign-in): outcome=%q err=%v checks=%+v", resBeforeSignIn.Outcome, err, resBeforeSignIn.Checks)
	}

	// Simulate human completing interactive sign-in on the synthetic tailnet.
	fh.status = meshvpn.TailscaleStatus{
		BackendState:   "Running",
		CurrentTailnet: syntheticTailnet,
		HostName:       "acme-ws-001",
		Tags:           []string{"tag:acme-workstation"},
		MeshIPs:        []string{syntheticIP},
	}
	resAfterSignIn, err := u.VerifyConnected(ctx, plan)
	if err != nil || resAfterSignIn.Outcome != contract.OutcomeVerified {
		t.Fatalf("VerifyConnected(after sign-in): outcome=%q err=%v checks=%+v", resAfterSignIn.Outcome, err, resAfterSignIn.Checks)
	}

	// Load real receipt and test interrupted Revert at BOTH daemon-stop and config-remove boundaries!
	entries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 receipt, got %v err=%v", entries, err)
	}
	rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", entries[0].Name())) //nolint:gosec // temp receipt
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	desc, _ := u.Describe(ctx)
	rtx := &revertTx{root: fsRoot, declared: map[string]bool{}, declaredKeys: map[contract.StateKey]bool{}}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
	}
	for _, k := range desc.OwnedStateKeys {
		rtx.declaredKeys[k] = true
	}

	// Boundary 1: interrupt while stopping daemon -> config file stays intact so retry knows to stop daemon.
	fh.failStopOnce = true
	if err := meshvpn.New(fh).Revert(ctx, rtx, receipt); err == nil {
		t.Fatalf("expected injected daemon stop interruption")
	}
	if _, err := os.Stat(configPath); err != nil {
		t.Fatalf("config file must remain intact after daemon-stop interruption: %v", err)
	}

	// Boundary 2: daemon stops cleanly, interrupt on removing configPath.
	rtx.failPath = configRel
	if err := meshvpn.New(fh).Revert(ctx, rtx, receipt); err == nil {
		t.Fatalf("expected injected config remove interruption")
	}
	if fh.daemonActive {
		t.Fatalf("daemon should be stopped after boundary 2 retry")
	}

	// Final resume completes Revert cleanly.
	rtx.failPath = ""
	if err := meshvpn.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("final resumed Revert: %v", err)
	}
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected configPath removed on Revert, got err=%v", err)
	}
	if rtx.setStateCalls == 0 {
		t.Fatalf("expected Revert to stop daemon via tx.SetState")
	}
	// Repeat Revert MUST be idempotent.
	if err := meshvpn.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}

func TestDaemonRollbackApplyPrefsVerifyMismatchesAndReplaceRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	realTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	fsRoot := filepath.Join(realTmp, "fsroot")
	configRel := "/etc/wskit/mesh-vpn.toml"
	configPath := filepath.Join(fsRoot, configRel)
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{filepath.Dir(configPath), journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	const syntheticTailnet = "acme-lab.example.invalid"
	syntheticIP := netip.AddrFrom4([4]byte{198, 51, 100, 10}).String()

	// 1. Failed daemon start MUST fail Apply cleanly and leave configPath absent.
	failHost := &fakeHost{
		OSHost:       meshvpn.NewOSHost(meshvpn.WithConfigPath(configRel), meshvpn.WithOS("linux")),
		root:         fsRoot,
		daemonActive: false,
		failStart:    true,
	}
	uFail := meshvpn.New(failHost)
	// A test Root with ScopeUser passes the Wave 1 root admission check; the
	// unit still describes its own scope.
	engFail, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeUser,
		Providers:       map[contract.StateProviderName]contract.StateProvider{meshvpn.ProviderName: uFail.Provider()},
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc016-fail")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc016-fail"}},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	planFail, err := engFail.Plan(ctx, uFail, contract.Inputs{Config: map[contract.ConfigKey]string{
		meshvpn.ConfigKeyTailnet:  syntheticTailnet,
		meshvpn.ConfigKeyTags:     "tag:acme-workstation",
		meshvpn.ConfigKeyHostname: "acme-ws-001",
	}})
	if err != nil {
		t.Fatalf("Plan(failStart): %v", err)
	}
	if err := engFail.Apply(ctx, uFail, planFail); err == nil {
		t.Fatalf("expected Apply error on failStart")
	}
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("configPath must not exist after failStart rollback, got err=%v", err)
	}

	// 2. Already-running daemon + existing config -> ApplyPrefs runs, no handover when matched,
	// and Verify catches wrong tailnet, missing tag, and wrong hostname.
	origCfg := meshvpn.RenderConfigRecord(meshvpn.ConfigRecord{
		SchemaVersion:   1,
		Tailnet:         syntheticTailnet,
		Tags:            []string{"tag:acme-workstation"},
		Hostname:        "acme-ws-001",
		WasDaemonActive: true,
	})
	if err := os.WriteFile(configPath, origCfg, 0o600); err != nil {
		t.Fatalf("write origCfg: %v", err)
	}
	if err := os.Chmod(configPath, 0o640); err != nil { //nolint:gosec // test fixture verifying mode preservation on revert
		t.Fatalf("chmod origCfg: %v", err)
	}

	runningHost := &fakeHost{
		OSHost:       meshvpn.NewOSHost(meshvpn.WithConfigPath(configRel), meshvpn.WithOS("linux")),
		root:         fsRoot,
		daemonActive: true,
		status: meshvpn.TailscaleStatus{
			BackendState:   "Running",
			CurrentTailnet: syntheticTailnet,
			HostName:       "acme-ws-002",
			Tags:           []string{"tag:acme-workstation"},
			MeshIPs:        []string{syntheticIP},
		},
	}
	uRun := meshvpn.New(runningHost)
	sink := &recordingSink{}
	engRun, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockPath,
		Root:            fsRoot,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, realTmp),
		Scope:           contract.ScopeUser,
		Sink:            sink,
		Providers:       map[contract.StateProviderName]contract.StateProvider{meshvpn.ProviderName: uRun.Provider()},
		Containment:     platformtest.NewContainment(platformtest.NewProcessTable("boot-epc016-run")),
		Inspector:       fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc016-run"}},
	})
	if err != nil {
		t.Fatalf("engine.New(run): %v", err)
	}
	planRun, err := engRun.Plan(ctx, uRun, contract.Inputs{Config: map[contract.ConfigKey]string{
		meshvpn.ConfigKeyTailnet:   syntheticTailnet,
		meshvpn.ConfigKeyTags:      "tag:acme-workstation",
		meshvpn.ConfigKeyHostname:  "acme-ws-002",
		meshvpn.ConfigKeyAcceptDNS: "on",
	}})
	if err != nil {
		t.Fatalf("Plan(run): %v", err)
	}
	if len(planRun.CannotUndo) == 0 || !strings.Contains(planRun.CannotUndo[0], "tailscale set") {
		t.Fatalf("expected CannotUndo to declare tailscale set pref changes, got %v", planRun.CannotUndo)
	}
	if err := engRun.Apply(ctx, uRun, planRun); err != nil {
		t.Fatalf("Apply(run): %v", err)
	}
	if runningHost.prefsApplied != 1 {
		t.Fatalf("expected ApplyPrefs called once, got %d", runningHost.prefsApplied)
	}
	for _, ev := range sink.events {
		if ev.Kind == contract.EventHandover {
			t.Fatalf("unexpected EventHandover when already signed in and matching: %+v", ev)
		}
	}

	// Verify MUST fail on wrong tailnet, missing tag, and wrong hostname!
	for _, tc := range []struct {
		name string
		st   meshvpn.TailscaleStatus
	}{
		{"wrong_tailnet", meshvpn.TailscaleStatus{BackendState: "Running", CurrentTailnet: "other.example.invalid", HostName: "acme-ws-002", Tags: []string{"tag:acme-workstation"}, MeshIPs: []string{syntheticIP}}},
		{"missing_tag", meshvpn.TailscaleStatus{BackendState: "Running", CurrentTailnet: syntheticTailnet, HostName: "acme-ws-002", Tags: []string{"tag:other"}, MeshIPs: []string{syntheticIP}}},
		{"wrong_hostname", meshvpn.TailscaleStatus{BackendState: "Running", CurrentTailnet: syntheticTailnet, HostName: "wrong-host", Tags: []string{"tag:acme-workstation"}, MeshIPs: []string{syntheticIP}}},
	} {
		runningHost.status = tc.st
		res, err := uRun.Verify(ctx, planRun)
		if err != nil || res.Outcome != contract.OutcomeFailed {
			t.Fatalf("Verify(%s) = (%q, %v), want OutcomeFailed", tc.name, res.Outcome, err)
		}
	}

	// 3. ActionReplace revert: missing backup MUST fail closed with ErrBackupMissing;
	// valid backup MUST restore origCfg with mode 0640 and keep daemon running!
	receiptFiles, _ := os.ReadDir(filepath.Join(journalDir, "receipts"))
	var replaceReceipt contract.Receipt
	for _, rf := range receiptFiles {
		raw, _ := os.ReadFile(filepath.Join(journalDir, "receipts", rf.Name())) //nolint:gosec // temp receipt
		var cand contract.Receipt
		if err := json.Unmarshal(raw, &cand); err == nil {
			for _, ch := range cand.Changes {
				if ch.Target == configRel && ch.Action == contract.ActionReplace {
					replaceReceipt = cand
				}
			}
		}
	}
	if replaceReceipt.RunID == "" {
		t.Fatalf("expected ActionReplace receipt")
	}

	emptyTx := &revertTx{root: fsRoot, declared: map[string]bool{configRel: true}, declaredKeys: map[contract.StateKey]bool{meshvpn.StateKeyDaemon: true}}
	if err := meshvpn.New(runningHost).Revert(ctx, emptyTx, replaceReceipt); !errors.Is(err, meshvpn.ErrBackupMissing) {
		t.Fatalf("Revert(missing backup) = %v, want ErrBackupMissing", err)
	}

	backupDir := filepath.Join(journalDir, "backups", string(replaceReceipt.RunID))
	rawMan, _ := os.ReadFile(filepath.Join(backupDir, "manifest.json")) //nolint:gosec // temp manifest
	var engMan engine.Manifest
	_ = json.Unmarshal(rawMan, &engMan)
	rtx := &revertTx{
		root:         fsRoot,
		declared:     map[string]bool{configRel: true},
		declaredKeys: map[contract.StateKey]bool{meshvpn.StateKeyDaemon: true},
		backups:      map[contract.BackupRef][]byte{},
		backupMeta:   map[contract.BackupRef]meshvpn.FileMetadata{},
	}
	for _, ch := range replaceReceipt.Changes {
		if ch.Action == contract.ActionReplace && ch.Target == configRel {
			for _, en := range engMan.Entries {
				if en.Kind == engine.KindFile && en.Path == configRel {
					b, _ := os.ReadFile(filepath.Join(backupDir, en.Data)) //nolint:gosec // temp backup
					rtx.backups[ch.Backup] = b
					rtx.backupMeta[ch.Backup] = meshvpn.FileMetadata{
						Mode:  en.Mode,
						Owner: contract.Owner{UID: en.UID, GID: en.GID},
					}
				}
			}
		}
	}
	if err := meshvpn.New(runningHost).Revert(ctx, rtx, replaceReceipt); err != nil {
		t.Fatalf("Revert(replace): %v", err)
	}
	if got, _ := os.ReadFile(configPath); !bytes.Equal(got, origCfg) { //nolint:gosec // temp file
		t.Fatalf("configPath not restored byte-for-byte")
	}
	if info, err := os.Stat(configPath); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("restored mode = %o (err=%v), want 0640", info.Mode().Perm(), err)
	}
	if !runningHost.daemonActive {
		t.Fatalf("originally active daemon must stay running on replace revert")
	}
}
