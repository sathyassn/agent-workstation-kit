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

const usrLocalPodman = "/usr/local/bin/podman"

func trustedIDPaths() [2]string     { return [2]string{"/usr/bin/id", "/bin/id"} }
func trustedPodmanPaths() [2]string { return [2]string{"/usr/bin/podman", usrLocalPodman} }

func trustedDarwinRuntimePaths(rt Runtime) []string {
	switch rt {
	case RuntimePodman:
		return []string{"/opt/homebrew/bin/podman", usrLocalPodman}
	case RuntimeColima:
		return []string{"/opt/homebrew/bin/colima", "/usr/local/bin/colima"}
	case RuntimeNone:
		return nil
	default:
		return nil
	}
}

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

// Host abstracts OS filesystem, account group/subid checks, binary trust, and
// read-only runtime readiness probes.
type Host interface {
	OS() string
	ConfigPath() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	AccountGroups(ctx context.Context, account string) ([]string, error)
	HasSubordinateIDs(ctx context.Context, account string) (bool, error)
	VerifyRuntimeBinary(ctx context.Context, rt Runtime, explicitPath string) (string, error)
	RuntimeReady(ctx context.Context, rt Runtime, resolvedBinary string) (bool, error)
}

// BackupReader is the unit-local optional backup-lookup interface matching the
// engine/contract backup reader shape without introducing an internal/engine
// import cycle.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaReader is the unit-local optional metadata-lookup interface
// returning standard fs.FileMode and contract.Owner values without introducing
// an internal/engine import cycle.
type BackupMetaReader interface {
	BackupMeta(ref contract.BackupRef) (fs.FileMode, contract.Owner, bool)
}

// OSHost is the default Host backed by the local OS.
type OSHost struct {
	goos          string
	configPath    string
	mu            sync.Mutex
	candidateDirs map[string]string
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithOS overrides the reported operating system ("linux" or "darwin").
func WithOS(goos string) OSHostOption { return func(h *OSHost) { h.goos = goos } }

// WithConfigPath overrides the workloads.toml path.
func WithConfigPath(p string) OSHostOption { return func(h *OSHost) { h.configPath = p } }

// NewOSHost constructs an OSHost with OS-appropriate defaults.
func NewOSHost(opts ...OSHostOption) (*OSHost, error) {
	h := &OSHost{
		goos:          runtime.GOOS,
		candidateDirs: make(map[string]string),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if h.configPath == "" {
		if h.goos == osDarwin {
			home, err := os.UserHomeDir()
			if err != nil || home == "" {
				return nil, fmt.Errorf("resolve user home dir: %w", err)
			}
			h.configPath = filepath.Join(home, ".config", "wskit", "workloads.toml")
		} else {
			h.configPath = "/etc/wskit/workloads.toml"
		}
	}
	return h, nil
}

// OS returns the target operating system.
func (h *OSHost) OS() string { return h.goos }

// ConfigPath returns the kit-owned workloads.toml path.
func (h *OSHost) ConfigPath() string { return h.configPath }

// Owner returns the target owner (UID 0 / GID 0 on Linux ScopeRoot; current
// user on macOS ScopeUser).
func (h *OSHost) Owner(ctx context.Context) (contract.Owner, error) {
	if err := ctx.Err(); err != nil {
		return contract.Owner{}, fmt.Errorf("owner: %w", err)
	}
	if h.goos == osLinux {
		return contract.Owner{UID: 0, GID: 0}, nil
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
// are not group/world-writable and satisfy the ownership policy:
//   - allowCurrentUser == false (Linux ScopeRoot): strictly root-owned (uid == 0)
//   - allowCurrentUser == true (macOS ScopeUser): owned by root OR current user
func VerifyTrustedExecutable(path string, allowCurrentUser bool) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: %s is not absolute", ErrUntrustedBinary, path)
	}
	curUID := os.Getuid()
	if err := checkTrustedAncestors(filepath.Dir(path), allowCurrentUser, curUID); err != nil {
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
	if !ok || !ownerAllowed(int(sys.Uid), allowCurrentUser, curUID) {
		return "", fmt.Errorf("%w: %s owner uid=%d not permitted", ErrUntrustedBinary, resolved, sys.Uid)
	}
	if err := checkTrustedAncestors(filepath.Dir(resolved), allowCurrentUser, curUID); err != nil {
		return "", err
	}
	return resolved, nil
}

func ownerAllowed(uid int, allowCurrentUser bool, curUID int) bool {
	if uid == 0 {
		return true
	}
	return allowCurrentUser && uid == curUID
}

func checkTrustedAncestors(dir string, allowCurrentUser bool, curUID int) error {
	parts := strings.Split(strings.TrimPrefix(filepath.Clean(dir), "/"), string(filepath.Separator))
	cur := "/"
	for _, part := range parts {
		if err := checkTrustedDir(cur, allowCurrentUser, curUID); err != nil {
			return err
		}
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
	}
	return checkTrustedDir(cur, allowCurrentUser, curUID)
}

func checkTrustedDir(dir string, allowCurrentUser bool, curUID int) error {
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
	if !ok || !ownerAllowed(int(sys.Uid), allowCurrentUser, curUID) {
		return fmt.Errorf("%w: directory %s owner uid=%d not permitted", ErrUntrustedBinary, dir, sys.Uid)
	}
	return nil
}

// AccountGroups returns the group names for account via trusted root-owned id -nG.
func (h *OSHost) AccountGroups(ctx context.Context, account string) ([]string, error) {
	var idBin string
	for _, cand := range trustedIDPaths() {
		if resolved, err := VerifyTrustedExecutable(cand, false); err == nil {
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

// HasSubordinateIDs checks that account has entries in both /etc/subuid and
// /etc/subgid. File read errors (other than ErrNotExist) are returned as errors
// distinct from missing ranges.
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

// VerifyRuntimeBinary resolves and verifies the configured or default runtime
// binary using Linux ScopeRoot (strict root) or macOS ScopeUser (root or current user).
// When the candidate path is a symlink (for example Homebrew /opt/homebrew/bin/colima
// pointing into Cellar), the already-verified pre-symlink directory is recorded
// so RuntimeReady can include it in PATH for sibling helpers like limactl.
func (h *OSHost) VerifyRuntimeBinary(ctx context.Context, rt Runtime, explicitPath string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("verify runtime binary: %w", err)
	}
	if rt == RuntimeNone {
		return "", nil
	}
	allowCurrentUser := h.goos == osDarwin
	if explicitPath != "" {
		resolved, err := VerifyTrustedExecutable(explicitPath, allowCurrentUser)
		if err != nil {
			return "", err
		}
		h.recordCandidateDir(resolved, filepath.Dir(filepath.Clean(explicitPath)))
		return resolved, nil
	}
	if h.goos == osDarwin {
		for _, cand := range trustedDarwinRuntimePaths(rt) {
			if resolved, err := VerifyTrustedExecutable(cand, true); err == nil {
				h.recordCandidateDir(resolved, filepath.Dir(filepath.Clean(cand)))
				return resolved, nil
			}
		}
		return "", fmt.Errorf("%w: trusted %s binary not found on macOS", ErrUntrustedBinary, rt)
	}
	if rt == RuntimePodman {
		for _, cand := range trustedPodmanPaths() {
			if resolved, err := VerifyTrustedExecutable(cand, false); err == nil {
				h.recordCandidateDir(resolved, filepath.Dir(filepath.Clean(cand)))
				return resolved, nil
			}
		}
	}
	return "", fmt.Errorf("%w: trusted root-owned %s binary not found", ErrUntrustedBinary, rt)
}

func (h *OSHost) recordCandidateDir(resolved, candDir string) {
	if candDir == "" || candDir == filepath.Dir(resolved) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.candidateDirs == nil {
		h.candidateDirs = make(map[string]string)
	}
	h.candidateDirs[resolved] = candDir
}

func (h *OSHost) candidateDir(resolved string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.candidateDirs[resolved]
}

// RuntimeReady probes whether the resolved rootless container runtime responds
// cleanly. On macOS ScopeUser it passes the executing user's HOME and a PATH
// containing the trusted directory of resolvedBinary, any verified pre-symlink
// candidate directory (such as /opt/homebrew/bin for Cellar keg symlinks), and
// /usr/bin:/bin so helper binaries (such as limactl for colima) resolve without
// inheriting untrusted caller PATH entries. Context cancellations and
// non-ExitError exec failures are propagated.
func (h *OSHost) RuntimeReady(ctx context.Context, rt Runtime, resolvedBinary string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("probe runtime %s: %w", rt, err)
	}
	if rt == RuntimeNone {
		return true, nil
	}
	if resolvedBinary == "" {
		return false, fmt.Errorf("%w: missing resolved binary for %s", ErrUntrustedBinary, rt)
	}
	args := []string{"info"}
	if rt == RuntimeColima {
		args = []string{"status"}
	}
	env := []string{envTrustedPath, envLocaleC}
	if h.goos == osDarwin {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return false, fmt.Errorf("probe runtime %s: resolve user home dir: %w", rt, err)
		}
		pathDirs := []string{filepath.Dir(resolvedBinary)}
		if candDir := h.candidateDir(resolvedBinary); candDir != "" && candDir != pathDirs[0] {
			if err := checkTrustedAncestors(candDir, true, os.Getuid()); err != nil {
				return false, fmt.Errorf("probe runtime %s: %w", rt, err)
			}
			pathDirs = append(pathDirs, candDir)
		}
		pathDirs = append(pathDirs, "/usr/bin", "/bin")
		env = []string{
			"HOME=" + home,
			"PATH=" + strings.Join(pathDirs, ":"),
			envLocaleC,
		}
	}
	cmd := exec.CommandContext(ctx, resolvedBinary, args...) //nolint:gosec // verified resolved binary
	cmd.Env = env
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return false, fmt.Errorf("probe runtime %s: %w", rt, ctx.Err())
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return false, nil
	}
	return false, fmt.Errorf("exec %s %v: %w", resolvedBinary, args, err)
}

type planBundle struct {
	cfg            Config
	resolvedBinary string
	configPath     string
	configBefore   FileState
	configAfter    []byte
	blockers       []string
	changes        []contract.Change
}

// Unit implements contract.Unit for contract.UnitWorkloads (EPC-019).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a workloads Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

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
		OwnedStateKeys: []contract.StateKey{},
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
// UID/GID ranges, and resolves the runtime binary once without running
// side-effecting runtime probes.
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

	if err := checkLinuxSecurityInvariants(ctx, u.host, cfg); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	var resolvedBin string
	if cfg.Runtime != RuntimeNone {
		resolvedBin, err = u.host.VerifyRuntimeBinary(ctx, cfg.Runtime, cfg.BinaryPath)
		if err != nil {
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

	configAfter := RenderConfigRecord(ConfigRecord{
		SchemaVersion:   configSchemaVersion,
		AgentAccount:    cfg.AgentAccount,
		Runtime:         cfg.Runtime,
		HeadlessDisplay: cfg.HeadlessDisplay,
		BinaryPath:      resolvedBin,
	})

	changes := []contract.Change{fileChange(configPath, configBefore, configAfter)}
	b := planBundle{
		cfg:            cfg,
		resolvedBinary: resolvedBin,
		configPath:     configPath,
		configBefore:   configBefore,
		configAfter:    configAfter,
		blockers:       slices.Clone(blockers),
		changes:        slices.Clone(changes),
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
	if len(b.blockers) > 0 {
		return fmt.Errorf("preconditions %s: %w: %s", u.ID(), ErrPlanBlocked, strings.Join(b.blockers, "; "))
	}
	if err := verifyPreApplyFile(ctx, u.host, b.configPath, b.configBefore); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if err := checkLinuxSecurityInvariants(ctx, u.host, b.cfg); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if b.cfg.Runtime != RuntimeNone {
		if _, err := u.host.VerifyRuntimeBinary(ctx, b.cfg.Runtime, b.resolvedBinary); err != nil {
			return fmt.Errorf("preconditions %s: %w", u.ID(), err)
		}
	}
	return nil
}

// Apply re-verifies Linux security invariants and binary trust, writes
// workloads.toml atomically via tx.WriteFile, and emits an operator hand-over
// if the rootless runtime is not yet ready.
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
	if err := checkLinuxSecurityInvariants(ctx, u.host, b.cfg); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if b.cfg.Runtime != RuntimeNone {
		if _, err := u.host.VerifyRuntimeBinary(ctx, b.cfg.Runtime, b.resolvedBinary); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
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

	if b.cfg.Runtime != RuntimeNone {
		if u.host.OS() == osLinux {
			// Linux runs as ScopeRoot; never execute `<binary> info` as root.
			// Emit an operator hand-over until agentctl can execute as the agent account.
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Kind: contract.EventHandover,
				Text: fmt.Sprintf("Account: %s | Step: Verify rootless %s runtime as the agent account (not run from root scope) | Verify: %s info", b.cfg.AgentAccount, b.cfg.Runtime, b.resolvedBinary),
			})
		} else {
			ready, rErr := u.host.RuntimeReady(ctx, b.cfg.Runtime, b.resolvedBinary)
			if rErr != nil {
				return fmt.Errorf("apply %s: probe runtime: %w", u.ID(), rErr)
			}
			if !ready {
				tx.Emit(contract.Event{
					Unit: u.ID(),
					Kind: contract.EventHandover,
					Text: fmt.Sprintf("Account: %s | Step: Initialise rootless %s runtime | Verify: wskit workloads verify", b.cfg.AgentAccount, b.cfg.Runtime),
				})
			}
		}
	}
	return nil
}

// Verify checks Linux security invariants, trusted runtime binary and
// readiness (on macOS ScopeUser using the exact resolved binary from Plan; on
// Linux ScopeRoot binary trust is checked and readiness is reported as
// not-checked from root scope until agentctl executes as the agent), and
// workloads.toml.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var secIssues, rtIssues, cfgIssues []string
	if err := checkLinuxSecurityInvariants(ctx, u.host, b.cfg); err != nil {
		secIssues = append(secIssues, err.Error())
	}

	rtDetail := ""
	if b.cfg.Runtime != RuntimeNone {
		if _, err := u.host.VerifyRuntimeBinary(ctx, b.cfg.Runtime, b.resolvedBinary); err != nil {
			rtIssues = append(rtIssues, err.Error())
		} else if u.host.OS() == osLinux {
			rtDetail = fmt.Sprintf("binary trusted (%s); runtime readiness not checked from root scope (run as %s)", b.resolvedBinary, b.cfg.AgentAccount)
		} else if ready, err := u.host.RuntimeReady(ctx, b.cfg.Runtime, b.resolvedBinary); err != nil {
			rtIssues = append(rtIssues, err.Error())
		} else if !ready {
			rtIssues = append(rtIssues, fmt.Sprintf("runtime %s not ready (initialise as %s and rerun verify)", b.cfg.Runtime, b.cfg.AgentAccount))
		}
	}

	if st, err := u.host.ReadFile(ctx, b.configPath); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	} else if !st.Exists || st.Symlink || !st.Regular || !bytes.Equal(st.Data, b.configAfter) {
		cfgIssues = append(cfgIssues, b.configPath+" missing or differs from plan")
	}

	if len(rtIssues) > 0 || rtDetail == "" {
		rtDetail = detailOrOK(rtIssues)
	}
	checks := []contract.CheckResult{
		{Name: CheckSecurity, OK: len(secIssues) == 0, Detail: detailOrOK(secIssues)},
		{Name: CheckRuntime, OK: len(rtIssues) == 0, Detail: rtDetail},
		{Name: CheckConfig, OK: len(cfgIssues) == 0, Detail: detailOrOK(cfgIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(secIssues) > 0 || len(rtIssues) > 0 || len(cfgIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates backups and drift BEFORE mutating anything and restores
// or removes workloads.toml with recorded mode and owner (retry-safe).
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	defaultOwner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	type backupMeta struct {
		mode  fs.FileMode
		owner contract.Owner
	}
	reader, _ := tx.(BackupReader)
	metaReader, _ := tx.(BackupMetaReader)
	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
	preloadedMeta := make(map[contract.BackupRef]backupMeta, len(r.Changes))
	alreadyDone := make([]bool, len(r.Changes))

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
				if mode, owner, ok := metaReader.BackupMeta(ch.Backup); ok {
					preloadedMeta[ch.Backup] = backupMeta{mode: mode, owner: owner}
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
					if (cur.Mode & fullModeMask) != (meta.mode & fullModeMask) {
						metaMatches = false
					}
					if cur.HasOwner && cur.Owner != meta.owner {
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
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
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
			targetOwner := defaultOwner
			if meta, hasMeta := preloadedMeta[ch.Backup]; hasMeta {
				perm = meta.mode & fullModeMask
				targetOwner = meta.owner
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

func checkLinuxSecurityInvariants(ctx context.Context, host Host, cfg Config) error {
	if host.OS() != osLinux {
		return nil
	}
	groups, err := host.AccountGroups(ctx, cfg.AgentAccount)
	if err != nil {
		return fmt.Errorf("check groups: %w", err)
	}
	if slices.Contains(groups, dockerGroup) {
		return fmt.Errorf("%w: %s", ErrDockerGroupForbidden, cfg.AgentAccount)
	}
	if cfg.Runtime == RuntimePodman {
		ok, err := host.HasSubordinateIDs(ctx, cfg.AgentAccount)
		if err != nil {
			return fmt.Errorf("check subids: %w", err)
		}
		if !ok {
			return fmt.Errorf("%w: %s", ErrSubordinateIDsMissing, cfg.AgentAccount)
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
	ResolvedBinary string            `json:"resolved_binary"`
	ConfigPath     string            `json:"config_path"`
	ConfigExists   bool              `json:"config_exists"`
	ConfigBefore   []byte            `json:"config_before"`
	ConfigAfter    []byte            `json:"config_after"`
	Blockers       []string          `json:"blockers"`
	Changes        []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		ResolvedBinary: b.resolvedBinary,
		ConfigPath:     b.configPath,
		ConfigExists:   b.configBefore.Exists,
		ConfigBefore:   b.configBefore.Data,
		ConfigAfter:    b.configAfter,
		Blockers:       b.blockers,
		Changes:        b.changes,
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
