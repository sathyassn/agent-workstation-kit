package remotedesktop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	// StateKeyNXService is the state key for the Linux NoMachine service
	// mask/enablement/running state recorded through contract.ProviderUnitMasks.
	StateKeyNXService contract.StateKey = "remotedesktop.nxserver"

	// ServiceStateReleased is passed to tx.SetState to unmask and start nxserver.
	ServiceStateReleased = "released"

	serviceSnapshotVer = 1
	defaultFilePerm    = fs.FileMode(0o644)
	maxCachedPlans     = 32
)

// Check names reported by Verify.
const (
	CheckServerCfg     = "remote_desktop.server_cfg"
	CheckNodeCfg       = "remote_desktop.node_cfg"
	CheckFirewall      = "remote_desktop.firewall"
	CheckServiceActive = "remote_desktop.service_active"
	CheckMacOSSharing  = "remote_desktop.macos_screen_sharing"
)

// BackupReader is the optional capability on a revert transaction that exposes
// verified backup bytes recorded by the engine.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaReader is an optional capability on a revert transaction that
// exposes recorded file mode and owner metadata for a backup ref.
type BackupMetaReader interface {
	BackupMode(ref contract.BackupRef) (fs.FileMode, bool)
	BackupOwner(ref contract.BackupRef) (contract.Owner, bool)
}

// FileState is a read-only snapshot of a configuration file or directory.
type FileState struct {
	Exists   bool
	Regular  bool
	Symlink  bool
	Mode     fs.FileMode
	HasOwner bool
	Owner    contract.Owner
	Data     []byte
}

// ServiceSnapshot captures the Linux NoMachine service state before Apply.
type ServiceSnapshot struct {
	Version int  `json:"version"`
	Masked  bool `json:"masked"`
	Enabled bool `json:"enabled"`
	Active  bool `json:"active"`
}

// ServiceController abstracts Linux nxserver.service control so tests can
// inject deterministic fakes without invoking real systemd.
type ServiceController interface {
	Masked(ctx context.Context) (bool, error)
	Enabled(ctx context.Context) (bool, error)
	Active(ctx context.Context) (bool, error)
	Release(ctx context.Context) error
	Restore(ctx context.Context, snap ServiceSnapshot) error
	Reload(ctx context.Context) error
}

// FirewallChecker reports whether the host firewall is active with default-deny
// inbound policy before remote desktop is released.
type FirewallChecker interface {
	FirewallActive(ctx context.Context) (bool, error)
}

// S5BarrierChecker reports whether the S5 dead-man disarm barrier has completed.
type S5BarrierChecker interface {
	S5Disarmed(ctx context.Context) (bool, error)
}

// MacOSScreenSharingStatus describes live macOS Screen Sharing state.
type MacOSScreenSharingStatus struct {
	Enabled        bool
	LockOnExit     bool
	CurtainCapable bool
	Detail         string
}

// MacOSScreenSharingChecker inspects macOS Screen Sharing state.
type MacOSScreenSharingChecker interface {
	CheckScreenSharing(ctx context.Context) (MacOSScreenSharingStatus, error)
}

// ServiceStateProvider implements contract.StateProvider for nxserver.service.
type ServiceStateProvider struct {
	svc ServiceController
}

var _ contract.StateProvider = (*ServiceStateProvider)(nil)

// NewServiceStateProvider constructs a StateProvider backed by svc.
func NewServiceStateProvider(svc ServiceController) *ServiceStateProvider {
	return &ServiceStateProvider{svc: svc}
}

// Name returns contract.ProviderUnitMasks.
func (p *ServiceStateProvider) Name() contract.StateProviderName {
	return contract.ProviderUnitMasks
}

// Read returns the current JSON-encoded ServiceSnapshot for StateKeyNXService.
func (p *ServiceStateProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeyNXService {
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	snap, err := p.readSnapshot(ctx)
	if err != nil {
		return contract.State{}, err
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return contract.State{}, fmt.Errorf("marshal nxserver state: %w", err)
	}
	return contract.State{Value: string(raw)}, nil
}

// Write applies ServiceStateReleased (calling Release) or restores a JSON
// ServiceSnapshot (calling Restore).
func (p *ServiceStateProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if key != StateKeyNXService {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	if p.svc == nil {
		return fmt.Errorf("%w: no remote-desktop service controller configured", ErrInvalidConfig)
	}
	if want.Value == ServiceStateReleased {
		if err := p.svc.Release(ctx); err != nil {
			return fmt.Errorf("release nxserver service: %w", err)
		}
		return nil
	}
	snap, err := parseServiceSnapshot([]byte(want.Value))
	if err != nil {
		return err
	}
	if err := p.svc.Restore(ctx, snap); err != nil {
		return fmt.Errorf("restore nxserver service: %w", err)
	}
	return nil
}

// Snapshot captures the current nxserver service state for engine rollback.
func (p *ServiceStateProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	snap, err := p.readSnapshot(ctx)
	if err != nil {
		return contract.Snapshot{}, err
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal nxserver snapshot: %w", err)
	}
	return contract.Snapshot{Provider: p.Name(), Data: raw}, nil
}

// Restore restores nxserver service state from s.
func (p *ServiceStateProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	if p.svc == nil {
		return fmt.Errorf("%w: no remote-desktop service controller configured", ErrInvalidConfig)
	}
	snap, err := parseServiceSnapshot(s.Data)
	if err != nil {
		return err
	}
	if err := p.svc.Restore(ctx, snap); err != nil {
		return fmt.Errorf("restore nxserver snapshot: %w", err)
	}
	return nil
}

func (p *ServiceStateProvider) readSnapshot(ctx context.Context) (ServiceSnapshot, error) {
	if p.svc == nil {
		return ServiceSnapshot{}, fmt.Errorf("%w: no remote-desktop service controller configured", ErrInvalidConfig)
	}
	masked, err := p.svc.Masked(ctx)
	if err != nil {
		return ServiceSnapshot{}, fmt.Errorf("read nxserver masked: %w", err)
	}
	enabled, err := p.svc.Enabled(ctx)
	if err != nil {
		return ServiceSnapshot{}, fmt.Errorf("read nxserver enabled: %w", err)
	}
	active, err := p.svc.Active(ctx)
	if err != nil {
		return ServiceSnapshot{}, fmt.Errorf("read nxserver active: %w", err)
	}
	return ServiceSnapshot{
		Version: serviceSnapshotVer,
		Masked:  masked,
		Enabled: enabled,
		Active:  active,
	}, nil
}

func parseServiceSnapshot(raw []byte) (ServiceSnapshot, error) {
	var snap ServiceSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return ServiceSnapshot{}, fmt.Errorf("%w: invalid nxserver snapshot: %w", ErrInvalidConfig, err)
	}
	if snap.Version != serviceSnapshotVer {
		return ServiceSnapshot{}, fmt.Errorf("%w: unsupported nxserver snapshot version %d", ErrInvalidConfig, snap.Version)
	}
	return snap, nil
}

// Host abstracts OS interactions for the remote-desktop unit.
type Host interface {
	OS() string
	ServerCfgPath() string
	NodeCfgPath() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	FirewallActive(ctx context.Context) (bool, error)
	S5Disarmed(ctx context.Context) (bool, error)
	ServiceStateProvider() contract.StateProvider
	IsServiceMasked(ctx context.Context) (bool, error)
	IsServiceActive(ctx context.Context) (bool, error)
	ReloadService(ctx context.Context) error
	CheckMacOSScreenSharing(ctx context.Context) (MacOSScreenSharingStatus, error)
}

// OSHost is the default Host implementation.
type OSHost struct {
	osName        string
	serverCfgPath string
	nodeCfgPath   string
	owner         *contract.Owner
	firewall      FirewallChecker
	s5Barrier     S5BarrierChecker
	svc           ServiceController
	svcProv       contract.StateProvider
	macSharing    MacOSScreenSharingChecker
}

// Option customises an OSHost.
type Option func(*OSHost)

// WithServerCfgPath overrides the default NoMachine server.cfg path.
func WithServerCfgPath(path string) Option {
	return func(h *OSHost) { h.serverCfgPath = path }
}

// WithNodeCfgPath overrides the default NoMachine node.cfg path.
func WithNodeCfgPath(path string) Option {
	return func(h *OSHost) { h.nodeCfgPath = path }
}

// WithOwner overrides the file owner used for tx.WriteFile (root 0:0 by default).
func WithOwner(owner contract.Owner) Option {
	return func(h *OSHost) {
		o := owner
		h.owner = &o
	}
}

// WithFirewallChecker injects the firewall readiness check.
func WithFirewallChecker(c FirewallChecker) Option {
	return func(h *OSHost) { h.firewall = c }
}

// WithS5BarrierChecker injects the S5 dead-man disarm barrier check.
func WithS5BarrierChecker(c S5BarrierChecker) Option {
	return func(h *OSHost) { h.s5Barrier = c }
}

// WithServiceController injects the Linux nxserver service controller.
func WithServiceController(c ServiceController) Option {
	return func(h *OSHost) { h.svc = c }
}

// WithServiceStateProvider injects the contract.StateProvider for nxserver.
func WithServiceStateProvider(p contract.StateProvider) Option {
	return func(h *OSHost) { h.svcProv = p }
}

// WithMacOSScreenSharingChecker injects the macOS Screen Sharing checker.
func WithMacOSScreenSharingChecker(c MacOSScreenSharingChecker) Option {
	return func(h *OSHost) { h.macSharing = c }
}

// NewOSHost constructs an OSHost for osName (OSLinux or OSMacOS).
func NewOSHost(osName string, opts ...Option) *OSHost {
	h := &OSHost{
		osName:        osName,
		serverCfgPath: DefaultLinuxServerCfgPath,
		nodeCfgPath:   DefaultLinuxNodeCfgPath,
	}
	if osName == OSMacOS {
		h.serverCfgPath = DefaultMacOSServerCfgPath
		h.nodeCfgPath = DefaultMacOSNodeCfgPath
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if h.svcProv == nil && h.svc != nil {
		h.svcProv = NewServiceStateProvider(h.svc)
	}
	return h
}

// OS returns the host operating system name.
func (h *OSHost) OS() string { return h.osName }

// ServerCfgPath returns the effective NoMachine server.cfg path.
func (h *OSHost) ServerCfgPath() string { return h.serverCfgPath }

// NodeCfgPath returns the effective NoMachine node.cfg path.
func (h *OSHost) NodeCfgPath() string { return h.nodeCfgPath }

// Owner returns the target file owner (0:0 by default for root scope).
func (h *OSHost) Owner(context.Context) (contract.Owner, error) {
	if h.owner != nil {
		return *h.owner, nil
	}
	return contract.Owner{UID: 0, GID: 0}, nil
}

// ReadFile inspects path without following symlinks and reads regular file bytes.
func (h *OSHost) ReadFile(_ context.Context, path string) (FileState, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileState{Exists: false}, nil
		}
		return FileState{}, fmt.Errorf("lstat %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return FileState{Exists: true, Symlink: true, Mode: fi.Mode().Perm()}, nil
	}
	if !fi.Mode().IsRegular() {
		return FileState{Exists: true, Regular: false, Mode: fi.Mode().Perm()}, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // configured NoMachine config path inspected after lstat
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	fsState := FileState{
		Exists:  true,
		Regular: true,
		Mode:    fi.Mode().Perm(),
		Data:    data,
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		fsState.HasOwner = true
		fsState.Owner = contract.Owner{UID: int(st.Uid), GID: int(st.Gid)}
	}
	return fsState, nil
}

// FirewallActive reports whether the host firewall is active (fails closed if
// no FirewallChecker is configured).
func (h *OSHost) FirewallActive(ctx context.Context) (bool, error) {
	if h.firewall == nil {
		return false, nil
	}
	active, err := h.firewall.FirewallActive(ctx)
	if err != nil {
		return false, fmt.Errorf("check firewall active: %w", err)
	}
	return active, nil
}

// S5Disarmed reports whether the S5 dead-man barrier is disarmed (fails closed
// if no S5BarrierChecker is configured).
func (h *OSHost) S5Disarmed(ctx context.Context) (bool, error) {
	if h.s5Barrier == nil {
		return false, nil
	}
	disarmed, err := h.s5Barrier.S5Disarmed(ctx)
	if err != nil {
		return false, fmt.Errorf("check S5 disarm barrier: %w", err)
	}
	return disarmed, nil
}

// ServiceStateProvider returns the StateProvider for nxserver.service.
func (h *OSHost) ServiceStateProvider() contract.StateProvider { return h.svcProv }

// IsServiceMasked reports whether nxserver.service is masked.
func (h *OSHost) IsServiceMasked(ctx context.Context) (bool, error) {
	if h.svc == nil {
		return false, fmt.Errorf("%w: no remote-desktop service controller configured", ErrInvalidConfig)
	}
	masked, err := h.svc.Masked(ctx)
	if err != nil {
		return false, fmt.Errorf("check nxserver masked: %w", err)
	}
	return masked, nil
}

// IsServiceActive reports whether nxserver.service is active.
func (h *OSHost) IsServiceActive(ctx context.Context) (bool, error) {
	if h.svc == nil {
		return false, fmt.Errorf("%w: no remote-desktop service controller configured", ErrInvalidConfig)
	}
	active, err := h.svc.Active(ctx)
	if err != nil {
		return false, fmt.Errorf("check nxserver active: %w", err)
	}
	return active, nil
}

// ReloadService reloads nxserver.service after configuration changes.
func (h *OSHost) ReloadService(ctx context.Context) error {
	if h.svc == nil {
		return fmt.Errorf("%w: no remote-desktop service controller configured", ErrInvalidConfig)
	}
	if err := h.svc.Reload(ctx); err != nil {
		return fmt.Errorf("reload nxserver service: %w", err)
	}
	return nil
}

// CheckMacOSScreenSharing inspects macOS Screen Sharing state (fails closed if
// no checker is configured).
func (h *OSHost) CheckMacOSScreenSharing(ctx context.Context) (MacOSScreenSharingStatus, error) {
	if h.macSharing == nil {
		return MacOSScreenSharingStatus{
			Enabled: false,
			Detail:  "macOS Screen Sharing checker is not wired",
		}, nil
	}
	st, err := h.macSharing.CheckScreenSharing(ctx)
	if err != nil {
		return MacOSScreenSharingStatus{}, fmt.Errorf("check macOS Screen Sharing: %w", err)
	}
	return st, nil
}

type planBundle struct {
	cfg          Config
	serverPath   string
	nodePath     string
	serverBefore FileState
	nodeBefore   FileState
	serverWant   []byte
	nodeWant     []byte
	notices      []string
	changes      []contract.Change
}

// Unit implements contract.Unit for contract.UnitRemoteDesktop (EPC-017).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a remote-desktop Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitRemoteDesktop.
func (u *Unit) ID() contract.UnitID { return contract.UnitRemoteDesktop }

// Describe returns static metadata, owned paths, and owned state keys.
func (u *Unit) Describe(context.Context) (contract.Description, error) {
	if u.host.OS() == OSMacOS {
		return contract.Description{
			Unit:           u.ID(),
			Scope:          contract.ScopeRoot,
			DependsOn:      []contract.UnitID{},
			Capabilities:   []contract.Capability{},
			OwnedPaths:     []string{},
			OwnedStateKeys: []contract.StateKey{},
			Irreversible:   []string{},
			DeclaredEnv:    []string{},
		}, nil
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitPackages, contract.UnitFirewall},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.host.ServerCfgPath(), u.host.NodeCfgPath()},
		OwnedStateKeys: []contract.StateKey{StateKeyNXService},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// StatusWithReceipt reports Status, with no drift until the kit holds a
// verified receipt for this unit: a configuration the kit has not changed yet
// has not drifted from anything the kit left there.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	st, err := u.Status(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	if last == nil {
		st.Drift = []string{}
	}
	return st, nil
}

// Status reports whether the remote-desktop configuration is applied and
// detects live directive and service drift on Linux or privacy drift on macOS.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	cfg := u.latestConfig()
	if u.host.OS() == OSMacOS {
		st, err := u.host.CheckMacOSScreenSharing(ctx)
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		drift := []string{}
		if st.Enabled && cfg.Privacy && !st.LockOnExit {
			drift = append(drift, "macOS Screen Sharing lock-on-disconnect is not enabled")
		}
		return contract.Status{Unit: u.ID(), Applied: st.Enabled, Drift: drift}, nil
	}

	drift := []string{}
	srv, err := u.host.ReadFile(ctx, u.host.ServerCfgPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if !srv.Exists || !srv.Regular || srv.Symlink {
		drift = append(drift, u.host.ServerCfgPath()+" missing or not a regular file")
	} else {
		for _, iss := range CheckNXDirectives(srv.Data, DesiredServerDirectives(cfg)) {
			drift = append(drift, "server.cfg: "+iss)
		}
	}

	node, err := u.host.ReadFile(ctx, u.host.NodeCfgPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if !node.Exists || !node.Regular || node.Symlink {
		drift = append(drift, u.host.NodeCfgPath()+" missing or not a regular file")
	} else {
		for _, iss := range CheckNXDirectives(node.Data, DesiredNodeDirectives(cfg)) {
			drift = append(drift, "node.cfg: "+iss)
		}
	}

	masked, err := u.host.IsServiceMasked(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if masked {
		drift = append(drift, "nxserver service is masked")
	}
	active, err := u.host.IsServiceActive(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if !active {
		drift = append(drift, "nxserver service is not active")
	}

	applied := srv.Exists && srv.Regular && !srv.Symlink &&
		node.Exists && node.Regular && !node.Symlink && !masked && active
	return contract.Status{Unit: u.ID(), Applied: applied, Drift: drift}, nil
}

// Plan validates settings, checks firewall and S5 disarm prerequisites on Linux
// (side-effect-free), computes file/service changes, and caches the plan.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	osName := u.host.OS()
	cfg, nonDefaults, err := ParseConfig(osName, in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	notices := PlanNotices(cfg)

	if osName == OSMacOS {
		blockers := []string{}
		fwActive, err := u.host.FirewallActive(ctx)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if !fwActive {
			blockers = append(blockers, "firewall must be active before enabling macOS Screen Sharing")
		}
		b := planBundle{
			cfg:     cfg,
			notices: notices,
			changes: []contract.Change{},
		}
		planID, planDigest := computePlanID(b)
		u.cachePlan(planID, b)
		return contract.Plan{
			ID:          planID,
			Unit:        u.ID(),
			Digest:      planDigest,
			Changes:     []contract.Change{},
			NonDefaults: nonDefaults,
			BlockedBy:   blockers,
			CannotUndo:  []string{},
		}, nil
	}

	serverPath := u.host.ServerCfgPath()
	nodePath := u.host.NodeCfgPath()

	blockers := []string{}
	fwActive, err := u.host.FirewallActive(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !fwActive {
		blockers = append(blockers, "firewall must be active with default-deny policy before releasing remote desktop")
	}
	s5Done, err := u.host.S5Disarmed(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !s5Done {
		blockers = append(blockers, "S5 dead-man disarm barrier must be completed before releasing remote desktop")
	}

	srvBefore, err := u.host.ReadFile(ctx, serverPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !srvBefore.Exists {
		blockers = append(blockers, serverPath+" does not exist (install NoMachine package first)")
	} else if srvBefore.Symlink || !srvBefore.Regular {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, serverPath)
	}

	nodeBefore, err := u.host.ReadFile(ctx, nodePath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !nodeBefore.Exists {
		blockers = append(blockers, nodePath+" does not exist (install NoMachine package first)")
	} else if nodeBefore.Symlink || !nodeBefore.Regular {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, nodePath)
	}

	srvWant := RenderNXConfig(srvBefore.Data, DesiredServerDirectives(cfg))
	nodeWant := RenderNXConfig(nodeBefore.Data, DesiredNodeDirectives(cfg))

	changes := []contract.Change{
		fileChange(serverPath, srvBefore, srvWant),
		fileChange(nodePath, nodeBefore, nodeWant),
		{
			Target: string(contract.ProviderUnitMasks) + ":" + string(StateKeyNXService),
			Action: contract.ActionSet,
			Risk:   contract.RiskMedium,
		},
	}

	b := planBundle{
		cfg:          cfg,
		serverPath:   serverPath,
		nodePath:     nodePath,
		serverBefore: srvBefore,
		nodeBefore:   nodeBefore,
		serverWant:   srvWant,
		nodeWant:     nodeWant,
		notices:      notices,
		changes:      slices.Clone(changes),
	}
	planID, planDigest := computePlanID(b)
	u.cachePlan(planID, b)

	return contract.Plan{
		ID:          planID,
		Unit:        u.ID(),
		Digest:      planDigest,
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   blockers,
		CannotUndo:  []string{},
	}, nil
}

// CheckPreconditions verifies live host facts for an approved root plan under
// the engine's host and journal locks before Apply mutates the target.
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() || !slices.Equal(p.Changes, b.changes) {
		return fmt.Errorf("preconditions %s: %w: plan does not match approved change set", u.ID(), ErrPlanDrifted)
	}
	if b.cfg.OS == OSMacOS {
		fwActive, err := u.host.FirewallActive(ctx)
		if err != nil {
			return fmt.Errorf("preconditions %s: %w", u.ID(), err)
		}
		if !fwActive {
			return fmt.Errorf("preconditions %s: %w", u.ID(), ErrFirewallRequired)
		}
		return nil
	}
	fwActive, err := u.host.FirewallActive(ctx)
	if err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if !fwActive {
		return fmt.Errorf("preconditions %s: %w", u.ID(), ErrFirewallRequired)
	}
	s5Done, err := u.host.S5Disarmed(ctx)
	if err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if !s5Done {
		return fmt.Errorf("preconditions %s: %w", u.ID(), ErrS5DisarmRequired)
	}
	if !b.serverBefore.Exists {
		return fmt.Errorf("preconditions %s: %w: %s does not exist (install NoMachine first)", u.ID(), ErrInvalidConfig, b.serverPath)
	}
	if !b.nodeBefore.Exists {
		return fmt.Errorf("preconditions %s: %w: %s does not exist (install NoMachine first)", u.ID(), ErrInvalidConfig, b.nodePath)
	}
	if err := verifyPreApplyState(ctx, u.host, b.serverPath, b.serverBefore); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if err := verifyPreApplyState(ctx, u.host, b.nodePath, b.nodeBefore); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if u.host.ServiceStateProvider() == nil {
		return fmt.Errorf("preconditions %s: %w: no remote-desktop service state provider configured", u.ID(), ErrInvalidConfig)
	}
	return nil
}

// Apply enforces the firewall and S5 disarm gates before mutating disk or
// service state, updates NoMachine server.cfg and node.cfg via tx.WriteFile,
// releases nxserver via tx.SetState, and emits operator notices/hand-overs.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() || !slices.Equal(p.Changes, b.changes) {
		return fmt.Errorf("apply %s: %w: plan does not match approved change set", u.ID(), ErrPlanDrifted)
	}

	if b.cfg.OS == OSMacOS {
		fwActive, err := u.host.FirewallActive(ctx)
		if err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		if !fwActive {
			return fmt.Errorf("apply %s: %w", u.ID(), ErrFirewallRequired)
		}
		emitNotices(tx, u.ID(), b.notices)
		tx.Emit(contract.Event{
			Kind: contract.EventHandover,
			Unit: u.ID(),
			Text: macOSScreenSharingHandover(b.cfg),
		})
		return nil
	}

	// Re-check firewall and S5 disarm gates live before any file or service mutation.
	fwActive, err := u.host.FirewallActive(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if !fwActive {
		return fmt.Errorf("apply %s: %w", u.ID(), ErrFirewallRequired)
	}
	s5Done, err := u.host.S5Disarmed(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if !s5Done {
		return fmt.Errorf("apply %s: %w", u.ID(), ErrS5DisarmRequired)
	}
	if !b.serverBefore.Exists {
		return fmt.Errorf("apply %s: %w: %s does not exist (install NoMachine first)", u.ID(), ErrInvalidConfig, b.serverPath)
	}
	if !b.nodeBefore.Exists {
		return fmt.Errorf("apply %s: %w: %s does not exist (install NoMachine first)", u.ID(), ErrInvalidConfig, b.nodePath)
	}

	if err := verifyPreApplyState(ctx, u.host, b.serverPath, b.serverBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := verifyPreApplyState(ctx, u.host, b.nodePath, b.nodeBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	svcProv := u.host.ServiceStateProvider()
	if svcProv == nil {
		return fmt.Errorf("apply %s: %w: no remote-desktop service state provider configured", u.ID(), ErrInvalidConfig)
	}
	defaultOwner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}

	filesWritten := false
	if !bytes.Equal(b.serverBefore.Data, b.serverWant) {
		perm := modeOrDefault(b.serverBefore)
		owner := ownerOrDefault(b.serverBefore, defaultOwner)
		if err := tx.WriteFile(ctx, b.serverPath, b.serverWant, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.serverPath, err)
		}
		filesWritten = true
	}
	if !bytes.Equal(b.nodeBefore.Data, b.nodeWant) {
		perm := modeOrDefault(b.nodeBefore)
		owner := ownerOrDefault(b.nodeBefore, defaultOwner)
		if err := tx.WriteFile(ctx, b.nodePath, b.nodeWant, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.nodePath, err)
		}
		filesWritten = true
	}

	wasActive, err := u.host.IsServiceActive(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := tx.SetState(ctx, svcProv, StateKeyNXService, contract.State{Value: ServiceStateReleased}); err != nil {
		return fmt.Errorf("apply %s: release nxserver: %w", u.ID(), err)
	}
	if filesWritten && wasActive {
		if err := u.host.ReloadService(ctx); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}

	emitNotices(tx, u.ID(), b.notices)
	tx.Emit(contract.Event{
		Kind: contract.EventHandover,
		Unit: u.ID(),
		Text: linuxNoMachineHandover(b.cfg, b.serverWant),
	})
	return nil
}

// Verify checks live NoMachine directives, firewall status, and unmasked/active
// nxserver state on Linux, or live Screen Sharing status on macOS.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	if b.cfg.OS == OSMacOS {
		st, err := u.host.CheckMacOSScreenSharing(ctx)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		var issues []string
		if !st.Enabled {
			if st.Detail != "" {
				issues = append(issues, st.Detail)
			} else {
				issues = append(issues, "macOS Screen Sharing is not enabled")
			}
		} else if b.cfg.Privacy && !st.LockOnExit {
			issues = append(issues, "macOS Screen Sharing lock-on-disconnect is not enabled (required when remote_desktop.privacy=on)")
		}
		ok := len(issues) == 0
		outcome := contract.OutcomeVerified
		if !ok {
			outcome = contract.OutcomeFailed
		}
		return contract.Result{
			Unit:    u.ID(),
			Outcome: outcome,
			Checks: []contract.CheckResult{
				{Name: CheckMacOSSharing, OK: ok, Detail: detailOrOK(issues)},
			},
		}, nil
	}

	var srvIssues []string
	srvCur, err := u.host.ReadFile(ctx, b.serverPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !srvCur.Exists || !srvCur.Regular || srvCur.Symlink {
		srvIssues = append(srvIssues, b.serverPath+" missing or not a regular file")
	} else {
		srvIssues = append(srvIssues, CheckNXDirectives(srvCur.Data, DesiredServerDirectives(b.cfg))...)
	}

	var nodeIssues []string
	nodeCur, err := u.host.ReadFile(ctx, b.nodePath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !nodeCur.Exists || !nodeCur.Regular || nodeCur.Symlink {
		nodeIssues = append(nodeIssues, b.nodePath+" missing or not a regular file")
	} else {
		nodeIssues = append(nodeIssues, CheckNXDirectives(nodeCur.Data, DesiredNodeDirectives(b.cfg))...)
	}

	var fwIssues []string
	fwActive, err := u.host.FirewallActive(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !fwActive {
		fwIssues = append(fwIssues, "firewall is not active")
	}

	var svcIssues []string
	masked, err := u.host.IsServiceMasked(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if masked {
		svcIssues = append(svcIssues, "nxserver service is still masked")
	}
	active, err := u.host.IsServiceActive(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !active {
		svcIssues = append(svcIssues, "nxserver service is not active")
	}

	checks := []contract.CheckResult{
		{Name: CheckServerCfg, OK: len(srvIssues) == 0, Detail: detailOrOK(srvIssues)},
		{Name: CheckNodeCfg, OK: len(nodeIssues) == 0, Detail: detailOrOK(nodeIssues)},
		{Name: CheckFirewall, OK: len(fwIssues) == 0, Detail: detailOrOK(fwIssues)},
		{Name: CheckServiceActive, OK: len(svcIssues) == 0, Detail: detailOrOK(svcIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(srvIssues) > 0 || len(nodeIssues) > 0 || len(fwIssues) > 0 || len(svcIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates all backups, drift, and service snapshots before mutating
// anything, restores server.cfg and node.cfg byte-for-byte via tx.WriteFile,
// restores nxserver service state via tx.SetState, and reloads nxserver if it
// remains active (retryable even when file bytes already match after an
// interrupted revert).
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return fmt.Errorf("revert %s: %w: receipt belongs to unit %q", u.ID(), ErrInvalidConfig, r.Unit)
	}
	if len(r.Changes) == 0 {
		return nil
	}

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	reader, _ := tx.(BackupReader)
	metaReader, _ := tx.(BackupMetaReader)
	svcProv := u.host.ServiceStateProvider()

	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
	alreadyDone := make([]bool, len(r.Changes))
	hasFileChange := false
	var svcSnapData []byte

	for i, ch := range r.Changes {
		switch ch.Action {
		case contract.ActionCreate:
			hasFileChange = true
			cur, err := u.host.ReadFile(ctx, ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.Exists {
				alreadyDone[i] = true
				continue
			}
			if cur.Symlink || !cur.Regular || (ch.After != "" && digestBytes(cur.Data) != ch.After) {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
		case contract.ActionReplace:
			hasFileChange = true
			if reader == nil {
				return fmt.Errorf("revert %s: %w: no backup reader for %s", u.ID(), ErrBackupMissing, ch.Target)
			}
			orig, ok := reader.Backup(ch.Backup)
			if !ok {
				return fmt.Errorf("revert %s: %w: backup %s for %s", u.ID(), ErrBackupMissing, ch.Backup, ch.Target)
			}
			if ch.Before != "" && digestBytes(orig) != ch.Before {
				return fmt.Errorf("revert %s: %w: backup %s for %s does not match receipt before digest", u.ID(), ErrChecksumMismatch, ch.Backup, ch.Target)
			}
			preloaded[ch.Backup] = orig

			cur, err := u.host.ReadFile(ctx, ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.Exists || cur.Symlink || !cur.Regular {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if bytes.Equal(cur.Data, orig) {
				alreadyDone[i] = true
				continue
			}
			if ch.After != "" && digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
		case contract.ActionSet:
			if strings.HasSuffix(ch.Target, ":"+string(StateKeyNXService)) {
				if svcProv == nil {
					return fmt.Errorf("revert %s: %w: no remote-desktop service state provider configured", u.ID(), ErrInvalidConfig)
				}
				if reader == nil {
					return fmt.Errorf("revert %s: %w: no backup reader for %s", u.ID(), ErrBackupMissing, ch.Target)
				}
				snapBytes, ok := reader.Backup(ch.Backup)
				if !ok {
					return fmt.Errorf("revert %s: %w: service snapshot %s for %s", u.ID(), ErrBackupMissing, ch.Backup, ch.Target)
				}
				if _, err := parseServiceSnapshot(snapBytes); err != nil {
					return fmt.Errorf("revert %s: validate service snapshot %s: %w", u.ID(), ch.Backup, err)
				}
				if svcSnapData == nil {
					svcSnapData = snapBytes
				}
			}
		case contract.ActionNone, contract.ActionRemove:
		}
	}

	for i := len(r.Changes) - 1; i >= 0; i-- {
		if alreadyDone[i] {
			continue
		}
		ch := r.Changes[i]
		switch ch.Action {
		case contract.ActionCreate:
			if err := tx.Remove(ctx, ch.Target); err != nil {
				return fmt.Errorf("revert %s: remove %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionReplace:
			perm := defaultFilePerm
			fileOwner := owner
			cur, curErr := u.host.ReadFile(ctx, ch.Target)
			if metaReader != nil {
				if m, ok := metaReader.BackupMode(ch.Backup); ok && m != 0 {
					perm = m
				} else if curErr == nil && cur.Exists && cur.Regular && cur.Mode != 0 {
					perm = cur.Mode
				}
				if o, ok := metaReader.BackupOwner(ch.Backup); ok {
					fileOwner = o
				} else if curErr == nil && cur.Exists && cur.HasOwner {
					fileOwner = cur.Owner
				}
			} else if curErr == nil && cur.Exists && cur.Regular {
				if cur.Mode != 0 {
					perm = cur.Mode
				}
				if cur.HasOwner {
					fileOwner = cur.Owner
				}
			}
			if err := tx.WriteFile(ctx, ch.Target, preloaded[ch.Backup], perm, fileOwner); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}

	if svcSnapData != nil && svcProv != nil {
		wantSnap, _ := parseServiceSnapshot(svcSnapData)
		curState, err := svcProv.Read(ctx, StateKeyNXService)
		if err != nil {
			return fmt.Errorf("revert %s: read nxserver state: %w", u.ID(), err)
		}
		curSnap, err := parseServiceSnapshot([]byte(curState.Value))
		if err != nil || curSnap != wantSnap {
			if err := tx.SetState(ctx, svcProv, StateKeyNXService, contract.State{Value: string(svcSnapData)}); err != nil {
				return fmt.Errorf("revert %s: restore nxserver state: %w", u.ID(), err)
			}
		}
	}

	if hasFileChange && u.host.OS() == OSLinux {
		active, err := u.host.IsServiceActive(ctx)
		if err != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), err)
		}
		if active {
			if err := u.host.ReloadService(ctx); err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
		}
	}
	return nil
}

func (u *Unit) cachePlan(id contract.PlanID, b planBundle) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, exists := u.plans[id]; !exists {
		if len(u.order) >= maxCachedPlans {
			delete(u.plans, u.order[0])
			u.order = u.order[1:]
		}
		u.order = append(u.order, id)
	}
	u.plans[id] = b
}

func (u *Unit) lookup(id contract.PlanID) (planBundle, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return planBundle{}, fmt.Errorf("%w: %s", ErrPlanUnknown, id)
	}
	return b, nil
}

func (u *Unit) latestConfig() Config {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.order) > 0 {
		if b, ok := u.plans[u.order[len(u.order)-1]]; ok {
			return b.cfg
		}
	}
	cfg, _, err := ParseConfig(u.host.OS(), nil)
	if err != nil {
		return Config{OS: u.host.OS(), Mode: ModePhysical, Privacy: true, Context: contextWork}
	}
	return cfg
}

func emitNotices(tx contract.Tx, id contract.UnitID, notices []string) {
	for _, msg := range notices {
		tx.Emit(contract.Event{
			Kind: contract.EventWarning,
			Unit: id,
			Text: msg,
		})
	}
}

func linuxNoMachineHandover(cfg Config, serverData []byte) string {
	port := "4000"
	if vals := ParseNXKeyValues(serverData)["NXPort"]; len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
		port = strings.TrimSpace(vals[0])
	}
	return fmt.Sprintf(
		"NoMachine client setup (mode=%s, privacy=%v): connect over the mesh-VPN address on port %s, attach to the existing physical display (or unlock keyring in virtual mode), and verify blank/lock behaviour per docs/remote-desktop.md",
		cfg.Mode, cfg.Privacy, port,
	)
}

func macOSScreenSharingHandover(cfg Config) string {
	return fmt.Sprintf(
		"macOS Screen Sharing setup (mode=%s, privacy=%v): enable Screen Sharing in System Settings > General > Sharing, choose Standard or High Performance mode (Apple silicon both sides, macOS 14+, UDP 5900-5902, ~75 Mbps wired preferred), and enable lock on disconnect per docs/remote-desktop.md",
		cfg.Mode, cfg.Privacy,
	)
}

func fileChange(target string, before FileState, want []byte) contract.Change {
	after := digestBytes(want)
	if !before.Exists {
		return contract.Change{Target: target, Action: contract.ActionCreate, After: after, Risk: contract.RiskLow}
	}
	beforeDigest := digestBytes(before.Data)
	if beforeDigest == after {
		return contract.Change{Target: target, Action: contract.ActionNone, Before: beforeDigest, After: after, Risk: contract.RiskLow}
	}
	return contract.Change{Target: target, Action: contract.ActionReplace, Before: beforeDigest, After: after, Risk: contract.RiskLow}
}

func modeOrDefault(st FileState) fs.FileMode {
	if st.Exists && st.Mode != 0 {
		return st.Mode
	}
	return defaultFilePerm
}

func ownerOrDefault(st FileState, fallback contract.Owner) contract.Owner {
	if st.Exists && st.HasOwner {
		return st.Owner
	}
	return fallback
}

func verifyPreApplyState(ctx context.Context, host Host, path string, planned FileState) error {
	cur, err := host.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink ||
		(cur.Exists && cur.Mode != planned.Mode) ||
		(cur.Exists && cur.HasOwner && planned.HasOwner && cur.Owner != planned.Owner) ||
		!bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

type planDigestPayload struct {
	OS                string            `json:"os"`
	Mode              Mode              `json:"mode"`
	Privacy           bool              `json:"privacy"`
	ServerPath        string            `json:"server_path"`
	NodePath          string            `json:"node_path"`
	ServerBeforeEx    bool              `json:"server_before_exists"`
	ServerBeforeMode  fs.FileMode       `json:"server_before_mode"`
	ServerBeforeOwner contract.Owner    `json:"server_before_owner"`
	ServerBeforeData  []byte            `json:"server_before_data"`
	NodeBeforeEx      bool              `json:"node_before_exists"`
	NodeBeforeMode    fs.FileMode       `json:"node_before_mode"`
	NodeBeforeOwner   contract.Owner    `json:"node_before_owner"`
	NodeBeforeData    []byte            `json:"node_before_data"`
	ServerWant        []byte            `json:"server_want"`
	NodeWant          []byte            `json:"node_want"`
	Changes           []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		OS:                b.cfg.OS,
		Mode:              b.cfg.Mode,
		Privacy:           b.cfg.Privacy,
		ServerPath:        b.serverPath,
		NodePath:          b.nodePath,
		ServerBeforeEx:    b.serverBefore.Exists,
		ServerBeforeMode:  b.serverBefore.Mode,
		ServerBeforeOwner: b.serverBefore.Owner,
		ServerBeforeData:  b.serverBefore.Data,
		NodeBeforeEx:      b.nodeBefore.Exists,
		NodeBeforeMode:    b.nodeBefore.Mode,
		NodeBeforeOwner:   b.nodeBefore.Owner,
		NodeBeforeData:    b.nodeBefore.Data,
		ServerWant:        b.serverWant,
		NodeWant:          b.nodeWant,
		Changes:           b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("remotedesktop-" + hexSum[:16]), contract.Digest(hexSum)
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func detailOrOK(issues []string) string {
	if len(issues) == 0 {
		return "ok"
	}
	return strings.Join(issues, "; ")
}
