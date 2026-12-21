package agentctl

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
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Check names reported by Verify.
const (
	CheckBinary  = "agentctl.binary"
	CheckConfig  = "agentctl.config"
	CheckSudoers = "agentctl.sudoers"
)

const (
	configPerm     fs.FileMode = 0o600
	sudoersPerm    fs.FileMode = 0o440
	fullModeMask   fs.FileMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	maxCachedPlans int         = 32
	osLinux                    = "linux"
)

func trustedVisudoPaths() [3]string {
	return [3]string{"/usr/sbin/visudo", "/sbin/visudo", "/usr/bin/visudo"}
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

// Host abstracts filesystem, binary/directory trust verification, and visudo validation.
type Host interface {
	OS() string
	ConfigPath() string
	SudoersPath() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	VerifyTargetDir(ctx context.Context, dir string) error
	VerifyBinary(ctx context.Context, path string) (string, error)
	ValidateSudoers(ctx context.Context, data []byte) error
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

// OSHost is the default Host backed by the Linux filesystem and trusted visudo.
type OSHost struct {
	goos        string
	configPath  string
	sudoersPath string
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithOS overrides the reported operating system.
func WithOS(goos string) OSHostOption { return func(h *OSHost) { h.goos = goos } }

// WithConfigPath overrides /etc/agentctl/config.toml.
func WithConfigPath(p string) OSHostOption { return func(h *OSHost) { h.configPath = p } }

// WithSudoersPath overrides /etc/sudoers.d/agentctl.
func WithSudoersPath(p string) OSHostOption { return func(h *OSHost) { h.sudoersPath = p } }

// NewOSHost constructs an OSHost with Linux defaults.
func NewOSHost(opts ...OSHostOption) *OSHost {
	h := &OSHost{
		goos:        runtime.GOOS,
		configPath:  "/etc/agentctl/config.toml",
		sudoersPath: "/etc/sudoers.d/agentctl",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// OS returns the target operating system.
func (h *OSHost) OS() string { return h.goos }

// ConfigPath returns /etc/agentctl/config.toml (or overridden path).
func (h *OSHost) ConfigPath() string { return h.configPath }

// SudoersPath returns /etc/sudoers.d/agentctl (or overridden path).
func (h *OSHost) SudoersPath() string { return h.sudoersPath }

// Owner returns the fixed root owner (UID 0, GID 0) for root-owned
// /etc/agentctl/config.toml and /etc/sudoers.d/agentctl files.
func (h *OSHost) Owner(ctx context.Context) (contract.Owner, error) {
	if err := ctx.Err(); err != nil {
		return contract.Owner{}, fmt.Errorf("owner: %w", err)
	}
	return contract.Owner{UID: 0, GID: 0}, nil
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
	data, err := os.ReadFile(path) //nolint:gosec // owned agentctl path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// VerifyTrustedExecutable checks that path has no symlink components anywhere
// from '/' down (refusing any path whose EvalSymlinks differs from clean path),
// that every ancestor directory is root-owned and not group/world-writable,
// and that the executable itself is a regular root-owned non-writable file.
// If wantBase is non-empty, the basename must match wantBase.
func VerifyTrustedExecutable(path, wantBase string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: %s is not absolute", ErrUntrustedBinary, path)
	}
	clean := filepath.Clean(path)
	if err := checkRootAncestors(filepath.Dir(clean)); err != nil {
		return "", err
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("%w: lstat %s: %w", ErrUntrustedBinary, clean, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: %s must not be a symlink", ErrUntrustedBinary, clean)
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("%w: resolve %s: %w", ErrUntrustedBinary, clean, err)
	}
	if resolved != clean {
		return "", fmt.Errorf("%w: %s resolves through a symlink to %s", ErrUntrustedBinary, clean, resolved)
	}
	if wantBase != "" && filepath.Base(clean) != wantBase {
		return "", fmt.Errorf("%w: binary %s does not have basename %q", ErrUntrustedBinary, clean, wantBase)
	}
	if !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%w: %s is not an executable regular file", ErrUntrustedBinary, clean)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return "", fmt.Errorf("%w: %s is group or world writable", ErrUntrustedBinary, clean)
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok || sys.Uid != 0 {
		return "", fmt.Errorf("%w: %s is not owned by root", ErrUntrustedBinary, clean)
	}
	return clean, nil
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
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: directory %s must not be a symlink", ErrUntrustedBinary, dir)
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

// VerifyTargetDir verifies that dir and all its ancestors are root-owned,
// non-symlink, and not group/world-writable.
func (h *OSHost) VerifyTargetDir(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("verify target dir %s: %w", dir, err)
	}
	return checkRootAncestors(dir)
}

// VerifyBinary verifies that path is a direct (non-symlink) root-owned,
// non-writable agentctl executable with root-owned, non-writable ancestors.
func (h *OSHost) VerifyBinary(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("verify binary: %w", err)
	}
	return VerifyTrustedExecutable(path, binaryBaseName)
}

// ValidateSudoers validates data using trusted root-owned visudo -c -f against
// a 0440 temporary file inside a private 0700 temporary directory.
func (h *OSHost) ValidateSudoers(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("validate sudoers: %w", err)
	}
	var visudoBin string
	for _, cand := range trustedVisudoPaths() {
		if resolved, err := VerifyTrustedExecutable(cand, "visudo"); err == nil {
			visudoBin = resolved
			break
		}
	}
	if visudoBin == "" {
		return fmt.Errorf("%w: trusted root-owned visudo executable not found", ErrInvalidSudoers)
	}
	tmpDir, err := os.MkdirTemp("", "wskit-agentctl-sudoers-*")
	if err != nil {
		return fmt.Errorf("%w: create temp dir: %w", ErrInvalidSudoers, err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if err := os.Chmod(tmpDir, 0o700); err != nil { //nolint:gosec // private 0700 directory for visudo temp file
		return fmt.Errorf("%w: chmod temp dir: %w", ErrInvalidSudoers, err)
	}
	tmpName := filepath.Join(tmpDir, "agentctl")
	if err := os.WriteFile(tmpName, data, 0o600); err != nil {
		return fmt.Errorf("%w: write temp sudoers file: %w", ErrInvalidSudoers, err)
	}
	if err := os.Chmod(tmpName, sudoersPerm); err != nil {
		return fmt.Errorf("%w: chmod temp sudoers file: %w", ErrInvalidSudoers, err)
	}
	cmd := exec.CommandContext(ctx, visudoBin, "-c", "-f", tmpName) //nolint:gosec // trusted root-owned visudo
	cmd.Env = []string{
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"LC_ALL=C",
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: visudo rejected rule: %w (%s)", ErrInvalidSudoers, err, strings.TrimSpace(string(out)))
	}
	return nil
}

type planBundle struct {
	cfg           Config
	wantOwner     contract.Owner
	configPath    string
	configBefore  FileState
	configAfter   []byte
	sudoersPath   string
	sudoersBefore FileState
	sudoersAfter  []byte
	blockers      []string
	changes       []contract.Change
}

// Unit implements contract.Unit for contract.UnitAgentctl (EPC-019).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs an agentctl Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitAgentctl.
func (u *Unit) ID() contract.UnitID { return contract.UnitAgentctl }

// Describe returns static metadata and owned paths (/etc/agentctl/config.toml
// and /etc/sudoers.d/agentctl).
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitAccounts},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.host.ConfigPath(), u.host.SudoersPath()},
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Status reports whether /etc/sudoers.d/agentctl and /etc/agentctl/config.toml
// exist on the host.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	cfgSt, err := u.host.ReadFile(ctx, u.host.ConfigPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	sudSt, err := u.host.ReadFile(ctx, u.host.SudoersPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	applied := cfgSt.Exists && cfgSt.Regular && !cfgSt.Symlink &&
		sudSt.Exists && sudSt.Regular && !sudSt.Symlink
	return contract.Status{Unit: u.ID(), Applied: applied, Drift: []string{}}, nil
}

// Plan validates Linux OS, binary trust, config syntax, and sudoers AC-1
// invariants, then previews the config and sudoers file changes.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if u.host.OS() != osLinux {
		return contract.Plan{}, fmt.Errorf("plan %s: %w (host OS is %q)", u.ID(), ErrUnsupportedOS, u.host.OS())
	}
	cfg, nonDefaults, err := ParseConfig(in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}

	configPath := u.host.ConfigPath()
	sudoersPath := u.host.SudoersPath()
	blockers := []string{}
	for _, target := range []string{configPath, sudoersPath} {
		dir := filepath.Dir(target)
		dirSt, err := u.host.ReadFile(ctx, dir)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if !dirSt.Exists {
			blockers = append(blockers, dir+" directory does not exist")
		} else if dirSt.Symlink || !dirSt.IsDir {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrInvalidConfig, dir)
		} else if err := u.host.VerifyTargetDir(ctx, dir); err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
	}

	if _, err := u.host.VerifyBinary(ctx, cfg.BinaryPath); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	wantOwner, err := u.host.Owner(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: read owner: %w", u.ID(), err)
	}

	configBefore, err := u.host.ReadFile(ctx, configPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if configBefore.Exists && (configBefore.Symlink || !configBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, configPath)
	}

	sudoersBefore, err := u.host.ReadFile(ctx, sudoersPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if sudoersBefore.Exists && (sudoersBefore.Symlink || !sudoersBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, sudoersPath)
	}

	configAfter := RenderConfigRecord(cfg)
	sudoersAfter, err := RenderSudoers(cfg)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	changes := []contract.Change{
		fileChange(configPath, configBefore, configAfter, configPerm, wantOwner, contract.RiskLow),
		fileChange(sudoersPath, sudoersBefore, sudoersAfter, sudoersPerm, wantOwner, contract.RiskHigh),
	}
	b := planBundle{
		cfg:           cfg,
		wantOwner:     wantOwner,
		configPath:    configPath,
		configBefore:  configBefore,
		configAfter:   configAfter,
		sudoersPath:   sudoersPath,
		sudoersBefore: sudoersBefore,
		sudoersAfter:  sudoersAfter,
		blockers:      slices.Clone(blockers),
		changes:       slices.Clone(changes),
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
	if err := verifyPreApplyFile(ctx, u.host, b.sudoersPath, b.sudoersBefore); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if err := u.host.VerifyTargetDir(ctx, filepath.Dir(b.configPath)); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if err := u.host.VerifyTargetDir(ctx, filepath.Dir(b.sudoersPath)); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	if _, err := u.host.VerifyBinary(ctx, b.cfg.BinaryPath); err != nil {
		return fmt.Errorf("preconditions %s: %w", u.ID(), err)
	}
	return nil
}

// Apply re-verifies binary trust and validates the sudoers rule via visudo
// BEFORE mutating any file, then writes /etc/agentctl/config.toml (0600) and
// /etc/sudoers.d/agentctl (0440) atomically via tx.WriteFile.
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
	if err := verifyPreApplyFile(ctx, u.host, b.sudoersPath, b.sudoersBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := u.host.VerifyTargetDir(ctx, filepath.Dir(b.configPath)); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := u.host.VerifyTargetDir(ctx, filepath.Dir(b.sudoersPath)); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if _, err := u.host.VerifyBinary(ctx, b.cfg.BinaryPath); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := ValidateSudoersRule(b.sudoersAfter, b.cfg); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := u.host.ValidateSudoers(ctx, b.sudoersAfter); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	if needsFileWrite(b.configBefore, b.configAfter, configPerm, b.wantOwner) {
		if err := tx.WriteFile(ctx, b.configPath, b.configAfter, configPerm, b.wantOwner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.configPath, err)
		}
	}
	if needsFileWrite(b.sudoersBefore, b.sudoersAfter, sudoersPerm, b.wantOwner) {
		if err := tx.WriteFile(ctx, b.sudoersPath, b.sudoersAfter, sudoersPerm, b.wantOwner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.sudoersPath, err)
		}
	}
	return nil
}

// Verify checks binary trust, /etc/agentctl/config.toml (mode 0600, owner), and
// /etc/sudoers.d/agentctl (mode 0440, owner, AC-1 invariants, and visudo validation).
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var binIssues, cfgIssues, sudIssues []string
	if _, err := u.host.VerifyBinary(ctx, b.cfg.BinaryPath); err != nil {
		binIssues = append(binIssues, err.Error())
	}

	if st, err := u.host.ReadFile(ctx, b.configPath); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	} else {
		switch {
		case !st.Exists || st.Symlink || !st.Regular:
			cfgIssues = append(cfgIssues, b.configPath+" missing or not a regular file")
		case (st.Mode & fullModeMask) != configPerm:
			cfgIssues = append(cfgIssues, fmt.Sprintf("%s mode=%#o, want %#o", b.configPath, st.Mode&fullModeMask, configPerm))
		case st.HasOwner && st.Owner != b.wantOwner:
			cfgIssues = append(cfgIssues, fmt.Sprintf("%s owner=%d:%d, want %d:%d", b.configPath, st.Owner.UID, st.Owner.GID, b.wantOwner.UID, b.wantOwner.GID))
		case !bytes.Equal(st.Data, b.configAfter):
			cfgIssues = append(cfgIssues, b.configPath+" differs from plan")
		}
	}

	if st, err := u.host.ReadFile(ctx, b.sudoersPath); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	} else {
		switch {
		case !st.Exists || st.Symlink || !st.Regular:
			sudIssues = append(sudIssues, b.sudoersPath+" missing or not a regular file")
		case (st.Mode & fullModeMask) != sudoersPerm:
			sudIssues = append(sudIssues, fmt.Sprintf("%s mode=%#o, want %#o", b.sudoersPath, st.Mode&fullModeMask, sudoersPerm))
		case st.HasOwner && st.Owner != b.wantOwner:
			sudIssues = append(sudIssues, fmt.Sprintf("%s owner=%d:%d, want %d:%d", b.sudoersPath, st.Owner.UID, st.Owner.GID, b.wantOwner.UID, b.wantOwner.GID))
		case !bytes.Equal(st.Data, b.sudoersAfter):
			sudIssues = append(sudIssues, b.sudoersPath+" differs from plan")
		default:
			if err := ValidateSudoersRule(st.Data, b.cfg); err != nil {
				sudIssues = append(sudIssues, err.Error())
			}
			if err := u.host.ValidateSudoers(ctx, st.Data); err != nil {
				sudIssues = append(sudIssues, err.Error())
			}
		}
	}

	checks := []contract.CheckResult{
		{Name: CheckBinary, OK: len(binIssues) == 0, Detail: detailOrOK(binIssues)},
		{Name: CheckConfig, OK: len(cfgIssues) == 0, Detail: detailOrOK(cfgIssues)},
		{Name: CheckSudoers, OK: len(sudIssues) == 0, Detail: detailOrOK(sudIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(binIssues) > 0 || len(cfgIssues) > 0 || len(sudIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates all backups, drift, and any restored sudoers syntax
// BEFORE mutating anything, then drops/restores /etc/sudoers.d/agentctl first
// and /etc/agentctl/config.toml last (retry-safe across every undo boundary).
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
			if ch.Target == u.host.SudoersPath() {
				if err := u.host.ValidateSudoers(ctx, orig); err != nil {
					return fmt.Errorf("revert %s: validate backup sudoers: %w", u.ID(), err)
				}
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

	// Reverse order drops /etc/sudoers.d/agentctl FIRST before /etc/agentctl/config.toml.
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
			perm := configPerm
			if ch.Target == u.host.SudoersPath() {
				perm = sudoersPerm
			}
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

func needsFileWrite(before FileState, want []byte, wantMode fs.FileMode, wantOwner contract.Owner) bool {
	if !before.Exists || !bytes.Equal(before.Data, want) {
		return true
	}
	if (before.Mode & fullModeMask) != (wantMode & fullModeMask) {
		return true
	}
	return before.HasOwner && before.Owner != wantOwner
}

func fileChange(target string, before FileState, want []byte, wantMode fs.FileMode, wantOwner contract.Owner, risk contract.Risk) contract.Change {
	after := digestBytes(want)
	if !before.Exists {
		return contract.Change{Target: target, Action: contract.ActionCreate, After: after, Risk: risk}
	}
	beforeDigest := digestBytes(before.Data)
	if !needsFileWrite(before, want, wantMode, wantOwner) {
		return contract.Change{Target: target, Action: contract.ActionNone, Before: beforeDigest, After: after, Risk: risk}
	}
	return contract.Change{Target: target, Action: contract.ActionReplace, Before: beforeDigest, After: after, Risk: risk}
}

func verifyPreApplyFile(ctx context.Context, host Host, path string, planned FileState) error {
	cur, err := host.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink ||
		(cur.Mode&fullModeMask) != (planned.Mode&fullModeMask) ||
		cur.HasOwner != planned.HasOwner || cur.Owner != planned.Owner ||
		!bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

type planDigestPayload struct {
	WantOwner          contract.Owner    `json:"want_owner"`
	ConfigPath         string            `json:"config_path"`
	ConfigExists       bool              `json:"config_exists"`
	ConfigBeforeMode   fs.FileMode       `json:"config_before_mode"`
	ConfigBeforeOwner  contract.Owner    `json:"config_before_owner"`
	ConfigBefore       []byte            `json:"config_before"`
	ConfigAfter        []byte            `json:"config_after"`
	SudoersPath        string            `json:"sudoers_path"`
	SudoersExists      bool              `json:"sudoers_exists"`
	SudoersBeforeMode  fs.FileMode       `json:"sudoers_before_mode"`
	SudoersBeforeOwner contract.Owner    `json:"sudoers_before_owner"`
	SudoersBefore      []byte            `json:"sudoers_before"`
	SudoersAfter       []byte            `json:"sudoers_after"`
	Blockers           []string          `json:"blockers"`
	Changes            []contract.Change `json:"changes"`
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	payload := planDigestPayload{
		WantOwner:          b.wantOwner,
		ConfigPath:         b.configPath,
		ConfigExists:       b.configBefore.Exists,
		ConfigBeforeMode:   b.configBefore.Mode & fullModeMask,
		ConfigBeforeOwner:  b.configBefore.Owner,
		ConfigBefore:       b.configBefore.Data,
		ConfigAfter:        b.configAfter,
		SudoersPath:        b.sudoersPath,
		SudoersExists:      b.sudoersBefore.Exists,
		SudoersBeforeMode:  b.sudoersBefore.Mode & fullModeMask,
		SudoersBeforeOwner: b.sudoersBefore.Owner,
		SudoersBefore:      b.sudoersBefore.Data,
		SudoersAfter:       b.sudoersAfter,
		Blockers:           b.blockers,
		Changes:            b.changes,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	hexSum := hex.EncodeToString(sum[:])
	return contract.PlanID("agentctl-" + hexSum[:16]), contract.Digest(hexSum)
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
