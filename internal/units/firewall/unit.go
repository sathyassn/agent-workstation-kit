package firewall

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

// State keys managed by the firewall unit.
const (
	StateKeyUFW         contract.StateKey = "firewall.ufw"
	StateKeyAvahi       contract.StateKey = "firewall.avahi"
	StateKeyAppFirewall contract.StateKey = "firewall.app_firewall"

	snapshotVersion = 1
	defaultFilePerm = fs.FileMode(0o644)
	maxCachedPlans  = 32

	policyDeny  = "deny"
	policyAllow = "allow"

	msgAppFWProviderMissing = "macOS app-firewall provider not configured"
)

// Check names reported by Verify.
const (
	CheckUFWPolicy  = "firewall.ufw_policy"
	CheckAvahiCfg   = "firewall.avahi_config"
	CheckAvahiSvc   = "firewall.avahi_service"
	CheckMacOSAppFW = "firewall.macos_app_firewall"
)

// BackupReader exposes verified backup bytes during Revert.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaReader exposes recorded file mode and owner metadata during Revert.
type BackupMetaReader interface {
	BackupMode(ref contract.BackupRef) (fs.FileMode, bool)
	BackupOwner(ref contract.BackupRef) (contract.Owner, bool)
}

// RunIDProvider is an optional capability on contract.Tx exposing the active run ID.
type RunIDProvider interface {
	RunID() contract.RunID
}

// DeadManArmProof attests that the dead-man timer is armed and acknowledged
// for a specific run and boot (EPC-015 AC-5).
type DeadManArmProof struct {
	RunID        contract.RunID
	BootID       string
	Acknowledged bool
}

// DeadManRecoveryClaim authorises a run-bound recovery revert when an earlier
// boot or expired dead-man deadline requires restoration (EPC-015 AC-6).
type DeadManRecoveryClaim struct {
	RunID       contract.RunID
	EarlierBoot bool
	Expired     bool
	Authorized  bool
}

// DeadManStatus abstracts dead-man timer queries.
type DeadManStatus interface {
	ArmProof(ctx context.Context) (DeadManArmProof, error)
	CurrentBootID(ctx context.Context) (string, error)
	ExpectedRunID(ctx context.Context) (contract.RunID, error)
	RecoveryClaim(ctx context.Context, runID contract.RunID) (DeadManRecoveryClaim, error)
	EarlierBootArmed(ctx context.Context) (bool, error)
	ConsoleOnly(ctx context.Context) (bool, error)
}

// MeshVPNProof identifies the proven mesh-VPN SSH path that Apply and Revert
// must preserve (EPC-015 AC-2, AC-7) unless in console-only mode.
type MeshVPNProof struct {
	Proven    bool
	Interface string
	Port      int
}

// FileState is a read-only snapshot of /etc/avahi/avahi-daemon.conf.
type FileState struct {
	Exists   bool
	Regular  bool
	Symlink  bool
	Mode     fs.FileMode
	HasOwner bool
	Owner    contract.Owner
	Data     []byte
}

// UFWSnapshot captures the Linux UFW policy and mDNS interface rules.
type UFWSnapshot struct {
	Version         int      `json:"version"`
	Enabled         bool     `json:"enabled"`
	DefaultIncoming string   `json:"default_incoming"`
	DefaultOutgoing string   `json:"default_outgoing"`
	DefaultRouted   string   `json:"default_routed"`
	MeshSSHAllowed  bool     `json:"mesh_ssh_allowed"`
	MeshInterface   string   `json:"mesh_interface"`
	SSHPort         int      `json:"ssh_port"`
	MDNSInterfaces  []string `json:"mdns_interfaces"`
}

// AvahiSnapshot captures the Linux avahi-daemon service state.
type AvahiSnapshot struct {
	Version int  `json:"version"`
	Enabled bool `json:"enabled"`
	Active  bool `json:"active"`
}

// AppFirewallSnapshot captures the macOS Application Firewall (socketfilterfw)
// state. pf is never touched on macOS (TSK-038 AC-3).
type AppFirewallSnapshot struct {
	Version              int  `json:"version"`
	GlobalEnabled        bool `json:"global_enabled"`
	StealthMode          bool `json:"stealth_mode"`
	BlockBonjourIncoming bool `json:"block_bonjour_incoming"`
}

// UFWController abstracts Linux UFW queries and mutations. Production
// implementations manage only the default policies (incoming, outgoing,
// routed), the mesh-VPN SSH rule, and kit-managed 5353/udp rules; unmodeled
// operator UFW rules must be preserved untouched.
type UFWController interface {
	Read(ctx context.Context) (UFWSnapshot, error)
	Apply(ctx context.Context, snap UFWSnapshot) error
}

// AvahiServiceController abstracts Linux avahi-daemon systemd control.
type AvahiServiceController interface {
	Read(ctx context.Context) (AvahiSnapshot, error)
	Apply(ctx context.Context, snap AvahiSnapshot) error
	Reload(ctx context.Context) error
}

// MacOSAppFirewallController abstracts macOS socketfilterfw queries and mutations.
type MacOSAppFirewallController interface {
	Read(ctx context.Context) (AppFirewallSnapshot, error)
	Apply(ctx context.Context, snap AppFirewallSnapshot) error
}

// UFWStateProvider implements contract.StateProvider for contract.ProviderUFW.
type UFWStateProvider struct {
	ctrl UFWController
}

var _ contract.StateProvider = (*UFWStateProvider)(nil)

// NewUFWStateProvider constructs a StateProvider backed by ctrl.
func NewUFWStateProvider(ctrl UFWController) *UFWStateProvider {
	return &UFWStateProvider{ctrl: ctrl}
}

// Name returns contract.ProviderUFW.
func (p *UFWStateProvider) Name() contract.StateProviderName { return contract.ProviderUFW }

// Read returns the current JSON-encoded UFWSnapshot.
func (p *UFWStateProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeyUFW {
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	if p.ctrl == nil {
		return contract.State{}, fmt.Errorf("%w: no UFW controller configured", ErrInvalidConfig)
	}
	snap, err := p.ctrl.Read(ctx)
	if err != nil {
		return contract.State{}, fmt.Errorf("read UFW state: %w", err)
	}
	snap = normaliseUFWSnapshot(snap)
	raw, err := json.Marshal(snap)
	if err != nil {
		return contract.State{}, fmt.Errorf("marshal UFW state: %w", err)
	}
	return contract.State{Value: string(raw)}, nil
}

// Write applies a JSON-encoded UFWSnapshot.
func (p *UFWStateProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if key != StateKeyUFW {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	if p.ctrl == nil {
		return fmt.Errorf("%w: no UFW controller configured", ErrInvalidConfig)
	}
	snap, err := parseUFWSnapshot([]byte(want.Value))
	if err != nil {
		return err
	}
	if err := p.ctrl.Apply(ctx, snap); err != nil {
		return fmt.Errorf("apply UFW state: %w", err)
	}
	return nil
}

// Snapshot captures the current UFW state for engine rollback.
func (p *UFWStateProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	st, err := p.Read(ctx, StateKeyUFW)
	if err != nil {
		return contract.Snapshot{}, err
	}
	return contract.Snapshot{Provider: p.Name(), Data: []byte(st.Value)}, nil
}

// Restore restores UFW state from s.
func (p *UFWStateProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	return p.Write(ctx, StateKeyUFW, contract.State{Value: string(s.Data)})
}

// AvahiStateProvider implements contract.StateProvider for avahi-daemon via
// contract.ProviderUnitMasks.
type AvahiStateProvider struct {
	ctrl AvahiServiceController
}

var _ contract.StateProvider = (*AvahiStateProvider)(nil)

// NewAvahiStateProvider constructs a StateProvider backed by ctrl.
func NewAvahiStateProvider(ctrl AvahiServiceController) *AvahiStateProvider {
	return &AvahiStateProvider{ctrl: ctrl}
}

// Name returns contract.ProviderUnitMasks.
func (p *AvahiStateProvider) Name() contract.StateProviderName { return contract.ProviderUnitMasks }

// Read returns the current JSON-encoded AvahiSnapshot.
func (p *AvahiStateProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeyAvahi {
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	if p.ctrl == nil {
		return contract.State{}, fmt.Errorf("%w: no avahi controller configured", ErrInvalidConfig)
	}
	snap, err := p.ctrl.Read(ctx)
	if err != nil {
		return contract.State{}, fmt.Errorf("read avahi state: %w", err)
	}
	snap.Version = snapshotVersion
	raw, err := json.Marshal(snap)
	if err != nil {
		return contract.State{}, fmt.Errorf("marshal avahi state: %w", err)
	}
	return contract.State{Value: string(raw)}, nil
}

// Write applies a JSON-encoded AvahiSnapshot.
func (p *AvahiStateProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if key != StateKeyAvahi {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	if p.ctrl == nil {
		return fmt.Errorf("%w: no avahi controller configured", ErrInvalidConfig)
	}
	snap, err := parseAvahiSnapshot([]byte(want.Value))
	if err != nil {
		return err
	}
	if err := p.ctrl.Apply(ctx, snap); err != nil {
		return fmt.Errorf("apply avahi state: %w", err)
	}
	return nil
}

// Snapshot captures the current avahi-daemon state for engine rollback.
func (p *AvahiStateProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	st, err := p.Read(ctx, StateKeyAvahi)
	if err != nil {
		return contract.Snapshot{}, err
	}
	return contract.Snapshot{Provider: p.Name(), Data: []byte(st.Value)}, nil
}

// Restore restores avahi-daemon state from s.
func (p *AvahiStateProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	return p.Write(ctx, StateKeyAvahi, contract.State{Value: string(s.Data)})
}

// MacOSAppFirewallStateProvider implements contract.StateProvider for
// contract.ProviderAppFirewall.
type MacOSAppFirewallStateProvider struct {
	ctrl MacOSAppFirewallController
}

var _ contract.StateProvider = (*MacOSAppFirewallStateProvider)(nil)

// NewMacOSAppFirewallStateProvider constructs a StateProvider backed by ctrl.
func NewMacOSAppFirewallStateProvider(ctrl MacOSAppFirewallController) *MacOSAppFirewallStateProvider {
	return &MacOSAppFirewallStateProvider{ctrl: ctrl}
}

// Name returns contract.ProviderAppFirewall.
func (p *MacOSAppFirewallStateProvider) Name() contract.StateProviderName {
	return contract.ProviderAppFirewall
}

// Read returns the current JSON-encoded AppFirewallSnapshot.
func (p *MacOSAppFirewallStateProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeyAppFirewall {
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	if p.ctrl == nil {
		return contract.State{}, fmt.Errorf("%w: no macOS Application Firewall controller configured", ErrInvalidConfig)
	}
	snap, err := p.ctrl.Read(ctx)
	if err != nil {
		return contract.State{}, fmt.Errorf("read macOS app-firewall state: %w", err)
	}
	snap.Version = snapshotVersion
	raw, err := json.Marshal(snap)
	if err != nil {
		return contract.State{}, fmt.Errorf("marshal macOS app-firewall state: %w", err)
	}
	return contract.State{Value: string(raw)}, nil
}

// Write applies a JSON-encoded AppFirewallSnapshot.
func (p *MacOSAppFirewallStateProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if key != StateKeyAppFirewall {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	if p.ctrl == nil {
		return fmt.Errorf("%w: no macOS Application Firewall controller configured", ErrInvalidConfig)
	}
	snap, err := parseAppFirewallSnapshot([]byte(want.Value))
	if err != nil {
		return err
	}
	if err := p.ctrl.Apply(ctx, snap); err != nil {
		return fmt.Errorf("apply macOS app-firewall state: %w", err)
	}
	return nil
}

// Snapshot captures the current macOS Application Firewall state.
func (p *MacOSAppFirewallStateProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	st, err := p.Read(ctx, StateKeyAppFirewall)
	if err != nil {
		return contract.Snapshot{}, err
	}
	return contract.Snapshot{Provider: p.Name(), Data: []byte(st.Value)}, nil
}

// Restore restores macOS Application Firewall state from s.
func (p *MacOSAppFirewallStateProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	return p.Write(ctx, StateKeyAppFirewall, contract.State{Value: string(s.Data)})
}

// Host abstracts OS interactions for the firewall unit.
type Host interface {
	OS() string
	AvahiConfigPath() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	ListLANInterfaces(ctx context.Context, meshIface string) ([]string, error)
	DeadManArmProof(ctx context.Context) (DeadManArmProof, error)
	CurrentBootID(ctx context.Context) (string, error)
	ExpectedRunID(ctx context.Context) (contract.RunID, error)
	DeadManRecoveryClaim(ctx context.Context, runID contract.RunID) (DeadManRecoveryClaim, error)
	DeadManEarlierBootArmed(ctx context.Context) (bool, error)
	DeadManConsoleOnly(ctx context.Context) (bool, error)
	MeshVPNProof(ctx context.Context) (MeshVPNProof, error)
	UFWProvider() contract.StateProvider
	AvahiProvider() contract.StateProvider
	ReloadAvahi(ctx context.Context) error
	AppFirewallProvider() contract.StateProvider
}

// OSHost is the default Host implementation.
type OSHost struct {
	osName    string
	avahiPath string
	owner     *contract.Owner
	lanLister func(context.Context) ([]string, error)
	deadman   DeadManStatus
	meshProof MeshVPNProof
	ufwCtrl   UFWController
	ufwProv   contract.StateProvider
	avahiCtrl AvahiServiceController
	avahiProv contract.StateProvider
	appFWCtrl MacOSAppFirewallController
	appFWProv contract.StateProvider
}

// Option customises an OSHost.
type Option func(*OSHost)

// WithAvahiConfigPath overrides /etc/avahi/avahi-daemon.conf (for tests).
func WithAvahiConfigPath(path string) Option {
	return func(h *OSHost) { h.avahiPath = path }
}

// WithOwner overrides the default file owner (0:0 by default).
func WithOwner(owner contract.Owner) Option {
	return func(h *OSHost) {
		o := owner
		h.owner = &o
	}
}

// WithLANInterfaceLister injects live network interface discovery on Linux.
func WithLANInterfaceLister(fn func(context.Context) ([]string, error)) Option {
	return func(h *OSHost) { h.lanLister = fn }
}

// WithDeadManStatus injects the dead-man timer status backend.
func WithDeadManStatus(d DeadManStatus) Option {
	return func(h *OSHost) { h.deadman = d }
}

// WithMeshVPNProof injects the proven mesh-VPN SSH path proof.
func WithMeshVPNProof(p MeshVPNProof) Option {
	return func(h *OSHost) { h.meshProof = p }
}

// WithUFWController injects the Linux UFW controller.
func WithUFWController(c UFWController) Option {
	return func(h *OSHost) { h.ufwCtrl = c }
}

// WithUFWProvider injects a custom contract.StateProvider for UFW.
func WithUFWProvider(p contract.StateProvider) Option {
	return func(h *OSHost) { h.ufwProv = p }
}

// WithAvahiController injects the Linux avahi-daemon service controller.
func WithAvahiController(c AvahiServiceController) Option {
	return func(h *OSHost) { h.avahiCtrl = c }
}

// WithAvahiProvider injects a custom contract.StateProvider for avahi-daemon.
func WithAvahiProvider(p contract.StateProvider) Option {
	return func(h *OSHost) { h.avahiProv = p }
}

// WithMacOSAppFirewallController injects the macOS socketfilterfw controller.
func WithMacOSAppFirewallController(c MacOSAppFirewallController) Option {
	return func(h *OSHost) { h.appFWCtrl = c }
}

// WithMacOSAppFirewallProvider injects a custom contract.StateProvider for macOS.
func WithMacOSAppFirewallProvider(p contract.StateProvider) Option {
	return func(h *OSHost) { h.appFWProv = p }
}

// NewOSHost constructs an OSHost for osName (OSLinux or OSMacOS).
func NewOSHost(osName string, opts ...Option) *OSHost {
	h := &OSHost{
		osName:    osName,
		avahiPath: DefaultAvahiConfigPath,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if h.ufwProv == nil && h.ufwCtrl != nil {
		h.ufwProv = NewUFWStateProvider(h.ufwCtrl)
	}
	if h.avahiProv == nil && h.avahiCtrl != nil {
		h.avahiProv = NewAvahiStateProvider(h.avahiCtrl)
	}
	if h.appFWProv == nil && h.appFWCtrl != nil {
		h.appFWProv = NewMacOSAppFirewallStateProvider(h.appFWCtrl)
	}
	return h
}

// OS returns the host operating system name.
func (h *OSHost) OS() string { return h.osName }

// AvahiConfigPath returns the effective avahi-daemon.conf path.
func (h *OSHost) AvahiConfigPath() string { return h.avahiPath }

// Owner returns the target file owner (0:0 by default).
func (h *OSHost) Owner(context.Context) (contract.Owner, error) {
	if h.owner != nil {
		return *h.owner, nil
	}
	return contract.Owner{UID: 0, GID: 0}, nil
}

// ReadFile inspects path without following symlinks and records mode + owner.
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
	data, err := os.ReadFile(path) //nolint:gosec // configured avahi-daemon.conf path inspected after lstat
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st := FileState{
		Exists:  true,
		Regular: true,
		Mode:    fi.Mode().Perm(),
		Data:    data,
	}
	if sys, ok := fi.Sys().(*syscall.Stat_t); ok && sys != nil {
		st.HasOwner = true
		st.Owner = contract.Owner{UID: int(sys.Uid), GID: int(sys.Gid)}
	}
	return st, nil
}

// ListLANInterfaces returns sorted non-mesh, non-loopback LAN interfaces.
func (h *OSHost) ListLANInterfaces(ctx context.Context, meshIface string) ([]string, error) {
	if h.lanLister == nil {
		return nil, nil
	}
	raw, err := h.lanLister(ctx)
	if err != nil {
		return nil, fmt.Errorf("list LAN interfaces: %w", err)
	}
	return FilterNonMeshInterfaces(raw, meshIface), nil
}

// DeadManArmProof returns the current dead-man timer arm proof.
func (h *OSHost) DeadManArmProof(ctx context.Context) (DeadManArmProof, error) {
	if h.deadman == nil {
		return DeadManArmProof{}, nil
	}
	p, err := h.deadman.ArmProof(ctx)
	if err != nil {
		return DeadManArmProof{}, fmt.Errorf("read dead-man arm proof: %w", err)
	}
	return p, nil
}

// CurrentBootID returns the current host boot identifier.
func (h *OSHost) CurrentBootID(ctx context.Context) (string, error) {
	if h.deadman == nil {
		return "", nil
	}
	id, err := h.deadman.CurrentBootID(ctx)
	if err != nil {
		return "", fmt.Errorf("read boot id: %w", err)
	}
	return id, nil
}

// ExpectedRunID returns the timer's expected run identifier for Plan preview.
func (h *OSHost) ExpectedRunID(ctx context.Context) (contract.RunID, error) {
	if h.deadman == nil {
		return "", nil
	}
	id, err := h.deadman.ExpectedRunID(ctx)
	if err != nil {
		return "", fmt.Errorf("read expected run id: %w", err)
	}
	return id, nil
}

// DeadManRecoveryClaim returns the run-bound recovery claim for runID.
func (h *OSHost) DeadManRecoveryClaim(ctx context.Context, runID contract.RunID) (DeadManRecoveryClaim, error) {
	if h.deadman == nil {
		return DeadManRecoveryClaim{}, nil
	}
	c, err := h.deadman.RecoveryClaim(ctx, runID)
	if err != nil {
		return DeadManRecoveryClaim{}, fmt.Errorf("read dead-man recovery claim: %w", err)
	}
	return c, nil
}

// DeadManEarlierBootArmed reports whether an armed step from an earlier boot awaits recovery.
func (h *OSHost) DeadManEarlierBootArmed(ctx context.Context) (bool, error) {
	if h.deadman == nil {
		return false, nil
	}
	v, err := h.deadman.EarlierBootArmed(ctx)
	if err != nil {
		return false, fmt.Errorf("check dead-man earlier boot: %w", err)
	}
	return v, nil
}

// DeadManConsoleOnly reports whether console-only mode is confirmed.
func (h *OSHost) DeadManConsoleOnly(ctx context.Context) (bool, error) {
	if h.deadman == nil {
		return false, nil
	}
	v, err := h.deadman.ConsoleOnly(ctx)
	if err != nil {
		return false, fmt.Errorf("check dead-man console mode: %w", err)
	}
	return v, nil
}

// MeshVPNProof returns the proven mesh-VPN SSH endpoint proof.
func (h *OSHost) MeshVPNProof(context.Context) (MeshVPNProof, error) { return h.meshProof, nil }

// UFWProvider returns the Linux UFW StateProvider.
func (h *OSHost) UFWProvider() contract.StateProvider { return h.ufwProv }

// AvahiProvider returns the Linux avahi-daemon StateProvider.
func (h *OSHost) AvahiProvider() contract.StateProvider { return h.avahiProv }

// ReloadAvahi reloads avahi-daemon after avahi-daemon.conf changes.
func (h *OSHost) ReloadAvahi(ctx context.Context) error {
	if h.avahiCtrl == nil {
		return fmt.Errorf("%w: no avahi controller configured", ErrInvalidConfig)
	}
	if err := h.avahiCtrl.Reload(ctx); err != nil {
		return fmt.Errorf("reload avahi-daemon: %w", err)
	}
	return nil
}

// AppFirewallProvider returns the macOS Application Firewall StateProvider.
func (h *OSHost) AppFirewallProvider() contract.StateProvider { return h.appFWProv }

type planBundle struct {
	cfg          Config
	avahiPath    string
	avahiBefore  FileState
	avahiWant    []byte
	resolvedMDNS []string
	wantUFW      UFWSnapshot
	wantAvahi    AvahiSnapshot
	wantAppFW    AppFirewallSnapshot
	notices      []string
	changes      []contract.Change
}

// Unit implements contract.Unit for contract.UnitFirewall (EPC-015 Unit 1, TSK-038).
type Unit struct {
	host    Host
	mu      sync.Mutex
	plans   map[contract.PlanID]planBundle
	order   []contract.PlanID
	applied *planBundle
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a firewall Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitFirewall.
func (u *Unit) ID() contract.UnitID { return contract.UnitFirewall }

// Describe returns static metadata, owned paths, and owned state keys.
func (u *Unit) Describe(context.Context) (contract.Description, error) {
	if u.host.OS() == OSMacOS {
		return contract.Description{
			Unit:           u.ID(),
			Scope:          contract.ScopeRoot,
			DependsOn:      []contract.UnitID{contract.UnitPackages},
			Capabilities:   []contract.Capability{},
			OwnedPaths:     []string{},
			OwnedStateKeys: []contract.StateKey{StateKeyAppFirewall},
			Irreversible:   []string{},
			DeclaredEnv:    []string{},
		}, nil
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitPackages},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.host.AvahiConfigPath()},
		OwnedStateKeys: []contract.StateKey{StateKeyUFW, StateKeyAvahi},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// StatusWithReceipt reports Status, with no drift until the kit holds a
// verified receipt for this unit: a firewall the kit has not changed yet has
// not drifted from anything the kit left there.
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

// Status reports live applied status and drift for Linux UFW+Avahi or macOS
// Application Firewall.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	cfg, wantMDNS := u.appliedConfigAndMDNS()
	if u.host.OS() == OSMacOS {
		prov := u.host.AppFirewallProvider()
		if prov == nil {
			return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{msgAppFWProviderMissing}}, nil
		}
		st, err := prov.Read(ctx, StateKeyAppFirewall)
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		cur, err := parseAppFirewallSnapshot([]byte(st.Value))
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		want := desiredAppFirewall(cfg)
		drift := compareAppFirewall(cur, want)
		return contract.Status{Unit: u.ID(), Applied: cur.GlobalEnabled, Drift: drift}, nil
	}

	var drift []string
	wantIfaces := wantMDNS
	if cfg.MDNS == MDNSOn {
		liveLAN, lErr := u.host.ListLANInterfaces(ctx, cfg.MeshInterface)
		if lErr != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), lErr)
		}
		wantIfaces = liveLAN
	}

	ufwApplied := false
	if prov := u.host.UFWProvider(); prov != nil {
		st, err := prov.Read(ctx, StateKeyUFW)
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		cur, err := parseUFWSnapshot([]byte(st.Value))
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		ufwApplied = cur.Enabled
		drift = append(drift, compareUFW(cur, desiredUFW(cfg, wantIfaces))...)
	} else {
		drift = append(drift, "UFW state provider not configured")
	}

	avahiFile, err := u.host.ReadFile(ctx, u.host.AvahiConfigPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if !avahiFile.Exists || !avahiFile.Regular || avahiFile.Symlink {
		drift = append(drift, u.host.AvahiConfigPath()+" missing or not a regular file")
	} else {
		drift = append(drift, CheckAvahiConfig(avahiFile.Data, cfg.MDNS, wantIfaces, cfg.MeshInterface)...)
	}

	if prov := u.host.AvahiProvider(); prov != nil {
		st, err := prov.Read(ctx, StateKeyAvahi)
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		curAvahi, err := parseAvahiSnapshot([]byte(st.Value))
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		drift = append(drift, compareAvahi(curAvahi, desiredAvahi(cfg))...)
	} else {
		drift = append(drift, "avahi state provider not configured")
	}

	if drift == nil {
		drift = []string{}
	}
	return contract.Status{Unit: u.ID(), Applied: ufwApplied && len(drift) == 0, Drift: drift}, nil
}

// Plan validates settings, checks dead-man timer / console-only / earlier-boot
// prerequisites, resolves non-mesh LAN interfaces on Linux, and caches the plan.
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

	blockers := []string{}
	armProof, err := u.host.DeadManArmProof(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	bootID, err := u.host.CurrentBootID(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	expectedRunID, err := u.host.ExpectedRunID(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if cfg.RemoteAccess {
		if !isArmValid(armProof, bootID, expectedRunID) {
			blockers = append(blockers, "dead-man timer must be armed and acknowledged for this run and boot before applying firewall with remote-access=on")
		}
	} else {
		consoleOnly, err := u.host.DeadManConsoleOnly(ctx)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if !consoleOnly {
			blockers = append(blockers, "console-only dead-man mode must be confirmed before applying firewall with remote-access=off")
		}
	}
	earlierBoot, err := u.host.DeadManEarlierBootArmed(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if earlierBoot {
		blockers = append(blockers, "armed step from an earlier boot must be restored at once before applying firewall")
	}

	notices := PlanNotices(cfg)

	if osName == OSMacOS {
		wantAppFW := desiredAppFirewall(cfg)
		changes := []contract.Change{
			{Target: string(contract.ProviderAppFirewall) + ":" + string(StateKeyAppFirewall), Action: contract.ActionSet, Risk: contract.RiskHigh},
		}
		changes = appendNoticeChanges(changes, notices)
		b := planBundle{
			cfg:       cfg,
			wantAppFW: wantAppFW,
			notices:   notices,
			changes:   slices.Clone(changes),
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

	var resolvedMDNS []string
	switch cfg.MDNS {
	case MDNSOff:
		resolvedMDNS = []string{}
	case MDNSOn:
		lanIfaces, err := u.host.ListLANInterfaces(ctx, cfg.MeshInterface)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		resolvedMDNS = lanIfaces
	case MDNSOnInterfaces:
		resolvedMDNS = slices.Clone(cfg.MDNSInterfaces)
	}

	avahiPath := u.host.AvahiConfigPath()
	avahiBefore, err := u.host.ReadFile(ctx, avahiPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !avahiBefore.Exists {
		blockers = append(blockers, avahiPath+" does not exist (install avahi-daemon package first)")
	} else if avahiBefore.Symlink || !avahiBefore.Regular {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, avahiPath)
	}

	avahiWant := RenderAvahiConfig(avahiBefore.Data, cfg.MDNS, resolvedMDNS, cfg.MeshInterface)
	wantUFW := desiredUFW(cfg, resolvedMDNS)
	wantAvahi := desiredAvahi(cfg)

	changes := []contract.Change{
		fileChange(avahiPath, avahiBefore, avahiWant),
		{Target: string(contract.ProviderUFW) + ":" + string(StateKeyUFW), Action: contract.ActionSet, Risk: contract.RiskHigh},
		{Target: string(contract.ProviderUnitMasks) + ":" + string(StateKeyAvahi), Action: contract.ActionSet, Risk: contract.RiskMedium},
	}
	changes = appendNoticeChanges(changes, notices)

	b := planBundle{
		cfg:          cfg,
		avahiPath:    avahiPath,
		avahiBefore:  avahiBefore,
		avahiWant:    avahiWant,
		resolvedMDNS: resolvedMDNS,
		wantUFW:      wantUFW,
		wantAvahi:    wantAvahi,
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

// Apply enforces the dead-man timer gate (strict tx.RunID() binding or
// DeadManConsoleOnly), mesh-VPN preservation, and pre-apply drift checks, then
// applies Linux UFW+Avahi or macOS Application Firewall changes via tx.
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

	if b.cfg.RemoteAccess {
		armProof, err := u.host.DeadManArmProof(ctx)
		if err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		bootID, err := u.host.CurrentBootID(ctx)
		if err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		var opRunID contract.RunID
		if rp, ok := tx.(RunIDProvider); ok {
			opRunID = rp.RunID()
		}
		if !isArmValid(armProof, bootID, opRunID) {
			return fmt.Errorf("apply %s: %w", u.ID(), ErrDeadManRequired)
		}
	} else {
		consoleOnly, err := u.host.DeadManConsoleOnly(ctx)
		if err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		if !consoleOnly {
			return fmt.Errorf("apply %s: %w: console-only mode not confirmed", u.ID(), ErrDeadManRequired)
		}
	}

	earlierBoot, err := u.host.DeadManEarlierBootArmed(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if earlierBoot {
		return fmt.Errorf("apply %s: %w: earlier-boot armed step must be restored first", u.ID(), ErrDeadManRequired)
	}

	if b.cfg.OS == OSMacOS {
		appProv := u.host.AppFirewallProvider()
		if appProv == nil {
			return fmt.Errorf("apply %s: %w: no macOS app-firewall provider configured", u.ID(), ErrInvalidConfig)
		}
		raw, err := json.Marshal(b.wantAppFW)
		if err != nil {
			return fmt.Errorf("apply %s: marshal app-firewall state: %w", u.ID(), err)
		}
		if err := tx.SetState(ctx, appProv, StateKeyAppFirewall, contract.State{Value: string(raw)}); err != nil {
			return fmt.Errorf("apply %s: set macOS app-firewall: %w", u.ID(), err)
		}
		u.setApplied(b)
		emitNotices(tx, u.ID(), b.notices)
		emitDisarmIfRemote(tx, u.ID(), b.cfg.RemoteAccess)
		return nil
	}

	if !b.avahiBefore.Exists {
		return fmt.Errorf("apply %s: %w: %s does not exist", u.ID(), ErrInvalidConfig, b.avahiPath)
	}
	if err := verifyPreApplyState(ctx, u.host, b.avahiPath, b.avahiBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	// Preserve proven mesh-VPN SSH path (AC-2).
	meshProof, err := u.host.MeshVPNProof(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read mesh-vpn proof: %w", u.ID(), err)
	}
	if meshProof.Proven && b.cfg.RemoteAccess {
		if err := checkUFWPreservesMesh(b.wantUFW, meshProof); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}

	ufwProv := u.host.UFWProvider()
	if ufwProv == nil {
		return fmt.Errorf("apply %s: %w: no UFW state provider configured", u.ID(), ErrInvalidConfig)
	}
	avahiProv := u.host.AvahiProvider()
	if avahiProv == nil {
		return fmt.Errorf("apply %s: %w: no avahi state provider configured", u.ID(), ErrInvalidConfig)
	}

	defaultOwner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}
	avahiWritten := false
	if !bytes.Equal(b.avahiBefore.Data, b.avahiWant) {
		perm := modeOrDefault(b.avahiBefore)
		owner := ownerOrDefault(b.avahiBefore, defaultOwner)
		if err := tx.WriteFile(ctx, b.avahiPath, b.avahiWant, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.avahiPath, err)
		}
		avahiWritten = true
	}

	ufwRaw, err := json.Marshal(b.wantUFW)
	if err != nil {
		return fmt.Errorf("apply %s: marshal UFW state: %w", u.ID(), err)
	}
	if err := tx.SetState(ctx, ufwProv, StateKeyUFW, contract.State{Value: string(ufwRaw)}); err != nil {
		return fmt.Errorf("apply %s: set UFW state: %w", u.ID(), err)
	}

	avahiRaw, err := json.Marshal(b.wantAvahi)
	if err != nil {
		return fmt.Errorf("apply %s: marshal avahi state: %w", u.ID(), err)
	}
	if err := tx.SetState(ctx, avahiProv, StateKeyAvahi, contract.State{Value: string(avahiRaw)}); err != nil {
		return fmt.Errorf("apply %s: set avahi state: %w", u.ID(), err)
	}
	if avahiWritten && b.wantAvahi.Active {
		if err := u.host.ReloadAvahi(ctx); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}

	u.setApplied(b)
	emitNotices(tx, u.ID(), b.notices)
	emitDisarmIfRemote(tx, u.ID(), b.cfg.RemoteAccess)
	return nil
}

// Verify checks live UFW rules (including newly added LAN interfaces under
// mdns=on), avahi-daemon.conf, and avahi-daemon state on Linux, or live macOS
// Application Firewall state on macOS.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	if b.cfg.OS == OSMacOS {
		appProv := u.host.AppFirewallProvider()
		if appProv == nil {
			return contract.Result{
				Unit:    u.ID(),
				Outcome: contract.OutcomeFailed,
				Checks:  []contract.CheckResult{{Name: CheckMacOSAppFW, OK: false, Detail: msgAppFWProviderMissing}},
			}, nil
		}
		st, err := appProv.Read(ctx, StateKeyAppFirewall)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		cur, err := parseAppFirewallSnapshot([]byte(st.Value))
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		issues := compareAppFirewall(cur, b.wantAppFW)
		outcome := contract.OutcomeVerified
		if len(issues) > 0 {
			outcome = contract.OutcomeFailed
		}
		return contract.Result{
			Unit:    u.ID(),
			Outcome: outcome,
			Checks:  []contract.CheckResult{{Name: CheckMacOSAppFW, OK: len(issues) == 0, Detail: detailOrOK(issues)}},
		}, nil
	}

	var ufwIssues []string
	wantIfaces := b.resolvedMDNS
	if b.cfg.MDNS == MDNSOn {
		liveLAN, err := u.host.ListLANInterfaces(ctx, b.cfg.MeshInterface)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		wantIfaces = liveLAN
	}
	if prov := u.host.UFWProvider(); prov == nil {
		ufwIssues = append(ufwIssues, "UFW provider not configured")
	} else {
		st, err := prov.Read(ctx, StateKeyUFW)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		cur, err := parseUFWSnapshot([]byte(st.Value))
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		ufwIssues = append(ufwIssues, compareUFW(cur, desiredUFW(b.cfg, wantIfaces))...)
	}

	var cfgIssues []string
	avahiCur, err := u.host.ReadFile(ctx, b.avahiPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !avahiCur.Exists || !avahiCur.Regular || avahiCur.Symlink {
		cfgIssues = append(cfgIssues, b.avahiPath+" missing or not a regular file")
	} else {
		cfgIssues = append(cfgIssues, CheckAvahiConfig(avahiCur.Data, b.cfg.MDNS, wantIfaces, b.cfg.MeshInterface)...)
	}

	var svcIssues []string
	if prov := u.host.AvahiProvider(); prov == nil {
		svcIssues = append(svcIssues, "avahi provider not configured")
	} else {
		st, err := prov.Read(ctx, StateKeyAvahi)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		curAvahi, err := parseAvahiSnapshot([]byte(st.Value))
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		svcIssues = append(svcIssues, compareAvahi(curAvahi, b.wantAvahi)...)
	}

	checks := []contract.CheckResult{
		{Name: CheckUFWPolicy, OK: len(ufwIssues) == 0, Detail: detailOrOK(ufwIssues)},
		{Name: CheckAvahiCfg, OK: len(cfgIssues) == 0, Detail: detailOrOK(cfgIssues)},
		{Name: CheckAvahiSvc, OK: len(svcIssues) == 0, Detail: detailOrOK(svcIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(ufwIssues) > 0 || len(cfgIssues) > 0 || len(svcIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert enforces the dead-man timer / recovery-claim / console-only gate,
// verifies mesh-VPN SSH preservation (AC-7), pre-validates all backups and
// drift before mutating anything, restores files and firewall/avahi/app-firewall
// state via tx, and runs retryable Avahi reload if active.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return fmt.Errorf("revert %s: %w: receipt belongs to unit %q", u.ID(), ErrInvalidConfig, r.Unit)
	}

	armProof, err := u.host.DeadManArmProof(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	bootID, err := u.host.CurrentBootID(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	claim, err := u.host.DeadManRecoveryClaim(ctx, r.RunID)
	if err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	consoleOnly, err := u.host.DeadManConsoleOnly(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if !isArmValid(armProof, bootID, r.RunID) && !isRecoveryClaimValid(claim, r.RunID) && !consoleOnly {
		return fmt.Errorf("revert %s: %w", u.ID(), ErrDeadManRequired)
	}
	if len(r.Changes) == 0 {
		return nil
	}

	defaultOwner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	reader, _ := tx.(BackupReader)
	metaReader, _ := tx.(BackupMetaReader)

	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
	alreadyDone := make([]bool, len(r.Changes))
	hasFileChange := false
	var ufwSnapData, avahiSnapData, appFWSnapData []byte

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
			if reader == nil {
				return fmt.Errorf("revert %s: %w: no backup reader for %s", u.ID(), ErrBackupMissing, ch.Target)
			}
			snapBytes, ok := reader.Backup(ch.Backup)
			if !ok {
				return fmt.Errorf("revert %s: %w: state snapshot %s for %s", u.ID(), ErrBackupMissing, ch.Backup, ch.Target)
			}
			if ch.Before != "" && digestBytes(snapBytes) != ch.Before {
				return fmt.Errorf("revert %s: %w: state snapshot %s for %s does not match receipt before digest", u.ID(), ErrChecksumMismatch, ch.Backup, ch.Target)
			}
			switch {
			case strings.HasSuffix(ch.Target, ":"+string(StateKeyUFW)):
				wantSnap, err := parseUFWSnapshot(snapBytes)
				if err != nil {
					return fmt.Errorf("revert %s: validate UFW snapshot: %w", u.ID(), err)
				}
				prov := u.host.UFWProvider()
				if prov == nil {
					return fmt.Errorf("revert %s: %w: no UFW provider configured", u.ID(), ErrInvalidConfig)
				}
				curState, err := prov.Read(ctx, StateKeyUFW)
				if err != nil {
					return fmt.Errorf("revert %s: read live UFW state: %w", u.ID(), err)
				}
				curSnap, err := parseUFWSnapshot([]byte(curState.Value))
				if err != nil {
					return fmt.Errorf("revert %s: parse live UFW state: %w", u.ID(), err)
				}
				if len(compareUFW(curSnap, wantSnap)) == 0 {
					alreadyDone[i] = true
				} else if ch.After != "" && digestBytes([]byte(curState.Value)) != ch.After {
					return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
				}
				ufwSnapData = snapBytes
			case strings.HasSuffix(ch.Target, ":"+string(StateKeyAvahi)):
				wantSnap, err := parseAvahiSnapshot(snapBytes)
				if err != nil {
					return fmt.Errorf("revert %s: validate avahi snapshot: %w", u.ID(), err)
				}
				prov := u.host.AvahiProvider()
				if prov == nil {
					return fmt.Errorf("revert %s: %w: no avahi provider configured", u.ID(), ErrInvalidConfig)
				}
				curState, err := prov.Read(ctx, StateKeyAvahi)
				if err != nil {
					return fmt.Errorf("revert %s: read live avahi state: %w", u.ID(), err)
				}
				curSnap, err := parseAvahiSnapshot([]byte(curState.Value))
				if err != nil {
					return fmt.Errorf("revert %s: parse live avahi state: %w", u.ID(), err)
				}
				if curSnap == wantSnap {
					alreadyDone[i] = true
				} else if ch.After != "" && digestBytes([]byte(curState.Value)) != ch.After {
					return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
				}
				avahiSnapData = snapBytes
			case strings.HasSuffix(ch.Target, ":"+string(StateKeyAppFirewall)):
				wantSnap, err := parseAppFirewallSnapshot(snapBytes)
				if err != nil {
					return fmt.Errorf("revert %s: validate app-firewall snapshot: %w", u.ID(), err)
				}
				prov := u.host.AppFirewallProvider()
				if prov == nil {
					return fmt.Errorf("revert %s: %w: no macOS app-firewall provider configured", u.ID(), ErrInvalidConfig)
				}
				curState, err := prov.Read(ctx, StateKeyAppFirewall)
				if err != nil {
					return fmt.Errorf("revert %s: read live app-firewall state: %w", u.ID(), err)
				}
				curSnap, err := parseAppFirewallSnapshot([]byte(curState.Value))
				if err != nil {
					return fmt.Errorf("revert %s: parse live app-firewall state: %w", u.ID(), err)
				}
				if curSnap == wantSnap {
					alreadyDone[i] = true
				} else if ch.After != "" && digestBytes([]byte(curState.Value)) != ch.After {
					return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
				}
				appFWSnapData = snapBytes
			default:
				return fmt.Errorf("revert %s: %w: unknown state target %q", u.ID(), ErrInvalidConfig, ch.Target)
			}
		case contract.ActionNone, contract.ActionRemove:
		}
	}

	// AC-7: Never restore a UFW snapshot that would sever the proven mesh-VPN SSH path.
	if !consoleOnly && ufwSnapData != nil {
		meshProof, err := u.host.MeshVPNProof(ctx)
		if err != nil {
			return fmt.Errorf("revert %s: read mesh-vpn proof: %w", u.ID(), err)
		}
		if meshProof.Proven {
			wantUFW, _ := parseUFWSnapshot(ufwSnapData)
			if err := checkUFWPreservesMesh(wantUFW, meshProof); err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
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
			fileOwner := defaultOwner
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
		case contract.ActionSet:
			switch {
			case strings.HasSuffix(ch.Target, ":"+string(StateKeyUFW)):
				if err := tx.SetState(ctx, u.host.UFWProvider(), StateKeyUFW, contract.State{Value: string(ufwSnapData)}); err != nil {
					return fmt.Errorf("revert %s: restore UFW: %w", u.ID(), err)
				}
			case strings.HasSuffix(ch.Target, ":"+string(StateKeyAvahi)):
				if err := tx.SetState(ctx, u.host.AvahiProvider(), StateKeyAvahi, contract.State{Value: string(avahiSnapData)}); err != nil {
					return fmt.Errorf("revert %s: restore avahi: %w", u.ID(), err)
				}
			case strings.HasSuffix(ch.Target, ":"+string(StateKeyAppFirewall)):
				if err := tx.SetState(ctx, u.host.AppFirewallProvider(), StateKeyAppFirewall, contract.State{Value: string(appFWSnapData)}); err != nil {
					return fmt.Errorf("revert %s: restore macOS app-firewall: %w", u.ID(), err)
				}
			}
		case contract.ActionNone, contract.ActionRemove:
		}
	}

	if hasFileChange && u.host.OS() == OSLinux {
		if prov := u.host.AvahiProvider(); prov != nil {
			st, err := prov.Read(ctx, StateKeyAvahi)
			if err != nil {
				return fmt.Errorf("revert %s: read avahi state: %w", u.ID(), err)
			}
			curAvahi, err := parseAvahiSnapshot([]byte(st.Value))
			if err != nil {
				return fmt.Errorf("revert %s: parse avahi state: %w", u.ID(), err)
			}
			if curAvahi.Active {
				if err := u.host.ReloadAvahi(ctx); err != nil {
					return fmt.Errorf("revert %s: %w", u.ID(), err)
				}
			}
		}
	}
	return nil
}

func isArmValid(proof DeadManArmProof, bootID string, expectedRunID contract.RunID) bool {
	if !proof.Acknowledged || proof.RunID == "" || proof.BootID == "" || bootID == "" || proof.BootID != bootID {
		return false
	}
	if expectedRunID == "" || proof.RunID != expectedRunID {
		return false
	}
	return true
}

func isRecoveryClaimValid(claim DeadManRecoveryClaim, runID contract.RunID) bool {
	return claim.Authorized && claim.RunID != "" && runID != "" && claim.RunID == runID && (claim.EarlierBoot || claim.Expired)
}

func desiredUFW(cfg Config, mdnsIfaces []string) UFWSnapshot {
	filtered := FilterNonMeshInterfaces(mdnsIfaces, cfg.MeshInterface)
	if filtered == nil {
		filtered = []string{}
	}
	return UFWSnapshot{
		Version:         snapshotVersion,
		Enabled:         true,
		DefaultIncoming: policyDeny,
		DefaultOutgoing: policyAllow,
		DefaultRouted:   policyDeny,
		MeshSSHAllowed:  true,
		MeshInterface:   cfg.MeshInterface,
		SSHPort:         cfg.SSHPort,
		MDNSInterfaces:  filtered,
	}
}

func desiredAvahi(cfg Config) AvahiSnapshot {
	if cfg.MDNS == MDNSOff {
		return AvahiSnapshot{Version: snapshotVersion, Enabled: false, Active: false}
	}
	return AvahiSnapshot{Version: snapshotVersion, Enabled: true, Active: true}
}

func desiredAppFirewall(cfg Config) AppFirewallSnapshot {
	if cfg.MDNS == MDNSOff {
		return AppFirewallSnapshot{
			Version:              snapshotVersion,
			GlobalEnabled:        true,
			StealthMode:          true,
			BlockBonjourIncoming: true,
		}
	}
	// TSK-038 AC-3: on macOS, on-interfaces behaves as on (stealth mode off,
	// Bonjour incoming allowed).
	return AppFirewallSnapshot{
		Version:              snapshotVersion,
		GlobalEnabled:        true,
		StealthMode:          false,
		BlockBonjourIncoming: false,
	}
}

func checkUFWPreservesMesh(snap UFWSnapshot, proof MeshVPNProof) error {
	if !proof.Proven {
		return nil
	}
	if !snap.Enabled || strings.ToLower(snap.DefaultIncoming) != policyDeny {
		return nil
	}
	if !snap.MeshSSHAllowed || !strings.EqualFold(snap.MeshInterface, proof.Interface) || snap.SSHPort != proof.Port {
		return fmt.Errorf("%w: UFW rules do not allow SSH on %s:%d", ErrMeshListenerSevered, proof.Interface, proof.Port)
	}
	return nil
}

func compareUFW(cur, want UFWSnapshot) []string {
	cur = normaliseUFWSnapshot(cur)
	want = normaliseUFWSnapshot(want)
	var issues []string
	if cur.Enabled != want.Enabled {
		issues = append(issues, fmt.Sprintf("ufw enabled=%v (want %v)", cur.Enabled, want.Enabled))
	}
	if !strings.EqualFold(cur.DefaultIncoming, want.DefaultIncoming) {
		issues = append(issues, fmt.Sprintf("ufw default_incoming=%q (want %q)", cur.DefaultIncoming, want.DefaultIncoming))
	}
	if !strings.EqualFold(cur.DefaultOutgoing, want.DefaultOutgoing) {
		issues = append(issues, fmt.Sprintf("ufw default_outgoing=%q (want %q)", cur.DefaultOutgoing, want.DefaultOutgoing))
	}
	if !strings.EqualFold(cur.DefaultRouted, want.DefaultRouted) {
		issues = append(issues, fmt.Sprintf("ufw default_routed=%q (want %q)", cur.DefaultRouted, want.DefaultRouted))
	}
	if cur.MeshSSHAllowed != want.MeshSSHAllowed || cur.MeshInterface != want.MeshInterface || cur.SSHPort != want.SSHPort {
		issues = append(issues, fmt.Sprintf("ufw mesh ssh=%v on %s:%d (want %v on %s:%d)",
			cur.MeshSSHAllowed, cur.MeshInterface, cur.SSHPort, want.MeshSSHAllowed, want.MeshInterface, want.SSHPort))
	}
	for _, iface := range cur.MDNSInterfaces {
		if isMeshInterface(iface, want.MeshInterface) {
			issues = append(issues, fmt.Sprintf("ufw allows 5353/udp on mesh interface %q", iface))
		}
	}
	if !slices.Equal(cur.MDNSInterfaces, want.MDNSInterfaces) {
		issues = append(issues, fmt.Sprintf("ufw mdns_interfaces=%v (want %v)", cur.MDNSInterfaces, want.MDNSInterfaces))
	}
	return issues
}

func compareAvahi(cur, want AvahiSnapshot) []string {
	var issues []string
	if cur.Enabled != want.Enabled {
		issues = append(issues, fmt.Sprintf("avahi enabled=%v (want %v)", cur.Enabled, want.Enabled))
	}
	if cur.Active != want.Active {
		issues = append(issues, fmt.Sprintf("avahi active=%v (want %v)", cur.Active, want.Active))
	}
	return issues
}

func compareAppFirewall(cur, want AppFirewallSnapshot) []string {
	var issues []string
	if cur.GlobalEnabled != want.GlobalEnabled {
		issues = append(issues, fmt.Sprintf("app-firewall global_enabled=%v (want %v)", cur.GlobalEnabled, want.GlobalEnabled))
	}
	if cur.StealthMode != want.StealthMode {
		issues = append(issues, fmt.Sprintf("app-firewall stealth_mode=%v (want %v)", cur.StealthMode, want.StealthMode))
	}
	if cur.BlockBonjourIncoming != want.BlockBonjourIncoming {
		issues = append(issues, fmt.Sprintf("app-firewall block_bonjour_incoming=%v (want %v)", cur.BlockBonjourIncoming, want.BlockBonjourIncoming))
	}
	return issues
}

func normaliseUFWSnapshot(s UFWSnapshot) UFWSnapshot {
	s.Version = snapshotVersion
	if s.MDNSInterfaces == nil {
		s.MDNSInterfaces = []string{}
	} else {
		s.MDNSInterfaces = slices.Clone(s.MDNSInterfaces)
		slices.Sort(s.MDNSInterfaces)
	}
	return s
}

func parseUFWSnapshot(raw []byte) (UFWSnapshot, error) {
	var s UFWSnapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return UFWSnapshot{}, fmt.Errorf("%w: invalid UFW snapshot: %w", ErrInvalidConfig, err)
	}
	if s.Version != snapshotVersion {
		return UFWSnapshot{}, fmt.Errorf("%w: unsupported UFW snapshot version %d", ErrInvalidConfig, s.Version)
	}
	return normaliseUFWSnapshot(s), nil
}

func parseAvahiSnapshot(raw []byte) (AvahiSnapshot, error) {
	var s AvahiSnapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return AvahiSnapshot{}, fmt.Errorf("%w: invalid avahi snapshot: %w", ErrInvalidConfig, err)
	}
	if s.Version != snapshotVersion {
		return AvahiSnapshot{}, fmt.Errorf("%w: unsupported avahi snapshot version %d", ErrInvalidConfig, s.Version)
	}
	return s, nil
}

func parseAppFirewallSnapshot(raw []byte) (AppFirewallSnapshot, error) {
	var s AppFirewallSnapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return AppFirewallSnapshot{}, fmt.Errorf("%w: invalid app-firewall snapshot: %w", ErrInvalidConfig, err)
	}
	if s.Version != snapshotVersion {
		return AppFirewallSnapshot{}, fmt.Errorf("%w: unsupported app-firewall snapshot version %d", ErrInvalidConfig, s.Version)
	}
	return s, nil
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

func (u *Unit) setApplied(b planBundle) {
	u.mu.Lock()
	defer u.mu.Unlock()
	copied := b
	copied.resolvedMDNS = slices.Clone(b.resolvedMDNS)
	u.applied = &copied
}

func (u *Unit) appliedConfigAndMDNS() (Config, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.applied != nil {
		return u.applied.cfg, slices.Clone(u.applied.resolvedMDNS)
	}
	cfg, _, err := ParseConfig(u.host.OS(), nil)
	if err != nil {
		return Config{OS: u.host.OS(), MDNS: MDNSOff, MeshInterface: DefaultLinuxMeshIface, SSHPort: DefaultSSHPort, RemoteAccess: true}, nil
	}
	return cfg, nil
}

func appendNoticeChanges(changes []contract.Change, notices []string) []contract.Change {
	for _, n := range notices {
		changes = append(changes, contract.Change{
			Target: "notice:" + n,
			Action: contract.ActionNone,
			Risk:   contract.RiskLow,
		})
	}
	return changes
}

func emitNotices(tx contract.Tx, id contract.UnitID, notices []string) {
	for _, msg := range notices {
		tx.Emit(contract.Event{Kind: contract.EventWarning, Unit: id, Text: msg})
	}
}

func emitDisarmIfRemote(tx contract.Tx, id contract.UnitID, remoteAccess bool) {
	if !remoteAccess {
		return
	}
	tx.Emit(contract.Event{
		Kind: contract.EventHandover,
		Unit: id,
		Text: "Prove SSH connectivity over the mesh-VPN path and run `wskit disarm` before the dead-man timer expires (EPC-015 AC-9)",
	})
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
	OS               string              `json:"os"`
	MDNS             MDNSMode            `json:"mdns"`
	MDNSInterfaces   []string            `json:"mdns_interfaces"`
	MeshInterface    string              `json:"mesh_interface"`
	SSHPort          int                 `json:"ssh_port"`
	RemoteAccess     bool                `json:"remote_access"`
	AvahiPath        string              `json:"avahi_path"`
	AvahiBeforeEx    bool                `json:"avahi_before_exists"`
	AvahiBeforeMode  fs.FileMode         `json:"avahi_before_mode"`
	AvahiBeforeOwner contract.Owner      `json:"avahi_before_owner"`
	AvahiBeforeData  []byte              `json:"avahi_before_data"`
	AvahiWant        []byte              `json:"avahi_want"`
	WantUFW          UFWSnapshot         `json:"want_ufw"`
	WantAvahi        AvahiSnapshot       `json:"want_avahi"`
	WantAppFW        AppFirewallSnapshot `json:"want_app_fw"`
	Changes          []contract.Change   `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		OS:               b.cfg.OS,
		MDNS:             b.cfg.MDNS,
		MDNSInterfaces:   b.resolvedMDNS,
		MeshInterface:    b.cfg.MeshInterface,
		SSHPort:          b.cfg.SSHPort,
		RemoteAccess:     b.cfg.RemoteAccess,
		AvahiPath:        b.avahiPath,
		AvahiBeforeEx:    b.avahiBefore.Exists,
		AvahiBeforeMode:  b.avahiBefore.Mode,
		AvahiBeforeOwner: b.avahiBefore.Owner,
		AvahiBeforeData:  b.avahiBefore.Data,
		AvahiWant:        b.avahiWant,
		WantUFW:          b.wantUFW,
		WantAvahi:        b.wantAvahi,
		WantAppFW:        b.wantAppFW,
		Changes:          b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("firewall-" + hexSum[:16]), contract.Digest(hexSum)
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
