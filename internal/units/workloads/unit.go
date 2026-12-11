package workloads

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

// Provider and state-key identifiers for workloads runtime state.
const (
	ProviderName    contract.StateProviderName = "workloads"
	StateKeyRuntime contract.StateKey          = "workloads:runtime"
)

// Check names reported by Verify.
const (
	CheckSecurity = "workloads.security"
	CheckRuntime  = "workloads.runtime"
	CheckConfig   = "workloads.config"
)

const (
	filePerm       fs.FileMode = 0o600
	fullModeMask   fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxCachedPlans int         = 32
	dockerGroup                = "docker"
	envTrustedPath             = "PATH=/usr/bin:/bin"
	envLocaleC                 = "LC_ALL=C"
)

func trustedIDPaths() [2]string     { return [2]string{"/usr/bin/id", "/bin/id"} }
func trustedPodmanPaths() [2]string { return [2]string{"/usr/bin/podman", "/usr/local/bin/podman"} }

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

// Host abstracts OS filesystem, account group/subid checks, binary trust, and
// rootless runtime lifecycle operations.
type Host interface {
	OS() string
	ConfigPath() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	AccountGroups(ctx context.Context, account string) ([]string, error)
	HasSubordinateIDs(ctx context.Context, account string) (bool, error)
	VerifyRuntimeBinary(ctx context.Context, rt Runtime, explicitPath string) (string, error)
	RuntimeReady(ctx context.Context, rt Runtime) (bool, error)
	EnableRuntime(ctx context.Context, cfg Config) error
	DisableRuntime(ctx context.Context, rt Runtime) error
}

// BackupReader is the unit-local optional backup-lookup interface matching the
// engine/contract backup reader shape without introducing an internal/engine
// import cycle.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaReader is the unit-local optional metadata-lookup interface
// matching the manifest-backed revert Tx shape without introducing an
// internal/engine import cycle.
type BackupMetaReader interface {
	BackupMeta(ref contract.BackupRef) (FileMetadata, bool)
}

// OSHost is the default Host backed by the local OS.
type OSHost struct {
	goos       string
	configPath string
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithOS overrides the reported operating system ("linux" or "darwin").
func WithOS(goos string) OSHostOption { return func(h *OSHost) { h.goos = goos } }

// WithConfigPath overrides the workloads.toml path.
func WithConfigPath(p string) OSHostOption { return func(h *OSHost) { h.configPath = p } }

// NewOSHost constructs an OSHost with OS-appropriate defaults.
func NewOSHost(opts ...OSHostOption) *OSHost {
	h := &OSHost{goos: runtime.GOOS}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if h.configPath == "" {
		if h.goos == osDarwin {
			home, _ := os.UserHomeDir()
			h.configPath = filepath.Join(home, ".config", "wskit", "workloads.toml")
		} else {
			h.configPath = "/etc/wskit/workloads.toml"
		}
	}
	return h
}

// OS returns the target operating system.
func (h *OSHost) OS() string { return h.goos }

// ConfigPath returns the kit-owned workloads.toml path.
func (h *OSHost) ConfigPath() string { return h.configPath }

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
	data, err := os.ReadFile(path) //nolint:gosec // owned workloads config path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// VerifyTrustedExecutable checks that path's candidate parent directories,
// symlink-resolved executable, and every parent directory of the resolved path
// are all root-owned and not group/world-writable.
func VerifyTrustedExecutable(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: %s is not absolute", ErrUntrustedBinary, path)
	}
	if err := checkRootAncestors(filepath.Dir(path)); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("%w: resolve %s: %w", ErrUntrustedBinary, path, err)
	}
	if !filepath.IsAbs(resolved) {
		return "", fmt.Errorf("%w: %s is not absolute", ErrUntrustedBinary, resolved)
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", fmt.Errorf("%w: lstat %s: %w", ErrUntrustedBinary, resolved, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%w: %s is not an executable regular file", ErrUntrustedBinary, resolved)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("%w: %s is group or world writable", ErrUntrustedBinary, resolved)
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != 0 {
		return "", fmt.Errorf("%w: %s is not owned by root", ErrUntrustedBinary, resolved)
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
		return fmt.Errorf("%w: lstat dir %s: %w", ErrUntrustedBinary, dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrUntrustedBinary, dir)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: directory %s is group or world writable", ErrUntrustedBinary, dir)
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != 0 {
		return fmt.Errorf("%w: directory %s is not owned by root", ErrUntrustedBinary, dir)
	}
	return nil
}

// AccountGroups returns the group names for account via trusted id -nG.
func (h *OSHost) AccountGroups(ctx context.Context, account string) ([]string, error) {
	var idBin string
	for _, cand := range trustedIDPaths() {
		if resolved, err := VerifyTrustedExecutable(cand); err == nil {
			idBin = resolved
			break
		}
	}
	if idBin == "" {
		return nil, fmt.Errorf("%w: trusted root-owned id executable not found", ErrUntrustedBinary)
	}
	cmd := exec.CommandContext(ctx, idBin, "-nG", "--", account) //nolint:gosec // trusted root-owned id
	cmd.Env = []string{envTrustedPath, envLocaleC}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("id -nG %s: %w", account, err)
	}
	return strings.Fields(string(out)), nil
}

// HasSubordinateIDs checks that account has entries in both /etc/subuid and /etc/subgid.
func (h *OSHost) HasSubordinateIDs(ctx context.Context, account string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("check subids: %w", err)
	}
	prefix := account + ":"
	for _, p := range []string{"/etc/subuid", "/etc/subgid"} {
		raw, err := os.ReadFile(p) //nolint:gosec // standard Linux subid registry
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, fmt.Errorf("read %s: %w", p, err)
		}
		found := false
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, prefix) {
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

// VerifyRuntimeBinary checks the configured or default runtime binary.
func (h *OSHost) VerifyRuntimeBinary(ctx context.Context, rt Runtime, explicitPath string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("verify runtime binary: %w", err)
	}
	if rt == RuntimeNone {
		return "", nil
	}
	if explicitPath != "" {
		return VerifyTrustedExecutable(explicitPath)
	}
	if rt == RuntimePodman {
		for _, cand := range trustedPodmanPaths() {
			if resolved, err := VerifyTrustedExecutable(cand); err == nil {
				return resolved, nil
			}
		}
	}
	return "", fmt.Errorf("%w: trusted root-owned %s binary not found", ErrUntrustedBinary, rt)
}

// RuntimeReady probes whether the rootless container runtime responds cleanly.
func (h *OSHost) RuntimeReady(ctx context.Context, rt Runtime) (bool, error) {
	if rt == RuntimeNone {
		return true, nil
	}
	bin, err := h.VerifyRuntimeBinary(ctx, rt, "")
	if err != nil {
		return false, err
	}
	cmd := exec.CommandContext(ctx, bin, "info") //nolint:gosec // trusted resolved binary
	cmd.Env = []string{envTrustedPath, envLocaleC}
	if err := cmd.Run(); err != nil {
		return false, nil
	}
	return true, nil
}

// EnableRuntime ensures the configured rootless runtime is initialised.
func (h *OSHost) EnableRuntime(ctx context.Context, cfg Config) error {
	if cfg.Runtime == RuntimeNone {
		return nil
	}
	_, err := h.VerifyRuntimeBinary(ctx, cfg.Runtime, cfg.BinaryPath)
	return err
}

// DisableRuntime disables kit-managed runtime state when reverting.
func (h *OSHost) DisableRuntime(ctx context.Context, _ Runtime) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("disable runtime: %w", err)
	}
	return nil
}

type runtimeSnapshot struct {
	Runtime Runtime `json:"runtime"`
	Ready   bool    `json:"ready"`
}

type runtimeWritePayload struct {
	Enable bool    `json:"enable"`
	Config Config  `json:"config"`
	StopRT Runtime `json:"stop_rt,omitempty"`
}

// StateProvider implements contract.StateProvider for rootless runtime state.
type StateProvider struct {
	host    Host
	mu      sync.Mutex
	runtime Runtime
}

var _ contract.StateProvider = (*StateProvider)(nil)

// NewStateProvider constructs a workloads StateProvider backed by host.
func NewStateProvider(host Host) *StateProvider {
	return &StateProvider{host: host, runtime: RuntimePodman}
}

// Name returns ProviderName.
func (p *StateProvider) Name() contract.StateProviderName { return ProviderName }

// TrackRuntime records the active runtime for Snapshot.
func (p *StateProvider) TrackRuntime(rt Runtime) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runtime = rt
}

// Read returns the current JSON-encoded runtime state.
func (p *StateProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if key != StateKeyRuntime {
		return contract.State{}, fmt.Errorf("%w: unknown workloads state key %q", ErrInvalidConfig, key)
	}
	snap, err := p.Snapshot(ctx)
	if err != nil {
		return contract.State{}, err
	}
	return contract.State{Value: string(snap.Data)}, nil
}

// Snapshot records whether the configured runtime is currently ready.
func (p *StateProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	p.mu.Lock()
	rt := p.runtime
	p.mu.Unlock()
	ready, err := p.host.RuntimeReady(ctx, rt)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot workloads runtime: %w", err)
	}
	raw, err := json.Marshal(runtimeSnapshot{Runtime: rt, Ready: ready})
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal runtime snapshot: %w", err)
	}
	return contract.Snapshot{Provider: ProviderName, Data: raw}, nil
}

// Write enables or disables the rootless runtime.
func (p *StateProvider) Write(ctx context.Context, key contract.StateKey, desired contract.State) error {
	if key != StateKeyRuntime {
		return fmt.Errorf("%w: unknown workloads state key %q", ErrInvalidConfig, key)
	}
	var payload runtimeWritePayload
	if err := json.Unmarshal([]byte(desired.Value), &payload); err != nil {
		return fmt.Errorf("%w: decode runtime payload: %w", ErrInvalidConfig, err)
	}
	if payload.Enable {
		p.TrackRuntime(payload.Config.Runtime)
		if err := p.host.EnableRuntime(ctx, payload.Config); err != nil {
			return fmt.Errorf("enable workloads runtime: %w", err)
		}
		return nil
	}
	if payload.StopRT != "" {
		p.TrackRuntime(payload.StopRT)
		if err := p.host.DisableRuntime(ctx, payload.StopRT); err != nil {
			return fmt.Errorf("disable workloads runtime: %w", err)
		}
	}
	return nil
}

// Restore disables the runtime ONLY if it was not ready in snap.
func (p *StateProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	var snap runtimeSnapshot
	if err := json.Unmarshal(s.Data, &snap); err != nil {
		return fmt.Errorf("decode runtime snapshot: %w", err)
	}
	p.TrackRuntime(snap.Runtime)
	if snap.Ready || snap.Runtime == RuntimeNone {
		return nil
	}
	ready, err := p.host.RuntimeReady(ctx, snap.Runtime)
	if err != nil {
		return fmt.Errorf("check runtime ready for restore: %w", err)
	}
	if !ready {
		return nil
	}
	if err := p.host.DisableRuntime(ctx, snap.Runtime); err != nil {
		return fmt.Errorf("disable runtime: %w", err)
	}
	return nil
}

type planBundle struct {
	cfg           Config
	configPath    string
	configBefore  FileState
	configAfter   []byte
	runtimeBefore bool
	enableRuntime bool
	blockers      []string
	changes       []contract.Change
}

// Unit implements contract.Unit for contract.UnitWorkloads (EPC-019).
type Unit struct {
	host     Host
	provider *StateProvider
	mu       sync.Mutex
	plans    map[contract.PlanID]planBundle
	order    []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a workloads Unit backed by host and an optional StateProvider.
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

// ID returns contract.UnitWorkloads.
func (u *Unit) ID() contract.UnitID { return contract.UnitWorkloads }

// Describe returns OS-appropriate scope and dependencies matching registry/units.toml:
// Linux runs as ScopeRoot depending on agentctl; macOS runs as ScopeUser depending on accounts.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	scope := contract.ScopeRoot
	deps := []contract.UnitID{contract.UnitAgentctl}
	if u.host.OS() == osDarwin {
		scope = contract.ScopeUser
		deps = []contract.UnitID{contract.UnitAccounts}
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          scope,
		DependsOn:      deps,
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.host.ConfigPath()},
		OwnedStateKeys: []contract.StateKey{StateKeyRuntime},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether workloads.toml exists on the host.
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

// Plan validates workload inputs, Linux docker-group prohibition, subordinate
// UID/GID ranges, runtime binary trust, and previews state and config changes.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cfg, nonDefaults, err := ParseConfig(u.host.OS(), in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	if u.host.OS() == osLinux {
		groups, err := u.host.AccountGroups(ctx, cfg.AgentAccount)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: check groups: %w", u.ID(), err)
		}
		if slices.Contains(groups, dockerGroup) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s", u.ID(), ErrDockerGroupForbidden, cfg.AgentAccount)
		}
		if cfg.Runtime == RuntimePodman {
			ok, err := u.host.HasSubordinateIDs(ctx, cfg.AgentAccount)
			if err != nil {
				return contract.Plan{}, fmt.Errorf("plan %s: check subids: %w", u.ID(), err)
			}
			if !ok {
				return contract.Plan{}, fmt.Errorf("plan %s: %w: %s", u.ID(), ErrSubordinateIDsMissing, cfg.AgentAccount)
			}
		}
	}

	if cfg.Runtime != RuntimeNone {
		if _, err := u.host.VerifyRuntimeBinary(ctx, cfg.Runtime, cfg.BinaryPath); err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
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

	runtimeBefore, err := u.host.RuntimeReady(ctx, cfg.Runtime)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: check runtime: %w", u.ID(), err)
	}
	wasRuntimeReady := runtimeBefore
	if configBefore.Exists {
		wasRuntimeReady = prevRec.WasRuntimeReady
	}
	enableRuntime := cfg.Runtime != RuntimeNone && !runtimeBefore

	configAfter := RenderConfigRecord(ConfigRecord{
		SchemaVersion:   configSchemaVersion,
		AgentAccount:    cfg.AgentAccount,
		Runtime:         cfg.Runtime,
		HeadlessDisplay: cfg.HeadlessDisplay,
		BinaryPath:      cfg.BinaryPath,
		WasRuntimeReady: wasRuntimeReady,
	})

	changes := make([]contract.Change, 0, 2)
	if enableRuntime {
		rawRT, _ := json.Marshal(runtimeWritePayload{Enable: true, Config: cfg})
		changes = append(changes, contract.Change{
			Target: string(StateKeyRuntime),
			Action: contract.ActionSet,
			After:  digestBytes(rawRT),
			Risk:   contract.RiskMedium,
		})
	}
	changes = append(changes, fileChange(configPath, configBefore, configAfter))

	b := planBundle{
		cfg:           cfg,
		configPath:    configPath,
		configBefore:  configBefore,
		configAfter:   configAfter,
		runtimeBefore: runtimeBefore,
		enableRuntime: enableRuntime,
		blockers:      slices.Clone(blockers),
		changes:       slices.Clone(changes),
	}
	planID, planDigest := computePlanID(b)
	u.provider.TrackRuntime(cfg.Runtime)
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

// Apply enables the rootless container runtime via tx.SetState and writes
// workloads.toml atomically via tx.WriteFile.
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
	liveReady, err := u.host.RuntimeReady(ctx, b.cfg.Runtime)
	if err != nil {
		return fmt.Errorf("apply %s: check runtime: %w", u.ID(), err)
	}
	if liveReady != b.runtimeBefore {
		return fmt.Errorf("apply %s: %w: runtime state changed since plan", u.ID(), ErrPlanDrifted)
	}

	u.provider.TrackRuntime(b.cfg.Runtime)
	if b.enableRuntime {
		rawRT, err := json.Marshal(runtimeWritePayload{Enable: true, Config: b.cfg})
		if err != nil {
			return fmt.Errorf("apply %s: encode runtime payload: %w", u.ID(), err)
		}
		if err := tx.SetState(ctx, u.provider, StateKeyRuntime, contract.State{Value: string(rawRT)}); err != nil {
			return fmt.Errorf("apply %s: enable runtime: %w", u.ID(), err)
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
	return nil
}

// Verify checks security invariants (no docker group, subuid/subgid on Linux),
// trusted runtime binary + readiness, and workloads.toml.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var secIssues, rtIssues, cfgIssues []string
	if u.host.OS() == osLinux {
		groups, err := u.host.AccountGroups(ctx, b.cfg.AgentAccount)
		if err != nil {
			secIssues = append(secIssues, "group lookup failed: "+err.Error())
		} else if slices.Contains(groups, dockerGroup) {
			secIssues = append(secIssues, b.cfg.AgentAccount+" belongs to forbidden docker group")
		}
		if b.cfg.Runtime == RuntimePodman {
			if ok, err := u.host.HasSubordinateIDs(ctx, b.cfg.AgentAccount); err != nil || !ok {
				secIssues = append(secIssues, b.cfg.AgentAccount+" missing /etc/subuid or /etc/subgid ranges")
			}
		}
	}

	if b.cfg.Runtime != RuntimeNone {
		if _, err := u.host.VerifyRuntimeBinary(ctx, b.cfg.Runtime, b.cfg.BinaryPath); err != nil {
			rtIssues = append(rtIssues, err.Error())
		} else if ready, err := u.host.RuntimeReady(ctx, b.cfg.Runtime); err != nil || !ready {
			rtIssues = append(rtIssues, fmt.Sprintf("runtime %s not ready", b.cfg.Runtime))
		}
	}

	if st, err := u.host.ReadFile(ctx, b.configPath); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	} else if !st.Exists || st.Symlink || !st.Regular || !bytes.Equal(st.Data, b.configAfter) {
		cfgIssues = append(cfgIssues, b.configPath+" missing or differs from plan")
	}

	checks := []contract.CheckResult{
		{Name: CheckSecurity, OK: len(secIssues) == 0, Detail: detailOrOK(secIssues)},
		{Name: CheckRuntime, OK: len(rtIssues) == 0, Detail: detailOrOK(rtIssues)},
		{Name: CheckConfig, OK: len(cfgIssues) == 0, Detail: detailOrOK(cfgIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(secIssues) > 0 || len(rtIssues) > 0 || len(cfgIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates backups and drift BEFORE mutating anything, disables the
// runtime via tx.SetState FIRST (only if it was not ready before Apply), and
// restores or removes workloads.toml LAST so an interrupted revert resumes cleanly.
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

	// 1. Disable runtime FIRST via tx.SetState (only if it was not ready before Apply).
	if hasAppliedRec && appliedRec.Runtime != RuntimeNone && !appliedRec.WasRuntimeReady {
		ready, err := u.host.RuntimeReady(ctx, appliedRec.Runtime)
		if err != nil {
			return fmt.Errorf("revert %s: check runtime: %w", u.ID(), err)
		}
		if ready {
			rawStop, err := json.Marshal(runtimeWritePayload{StopRT: appliedRec.Runtime})
			if err != nil {
				return fmt.Errorf("revert %s: encode stop payload: %w", u.ID(), err)
			}
			if err := tx.SetState(ctx, u.provider, StateKeyRuntime, contract.State{Value: string(rawStop)}); err != nil {
				return fmt.Errorf("revert %s: disable runtime: %w", u.ID(), err)
			}
		}
	}

	// 2. Restore or remove workloads.toml LAST so an interrupted revert keeps the record.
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
	ConfigPath    string            `json:"config_path"`
	ConfigExists  bool              `json:"config_exists"`
	ConfigBefore  []byte            `json:"config_before"`
	ConfigAfter   []byte            `json:"config_after"`
	RuntimeBefore bool              `json:"runtime_before"`
	EnableRuntime bool              `json:"enable_runtime"`
	Blockers      []string          `json:"blockers"`
	Changes       []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		ConfigPath:    b.configPath,
		ConfigExists:  b.configBefore.Exists,
		ConfigBefore:  b.configBefore.Data,
		ConfigAfter:   b.configAfter,
		RuntimeBefore: b.runtimeBefore,
		EnableRuntime: b.enableRuntime,
		Blockers:      b.blockers,
		Changes:       b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("workloads-" + hexSum[:16]), contract.Digest(hexSum)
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
