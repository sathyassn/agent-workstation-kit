package resourcelimits

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// DefaultBaselineStoreRelPath is the default location (under root or the host)
// shared between the doctor baseline collector and resource-limits planning.
const (
	DefaultBaselineStoreRelPath = "/var/lib/agent-workstation-kit/memory-baseline.jsonl"
	defaultSystemKillLogPath    = "/var/lib/agent-workstation-kit/memory-kills.jsonl"
	defaultCgroupRoot           = "/sys/fs/cgroup"
)

// DefaultUserBaselinePath returns the user-scoped state path for the doctor
// memory baseline store under xdgStateHome (or homeDir/.local/state).
func DefaultUserBaselinePath(xdgStateHome, homeDir string) string {
	base := xdgStateHome
	if base == "" && filepath.IsAbs(homeDir) {
		base = filepath.Join(homeDir, ".local", "state")
	}
	if !filepath.IsAbs(base) {
		return ""
	}
	return filepath.Join(base, "agent-workstation-kit", "memory-baseline.jsonl")
}

// DefaultKillLogPath returns the private append-only kill log path under
// xdgStateHome (or homeDir/.local/state), falling back to /var/lib when running
// as root without XDG state.
func DefaultKillLogPath(xdgStateHome, homeDir string) string {
	base := xdgStateHome
	if base == "" && filepath.IsAbs(homeDir) {
		base = filepath.Join(homeDir, ".local", "state")
	}
	if filepath.IsAbs(base) {
		return filepath.Join(base, "agent-workstation-kit", "memory-kills.jsonl")
	}
	return defaultSystemKillLogPath
}

// ResolveDefaultKillLogPath resolves the default writable kill-log path for
// the current process using getenv("XDG_STATE_HOME") and getenv("HOME") (or
// os.UserHomeDir() for non-root callers) so ordinary users always write to
// private user state instead of the root-only /var/lib directory.
func ResolveDefaultKillLogPath(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	xdg := getenv("XDG_STATE_HOME")
	home := getenv("HOME")
	if home == "" && os.Geteuid() != 0 {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if p := DefaultUserBaselinePath(xdg, home); p != "" {
		return filepath.Join(filepath.Dir(p), "memory-kills.jsonl")
	}
	if os.Geteuid() == 0 {
		return defaultSystemKillLogPath
	}
	return ""
}

// MetricsReader probes live host metrics for OSHost.
type MetricsReader func(ctx context.Context) (HostMetrics, error)

// OSHost is the default Host backed by the local filesystem (or a test root).
type OSHost struct {
	osName              string
	root                string
	cgroupRoot          string
	researchNotePath    string
	baselinePath        string
	baselineExplicit    bool
	systemBaselinePath  string
	systemBaselineOwner *int
	userBaselinePath    string
	userBaselineSet     bool
	effectiveUID        *int
	pageSize            uint64
	vendorOOMD          []linux.OOMDVendorDropIn
	vendorOOMDExplicit  bool
	sessionScopeDir     string
	systemctlBin        string
	runner              platform.CommandRunner
	offline             bool
	oomdProvider        contract.StateProvider
	metricsReader       MetricsReader
	resourceAdapter     *linux.ResourceAdapter
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithRoot prefixes every owned file read with root (for test roots).
func WithRoot(root string) OSHostOption {
	return func(h *OSHost) { h.root = root }
}

// WithCgroupRoot overrides the cgroup v2 root (default /sys/fs/cgroup).
func WithCgroupRoot(cgroupRoot string) OSHostOption {
	return func(h *OSHost) { h.cgroupRoot = cgroupRoot }
}

// WithResearchNotePath sets the path to the cited oomd and freezer research note.
func WithResearchNotePath(path string) OSHostOption {
	return func(h *OSHost) { h.researchNotePath = path }
}

// WithBaselinePath connects a doctor BaselineStore JSONL file to OSHost so
// ReadMetrics automatically loads recorded non-agent baseline samples.
func WithBaselinePath(path string) OSHostOption {
	return func(h *OSHost) {
		h.baselinePath = path
		h.baselineExplicit = true
	}
}

// WithSystemBaselinePath overrides the root-owned shared baseline store path
// (default /var/lib/agent-workstation-kit/memory-baseline.jsonl).
func WithSystemBaselinePath(path string) OSHostOption {
	return func(h *OSHost) { h.systemBaselinePath = path }
}

// WithSystemBaselineOwner overrides the required owner UID verified when
// reading the shared system baseline store (default 0 / root).
func WithSystemBaselineOwner(uid int) OSHostOption {
	return func(h *OSHost) {
		u := uid
		h.systemBaselineOwner = &u
	}
}

// WithUserBaselinePath overrides the operator's private XDG baseline store path
// consulted only by non-root planning when no trusted system baseline exists.
func WithUserBaselinePath(path string) OSHostOption {
	return func(h *OSHost) {
		h.userBaselinePath = path
		h.userBaselineSet = true
	}
}

// WithEffectiveUID overrides os.Geteuid() for root-boundary baseline trust
// checks in tests.
func WithEffectiveUID(uid int) OSHostOption {
	return func(h *OSHost) {
		u := uid
		h.effectiveUID = &u
	}
}

// WithPageSize sets the target host page size (e.g. 4096 or 65536 for arm64
// 64 KiB kernels) used for cgroup v2 limit alignment and verification.
func WithPageSize(pageSize uint64) OSHostOption {
	return func(h *OSHost) { h.pageSize = pageSize }
}

// WithVendorOOMDDropIns overrides automatic vendor oomd drop-in discovery with
// an explicit list of entries.
func WithVendorOOMDDropIns(dropIns []linux.OOMDVendorDropIn) OSHostOption {
	return func(h *OSHost) {
		h.vendorOOMD = append([]linux.OOMDVendorDropIn(nil), dropIns...)
		h.vendorOOMDExplicit = true
	}
}

// WithSessionScopeDir sets the session scope cgroup directory verified for memory.oom.group=0.
func WithSessionScopeDir(dir string) OSHostOption {
	return func(h *OSHost) { h.sessionScopeDir = dir }
}

// WithSystemctlBin sets the absolute path to systemctl used for manager reloads and queries.
func WithSystemctlBin(bin string) OSHostOption {
	return func(h *OSHost) { h.systemctlBin = bin }
}

// WithCommandRunner sets the CommandRunner used for read-only systemctl queries
// (such as verifying effective ManagedOOM properties and slice ceilings).
func WithCommandRunner(r platform.CommandRunner) OSHostOption {
	return func(h *OSHost) { h.runner = r }
}

// WithOfflineChecks switches verification from live systemd manager queries to
// explicit offline on-disk evaluation (intended only for offline fixture checks
// with no running systemd manager).
func WithOfflineChecks(offline bool) OSHostOption {
	return func(h *OSHost) { h.offline = offline }
}

// WithOOMDProvider attaches a StateProvider managing systemd-oomd.service.
func WithOOMDProvider(provider contract.StateProvider) OSHostOption {
	return func(h *OSHost) { h.oomdProvider = provider }
}

// WithMetricsReader supplies the function that collects host RAM, swap, CPU, role, and baseline samples.
func WithMetricsReader(fn MetricsReader) OSHostOption {
	return func(h *OSHost) { h.metricsReader = fn }
}

// WithResourceAdapter attaches a linux.ResourceAdapter (from TSK-030) for
// outside-slice process detection, user override scanning, and live host facts.
func WithResourceAdapter(adapter *linux.ResourceAdapter) OSHostOption {
	return func(h *OSHost) { h.resourceAdapter = adapter }
}

// NewOSHost constructs an OSHost for osName ("linux" or "darwin").
// By default it connects to the shared doctor baseline store path and
// automatically discovers vendor systemd-oomd drop-ins under root.
func NewOSHost(osName string, opts ...OSHostOption) *OSHost {
	h := &OSHost{
		osName:           osName,
		cgroupRoot:       defaultCgroupRoot,
		researchNotePath: ResearchNotePath,
		systemctlBin:     linux.DefaultBinaries().Systemctl,
		pageSize:         linux.HostPageSize(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if !h.baselineExplicit {
		if h.root != "" {
			h.baselinePath = filepath.Join(h.root, DefaultBaselineStoreRelPath)
		} else if p := h.resolvedUserBaselinePath(); p != "" && h.curEffectiveUID() != 0 {
			h.baselinePath = p
		} else {
			h.baselinePath = h.resolvedSystemBaselinePath()
		}
	}
	return h
}

func (h *OSHost) curEffectiveUID() int {
	if h.effectiveUID != nil {
		return *h.effectiveUID
	}
	return os.Geteuid()
}

func (h *OSHost) resolvedSystemBaselinePath() string {
	if h.systemBaselinePath != "" {
		return h.systemBaselinePath
	}
	if h.root != "" {
		return filepath.Join(h.root, DefaultBaselineStoreRelPath)
	}
	return DefaultBaselineStoreRelPath
}

func (h *OSHost) resolvedSystemBaselineOwner() int {
	if h.systemBaselineOwner != nil {
		return *h.systemBaselineOwner
	}
	if h.root != "" {
		return os.Geteuid()
	}
	return 0
}

func (h *OSHost) resolvedUserBaselinePath() string {
	if h.userBaselineSet {
		return h.userBaselinePath
	}
	if h.root != "" {
		return ""
	}
	return DefaultUserBaselinePath(os.Getenv("XDG_STATE_HOME"), os.Getenv("HOME"))
}

// OS returns the target operating system name.
func (h *OSHost) OS() string { return h.osName }

// CgroupRoot returns the configured cgroup v2 root path.
func (h *OSHost) CgroupRoot() string { return h.cgroupRoot }

// BaselinePath returns the BaselineStore file path read during planning.
func (h *OSHost) BaselinePath() string { return h.baselinePath }

// PageSize returns the target page size in bytes (e.g. 4096 or 65536).
func (h *OSHost) PageSize() uint64 {
	if h.pageSize > 0 {
		return h.pageSize
	}
	return linux.HostPageSize()
}

// VendorOOMDDropIns returns explicitly configured vendor oomd drop-ins or, by
// default, discovers distro vendor oomd drop-ins under root.
func (h *OSHost) VendorOOMDDropIns() []linux.OOMDVendorDropIn {
	if h.vendorOOMDExplicit {
		return h.vendorOOMD
	}
	discovered, err := linux.DiscoverOOMDVendorDropIns(context.Background(), h.root)
	if err != nil {
		return nil
	}
	return discovered
}

// EffectiveOOMDState resolves effective ManagedOOM properties for -.slice,
// user@<uid>.service, agent-work.slice, and agent-work-jobs.slice from live
// systemd manager properties (or on-disk drop-in precedence only when explicit
// offline checks are enabled via WithOfflineChecks).
func (h *OSHost) EffectiveOOMDState(ctx context.Context, agentUser string, agentUID int, userMgrActive bool) (linux.EffectiveOOMDState, error) {
	if h.offline {
		st, err := linux.ResolveEffectiveOOMDStateOffline(ctx, h.root, agentUID)
		if err != nil {
			return linux.EffectiveOOMDState{}, fmt.Errorf("offline effective oomd state: %w", err)
		}
		return st, nil
	}
	st, err := linux.ResolveEffectiveOOMDState(ctx, h.effectiveRunner(), h.SystemctlBin(), h.root, agentUser, agentUID, userMgrActive)
	if err != nil {
		return linux.EffectiveOOMDState{}, fmt.Errorf("effective oomd state: %w", err)
	}
	return st, nil
}

func (h *OSHost) effectiveRunner() platform.CommandRunner {
	if h.runner != nil {
		return h.runner
	}
	if h.resourceAdapter != nil && h.resourceAdapter.Runner != nil {
		return h.resourceAdapter.Runner
	}
	if h.offline {
		return nil
	}
	return platform.OSCommandRunner{}
}

func (h *OSHost) adapter() *linux.ResourceAdapter {
	if h.resourceAdapter != nil {
		cp := *h.resourceAdapter
		if cp.CgroupRoot == "" {
			cp.CgroupRoot = h.cgroupRoot
		}
		if cp.Runner == nil {
			cp.Runner = h.effectiveRunner()
		}
		if cp.Systemctl == "" {
			cp.Systemctl = h.SystemctlBin()
		}
		return &cp
	}
	return &linux.ResourceAdapter{
		Root:       h.root,
		CgroupRoot: h.cgroupRoot,
		Runner:     h.effectiveRunner(),
		Systemctl:  h.SystemctlBin(),
	}
}

// UserServiceOOMFloor reads user@<uid>.service's configured and live
// OOMScoreAdjust floor (or on-disk precedence only when explicit offline checks
// are enabled via WithOfflineChecks).
func (h *OSHost) UserServiceOOMFloor(ctx context.Context, uid int) (linux.UserServiceOOMFloorState, error) {
	if h.offline {
		st, err := linux.ReadUserServiceOOMFloorOffline(ctx, h.root, uid)
		if err != nil {
			return linux.UserServiceOOMFloorState{}, fmt.Errorf("offline user service oom floor: %w", err)
		}
		return st, nil
	}
	st, err := linux.ReadUserServiceOOMFloor(ctx, h.effectiveRunner(), h.SystemctlBin(), h.root, uid)
	if err != nil {
		return linux.UserServiceOOMFloorState{}, fmt.Errorf("user service oom floor: %w", err)
	}
	return st, nil
}

// UserManagerActiveState probes whether user@<uid>.service is currently active,
// distinguishing probe errors from genuine inactivity (TSK-045 H2). In explicit
// offline mode, it reads UserManagerActive from ReadMetrics without shelling out.
func (h *OSHost) UserManagerActiveState(ctx context.Context, uid int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("user manager state for uid %d: %w", uid, err)
	}
	if h.offline {
		m, err := h.ReadMetrics(ctx)
		if err != nil {
			return false, err
		}
		return m.UserManagerActive, nil
	}
	active, err := h.adapter().UserManagerState(ctx, uid)
	if err != nil {
		return false, fmt.Errorf("user manager state for uid %d: %w", uid, err)
	}
	return active, nil
}

// EffectiveSliceProperties returns effective cgroup controllers, delegation,
// and systemd slice limits for agent-work.slice, agent.slice, and
// user-<uid>.slice (TSK-030 / B2). In explicit offline mode it evaluates
// on-disk drop-in precedence instead of querying a live systemd manager.
func (h *OSHost) EffectiveSliceProperties(ctx context.Context, agentUser string, uid int) (linux.EffectiveSliceState, error) {
	if h.offline {
		st, err := h.adapter().OfflineEffectiveSliceProperties(ctx, uid)
		if err != nil {
			return linux.EffectiveSliceState{}, fmt.Errorf("offline effective slice properties: %w", err)
		}
		return st, nil
	}
	st, err := h.adapter().EffectiveSliceProperties(ctx, agentUser, uid)
	if err != nil {
		return linux.EffectiveSliceState{}, fmt.Errorf("effective slice properties: %w", err)
	}
	return st, nil
}

// UserSliceOverrides reports user-level overrides affecting agent-work.slice
// or agent.slice (TSK-030 AC-3), connected by default on Linux.
func (h *OSHost) UserSliceOverrides(ctx context.Context, agentHome string, uid int) ([]string, error) {
	overrides, err := h.adapter().UserSliceOverrides(ctx, agentHome, uid)
	if err != nil {
		return nil, fmt.Errorf("user slice overrides: %w", err)
	}
	return overrides, nil
}

// AgentProcessesOutsideSlice reports agent processes running outside
// agent-work.slice (TSK-030 AC-3), connected by default on Linux.
func (h *OSHost) AgentProcessesOutsideSlice(ctx context.Context, uid int) ([]linux.ProcessOutsideSlice, error) {
	a := h.adapter()
	if h.offline && a.Root != "" {
		if _, err := os.Stat(filepath.Join(a.Root, "proc")); errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
	}
	procs, err := a.AgentProcessesOutsideSlice(ctx, uid)
	if err != nil {
		return nil, fmt.Errorf("agent processes outside slice: %w", err)
	}
	return procs, nil
}

// SessionScopeDir returns the session scope cgroup path, if configured.
func (h *OSHost) SessionScopeDir() string { return h.sessionScopeDir }

// SystemctlBin returns the absolute path to systemctl.
func (h *OSHost) SystemctlBin() string {
	if h.systemctlBin != "" {
		return h.systemctlBin
	}
	return linux.DefaultBinaries().Systemctl
}

// OOMDProvider returns the configured systemd-oomd.service StateProvider.
func (h *OSHost) OOMDProvider() contract.StateProvider { return h.oomdProvider }

// DecodeOOMDSnapshot decodes a snapshot written by linux.OOMDProvider.
func (*OSHost) DecodeOOMDSnapshot(data []byte) (string, error) {
	st, err := linux.DecodeOOMDSnapshot(data)
	if err != nil {
		return "", fmt.Errorf("decode oomd snapshot: %w", err)
	}
	return st, nil
}

// ResolveOOMDStateByDigest maps a SHA-256 hex digest back to its canonical
// "<enable>:<active>" oomd state string.
func (*OSHost) ResolveOOMDStateByDigest(d contract.Digest) (string, bool) {
	return linux.ResolveOOMDStateByDigest(d)
}

// Owner returns the current process UID/GID as a contract.Owner.
func (*OSHost) Owner(ctx context.Context) (contract.Owner, error) {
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
	return readRegularFile(h.real(path))
}

// EnsureDir creates missing directories under root with exact mode perm by
// walking every ancestor via open directory descriptors (O_DIRECTORY|O_NOFOLLOW)
// and using mkdirat + fchmod before any mutation occurs.
func (h *OSHost) EnsureDir(ctx context.Context, dir string, perm fs.FileMode) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ensure dir %s: %w", dir, err)
	}
	return ensureDirUnderRoot(h.root, dir, perm)
}

// RemoveEmptyDir removes logical dir under root if it is an empty regular
// directory. Missing or non-empty directories are left untouched.
func (h *OSHost) RemoveEmptyDir(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("remove empty dir %s: %w", dir, err)
	}
	return removeEmptyDirUnderRoot(h.root, dir)
}

// ReadMetrics delegates to the configured MetricsReader and, when a
// BaselineStore path is attached and no inline baseline was provided, loads
// the doctor's persisted baseline samples automatically.
func (h *OSHost) ReadMetrics(ctx context.Context) (HostMetrics, error) {
	if err := ctx.Err(); err != nil {
		return HostMetrics{}, fmt.Errorf("read metrics: %w", err)
	}
	if h.metricsReader == nil {
		return HostMetrics{}, fmt.Errorf("%w: no host metrics reader configured", ErrInvalidConfig)
	}
	m, err := h.metricsReader(ctx)
	if err != nil {
		return HostMetrics{}, err
	}
	if m.PageSize == 0 {
		m.PageSize = h.PageSize()
	}
	if len(m.Baseline.Samples) == 0 {
		b, err := h.loadTrustedBaseline(ctx, m.AgentUID)
		if err != nil {
			return HostMetrics{}, fmt.Errorf("load doctor baseline: %w", err)
		}
		if len(b.Samples) > 0 {
			m.Baseline = b
		}
	}
	return m, nil
}

func (h *OSHost) loadTrustedBaseline(ctx context.Context, agentUID int) (Baseline, error) {
	if h.baselineExplicit {
		if h.baselinePath == "" {
			return Baseline{Source: BaselineNone}, nil
		}
		return NewBaselineStore(h.baselinePath).LoadForAgent(ctx, agentUID)
	}

	// 1. Always consult the trusted root-owned system baseline store first.
	//    When running as root (euid == 0), this is the ONLY store trusted
	//    across the root boundary; unprivileged user XDG files are ignored.
	sysPath := h.resolvedSystemBaselinePath()
	sysOwner := h.resolvedSystemBaselineOwner()
	sysStore := NewBaselineStore(sysPath)
	sysStore.RequireOwnerUID = &sysOwner
	if b, err := sysStore.LoadForAgent(ctx, agentUID); err == nil && len(b.Samples) > 0 {
		return b, nil
	} else if err != nil && h.curEffectiveUID() == 0 {
		return Baseline{}, err
	}

	if h.curEffectiveUID() == 0 {
		return Baseline{Source: BaselineNone}, nil
	}

	// 2. For non-root planning when no root-owned system baseline exists yet,
	//    fall back to the invoking operator's own private XDG baseline store.
	userPath := h.resolvedUserBaselinePath()
	if userPath == "" {
		return Baseline{Source: BaselineNone}, nil
	}
	userOwner := os.Geteuid()
	userStore := NewBaselineStore(userPath)
	userStore.RequireOwnerUID = &userOwner
	return userStore.LoadForAgent(ctx, agentUID)
}

// ReadResearchNote reads the configured research note without following symlinks.
func (h *OSHost) ReadResearchNote(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read research note: %w", err)
	}
	if h.researchNotePath == "" {
		return nil, fmt.Errorf("%w: research note path is empty", ErrFreezeResearchRequired)
	}
	st, err := readRegularFile(h.researchNotePath)
	if err != nil {
		return nil, err
	}
	if !st.Exists || st.Symlink || !st.Regular {
		return nil, fmt.Errorf("%w: %s is missing or not a regular file", ErrFreezeResearchRequired, h.researchNotePath)
	}
	return st.Data, nil
}

func (h *OSHost) real(path string) string {
	if h.root == "" {
		return path
	}
	return filepath.Join(h.root, path)
}

func ensureDirUnderRoot(root, dir string, perm fs.FileMode) error {
	base := "/"
	if root != "" {
		absRoot, err := filepath.Abs(root)
		if err != nil {
			return fmt.Errorf("resolve root %q: %w", root, err)
		}
		base = filepath.Clean(absRoot)
	}
	f, err := ensureDirNoFollowFromRoot(base, dir, perm)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close dir %q: %w", dir, err)
	}
	return nil
}

func removeEmptyDirUnderRoot(root, dir string) error {
	target := filepath.Clean(dir)
	if root != "" {
		target = filepath.Clean(filepath.Join(root, dir))
	}
	info, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lstat %s: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return fmt.Errorf("readdir %s: %w", dir, err)
	}
	if len(entries) > 0 {
		return nil
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("rmdir %s: %w", dir, err)
	}
	return nil
}

func readRegularFile(path string) (FileState, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return FileState{Exists: false}, nil
	}
	if err != nil {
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
	// #nosec G304 -- path is checked with Lstat above and confined to unit-owned paths or the research note.
	data, err := os.ReadFile(path)
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}
