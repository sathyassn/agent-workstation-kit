package ssh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Check names reported by Verify.
const (
	CheckDropInFile   = "ssh.dropin_config"
	CheckSSHDValidate = "ssh.sshd_validate"
	CheckSSHDPolicy   = "ssh.effective_policy"
	CheckSSHActive    = "ssh.service_active"
)

// State keys and service state values recorded through tx.SetState.
const (
	StateKeySSHService   contract.StateKey = "ssh.service"
	ServiceStateReleased string            = "released"
)

const (
	filePerm           fs.FileMode = 0o600
	maxCachedPlans     int         = 32
	serviceSnapshotVer int         = 2
	trustedSSHDBin     string      = "/usr/sbin/sshd"
)

// Loopback plus a CGNAT address (RFC 6598) so Match Address blocks for both
// paths are evaluated.
var effectivePolicyTestAddrs = []string{"127.0.0.1", netip.AddrFrom4([4]byte{100, 64, 0, 1}).String()}

// FileState summarises a target file inspected without following symlinks.
type FileState struct {
	Exists  bool
	Regular bool
	Symlink bool
	Mode    fs.FileMode
	Data    []byte
}

// DeadManArmProof is the acknowledged, run- and boot-bound proof that a
// dead-man timer is actively armed for the current apply or revert run.
type DeadManArmProof struct {
	RunID        contract.RunID
	BootID       string
	Acknowledged bool
}

// DeadManRecoveryClaim is a separate run-bound claim authorising recovery
// revert of an earlier-boot armed step or an expired deadline.
type DeadManRecoveryClaim struct {
	RunID       contract.RunID
	EarlierBoot bool
	Expired     bool
	Authorized  bool
}

// DeadManStatus reports the dead-man timer state required by EPC-015 AC-5, AC-6.
type DeadManStatus interface {
	ArmProof(ctx context.Context) (DeadManArmProof, error)
	CurrentBootID(ctx context.Context) (string, error)
	ExpectedRunID(ctx context.Context) (contract.RunID, error)
	RecoveryClaim(ctx context.Context, runID contract.RunID) (DeadManRecoveryClaim, error)
	EarlierBootArmed(ctx context.Context) (bool, error)
	ConsoleOnly(ctx context.Context) (bool, error)
}

// RunIDProvider is an optional capability on contract.Tx exposing the active run ID.
type RunIDProvider interface {
	RunID() contract.RunID
}

// MeshVPNListenerProof identifies a proven mesh-VPN SSH endpoint, client IP,
// login account, key algorithm, completed auth methods, authorized_keys path,
// and live UsePAM setting that Revert must preserve (EPC-015 AC-7) unless
// operating in console-only mode.
type MeshVPNListenerProof struct {
	Proven            bool
	Address           string
	Port              int
	Account           string
	HomeDir           string
	ClientAddr        string
	RequirePubkey     bool
	KeyAlgorithm      string
	CompletedMethods  []string
	AuthorizedKeyFile string
	LiveUsePAM        string
}

// ServiceSnapshot captures the SSH service and socket state before Apply (Version 2).
// On macOS, Masked means `launchctl print-disabled system` reports
// `"com.openssh.sshd" => disabled`, and Enabled means the service is not
// disabled in launchd (!Masked) and loaded for on-demand activation.
type ServiceSnapshot struct {
	Version             int  `json:"version"`
	Masked              bool `json:"masked"`
	Enabled             bool `json:"enabled"`
	WantActiveOnRestore bool `json:"want_active_on_restore"`
	SocketMasked        bool `json:"socket_masked"`
	SocketEnabled       bool `json:"socket_enabled"`
	SocketWantActive    bool `json:"socket_want_active"`
}

// ServiceController manages the SSH daemon release (S5 unmask), restore, and reload.
type ServiceController interface {
	Release(ctx context.Context) error
	Restore(ctx context.Context, snap ServiceSnapshot) error
	Reload(ctx context.Context) error
	Active(ctx context.Context) (bool, error)
	Masked(ctx context.Context) (bool, error)
}

// ExtendedServiceController is an optional extension on ServiceController for
// Version 2 enablement, Ubuntu 24.04 ssh.socket state, and deferred start/restart.
type ExtendedServiceController interface {
	Enabled(ctx context.Context) (bool, error)
	SocketState(ctx context.Context) (masked, enabled, active bool, err error)
	StartOrReload(ctx context.Context, restartSocket bool) error
}

// ServiceStateProvider adapts a ServiceController into a contract.StateProvider
// so engine.Engine snapshots and rolls back SSH service/socket mask, enablement,
// and deferred activation state atomically alongside the sshd drop-in file.
type ServiceStateProvider struct {
	providerName         contract.StateProviderName
	svc                  ServiceController
	mu                   sync.Mutex
	pendingActiveRestore bool
	pendingSocketRestore bool
}

var _ contract.StateProvider = (*ServiceStateProvider)(nil)

// NewServiceStateProvider wraps svc as a contract.StateProvider for osName
// (contract.ProviderUnitMasks on Linux, contract.ProviderLaunchd on macOS).
func NewServiceStateProvider(osName string, svc ServiceController) *ServiceStateProvider {
	name := contract.ProviderUnitMasks
	if osName == OSMacOS {
		name = contract.ProviderLaunchd
	}
	return &ServiceStateProvider{providerName: name, svc: svc}
}

// Name returns the OS-specific state provider name.
func (p *ServiceStateProvider) Name() contract.StateProviderName { return p.providerName }

// Read returns the current SSH service mask/active snapshot as canonical JSON.
func (p *ServiceStateProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeySSHService {
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	snap, err := p.readSnapshot(ctx)
	if err != nil {
		return contract.State{}, err
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return contract.State{}, fmt.Errorf("marshal ssh service state: %w", err)
	}
	return contract.State{Value: string(raw)}, nil
}

// Write applies ServiceStateReleased (calling Release) or a JSON ServiceSnapshot
// (calling Restore).
func (p *ServiceStateProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if key != StateKeySSHService {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	if p.svc == nil {
		return fmt.Errorf("%w: no ssh service controller configured", ErrInvalidConfig)
	}
	if want.Value == ServiceStateReleased {
		if err := p.svc.Release(ctx); err != nil {
			return fmt.Errorf("release ssh service: %w", err)
		}
		return nil
	}
	snap, err := parseServiceSnapshot([]byte(want.Value))
	if err != nil {
		return err
	}
	if err := p.svc.Restore(ctx, snap); err != nil {
		return fmt.Errorf("restore ssh service state: %w", err)
	}
	p.mu.Lock()
	if snap.Masked {
		p.pendingActiveRestore = false
		p.pendingSocketRestore = false
	} else {
		p.pendingActiveRestore = snap.WantActiveOnRestore
		p.pendingSocketRestore = snap.SocketWantActive
	}
	p.mu.Unlock()
	return nil
}

// Snapshot captures the pre-apply SSH service mask and running state.
func (p *ServiceStateProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	snap, err := p.readSnapshot(ctx)
	if err != nil {
		return contract.Snapshot{}, err
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal ssh service snapshot: %w", err)
	}
	return contract.Snapshot{Provider: p.providerName, Data: raw}, nil
}

// Restore restores the SSH service/socket mask and enablement state from s,
// recording deferred start/reload intent when the service or socket was active
// before apply so backup.go:675 matches byte-for-byte before restoreOne runs.
func (p *ServiceStateProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if s.Provider != p.providerName {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.providerName)
	}
	if p.svc == nil {
		return fmt.Errorf("%w: no ssh service controller configured", ErrInvalidConfig)
	}
	snap, err := parseServiceSnapshot(s.Data)
	if err != nil {
		return err
	}
	// Three pre-apply states:
	// 1. Masked == true -> stop & mask, no deferred activation.
	// 2. !Masked && (WantActiveOnRestore || SocketWantActive) -> unmask & restore
	//    recorded enablement, defer start/reload until after restoreOne.
	// 3. !Masked && !WantActiveOnRestore && !SocketWantActive -> stop & restore
	//    recorded Enabled/SocketEnabled without starting; no deferred activation.
	if err := p.svc.Restore(ctx, snap); err != nil {
		return fmt.Errorf("restore ssh service snapshot: %w", err)
	}
	p.mu.Lock()
	if snap.Masked {
		p.pendingActiveRestore = false
		p.pendingSocketRestore = false
	} else {
		p.pendingActiveRestore = snap.WantActiveOnRestore
		p.pendingSocketRestore = snap.SocketWantActive
	}
	p.mu.Unlock()
	return nil
}

// ConsumePendingRestore atomically returns and clears deferred service/socket
// activation flags set by Restore.
func (p *ServiceStateProvider) ConsumePendingRestore() (wantService, wantSocket bool) {
	if p == nil {
		return false, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	wantService, wantSocket = p.pendingActiveRestore, p.pendingSocketRestore
	p.pendingActiveRestore = false
	p.pendingSocketRestore = false
	return wantService, wantSocket
}

// RollbackReloadValidator implements engine.RestoreValidator so that after
// engine.Engine restores the sshd drop-in file on rollback or Resume, an
// originally-active SSH service or socket validates and starts/reloads the
// restored on-disk configuration (EPC-015 AC-4). Unrelated unit restores and
// State 3 (!WantActiveOnRestore) restores are strict no-ops.
type RollbackReloadValidator struct {
	host    Host
	svcProv *ServiceStateProvider
}

// NewRollbackReloadValidator constructs a RollbackReloadValidator for host.
func NewRollbackReloadValidator(host Host) *RollbackReloadValidator {
	var sp *ServiceStateProvider
	if host != nil {
		sp, _ = host.ServiceStateProvider().(*ServiceStateProvider)
	}
	return &RollbackReloadValidator{host: host, svcProv: sp}
}

// Name returns the validator name reported by engine.Engine.
func (v *RollbackReloadValidator) Name() string { return "ssh.rollback_reload" }

// Validate starts/reloads sshd or ssh.socket only when UnitSSH's own Restore
// marked deferred activation pending.
func (v *RollbackReloadValidator) Validate(ctx context.Context) error {
	if v.host == nil {
		return nil
	}
	wantSvc, wantSock := v.svcProv.ConsumePendingRestore()
	if !wantSvc && !wantSock {
		return nil
	}
	if err := v.host.ValidateSSHDConfig(ctx, v.host.DropInPath()); err != nil {
		return fmt.Errorf("validate restored sshd config: %w", err)
	}
	if v.svcProv != nil {
		if ext, ok := v.svcProv.svc.(ExtendedServiceController); ok {
			if err := ext.StartOrReload(ctx, wantSock); err != nil {
				return fmt.Errorf("start/reload restored sshd: %w", err)
			}
			return nil
		}
	}
	if err := v.host.ReloadSSH(ctx); err != nil {
		return fmt.Errorf("reload restored sshd config: %w", err)
	}
	return nil
}

func (p *ServiceStateProvider) readSnapshot(ctx context.Context) (ServiceSnapshot, error) {
	if p.svc == nil {
		return ServiceSnapshot{}, fmt.Errorf("%w: no ssh service controller configured", ErrInvalidConfig)
	}
	masked, err := p.svc.Masked(ctx)
	if err != nil {
		return ServiceSnapshot{}, fmt.Errorf("read ssh masked state: %w", err)
	}
	active, err := p.svc.Active(ctx)
	if err != nil {
		return ServiceSnapshot{}, fmt.Errorf("read ssh active state: %w", err)
	}
	enabled := !masked
	var sockMasked, sockEnabled, sockActive bool
	if ext, ok := p.svc.(ExtendedServiceController); ok {
		enabled, err = ext.Enabled(ctx)
		if err != nil {
			return ServiceSnapshot{}, fmt.Errorf("read ssh enabled state: %w", err)
		}
		sockMasked, sockEnabled, sockActive, err = ext.SocketState(ctx)
		if err != nil {
			return ServiceSnapshot{}, fmt.Errorf("read ssh.socket state: %w", err)
		}
	}
	p.mu.Lock()
	wantActive := active || p.pendingActiveRestore
	wantSockActive := sockActive || p.pendingSocketRestore
	p.mu.Unlock()
	return ServiceSnapshot{
		Version:             serviceSnapshotVer,
		Masked:              masked,
		Enabled:             enabled,
		WantActiveOnRestore: wantActive,
		SocketMasked:        sockMasked,
		SocketEnabled:       sockEnabled,
		SocketWantActive:    wantSockActive,
	}, nil
}

func parseServiceSnapshot(data []byte) (ServiceSnapshot, error) {
	var snap ServiceSnapshot
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return ServiceSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if snap.Version != serviceSnapshotVer {
		return ServiceSnapshot{}, fmt.Errorf("%w: unsupported ssh service snapshot version %d", platform.ErrCorruptSnapshot, snap.Version)
	}
	return snap, nil
}

// ConfigValidator validates the sshd configuration before reload.
type ConfigValidator func(ctx context.Context, dropInPath string) error

// EffectivePolicyRunner returns raw `sshd -T -C user=<u>,host=localhost,addr=<addr>` output.
type EffectivePolicyRunner func(ctx context.Context, username, addr string) (string, error)

// RevertListenerChecker verifies whether the post-revert sshd configuration
// still listens on the proven mesh-VPN endpoint.
type RevertListenerChecker func(ctx context.Context, proof MeshVPNListenerProof, postRevertDropIn []byte) error

// Host abstracts filesystem, dead-man timer, sshd validation, effective policy,
// mesh-VPN listener proof, and service control.
type Host interface {
	OS() string
	DropInPath() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	DeadManArmProof(ctx context.Context) (DeadManArmProof, error)
	CurrentBootID(ctx context.Context) (string, error)
	ExpectedRunID(ctx context.Context) (contract.RunID, error)
	DeadManRecoveryClaim(ctx context.Context, runID contract.RunID) (DeadManRecoveryClaim, error)
	DeadManEarlierBootArmed(ctx context.Context) (bool, error)
	DeadManConsoleOnly(ctx context.Context) (bool, error)
	MeshVPNProof(ctx context.Context) (MeshVPNListenerProof, error)
	CheckRevertListenerPreserved(ctx context.Context, proof MeshVPNListenerProof, postRevertDropIn []byte) error
	ValidateSSHDConfig(ctx context.Context, dropInPath string) error
	ValidateEffectivePolicy(ctx context.Context, cfg Config) error
	ServiceStateProvider() contract.StateProvider
	ReloadSSH(ctx context.Context) error
	IsSSHActive(ctx context.Context) (bool, error)
}

// BackupReader is the optional backup-lookup capability supplied by a revert Tx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// GroupLookup resolves an account's live primary and supplementary group names.
type GroupLookup func(ctx context.Context, username string) ([]string, error)

// OSHost is the default Host for Linux and macOS.
type OSHost struct {
	osName           string
	dropInPath       string
	mainConfigPath   string
	deadman          DeadManStatus
	svc              ServiceController
	svcProvider      contract.StateProvider
	validator        ConfigValidator
	effectiveRunner  EffectivePolicyRunner
	meshProof        MeshVPNListenerProof
	revertChecker    RevertListenerChecker
	platformListener PlatformListener
	groupLookup      GroupLookup
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithDropInPath overrides the sshd_config.d drop-in file path.
func WithDropInPath(path string) OSHostOption { return func(h *OSHost) { h.dropInPath = path } }

// WithMainConfigPath overrides the main sshd_config path scanned for Match blocks.
func WithMainConfigPath(path string) OSHostOption { return func(h *OSHost) { h.mainConfigPath = path } }

// WithDeadManStatus injects the dead-man timer status probe.
func WithDeadManStatus(d DeadManStatus) OSHostOption { return func(h *OSHost) { h.deadman = d } }

// WithServiceController injects the SSH service controller and wires a default
// ServiceStateProvider backed by it.
func WithServiceController(s ServiceController) OSHostOption {
	return func(h *OSHost) {
		h.svc = s
		if h.svcProvider == nil && s != nil {
			h.svcProvider = NewServiceStateProvider(h.osName, s)
		}
	}
}

// WithServiceStateProvider injects a custom contract.StateProvider for SSH service state.
func WithServiceStateProvider(p contract.StateProvider) OSHostOption {
	return func(h *OSHost) { h.svcProvider = p }
}

// WithConfigValidator injects the sshd -t configuration validator.
func WithConfigValidator(fn ConfigValidator) OSHostOption {
	return func(h *OSHost) { h.validator = fn }
}

// WithEffectivePolicyRunner injects the `sshd -T -C` runner.
func WithEffectivePolicyRunner(fn EffectivePolicyRunner) OSHostOption {
	return func(h *OSHost) { h.effectiveRunner = fn }
}

// WithMeshVPNProof configures the proven mesh-VPN SSH endpoint preserved across Revert.
func WithMeshVPNProof(p MeshVPNListenerProof) OSHostOption {
	return func(h *OSHost) { h.meshProof = p }
}

// WithRevertListenerChecker injects a custom post-revert mesh listener checker.
func WithRevertListenerChecker(fn RevertListenerChecker) OSHostOption {
	return func(h *OSHost) { h.revertChecker = fn }
}

// WithPlatformListener injects Ubuntu ssh.socket or macOS launchd listener metadata.
func WithPlatformListener(pl PlatformListener) OSHostOption {
	return func(h *OSHost) { h.platformListener = pl }
}

// WithGroupLookup injects a live OS group resolver for AllowGroups/DenyGroups checks.
func WithGroupLookup(fn GroupLookup) OSHostOption {
	return func(h *OSHost) { h.groupLookup = fn }
}

// NewOSHost constructs an OSHost for osName ("linux" or "macos").
// On macOS, DropInPath defaults to canonical /private/etc/ssh/sshd_config.d/...
// so O_NOFOLLOW never encounters the /etc -> private/etc symlink.
func NewOSHost(osName string, opts ...OSHostOption) *OSHost {
	dropIn := DefaultDropInPath
	mainCfg := DefaultSSHDConfigPath
	if osName == OSMacOS {
		dropIn = DefaultMacOSDropInPath
		mainCfg = DefaultMacOSSSHDConfigPath
	}
	h := &OSHost{
		osName:         osName,
		dropInPath:     dropIn,
		mainConfigPath: mainCfg,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// OS returns the host operating system name.
func (h *OSHost) OS() string { return h.osName }

// DropInPath returns the managed sshd_config.d drop-in path.
func (h *OSHost) DropInPath() string { return h.dropInPath }

// ServiceStateProvider returns the SSH service contract.StateProvider.
func (h *OSHost) ServiceStateProvider() contract.StateProvider { return h.svcProvider }

// Owner returns the current process UID/GID as a contract.Owner.
func (h *OSHost) Owner(ctx context.Context) (contract.Owner, error) {
	if err := ctx.Err(); err != nil {
		return contract.Owner{}, fmt.Errorf("owner: %w", err)
	}
	u, err := user.Current()
	if err != nil {
		return contract.Owner{}, fmt.Errorf("current user: %w", err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return contract.Owner{}, fmt.Errorf("parse uid %q: %w", u.Uid, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return contract.Owner{}, fmt.Errorf("parse gid %q: %w", u.Gid, err)
	}
	return contract.Owner{UID: uid, GID: gid}, nil
}

// ReadFile inspects path with Lstat and reads its bytes if it is a regular file.
func (h *OSHost) ReadFile(ctx context.Context, path string) (FileState, error) {
	if err := ctx.Err(); err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileState{Exists: false}, nil
		}
		return FileState{}, fmt.Errorf("lstat %s: %w", path, err)
	}
	st := FileState{
		Exists:  true,
		Regular: info.Mode().IsRegular(),
		Symlink: info.Mode()&os.ModeSymlink != 0,
		Mode:    info.Mode().Perm(),
	}
	if !st.Regular || st.Symlink {
		return st, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // owned sshd drop-in path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// DeadManArmProof fails closed (unacknowledged) when no DeadManStatus is configured.
func (h *OSHost) DeadManArmProof(ctx context.Context) (DeadManArmProof, error) {
	if h.deadman == nil {
		return DeadManArmProof{}, nil
	}
	proof, err := h.deadman.ArmProof(ctx)
	if err != nil {
		return DeadManArmProof{}, fmt.Errorf("check dead-man arm proof: %w", err)
	}
	return proof, nil
}

// CurrentBootID returns the current host boot identifier.
func (h *OSHost) CurrentBootID(ctx context.Context) (string, error) {
	if h.deadman == nil {
		return "", nil
	}
	id, err := h.deadman.CurrentBootID(ctx)
	if err != nil {
		return "", fmt.Errorf("read current boot id: %w", err)
	}
	return id, nil
}

// ExpectedRunID returns the current operation run identifier bound to the dead-man timer.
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
	claim, err := h.deadman.RecoveryClaim(ctx, runID)
	if err != nil {
		return DeadManRecoveryClaim{}, fmt.Errorf("check dead-man recovery claim: %w", err)
	}
	return claim, nil
}

// DeadManEarlierBootArmed checks whether an earlier-boot armed step awaits restore.
func (h *OSHost) DeadManEarlierBootArmed(ctx context.Context) (bool, error) {
	if h.deadman == nil {
		return false, nil
	}
	expired, err := h.deadman.EarlierBootArmed(ctx)
	if err != nil {
		return false, fmt.Errorf("check dead-man earlier boot: %w", err)
	}
	return expired, nil
}

// DeadManConsoleOnly reports whether the host is explicitly in remote-access=off console mode.
func (h *OSHost) DeadManConsoleOnly(ctx context.Context) (bool, error) {
	if h.deadman == nil {
		return false, nil
	}
	console, err := h.deadman.ConsoleOnly(ctx)
	if err != nil {
		return false, fmt.Errorf("check dead-man console mode: %w", err)
	}
	return console, nil
}

// MeshVPNProof returns the configured proven mesh-VPN listener proof.
func (h *OSHost) MeshVPNProof(context.Context) (MeshVPNListenerProof, error) {
	return h.meshProof, nil
}

// CheckRevertListenerPreserved verifies that reverting the drop-in preserves
// the proven mesh-VPN listener, login account, live groups, and auth
// requirements by staging the candidate post-revert config and evaluating it
// with native `sshd -T -C` (passing host=<clientAddr> with UseDNS no).
func (h *OSHost) CheckRevertListenerPreserved(ctx context.Context, proof MeshVPNListenerProof, postRevertDropIn []byte) error {
	if !proof.Proven {
		return nil
	}
	if h.revertChecker != nil {
		if err := h.revertChecker(ctx, proof, postRevertDropIn); err != nil {
			return fmt.Errorf("%w: %w", ErrMeshListenerSevered, err)
		}
		return nil
	}
	candidateRaw, err := EvaluateCandidateSSHDConfig(ctx, h.mainConfigPath, h.dropInPath, postRevertDropIn, proof)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMeshListenerSevered, err)
	}
	if err := CheckPlatformListener(h.osName, h.platformListener, candidateRaw, proof.Address, proof.Port); err != nil {
		return fmt.Errorf("%w: %w", ErrMeshListenerSevered, err)
	}
	liveGroups, err := h.lookupUserGroups(ctx, proof.Account)
	if err != nil {
		return fmt.Errorf("%w: lookup live groups for %q: %w", ErrMeshListenerSevered, proof.Account, err)
	}
	if proof.HomeDir == "" && proof.Account != "" {
		if u, uErr := user.Lookup(proof.Account); uErr == nil && u.HomeDir != "" {
			proof.HomeDir = u.HomeDir
		}
	}
	if err := CheckEffectiveAccountAndAuth(candidateRaw, proof, liveGroups); err != nil {
		return fmt.Errorf("%w: %w", ErrMeshListenerSevered, err)
	}
	return nil
}

func (h *OSHost) lookupUserGroups(ctx context.Context, username string) ([]string, error) {
	if h.groupLookup != nil {
		return h.groupLookup(ctx, username)
	}
	if username == "" {
		return nil, nil
	}
	u, err := user.Lookup(username)
	if err != nil {
		return nil, fmt.Errorf("lookup user %q: %w", username, err)
	}
	gids, err := u.GroupIds()
	if err != nil {
		return nil, fmt.Errorf("lookup group ids for %q: %w", username, err)
	}
	if u.Gid != "" && !slices.Contains(gids, u.Gid) {
		gids = append(gids, u.Gid)
	}
	names := make([]string, 0, len(gids))
	for _, gid := range gids {
		if g, gErr := user.LookupGroupId(gid); gErr == nil && g.Name != "" {
			names = append(names, g.Name)
		}
	}
	return names, nil
}

// ValidateSSHDConfig validates sshd configuration using the trusted /usr/sbin/sshd -t binary.
func (h *OSHost) ValidateSSHDConfig(ctx context.Context, dropInPath string) error {
	if h.validator != nil {
		if err := h.validator(ctx, dropInPath); err != nil {
			return fmt.Errorf("%w: %w", ErrValidationFailed, err)
		}
		return nil
	}
	cmd := exec.CommandContext(ctx, trustedSSHDBin, "-t")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %w (%s)", ErrValidationFailed, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ValidateEffectivePolicy checks `sshd -T -C` for every allowed user and test
// address, and scans sshd_config + Include files for Match blocks overriding
// hardened keywords.
func (h *OSHost) ValidateEffectivePolicy(ctx context.Context, cfg Config) error {
	if h.mainConfigPath != "" {
		if _, err := os.Lstat(h.mainConfigPath); err == nil {
			if err := ScanSSHDMatchBlocks(h.mainConfigPath); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: inspect %s: %w", ErrPolicyViolation, h.mainConfigPath, err)
		}
	}

	addrs := slices.Clone(effectivePolicyTestAddrs)
	if cfg.ListenAddress != "" && !slices.Contains(addrs, cfg.ListenAddress) {
		addrs = append(addrs, cfg.ListenAddress)
	}
	for _, u := range cfg.AllowUsers {
		for _, addr := range addrs {
			raw, err := h.evalEffectivePolicy(ctx, u, addr)
			if err != nil {
				return fmt.Errorf("%w: sshd -T -C user=%s,addr=%s: %w", ErrPolicyViolation, u, addr, err)
			}
			if err := CheckEffectivePolicy(raw, cfg); err != nil {
				return fmt.Errorf("user=%s addr=%s: %w", u, addr, err)
			}
		}
	}
	return nil
}

func (h *OSHost) evalEffectivePolicy(ctx context.Context, username, addr string) (string, error) {
	if h.effectiveRunner != nil {
		return h.effectiveRunner(ctx, username, addr)
	}
	conn := fmt.Sprintf("user=%s,host=localhost,addr=%s", username, addr)
	cmd := exec.CommandContext(ctx, trustedSSHDBin, "-T", "-C", conn) //nolint:gosec // trusted fixed /usr/sbin/sshd binary with validated user/addr
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w (%s)", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// ReloadSSH reloads the SSH daemon after sshd -t succeeds.
func (h *OSHost) ReloadSSH(ctx context.Context) error {
	if h.svc == nil {
		return fmt.Errorf("%w: no ssh service controller configured", ErrInvalidConfig)
	}
	if err := h.svc.Reload(ctx); err != nil {
		return fmt.Errorf("reload ssh service: %w", err)
	}
	return nil
}

// IsSSHActive reports whether the SSH daemon is active.
func (h *OSHost) IsSSHActive(ctx context.Context) (bool, error) {
	if h.svc == nil {
		return false, fmt.Errorf("%w: no ssh service controller configured", ErrInvalidConfig)
	}
	active, err := h.svc.Active(ctx)
	if err != nil {
		return false, fmt.Errorf("check ssh active: %w", err)
	}
	return active, nil
}

type planBundle struct {
	osName       string
	cfg          Config
	dropInPath   string
	dropInData   []byte
	dropInBefore FileState
	deadManArmed bool
	changes      []contract.Change
}

// Unit implements contract.Unit for contract.UnitSSH (EPC-015).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs an ssh Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitSSH.
func (u *Unit) ID() contract.UnitID { return contract.UnitSSH }

// Describe returns static metadata, owned paths, and owned state keys for the ssh unit.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitAccounts, contract.UnitFirewall},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.host.DropInPath()},
		OwnedStateKeys: []contract.StateKey{StateKeySSHService},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether the hardened sshd drop-in exists on the host.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	st, err := u.host.ReadFile(ctx, u.host.DropInPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	return contract.Status{Unit: u.ID(), Applied: st.Exists && st.Regular && !st.Symlink, Drift: []string{}}, nil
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

// Plan validates ssh config, checks drop-in directory and run+boot-bound
// dead-man timer prerequisites (AC-5, AC-6, AC-8), and builds the plan.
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
	dropInPath := u.host.DropInPath()
	dropInDir := filepath.Dir(dropInPath)
	dirState, err := u.host.ReadFile(ctx, dropInDir)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !dirState.Exists {
		blockers = append(blockers, dropInDir+" directory does not exist")
	} else if dirState.Symlink || dirState.Regular {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrInvalidConfig, dropInDir)
	}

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
	armed := isArmValid(armProof, bootID, expectedRunID)
	if cfg.RemoteAccess {
		if !armed {
			blockers = append(blockers, "dead-man timer must be armed and acknowledged for this run and boot before applying ssh with remote-access=on")
		}
	} else {
		consoleOnly, err := u.host.DeadManConsoleOnly(ctx)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if !consoleOnly {
			blockers = append(blockers, "console-only dead-man mode must be confirmed before applying ssh with remote-access=off")
		}
	}
	earlierBoot, err := u.host.DeadManEarlierBootArmed(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if earlierBoot {
		blockers = append(blockers, "armed ssh step from an earlier boot must be restored at once before applying")
	}

	dropInBefore, err := u.host.ReadFile(ctx, dropInPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if dropInBefore.Exists && (dropInBefore.Symlink || !dropInBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, dropInPath)
	}

	dropInData := RenderSSHDConfig(cfg)
	svcProviderName := contract.ProviderUnitMasks
	if osName == OSMacOS {
		svcProviderName = contract.ProviderLaunchd
	}
	changes := []contract.Change{
		fileChange(dropInPath, dropInBefore, dropInData),
		{Target: string(svcProviderName) + ":" + string(StateKeySSHService), Action: contract.ActionSet, Risk: contract.RiskHigh},
	}

	b := planBundle{
		osName:       osName,
		cfg:          cfg,
		dropInPath:   dropInPath,
		dropInData:   dropInData,
		dropInBefore: dropInBefore,
		deadManArmed: armed,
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
	if !b.cfg.RemoteAccess {
		consoleOnly, err := u.host.DeadManConsoleOnly(ctx)
		if err != nil {
			return fmt.Errorf("preconditions %s: %w", u.ID(), err)
		}
		if !consoleOnly {
			return fmt.Errorf("preconditions %s: %w: console-only mode not confirmed", u.ID(), ErrDeadManRequired)
		}
	}
	earlierBoot, err := u.host.DeadManEarlierBootArmed(ctx)
	if err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if earlierBoot {
		return fmt.Errorf("preconditions %s: %w: earlier-boot armed step must be restored first", u.ID(), ErrDeadManRequired)
	}
	if err := verifyPreApplyState(ctx, u.host, b.dropInPath, b.dropInBefore); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if u.host.ServiceStateProvider() == nil {
		return fmt.Errorf("preconditions %s: %w: no ssh service state provider configured", u.ID(), ErrInvalidConfig)
	}
	return nil
}

// Apply enforces the run+boot-bound dead-man timer gate (AC-5, AC-6, AC-8),
// writes the hardened drop-in via tx.WriteFile, validates `sshd -t` AND
// effective `sshd -T` policy BEFORE releasing SSH via tx.SetState (so engine
// rollback restores both file and service state on any failure), reloads SSH,
// and emits the disarm hand-over (AC-9).
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	// Engine.Plan replaces Plan.Digest with its own canonical engine digest;
	// bind Apply by Plan.ID, Unit, and approved Changes plus live state recheck.
	if p.Unit != u.ID() || !slices.Equal(p.Changes, b.changes) {
		return fmt.Errorf("apply %s: %w: plan does not match approved change set", u.ID(), ErrPlanDrifted)
	}

	// AC-5 & AC-8: Require run+boot-bound acknowledged arm (bound strictly to
	// tx.RunID() with no fallback to timer ExpectedRunID) when remote-access=on,
	// or explicit DeadManConsoleOnly confirmation when remote-access=off.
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
	// AC-6: Refuse apply if an armed step from an earlier boot awaits recovery.
	earlierBoot, err := u.host.DeadManEarlierBootArmed(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if earlierBoot {
		return fmt.Errorf("apply %s: %w: earlier-boot armed step must be restored first", u.ID(), ErrDeadManRequired)
	}

	if err := verifyPreApplyState(ctx, u.host, b.dropInPath, b.dropInBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	svcProv := u.host.ServiceStateProvider()
	if svcProv == nil {
		return fmt.Errorf("apply %s: %w: no ssh service state provider configured", u.ID(), ErrInvalidConfig)
	}

	if !b.dropInBefore.Exists || !bytes.Equal(b.dropInBefore.Data, b.dropInData) {
		owner, err := u.host.Owner(ctx)
		if err != nil {
			return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
		}
		perm := filePerm
		if b.dropInBefore.Exists && b.dropInBefore.Mode != 0 {
			perm = b.dropInBefore.Mode
		}
		if err := tx.WriteFile(ctx, b.dropInPath, b.dropInData, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.dropInPath, err)
		}
	}

	// Validate sshd -t AND effective sshd -T policy BEFORE releasing/reloading SSH
	// so a broken or overridden config is rolled back without touching the daemon.
	if err := u.host.ValidateSSHDConfig(ctx, b.dropInPath); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := u.host.ValidateEffectivePolicy(ctx, b.cfg); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	// Record and release SSH service state through tx.SetState so engine rollback
	// automatically restores prior mask/running state if Release or Reload fails.
	if err := tx.SetState(ctx, svcProv, StateKeySSHService, contract.State{Value: ServiceStateReleased}); err != nil {
		return fmt.Errorf("apply %s: set %s: %w", u.ID(), StateKeySSHService, err)
	}
	if err := u.host.ReloadSSH(ctx); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	// AC-9: After applying under the dead-man timer, next step is `disarm`.
	if b.cfg.RemoteAccess {
		tx.Emit(contract.Event{
			Unit: u.ID(),
			Kind: contract.EventHandover,
			Text: "Prove SSH connectivity over the mesh-VPN path and run `wskit disarm` before the dead-man timer expires.",
		})
	}
	return nil
}

// Verify checks the drop-in file, sshd -t, effective sshd -T policy (including
// Match blocks / AllowUsers / Include), and confirms SSH is active.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var fileIssues, valIssues, policyIssues, svcIssues []string
	st, err := u.host.ReadFile(ctx, b.dropInPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !st.Exists || st.Symlink || !st.Regular || !bytes.Equal(st.Data, b.dropInData) {
		fileIssues = append(fileIssues, b.dropInPath+" missing or differs from plan")
	}
	if err := u.host.ValidateSSHDConfig(ctx, b.dropInPath); err != nil {
		valIssues = append(valIssues, err.Error())
	}
	if err := u.host.ValidateEffectivePolicy(ctx, b.cfg); err != nil {
		policyIssues = append(policyIssues, err.Error())
	}
	active, err := u.host.IsSSHActive(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !active {
		svcIssues = append(svcIssues, "ssh service is not active")
	}

	checks := []contract.CheckResult{
		{Name: CheckDropInFile, OK: len(fileIssues) == 0, Detail: detailOrOK(fileIssues)},
		{Name: CheckSSHDValidate, OK: len(valIssues) == 0, Detail: detailOrOK(valIssues)},
		{Name: CheckSSHDPolicy, OK: len(policyIssues) == 0, Detail: detailOrOK(policyIssues)},
		{Name: CheckSSHActive, OK: len(svcIssues) == 0, Detail: detailOrOK(svcIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(fileIssues) > 0 || len(valIssues) > 0 || len(policyIssues) > 0 || len(svcIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert enforces the dead-man timer gate (run+boot-bound arm, separate
// run-bound recovery claim, or console-only mode), verifies that reverting will
// not sever a proven mesh-VPN listener (AC-7), pre-validates drift and backups,
// restores/removes the drop-in and service state, and runs retryable
// validation + reload even if file bytes already matched from an earlier attempt.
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

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	reader, _ := tx.(BackupReader)
	svcProv := u.host.ServiceStateProvider()
	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
	alreadyDone := make([]bool, len(r.Changes))
	hasFileChange := false
	var postRevertDropIn []byte
	var svcSnapData []byte

	for i, ch := range r.Changes {
		switch ch.Action {
		case contract.ActionCreate:
			hasFileChange = true
			postRevertDropIn = nil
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
			postRevertDropIn = orig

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
			if strings.HasSuffix(ch.Target, ":"+string(StateKeySSHService)) {
				if svcProv == nil {
					return fmt.Errorf("revert %s: %w: no ssh service state provider configured", u.ID(), ErrInvalidConfig)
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

	// AC-7: Before mutating the drop-in or service, verify reverting will not
	// sever the proven mesh-VPN SSH endpoint (either by dropping the listener or
	// by restoring an inactive/masked SSH service).
	if !consoleOnly && (hasFileChange || svcSnapData != nil) {
		meshProof, err := u.host.MeshVPNProof(ctx)
		if err != nil {
			return fmt.Errorf("revert %s: read mesh-vpn proof: %w", u.ID(), err)
		}
		if meshProof.Proven {
			if svcSnapData != nil {
				wantSnap, err := parseServiceSnapshot(svcSnapData)
				if err != nil {
					return fmt.Errorf("revert %s: parse service snapshot: %w", u.ID(), err)
				}
				if (!wantSnap.WantActiveOnRestore && !wantSnap.SocketWantActive) || wantSnap.Masked {
					return fmt.Errorf("revert %s: %w: restoring inactive/masked ssh service would sever %s:%d",
						u.ID(), ErrMeshListenerSevered, meshProof.Address, meshProof.Port)
				}
			}
			if hasFileChange {
				if err := u.host.CheckRevertListenerPreserved(ctx, meshProof, postRevertDropIn); err != nil {
					return fmt.Errorf("revert %s: %w", u.ID(), err)
				}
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
			perm := filePerm
			if cur, err := u.host.ReadFile(ctx, ch.Target); err == nil && cur.Exists && cur.Regular && cur.Mode != 0 {
				perm = cur.Mode
			}
			if err := tx.WriteFile(ctx, ch.Target, preloaded[ch.Backup], perm, owner); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}

	var wantSvc, wantSock bool
	if svcSnapData != nil && svcProv != nil {
		wantSnap, _ := parseServiceSnapshot(svcSnapData)
		curState, err := svcProv.Read(ctx, StateKeySSHService)
		if err != nil {
			return fmt.Errorf("revert %s: read ssh service state: %w", u.ID(), err)
		}
		curSnap, err := parseServiceSnapshot([]byte(curState.Value))
		if err != nil || curSnap != wantSnap {
			if err := tx.SetState(ctx, svcProv, StateKeySSHService, contract.State{Value: string(svcSnapData)}); err != nil {
				return fmt.Errorf("revert %s: restore ssh service state: %w", u.ID(), err)
			}
		}
		if sp, ok := svcProv.(*ServiceStateProvider); ok {
			wantSvc, wantSock = sp.ConsumePendingRestore()
			if !wantSock && wantSnap.SocketWantActive {
				wantSock = true
			}
		}
	}

	// AC-4: Reload/restart is part of retryable completion whenever the receipt
	// changed the drop-in and SSH remains active (or a socket-activated service
	// needs daemon-reload + restart), even if file bytes already matched from an
	// earlier interrupted attempt.
	if hasFileChange || wantSvc || wantSock {
		active := wantSvc || wantSock
		if !active {
			var err error
			active, err = u.host.IsSSHActive(ctx)
			if err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
		}
		if active {
			if err := u.host.ValidateSSHDConfig(ctx, u.host.DropInPath()); err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			if sp, ok := svcProv.(*ServiceStateProvider); ok {
				if ext, ok := sp.svc.(ExtendedServiceController); ok && (wantSvc || wantSock) {
					if err := ext.StartOrReload(ctx, wantSock); err != nil {
						return fmt.Errorf("revert %s: %w", u.ID(), err)
					}
					return nil
				}
			}
			if err := u.host.ReloadSSH(ctx); err != nil {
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

func verifyPreApplyState(ctx context.Context, host Host, path string, planned FileState) error {
	cur, err := host.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink ||
		(cur.Exists && cur.Mode != planned.Mode) || !bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

type planDigestPayload struct {
	OS               string            `json:"os"`
	DropInPath       string            `json:"dropin_path"`
	DropInData       []byte            `json:"dropin_data"`
	DropInBeforeEx   bool              `json:"dropin_before_exists"`
	DropInBeforeMode fs.FileMode       `json:"dropin_before_mode"`
	DropInBeforeData []byte            `json:"dropin_before_data"`
	RemoteAccess     bool              `json:"remote_access"`
	DeadManArmed     bool              `json:"dead_man_armed"`
	Changes          []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		OS:               b.osName,
		DropInPath:       b.dropInPath,
		DropInData:       b.dropInData,
		DropInBeforeEx:   b.dropInBefore.Exists,
		DropInBeforeMode: b.dropInBefore.Mode,
		DropInBeforeData: b.dropInBefore.Data,
		RemoteAccess:     b.cfg.RemoteAccess,
		DeadManArmed:     b.deadManArmed,
		Changes:          b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("ssh-" + hexSum[:16]), contract.Digest(hexSum)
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
