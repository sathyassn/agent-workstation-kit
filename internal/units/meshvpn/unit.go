package meshvpn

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
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Provider and state-key identifiers for mesh-vpn daemon state.
const (
	ProviderName   contract.StateProviderName = "mesh-vpn"
	StateKeyDaemon contract.StateKey          = "mesh-vpn:daemon"
)

// Check names reported by Verify.
const (
	CheckConfig     = "mesh_vpn.config"
	CheckDaemon     = "mesh_vpn.daemon"
	CheckConnection = "mesh_vpn.connection"
)

const (
	filePerm       fs.FileMode = 0o600
	fullModeMask   fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxCachedPlans int         = 32
	backendRunning             = "Running"
	osDarwin                   = "darwin"
)

func trustedTailscalePaths() []string {
	return []string{
		"/usr/bin/tailscale",
		"/usr/local/bin/tailscale",
		"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
	}
}

func trustedSystemctlPaths() []string { return []string{"/usr/bin/systemctl", "/bin/systemctl"} }
func trustedLaunchctlPaths() []string { return []string{"/bin/launchctl"} }

const darwinTailscalePlist = "/Library/LaunchDaemons/com.tailscale.tailscaled.plist"

// FileState summarises a filesystem entry inspected without following symlinks.
type FileState struct {
	Exists   bool
	Regular  bool
	IsDir    bool
	Symlink  bool
	Mode     fs.FileMode
	HasOwner bool
	Owner    contract.Owner
	Data     []byte
}

// FileMetadata holds recorded permissions and ownership from an engine backup
// manifest entry.
type FileMetadata struct {
	Mode  fs.FileMode
	Owner contract.Owner
}

// TailscaleStatus holds the non-secret fields parsed from `tailscale status --json`.
type TailscaleStatus struct {
	BackendState   string   `json:"backend_state"`
	CurrentTailnet string   `json:"current_tailnet"`
	HostName       string   `json:"hostname"`
	Tags           []string `json:"tags"`
	MeshIPs        []string `json:"mesh_ips"`
}

// Host abstracts filesystem, service manager, and tailscale CLI operations.
type Host interface {
	ConfigPath() string
	OS() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	DaemonActive(ctx context.Context) (bool, error)
	StartDaemon(ctx context.Context) error
	StopDaemon(ctx context.Context) error
	QueryStatus(ctx context.Context) (TailscaleStatus, error)
	ApplyPrefs(ctx context.Context, cfg Config) error
}

// BackupReader is the optional backup-lookup capability supplied by a revert Tx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaReader is the optional metadata-lookup capability supplied by a
// manifest-backed revert Tx.
type BackupMetaReader interface {
	BackupMeta(ref contract.BackupRef) (FileMetadata, bool)
}

// OSHost is the default Host backed by the local OS service manager and tailscale CLI.
type OSHost struct {
	configPath string
	goos       string
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithConfigPath overrides the kit-owned mesh-vpn.toml path.
func WithConfigPath(p string) OSHostOption { return func(h *OSHost) { h.configPath = p } }

// WithOS overrides the target OS ("linux" or "darwin").
func WithOS(goos string) OSHostOption { return func(h *OSHost) { h.goos = goos } }

// NewOSHost constructs an OSHost with platform-appropriate defaults.
func NewOSHost(opts ...OSHostOption) *OSHost {
	h := &OSHost{goos: runtime.GOOS}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if h.configPath == "" {
		if h.goos == osDarwin {
			h.configPath = "/Library/Application Support/wskit/mesh-vpn.toml"
		} else {
			h.configPath = "/etc/wskit/mesh-vpn.toml"
		}
	}
	return h
}

// ConfigPath returns the kit-owned mesh-vpn.toml path.
func (h *OSHost) ConfigPath() string { return h.configPath }

// OS returns the target operating system ("linux" or "darwin").
func (h *OSHost) OS() string { return h.goos }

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
		IsDir:   info.IsDir(),
		Symlink: info.Mode()&os.ModeSymlink != 0,
		Mode:    info.Mode() & fullModeMask,
	}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		st.HasOwner = true
		st.Owner = contract.Owner{UID: int(sys.Uid), GID: int(sys.Gid)}
	}
	if !st.Regular || st.Symlink {
		return st, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // owned mesh-vpn config path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// VerifyTrustedBinary checks that path's original parent directories, the
// symlink-resolved executable, and every parent directory of the resolved
// executable are all root-owned and not group/world-writable. It returns the
// verified resolved path so callers execute the exact checked file.
func VerifyTrustedBinary(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: %s is not absolute", ErrInvalidConfig, path)
	}
	if err := checkRootAncestors(filepath.Dir(path)); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	if !filepath.IsAbs(resolved) {
		return "", fmt.Errorf("%w: %s is not absolute", ErrInvalidConfig, resolved)
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", fmt.Errorf("lstat %s: %w", resolved, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%w: %s is not an executable regular file", ErrInvalidConfig, resolved)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("%w: %s is group or world writable", ErrInvalidConfig, resolved)
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != 0 {
		return "", fmt.Errorf("%w: %s is not owned by root", ErrInvalidConfig, resolved)
	}
	if err := checkRootAncestors(filepath.Dir(resolved)); err != nil {
		return "", err
	}
	return resolved, nil
}

func checkRootAncestors(dir string) error {
	parts := strings.Split(strings.TrimPrefix(filepath.Clean(dir), "/"), string(filepath.Separator))
	cur := "/"
	for _, part := range parts {
		if err := checkRootDir(cur); err != nil {
			return err
		}
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
	}
	return checkRootDir(cur)
}

func checkRootDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("lstat dir %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrInvalidConfig, dir)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: directory %s is group or world writable", ErrInvalidConfig, dir)
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != 0 {
		return fmt.Errorf("%w: directory %s is not owned by root", ErrInvalidConfig, dir)
	}
	return nil
}

func resolveTrusted(candidates []string, name string) (string, error) {
	for _, p := range candidates {
		if resolved, err := VerifyTrustedBinary(p); err == nil {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("%w: trusted root-owned %s executable not found", ErrInvalidConfig, name)
}

func runTrusted(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // trusted root-owned absolute executable
	cmd.Env = []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"LC_ALL=C",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %v: %w", filepath.Base(bin), args, err)
	}
	return out, nil
}

// DaemonActive reports whether the platform Tailscale daemon is currently active.
// Unexpected service-manager errors fail closed instead of being treated as inactive.
func (h *OSHost) DaemonActive(ctx context.Context) (bool, error) {
	if h.goos == osDarwin {
		bin, err := resolveTrusted(trustedLaunchctlPaths(), "launchctl")
		if err != nil {
			return false, err
		}
		out, err := runTrusted(ctx, bin, "print", "system/com.tailscale.tailscaled")
		if err == nil {
			return strings.Contains(string(out), "state = running"), nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && (exitErr.ExitCode() == 113 || strings.Contains(string(out), "Could not find service")) {
			return false, nil
		}
		return false, fmt.Errorf("launchctl print tailscaled: %w", err)
	}
	bin, err := resolveTrusted(trustedSystemctlPaths(), "systemctl")
	if err != nil {
		return false, err
	}
	out, err := runTrusted(ctx, bin, "is-active", "tailscaled")
	state := strings.TrimSpace(string(out))
	if err == nil {
		return state == "active", nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 3 && (state == "inactive" || state == "deactivating" || state == "failed") {
		return false, nil
	}
	return false, fmt.Errorf("systemctl is-active tailscaled: %w", err)
}

// StartDaemon enables and starts the platform Tailscale daemon.
func (h *OSHost) StartDaemon(ctx context.Context) error {
	if h.goos == osDarwin {
		bin, err := resolveTrusted(trustedLaunchctlPaths(), "launchctl")
		if err != nil {
			return err
		}
		_, _ = runTrusted(ctx, bin, "enable", "system/com.tailscale.tailscaled")
		if _, err := runTrusted(ctx, bin, "kickstart", "-k", "system/com.tailscale.tailscaled"); err == nil {
			return nil
		}
		if _, statErr := os.Stat(darwinTailscalePlist); statErr == nil {
			if _, bErr := runTrusted(ctx, bin, "bootstrap", "system", darwinTailscalePlist); bErr != nil {
				return bErr
			}
		}
		_, err = runTrusted(ctx, bin, "kickstart", "-k", "system/com.tailscale.tailscaled")
		return err
	}
	bin, err := resolveTrusted(trustedSystemctlPaths(), "systemctl")
	if err != nil {
		return err
	}
	_, err = runTrusted(ctx, bin, "enable", "--now", "tailscaled")
	return err
}

// StopDaemon stops and disables the platform Tailscale daemon. On macOS,
// launchctl disable followed by bootout stops KeepAlive services cleanly
// without respawning; StartDaemon pairs with this via enable + bootstrap
// (from darwinTailscalePlist) + kickstart.
func (h *OSHost) StopDaemon(ctx context.Context) error {
	if h.goos == osDarwin {
		bin, err := resolveTrusted(trustedLaunchctlPaths(), "launchctl")
		if err != nil {
			return err
		}
		if _, err := runTrusted(ctx, bin, "disable", "system/com.tailscale.tailscaled"); err != nil {
			return err
		}
		if out, err := runTrusted(ctx, bin, "bootout", "system/com.tailscale.tailscaled"); err != nil {
			var exitErr *exec.ExitError
			if (!errors.As(err, &exitErr) || exitErr.ExitCode() != 113) && !strings.Contains(string(out), "Could not find service") {
				return err
			}
		}
		return nil
	}
	bin, err := resolveTrusted(trustedSystemctlPaths(), "systemctl")
	if err != nil {
		return err
	}
	_, err = runTrusted(ctx, bin, "disable", "--now", "tailscaled")
	return err
}

// ParseTailscaleStatusJSON parses the non-secret fields from `tailscale status --json`.
func ParseTailscaleStatusJSON(data []byte) (TailscaleStatus, error) {
	var raw struct {
		BackendState   string   `json:"BackendState"`
		TailscaleIPs   []string `json:"TailscaleIPs"`
		CurrentTailnet *struct {
			Name string `json:"Name"`
		} `json:"CurrentTailnet"`
		Self *struct {
			HostName string   `json:"HostName"`
			Tags     []string `json:"Tags"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return TailscaleStatus{}, fmt.Errorf("parse tailscale status JSON: %w", err)
	}
	st := TailscaleStatus{
		BackendState: raw.BackendState,
		MeshIPs:      slices.Clone(raw.TailscaleIPs),
	}
	if raw.CurrentTailnet != nil {
		st.CurrentTailnet = raw.CurrentTailnet.Name
	}
	if raw.Self != nil {
		st.HostName = raw.Self.HostName
		st.Tags = slices.Clone(raw.Self.Tags)
	}
	slices.Sort(st.Tags)
	slices.Sort(st.MeshIPs)
	return st, nil
}

// QueryStatus runs `tailscale status --json` and parses non-secret status fields.
func (h *OSHost) QueryStatus(ctx context.Context) (TailscaleStatus, error) {
	bin, err := resolveTrusted(trustedTailscalePaths(), "tailscale")
	if err != nil {
		return TailscaleStatus{}, err
	}
	out, err := runTrusted(ctx, bin, "status", "--json")
	if err != nil {
		return TailscaleStatus{}, err
	}
	return ParseTailscaleStatusJSON(out)
}

// ApplyPrefs applies non-auth preferences via `tailscale set` when already signed in.
func (h *OSHost) ApplyPrefs(ctx context.Context, cfg Config) error {
	bin, err := resolveTrusted(trustedTailscalePaths(), "tailscale")
	if err != nil {
		return err
	}
	args := []string{
		"set",
		"--accept-dns=" + strconv.FormatBool(cfg.AcceptDNS),
		"--ssh=" + strconv.FormatBool(cfg.EnableSSH),
	}
	if cfg.Hostname != "" {
		args = append(args, "--hostname="+cfg.Hostname)
	}
	_, err = runTrusted(ctx, bin, args...)
	return err
}

type daemonSnapshot struct {
	Active bool `json:"active"`
}

type daemonWritePayload struct {
	StartDaemon bool   `json:"start_daemon"`
	StopDaemon  bool   `json:"stop_daemon"`
	ApplyPrefs  bool   `json:"apply_prefs"`
	Config      Config `json:"config"`
}

// StateProvider implements contract.StateProvider for the Tailscale daemon so
// engine.Engine can snapshot and roll back daemon state on Apply failure.
type StateProvider struct {
	host Host
}

var _ contract.StateProvider = (*StateProvider)(nil)

// NewStateProvider constructs a mesh-vpn StateProvider backed by host.
func NewStateProvider(host Host) *StateProvider {
	return &StateProvider{host: host}
}

// Name returns ProviderName.
func (p *StateProvider) Name() contract.StateProviderName { return ProviderName }

// Read returns the current JSON-encoded daemon state.
func (p *StateProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeyDaemon {
		return contract.State{}, fmt.Errorf("%w: unknown mesh-vpn state key %q", ErrInvalidConfig, key)
	}
	snap, err := p.Snapshot(ctx)
	if err != nil {
		return contract.State{}, err
	}
	return contract.State{Value: string(snap.Data)}, nil
}

// Snapshot records whether the Tailscale daemon is currently active.
func (p *StateProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	active, err := p.host.DaemonActive(ctx)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot mesh-vpn daemon: %w", err)
	}
	raw, err := json.Marshal(daemonSnapshot{Active: active})
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal daemon snapshot: %w", err)
	}
	return contract.Snapshot{Provider: ProviderName, Data: raw}, nil
}

// Write starts the daemon if requested and applies non-auth preferences if
// already signed in.
func (p *StateProvider) Write(ctx context.Context, key contract.StateKey, desired contract.State) error {
	if key != StateKeyDaemon {
		return fmt.Errorf("%w: unknown mesh-vpn state key %q", ErrInvalidConfig, key)
	}
	var payload daemonWritePayload
	if err := json.Unmarshal([]byte(desired.Value), &payload); err != nil {
		return fmt.Errorf("%w: decode daemon payload: %w", ErrInvalidConfig, err)
	}
	if payload.StartDaemon {
		if err := p.host.StartDaemon(ctx); err != nil {
			return fmt.Errorf("start mesh-vpn daemon: %w", err)
		}
	}
	if payload.StopDaemon {
		if err := p.host.StopDaemon(ctx); err != nil {
			return fmt.Errorf("stop mesh-vpn daemon: %w", err)
		}
	}
	if payload.ApplyPrefs {
		if err := p.host.ApplyPrefs(ctx, payload.Config); err != nil {
			return fmt.Errorf("apply mesh-vpn prefs: %w", err)
		}
	}
	return nil
}

// Restore stops the daemon ONLY if it was inactive in snap.
func (p *StateProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	var snap daemonSnapshot
	if err := json.Unmarshal(s.Data, &snap); err != nil {
		return fmt.Errorf("decode daemon snapshot: %w", err)
	}
	if snap.Active {
		return nil
	}
	active, err := p.host.DaemonActive(ctx)
	if err != nil {
		return fmt.Errorf("check daemon active for restore: %w", err)
	}
	if !active {
		return nil
	}
	if err := p.host.StopDaemon(ctx); err != nil {
		return fmt.Errorf("stop mesh-vpn daemon: %w", err)
	}
	return nil
}

type planBundle struct {
	cfg          Config
	configPath   string
	configBefore FileState
	configAfter  []byte
	daemonBefore bool
	statusBefore TailscaleStatus
	startDaemon  bool
	applyPrefs   bool
	needsSignIn  bool
	blockers     []string
	cannotUndo   []string
	changes      []contract.Change
}

// Unit implements contract.Unit for contract.UnitMeshVPN (EPC-016).
type Unit struct {
	host     Host
	provider *StateProvider
	mu       sync.Mutex
	plans    map[contract.PlanID]planBundle
	order    []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a meshvpn Unit backed by host and an optional StateProvider.
func New(host Host, provider ...*StateProvider) *Unit {
	var prov *StateProvider
	if len(provider) > 0 && provider[0] != nil {
		prov = provider[0]
	} else {
		prov = NewStateProvider(host)
	}
	return &Unit{
		host:     host,
		provider: prov,
		plans:    make(map[contract.PlanID]planBundle),
	}
}

// Provider returns the unit's StateProvider for registration in engine.Options.
func (u *Unit) Provider() *StateProvider { return u.provider }

// ID returns contract.UnitMeshVPN.
func (u *Unit) ID() contract.UnitID { return contract.UnitMeshVPN }

// Describe returns static metadata, owned config path, and daemon state key.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitPackages},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.host.ConfigPath()},
		OwnedStateKeys: []contract.StateKey{StateKeyDaemon},
		Irreversible:   []string{"tailscale set non-auth preferences (accept-dns, ssh, hostname) when already signed in"},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether the managed mesh-vpn config exists on the host.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	st, err := u.host.ReadFile(ctx, u.host.ConfigPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	return contract.Status{Unit: u.ID(), Applied: st.Exists && st.Regular && !st.Symlink, Drift: []string{}}, nil
}

// Plan validates mesh-vpn inputs, inspects live daemon/connection status, and
// previews daemon start, preference updates, config write, and sign-in hand-over.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cfg, nonDefaults, err := ParseConfig(in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	configPath := u.host.ConfigPath()
	blockers := []string{}
	configDir := filepath.Dir(configPath)
	dirSt, err := u.host.ReadFile(ctx, configDir)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !dirSt.Exists {
		blockers = append(blockers, configDir+" directory does not exist")
	} else if dirSt.Symlink || !dirSt.IsDir {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrInvalidConfig, configDir)
	}

	configBefore, err := u.host.ReadFile(ctx, configPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if configBefore.Exists && (configBefore.Symlink || !configBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, configPath)
	}
	prevRec, err := ParseConfigRecord(configBefore.Data)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	daemonBefore, err := u.host.DaemonActive(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: check daemon: %w", u.ID(), err)
	}
	var statusBefore TailscaleStatus
	if daemonBefore {
		if qs, qErr := u.host.QueryStatus(ctx); qErr == nil {
			statusBefore = qs
		}
	}

	wasDaemonActive := daemonBefore
	if configBefore.Exists {
		wasDaemonActive = prevRec.WasDaemonActive
	}

	startDaemon := !daemonBefore
	alreadyRunning := daemonBefore && statusBefore.BackendState == backendRunning
	applyPrefs := alreadyRunning
	needsSignIn := !alreadyRunning || !statusMatchesConfig(statusBefore, cfg)

	configAfter := RenderConfigRecord(ConfigRecord{
		SchemaVersion:   configSchemaVersion,
		Tailnet:         cfg.Tailnet,
		Tags:            cfg.Tags,
		Hostname:        cfg.Hostname,
		AcceptDNS:       cfg.AcceptDNS,
		EnableSSH:       cfg.EnableSSH,
		WasDaemonActive: wasDaemonActive,
	})

	changes := make([]contract.Change, 0, 2)
	if startDaemon || applyPrefs {
		rawDaemon, _ := json.Marshal(daemonWritePayload{
			StartDaemon: startDaemon,
			ApplyPrefs:  applyPrefs,
			Config:      cfg,
		})
		changes = append(changes, contract.Change{
			Target: string(StateKeyDaemon),
			Action: contract.ActionSet,
			After:  digestBytes(rawDaemon),
			Risk:   contract.RiskMedium,
		})
	}
	changes = append(changes, fileChange(configPath, configBefore, configAfter))

	cannotUndo := []string{}
	if applyPrefs {
		cannotUndo = append(cannotUndo, fmt.Sprintf("tailscale set preferences (accept-dns=%t, ssh=%t, hostname=%q) are not automatically undone by revert; reset with sudo tailscale set", cfg.AcceptDNS, cfg.EnableSSH, cfg.Hostname))
	}

	b := planBundle{
		cfg:          cfg,
		configPath:   configPath,
		configBefore: configBefore,
		configAfter:  configAfter,
		daemonBefore: daemonBefore,
		statusBefore: statusBefore,
		startDaemon:  startDaemon,
		applyPrefs:   applyPrefs,
		needsSignIn:  needsSignIn,
		blockers:     slices.Clone(blockers),
		cannotUndo:   slices.Clone(cannotUndo),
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
		CannotUndo:  cannotUndo,
	}, nil
}

// Apply enables/starts the daemon, applies non-auth preferences when already
// signed in, writes the config file, and emits an EventHandover whenever
// interactive tailnet sign-in is required.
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
	if len(b.blockers) > 0 {
		return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrPlanBlocked, strings.Join(b.blockers, "; "))
	}

	if err := verifyPreApplyFile(ctx, u.host, b.configPath, b.configBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	liveDaemon, err := u.host.DaemonActive(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: check daemon: %w", u.ID(), err)
	}
	if liveDaemon != b.daemonBefore {
		return fmt.Errorf("apply %s: %w: daemon active state changed since plan", u.ID(), ErrPlanDrifted)
	}

	if b.startDaemon || b.applyPrefs {
		rawDaemon, err := json.Marshal(daemonWritePayload{
			StartDaemon: b.startDaemon,
			ApplyPrefs:  b.applyPrefs,
			Config:      b.cfg,
		})
		if err != nil {
			return fmt.Errorf("apply %s: encode daemon payload: %w", u.ID(), err)
		}
		if err := tx.SetState(ctx, u.provider, StateKeyDaemon, contract.State{Value: string(rawDaemon)}); err != nil {
			return fmt.Errorf("apply %s: configure daemon: %w", u.ID(), err)
		}
	}

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}
	if !b.configBefore.Exists || !bytes.Equal(b.configBefore.Data, b.configAfter) {
		perm := filePerm
		if b.configBefore.Exists {
			perm = b.configBefore.Mode & fullModeMask
		}
		if err := tx.WriteFile(ctx, b.configPath, b.configAfter, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.configPath, err)
		}
	}

	// Emit explicit operator hand-over for interactive sign-in (never embedding auth keys).
	curStatus, qErr := u.host.QueryStatus(ctx)
	if qErr != nil || curStatus.BackendState != backendRunning || !statusMatchesConfig(curStatus, b.cfg) {
		tx.Emit(contract.Event{
			Unit: u.ID(),
			Kind: contract.EventHandover,
			Text: fmt.Sprintf("Account: root (admin) | Step: Sign in to tailnet %q interactively | Command: %s | Verify: wskit mesh-vpn verify", b.cfg.Tailnet, HandoverCommand(b.cfg)),
		})
	}
	return nil
}

// Verify checks the managed config file, active daemon state, and tailscale
// status. When BackendState is NeedsLogin (awaiting the operator sign-in
// hand-over emitted by Apply), Verify passes so Apply commits cleanly; once
// Running, Verify strictly checks tailnet, mesh IP, and required tags. Use
// VerifyConnected after the person completes sign-in to require Running state.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	return u.verify(ctx, p, false)
}

// VerifyConnected performs the full post-handover check, requiring
// BackendState == "Running", matching tailnet, assigned mesh IP, and every
// configured tag:*.
func (u *Unit) VerifyConnected(ctx context.Context, p contract.Plan) (contract.Result, error) {
	return u.verify(ctx, p, true)
}

func (u *Unit) verify(ctx context.Context, p contract.Plan, requireConnected bool) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var configIssues, daemonIssues, connIssues []string
	connDetail := ""
	if st, err := u.host.ReadFile(ctx, b.configPath); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	} else if !st.Exists || st.Symlink || !st.Regular || !bytes.Equal(st.Data, b.configAfter) {
		configIssues = append(configIssues, b.configPath+" missing or differs from plan")
	}

	active, err := u.host.DaemonActive(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !active {
		daemonIssues = append(daemonIssues, "tailscaled daemon is not active")
		connIssues = append(connIssues, "daemon inactive; complete sign-in hand-over after starting daemon")
	} else {
		qs, qErr := u.host.QueryStatus(ctx)
		if qErr != nil {
			daemonIssues = append(daemonIssues, "tailscale status failed: "+qErr.Error())
			connIssues = append(connIssues, "unable to inspect tailnet connection")
		} else if qs.BackendState == backendRunning {
			if qs.CurrentTailnet != b.cfg.Tailnet {
				connIssues = append(connIssues, fmt.Sprintf("tailnet=%q want %q", qs.CurrentTailnet, b.cfg.Tailnet))
			}
			if b.cfg.Hostname != "" && qs.HostName != b.cfg.Hostname {
				connIssues = append(connIssues, fmt.Sprintf("hostname=%q want %q", qs.HostName, b.cfg.Hostname))
			}
			if len(qs.MeshIPs) == 0 {
				connIssues = append(connIssues, "no mesh IP address assigned")
			}
			for _, wantTag := range b.cfg.Tags {
				if !slices.Contains(qs.Tags, wantTag) {
					connIssues = append(connIssues, fmt.Sprintf("missing required tag %q", wantTag))
				}
			}
		} else if requireConnected {
			connIssues = append(connIssues, fmt.Sprintf("BackendState=%q (complete sign-in hand-over: %s)", qs.BackendState, HandoverCommand(b.cfg)))
		} else {
			connDetail = fmt.Sprintf("awaiting operator sign-in hand-over (BackendState=%q)", qs.BackendState)
		}
	}

	if connDetail == "" {
		connDetail = detailOrOK(connIssues)
	}
	checks := []contract.CheckResult{
		{Name: CheckConfig, OK: len(configIssues) == 0, Detail: detailOrOK(configIssues)},
		{Name: CheckDaemon, OK: len(daemonIssues) == 0, Detail: detailOrOK(daemonIssues)},
		{Name: CheckConnection, OK: len(connIssues) == 0, Detail: connDetail},
	}
	outcome := contract.OutcomeVerified
	if len(configIssues) > 0 || len(daemonIssues) > 0 || len(connIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates config backups and drift BEFORE mutating anything,
// stops the daemon first if it was inactive prior to Apply, and restores or
// removes the config file last so an interrupted revert always resumes cleanly.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	defaultOwner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	reader, _ := tx.(BackupReader)
	metaReader, _ := tx.(BackupMetaReader)
	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
	preloadedMeta := make(map[contract.BackupRef]FileMetadata, len(r.Changes))
	alreadyDone := make([]bool, len(r.Changes))

	var appliedRec ConfigRecord
	hasAppliedRec := false

	for i, ch := range r.Changes {
		switch ch.Action {
		case contract.ActionCreate:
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
			if ch.Target == u.host.ConfigPath() {
				rec, err := ParseConfigRecord(cur.Data)
				if err != nil {
					return fmt.Errorf("revert %s: %w", u.ID(), err)
				}
				appliedRec = rec
				hasAppliedRec = true
			}
		case contract.ActionReplace:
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
			if metaReader != nil {
				if meta, ok := metaReader.BackupMeta(ch.Backup); ok {
					preloadedMeta[ch.Backup] = meta
				}
			}

			cur, err := u.host.ReadFile(ctx, ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.Exists || cur.Symlink || !cur.Regular {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if bytes.Equal(cur.Data, orig) {
				metaMatches := true
				if meta, hasMeta := preloadedMeta[ch.Backup]; hasMeta {
					if (cur.Mode & fullModeMask) != (meta.Mode & fullModeMask) {
						metaMatches = false
					}
					if cur.HasOwner && cur.Owner != meta.Owner {
						metaMatches = false
					}
				}
				if metaMatches {
					alreadyDone[i] = true
				}
				continue
			}
			if ch.After != "" && digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if ch.Target == u.host.ConfigPath() {
				rec, err := ParseConfigRecord(cur.Data)
				if err != nil {
					return fmt.Errorf("revert %s: %w", u.ID(), err)
				}
				appliedRec = rec
				hasAppliedRec = true
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}

	// 1. Restore daemon state FIRST through tx.SetState (stop only if it was inactive before Apply).
	if hasAppliedRec && !appliedRec.WasDaemonActive {
		active, err := u.host.DaemonActive(ctx)
		if err != nil {
			return fmt.Errorf("revert %s: check daemon: %w", u.ID(), err)
		}
		if active {
			rawStop, err := json.Marshal(daemonWritePayload{StopDaemon: true})
			if err != nil {
				return fmt.Errorf("revert %s: encode stop payload: %w", u.ID(), err)
			}
			if err := tx.SetState(ctx, u.provider, StateKeyDaemon, contract.State{Value: string(rawStop)}); err != nil {
				return fmt.Errorf("revert %s: stop daemon: %w", u.ID(), err)
			}
		}
	}

	// 2. Restore or remove config file LAST so an interrupted revert keeps the record.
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
			targetOwner := defaultOwner
			if meta, hasMeta := preloadedMeta[ch.Backup]; hasMeta {
				perm = meta.Mode & fullModeMask
				targetOwner = meta.Owner
			} else if cur, err := u.host.ReadFile(ctx, ch.Target); err == nil && cur.Exists && cur.Regular {
				perm = cur.Mode & fullModeMask
			}
			if err := tx.WriteFile(ctx, ch.Target, preloaded[ch.Backup], perm, targetOwner); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}
	return nil
}

func statusMatchesConfig(st TailscaleStatus, cfg Config) bool {
	if st.BackendState != backendRunning || st.CurrentTailnet != cfg.Tailnet || len(st.MeshIPs) == 0 {
		return false
	}
	if cfg.Hostname != "" && st.HostName != cfg.Hostname {
		return false
	}
	for _, want := range cfg.Tags {
		if !slices.Contains(st.Tags, want) {
			return false
		}
	}
	return true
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

func verifyPreApplyFile(ctx context.Context, host Host, path string, planned FileState) error {
	cur, err := host.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink || !bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

type planDigestPayload struct {
	ConfigPath   string            `json:"config_path"`
	ConfigExists bool              `json:"config_exists"`
	ConfigBefore []byte            `json:"config_before"`
	ConfigAfter  []byte            `json:"config_after"`
	DaemonBefore bool              `json:"daemon_before"`
	StartDaemon  bool              `json:"start_daemon"`
	ApplyPrefs   bool              `json:"apply_prefs"`
	NeedsSignIn  bool              `json:"needs_signin"`
	Blockers     []string          `json:"blockers"`
	CannotUndo   []string          `json:"cannot_undo"`
	Changes      []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		ConfigPath:   b.configPath,
		ConfigExists: b.configBefore.Exists,
		ConfigBefore: b.configBefore.Data,
		ConfigAfter:  b.configAfter,
		DaemonBefore: b.daemonBefore,
		StartDaemon:  b.startDaemon,
		ApplyPrefs:   b.applyPrefs,
		NeedsSignIn:  b.needsSignIn,
		Blockers:     b.blockers,
		CannotUndo:   b.cannotUndo,
		Changes:      b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("meshvpn-" + hexSum[:16]), contract.Digest(hexSum)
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
