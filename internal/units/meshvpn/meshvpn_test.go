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
	daemonActive   bool
	status         meshvpn.TailscaleStatus
	prefsApplied   int
	failStart      bool
	failStopOnce   bool
	stopFailedOnce bool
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
	declared   map[string]bool
	backups    map[contract.BackupRef][]byte
	backupMeta map[contract.BackupRef]meshvpn.FileMetadata
	failPath   string
	failedOnce map[string]bool
	events     []contract.Event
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

func (r *revertTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	if !r.declared[path] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if r.shouldFail(path) {
		return errors.New("injected mid-revert write interruption")
	}
	if err := os.WriteFile(path, data, perm); err != nil {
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

func TestConfigValidationAndStatusJSONParsing(t *testing.T) {
	t.Parallel()
	const syntheticTailnet = "acme-lab.example.invalid"

	// Reject unresolved "ask", missing tags, bad tag prefix, and bad boolean.
	for _, tc := range []struct {
		name string
		in   map[contract.ConfigKey]string
	}{
		{"ask_tailnet", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: "ask", meshvpn.ConfigKeyTags: "tag:acme-ws"}},
		{"missing_tags", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: syntheticTailnet}},
		{"bad_tag_prefix", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: syntheticTailnet, meshvpn.ConfigKeyTags: "acme-ws"}},
		{"bad_hostname", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: syntheticTailnet, meshvpn.ConfigKeyTags: "tag:acme-ws", meshvpn.ConfigKeyHostname: "-bad"}},
		{"bad_accept_dns", map[contract.ConfigKey]string{meshvpn.ConfigKeyTailnet: syntheticTailnet, meshvpn.ConfigKeyTags: "tag:acme-ws", meshvpn.ConfigKeyAcceptDNS: "maybe"}},
	} {
		if _, _, err := meshvpn.ParseConfig(tc.in); !errors.Is(err, meshvpn.ErrInvalidConfig) {
			t.Fatalf("ParseConfig(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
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
	etcDir := filepath.Join(realTmp, "etc-wskit")
	journalDir := filepath.Join(realTmp, "journal")
	lockPath := filepath.Join(realTmp, "host.lock")
	for _, d := range []string{etcDir, journalDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	const syntheticTailnet = "acme-lab.example.invalid"
	syntheticIP := netip.AddrFrom4([4]byte{198, 51, 100, 10}).String()
	configPath := filepath.Join(etcDir, "mesh-vpn.toml")

	fh := &fakeHost{
		OSHost:       meshvpn.NewOSHost(meshvpn.WithConfigPath(configPath), meshvpn.WithOS("linux")),
		daemonActive: false,
		status:       meshvpn.TailscaleStatus{BackendState: "NeedsLogin"},
	}
	u := meshvpn.New(fh)
	sink := &recordingSink{}
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    lockPath,
		Scope:       contract.ScopeRoot,
		Sink:        sink,
		Providers:   map[contract.StateProviderName]contract.StateProvider{meshvpn.ProviderName: u.Provider()},
		Containment: platformtest.NewContainment(platformtest.NewProcessTable("boot-epc016-mv")),
		Inspector:   fakeInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-epc016-mv"}},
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

	// Assert interactive sign-in hand-over event was emitted!
	sawHandover := false
	for _, ev := range sink.events {
		if ev.Kind == contract.EventHandover && ev.Unit == contract.UnitMeshVPN && strings.Contains(ev.Text, "sudo tailscale up") {
			sawHandover = true
		}
	}
	if !sawHandover {
		t.Fatalf("expected EventHandover for interactive sign-in, got events=%+v", sink.events)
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
	rtx := &revertTx{declared: map[string]bool{}}
	for _, p := range desc.OwnedPaths {
		rtx.declared[p] = true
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
	rtx.failPath = configPath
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
	// Repeat Revert MUST be idempotent.
	if err := meshvpn.New(fh).Revert(ctx, rtx, receipt); err != nil {
		t.Fatalf("idempotent repeat Revert: %v", err)
	}
}
