package runtimes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Check names reported by Verify.
const (
	CheckMiseConfig   = "runtimes.mise_config"
	CheckMiseLockfile = "runtimes.mise_lockfile"
	CheckPinVersions  = "runtimes.installed_pins"
)

const (
	filePerm              fs.FileMode = 0o600
	dirPerm               fs.FileMode = 0o700
	installTimeout                    = 5 * time.Minute
	maxCachedPlans                    = 32
	envKeyHome                        = "HOME"
	envKeyPath                        = "PATH"
	driftMissingSuffix                = " missing"
	driftNonRegularSuffix             = " is not a regular file"
	driftVerifiedSuffix               = " differs from verified state"
	driftManagedSuffix                = " differs from managed content"
)

// FileState summarises a target file inspected without following symlinks.
type FileState struct {
	Exists  bool
	Regular bool
	Symlink bool
	Mode    fs.FileMode
	Data    []byte
}

// Host abstracts filesystem, mise binary discovery, pin availability checks,
// and installed runtime probes so tests run without network or host mutation.
type Host interface {
	OS() string
	HomeDir() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	EnsureDir(ctx context.Context, path string, perm fs.FileMode) error
	MiseBinary(ctx context.Context) (string, error)
	VerifyPinAvailability(ctx context.Context, pin RuntimePin) error
	InstalledVersion(ctx context.Context, name string) (string, error)
}

// BackupReader is the optional backup-lookup capability supplied by a revert Tx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// PinChecker verifies that a runtime's configured upstream source still serves
// the exact pinned version and checksum.
type PinChecker func(ctx context.Context, pin RuntimePin) error

// VersionProbe reports the currently installed version of a named runtime.
type VersionProbe func(ctx context.Context, name string) (string, error)

// OSHost is the default Host backed by the local filesystem and optional
// mise binary / pin checker / version probe hooks.
type OSHost struct {
	osName       string
	homeDir      string
	miseOverride string
	pinChecker   PinChecker
	versionProbe VersionProbe
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithMiseBinary pins the mise binary path used by OSHost.
func WithMiseBinary(path string) OSHostOption {
	return func(h *OSHost) { h.miseOverride = path }
}

// WithPinChecker supplies the pin-availability check function.
func WithPinChecker(fn PinChecker) OSHostOption {
	return func(h *OSHost) { h.pinChecker = fn }
}

// WithVersionProbe supplies the installed-version probe function.
func WithVersionProbe(fn VersionProbe) OSHostOption {
	return func(h *OSHost) { h.versionProbe = fn }
}

// NewOSHost constructs an OSHost for osName ("linux" or "macos") and homeDir.
func NewOSHost(osName, homeDir string, opts ...OSHostOption) *OSHost {
	h := &OSHost{osName: osName, homeDir: homeDir}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// OS returns the host operating system name.
func (h *OSHost) OS() string { return h.osName }

// HomeDir returns the target account's home directory.
func (h *OSHost) HomeDir() string { return h.homeDir }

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
	data, err := os.ReadFile(path) //nolint:gosec // path is an owned config path under HomeDir
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// EnsureDir creates dir (and any missing parents under HomeDir) after
// verifying that no existing ancestor component is a symlink.
func (h *OSHost) EnsureDir(ctx context.Context, dir string, perm fs.FileMode) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ensure dir %s: %w", dir, err)
	}
	clean := filepath.Clean(dir)
	cur := clean
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("%w: %s is a symlink or not a directory", ErrInvalidConfig, cur)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("lstat %s: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if err := os.MkdirAll(clean, perm); err != nil {
		return fmt.Errorf("mkdir %s: %w", clean, err)
	}
	return nil
}

// MiseBinary locates the mise executable.
func (h *OSHost) MiseBinary(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("locate mise: %w", err)
	}
	if h.miseOverride != "" {
		if info, err := os.Stat(h.miseOverride); err == nil && !info.IsDir() {
			return h.miseOverride, nil
		}
		return "", nil
	}
	local := filepath.Join(h.homeDir, ".local", "bin", "mise")
	if info, err := os.Stat(local); err == nil && !info.IsDir() {
		return local, nil
	}
	if found, err := exec.LookPath("mise"); err == nil {
		return found, nil
	}
	return "", nil
}

// VerifyPinAvailability verifies that pin is available at its pinned version
// and digest. When no PinChecker is configured, it fails closed with ErrPinUnavailable.
func (h *OSHost) VerifyPinAvailability(ctx context.Context, pin RuntimePin) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("verify pin %s: %w", pin.Name, err)
	}
	if h.pinChecker == nil {
		return fmt.Errorf("%w: no pin availability checker configured for %s@%s", ErrPinUnavailable, pin.Name, pin.Version)
	}
	return h.pinChecker(ctx, pin)
}

// InstalledVersion returns the currently installed version of name.
func (h *OSHost) InstalledVersion(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("probe installed %s: %w", name, err)
	}
	if h.versionProbe != nil {
		return h.versionProbe(ctx, name)
	}
	return "", nil
}

type planBundle struct {
	pins         PinSet
	miseBin      string
	configPath   string
	lockfilePath string
	configData   []byte
	lockfileData []byte
	configBefore FileState
	lockBefore   FileState
	needsInstall bool
}

// Unit implements contract.Unit for contract.UnitRuntimes (EPC-013).
type Unit struct {
	host           Host
	mu             sync.Mutex
	plans          map[contract.PlanID]planBundle
	order          []contract.PlanID
	hasVerified    bool
	verifiedConfig []byte
	verifiedLock   []byte
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a runtimes Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitRuntimes.
func (u *Unit) ID() contract.UnitID { return contract.UnitRuntimes }

// Describe returns static metadata and owned paths for the runtimes unit.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{contract.UnitShell},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{u.configPath(), u.lockfilePath()},
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{envKeyHome, envKeyPath},
	}, nil
}

// Status reports whether the pinned mise config and lockfile match managed
// state on the host.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	return u.StatusWithReceipt(ctx, nil)
}

// StatusWithReceipt compares live mise config and lockfile bytes against the
// last verified receipt (or in-process verified state) when present, and
// against managed content when both files already exist without a verified
// receipt.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	cfgPath := u.configPath()
	lockPath := u.lockfilePath()
	cfgState, err := u.host.ReadFile(ctx, cfgPath)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	lockState, err := u.host.ReadFile(ctx, lockPath)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}

	verifiedCfg, hasVerifiedCfg, verifiedCfgRemoved := receiptTargetDigest(last, u.ID(), cfgPath)
	verifiedLock, hasVerifiedLock, verifiedLockRemoved := receiptTargetDigest(last, u.ID(), lockPath)
	if !hasVerifiedCfg && !hasVerifiedLock {
		if cfgSum, lockSum, ok := u.verifiedDigests(); ok {
			verifiedCfg, hasVerifiedCfg = cfgSum, true
			verifiedLock, hasVerifiedLock = lockSum, true
		}
	}

	drift := []string{}
	if hasVerifiedCfg || hasVerifiedLock {
		if hasVerifiedCfg {
			drift = appendVerifiedFileDrift(drift, cfgPath, cfgState, verifiedCfg, verifiedCfgRemoved)
		}
		if hasVerifiedLock {
			drift = appendVerifiedFileDrift(drift, lockPath, lockState, verifiedLock, verifiedLockRemoved)
		}
		applied := cfgState.Exists && lockState.Exists && len(drift) == 0 && !verifiedCfgRemoved && !verifiedLockRemoved
		return contract.Status{
			Unit:        u.ID(),
			Applied:     applied,
			Drift:       drift,
			LastReceipt: last,
		}, nil
	}

	if !cfgState.Exists && !lockState.Exists {
		return contract.Status{
			Unit:    u.ID(),
			Applied: false,
			Drift:   drift,
		}, nil
	}
	if cfgState.Exists != lockState.Exists {
		if !cfgState.Exists {
			drift = append(drift, cfgPath+driftMissingSuffix)
		} else if cfgState.Symlink || !cfgState.Regular {
			drift = append(drift, cfgPath+driftNonRegularSuffix)
		}
		if !lockState.Exists {
			drift = append(drift, lockPath+driftMissingSuffix)
		} else if lockState.Symlink || !lockState.Regular {
			drift = append(drift, lockPath+driftNonRegularSuffix)
		}
		return contract.Status{
			Unit:    u.ID(),
			Applied: false,
			Drift:   drift,
		}, nil
	}

	wantCfg, wantLock, err := u.managedContent()
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if cfgState.Symlink || !cfgState.Regular {
		drift = append(drift, cfgPath+driftNonRegularSuffix)
	} else if !bytes.Equal(cfgState.Data, wantCfg) {
		drift = append(drift, cfgPath+driftManagedSuffix)
	}
	if lockState.Symlink || !lockState.Regular {
		drift = append(drift, lockPath+driftNonRegularSuffix)
	} else if !bytes.Equal(lockState.Data, wantLock) {
		drift = append(drift, lockPath+driftManagedSuffix)
	}
	return contract.Status{
		Unit:    u.ID(),
		Applied: len(drift) == 0,
		Drift:   drift,
	}, nil
}

func receiptTargetDigest(r *contract.Receipt, unit contract.UnitID, target string) (sum contract.Digest, found, removed bool) {
	if r == nil || r.Outcome != contract.OutcomeVerified || r.Unit != unit {
		return "", false, false
	}
	for _, ch := range r.Changes {
		if ch.Target != target {
			continue
		}
		if ch.Action == contract.ActionRemove {
			return "", true, true
		}
		if ch.After != "" {
			return ch.After, true, false
		}
	}
	return "", false, false
}

func appendVerifiedFileDrift(drift []string, path string, st FileState, want contract.Digest, removed bool) []string {
	if removed {
		if st.Exists {
			return append(drift, path+driftVerifiedSuffix)
		}
		return drift
	}
	switch {
	case !st.Exists:
		return append(drift, path+driftMissingSuffix)
	case st.Symlink || !st.Regular:
		return append(drift, path+driftNonRegularSuffix)
	case digestBytes(st.Data) != want:
		return append(drift, path+driftVerifiedSuffix)
	default:
		return drift
	}
}

// Plan validates every runtime pin, checks mise availability and upstream pin
// availability (failing closed if a source drops a pin), and computes the plan.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	ps, _, err := ParsePinSet(in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	configData, err := RenderMiseConfig(ps)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	lockfileData, err := RenderMiseLockfile(ps)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	// AC-1: Fail closed if any upstream source no longer serves the exact pin.
	for _, pin := range sortedPins(ps.Pins) {
		if err := u.host.VerifyPinAvailability(ctx, pin); err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: pin %s@%s: %w", u.ID(), pin.Name, pin.Version, err)
		}
	}

	miseBin, err := u.host.MiseBinary(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	blockers := []string{}
	if miseBin == "" {
		blockers = append(blockers, "mise binary not found in ~/.local/bin/mise or PATH")
	}

	cfgPath := u.configPath()
	lockPath := u.lockfilePath()
	miseDir := filepath.Dir(cfgPath)
	miseDirState, err := u.host.ReadFile(ctx, miseDir)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if !miseDirState.Exists {
		blockers = append(blockers, miseDir+" directory does not exist (create with mode 0700 before apply)")
	} else if miseDirState.Symlink || miseDirState.Regular {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a directory", u.ID(), ErrInvalidConfig, miseDir)
	}
	cfgState, err := u.host.ReadFile(ctx, cfgPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if cfgState.Exists && (cfgState.Symlink || !cfgState.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, cfgPath)
	}
	lockState, err := u.host.ReadFile(ctx, lockPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if lockState.Exists && (lockState.Symlink || !lockState.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, lockPath)
	}

	needsInstall := false
	for _, pin := range sortedPins(ps.Pins) {
		got, err := u.host.InstalledVersion(ctx, pin.Name)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: probe %s: %w", u.ID(), pin.Name, err)
		}
		if got != pin.Version {
			needsInstall = true
		}
	}

	changes := []contract.Change{
		fileChange(cfgPath, cfgState, configData),
		fileChange(lockPath, lockState, lockfileData),
	}
	if changes[0].Action != contract.ActionNone || changes[1].Action != contract.ActionNone {
		needsInstall = true
	}
	installAction := contract.ActionNone
	if needsInstall {
		installAction = contract.ActionSet
	}
	changes = append(changes, contract.Change{
		Target: "mise:install",
		Action: installAction,
		After:  digestBytes(lockfileData),
		Risk:   contract.RiskMedium,
	})

	b := planBundle{
		pins:         ps,
		miseBin:      miseBin,
		configPath:   cfgPath,
		lockfilePath: lockPath,
		configData:   configData,
		lockfileData: lockfileData,
		configBefore: cfgState,
		lockBefore:   lockState,
		needsInstall: needsInstall,
	}
	planID, planDigest := computePlanID(b)
	u.cachePlan(planID, b)

	return contract.Plan{
		ID:          planID,
		Unit:        u.ID(),
		Digest:      planDigest,
		Changes:     changes,
		NonDefaults: []contract.ConfigKey{},
		BlockedBy:   blockers,
		CannotUndo:  []string{},
	}, nil
}

// Apply re-verifies pre-apply drift and upstream pin availability, writes
// ~/.config/mise/config.toml and ~/.config/mise/mise.lock through tx, and runs
// locked `mise install --locked` when needed.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if b.miseBin == "" {
		return fmt.Errorf("apply %s: %w", u.ID(), ErrMiseMissing)
	}

	// Re-check file drift before mutating anything.
	if err := verifyPreApplyState(ctx, u.host, b.configPath, b.configBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := verifyPreApplyState(ctx, u.host, b.lockfilePath, b.lockBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	// AC-1: Re-verify every pin against its source right before mutating.
	for _, pin := range sortedPins(b.pins.Pins) {
		if err := u.host.VerifyPinAvailability(ctx, pin); err != nil {
			return fmt.Errorf("apply %s: pin %s@%s: %w", u.ID(), pin.Name, pin.Version, err)
		}
	}

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}

	// Ensure ~/.config/mise exists on fresh homes before engine.Tx.WriteFile.
	if err := u.host.EnsureDir(ctx, filepath.Dir(b.configPath), dirPerm); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	cfgPerm := filePerm
	if b.configBefore.Exists && b.configBefore.Mode != 0 {
		cfgPerm = b.configBefore.Mode
	}
	if !b.configBefore.Exists || !bytes.Equal(b.configBefore.Data, b.configData) {
		if err := tx.WriteFile(ctx, b.configPath, b.configData, cfgPerm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.configPath, err)
		}
	}

	lockPerm := filePerm
	if b.lockBefore.Exists && b.lockBefore.Mode != 0 {
		lockPerm = b.lockBefore.Mode
	}
	if !b.lockBefore.Exists || !bytes.Equal(b.lockBefore.Data, b.lockfileData) {
		if err := tx.WriteFile(ctx, b.lockfilePath, b.lockfileData, lockPerm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.lockfilePath, err)
		}
	}

	if b.needsInstall {
		res, err := tx.Run(ctx, contract.Command{
			Argv:               []string{b.miseBin, "install", "--locked"},
			EnvKeys:            []string{envKeyHome, envKeyPath},
			Dir:                filepath.Dir(b.configPath),
			Timeout:            installTimeout,
			PackageTransaction: true,
		})
		if err != nil {
			return fmt.Errorf("apply %s: mise install: %w", u.ID(), err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("apply %s: %w: mise install --locked exited %d", u.ID(), ErrInstallFailed, res.ExitCode)
		}
	}
	return nil
}

// Verify checks config.toml, mise.lock, and every pinned runtime version.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var cfgIssues, lockIssues, verIssues []string
	cfgState, err := u.host.ReadFile(ctx, b.configPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !cfgState.Exists || cfgState.Symlink || !cfgState.Regular || !bytes.Equal(cfgState.Data, b.configData) {
		cfgIssues = append(cfgIssues, b.configPath+" missing or differs from pinned config")
	}

	lockState, err := u.host.ReadFile(ctx, b.lockfilePath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !lockState.Exists || lockState.Symlink || !lockState.Regular || !bytes.Equal(lockState.Data, b.lockfileData) {
		lockIssues = append(lockIssues, b.lockfilePath+" missing or differs from pinned lockfile")
	}

	for _, pin := range sortedPins(b.pins.Pins) {
		got, err := u.host.InstalledVersion(ctx, pin.Name)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: probe %s: %w", u.ID(), pin.Name, err)
		}
		if got != pin.Version {
			verIssues = append(verIssues, fmt.Sprintf("%s=%q (want %q)", pin.Name, got, pin.Version))
		}
	}

	checks := []contract.CheckResult{
		{Name: CheckMiseConfig, OK: len(cfgIssues) == 0, Detail: detailOrOK(cfgIssues)},
		{Name: CheckMiseLockfile, OK: len(lockIssues) == 0, Detail: detailOrOK(lockIssues)},
		{Name: CheckPinVersions, OK: len(verIssues) == 0, Detail: detailOrOK(verIssues)},
	}
	outcome := contract.OutcomeVerified
	if len(cfgIssues) > 0 || len(lockIssues) > 0 || len(verIssues) > 0 {
		outcome = contract.OutcomeFailed
	} else {
		u.setVerified(b.configData, b.lockfileData)
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates post-apply drift and all required backups BEFORE
// mutating any file, then restores config.toml and mise.lock byte-for-byte.
// It is retry-safe and idempotent if interrupted mid-revert.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	reader, _ := tx.(BackupReader)
	preloaded := make(map[contract.BackupRef][]byte, len(r.Changes))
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
			if cur, err := u.host.ReadFile(ctx, ch.Target); err == nil && cur.Exists && cur.Regular && cur.Mode != 0 {
				perm = cur.Mode
			}
			if err := tx.WriteFile(ctx, ch.Target, preloaded[ch.Backup], perm, owner); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}
	u.clearVerified()
	return nil
}

func (u *Unit) configPath() string   { return filepath.Join(u.host.HomeDir(), MiseConfigRelPath) }
func (u *Unit) lockfilePath() string { return filepath.Join(u.host.HomeDir(), MiseLockfileRelPath) }

func (u *Unit) setVerified(cfg, lock []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.hasVerified = true
	u.verifiedConfig = bytes.Clone(cfg)
	u.verifiedLock = bytes.Clone(lock)
}

func (u *Unit) clearVerified() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.hasVerified = false
	u.verifiedConfig = nil
	u.verifiedLock = nil
}

func (u *Unit) verifiedDigests() (cfg, lock contract.Digest, ok bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.hasVerified {
		return "", "", false
	}
	return digestBytes(u.verifiedConfig), digestBytes(u.verifiedLock), true
}

func (u *Unit) managedContent() (cfg, lock []byte, err error) {
	u.mu.Lock()
	if len(u.order) > 0 {
		b := u.plans[u.order[len(u.order)-1]]
		cfg = bytes.Clone(b.configData)
		lock = bytes.Clone(b.lockfileData)
		u.mu.Unlock()
		return cfg, lock, nil
	}
	u.mu.Unlock()
	ps := DefaultPinSet()
	cfg, err = RenderMiseConfig(ps)
	if err != nil {
		return nil, nil, err
	}
	lock, err = RenderMiseLockfile(ps)
	if err != nil {
		return nil, nil, err
	}
	return cfg, lock, nil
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
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink || !bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	h := sha256.New()
	_, _ = h.Write([]byte(b.configPath + "\x00" + b.lockfilePath + "\x00" + b.miseBin + "\x00"))
	_, _ = h.Write(b.configData)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(b.lockfileData)
	_, _ = h.Write([]byte{0})
	if b.configBefore.Exists {
		_, _ = h.Write([]byte("cfg=1:"))
	} else {
		_, _ = h.Write([]byte("cfg=0:"))
	}
	_, _ = h.Write(b.configBefore.Data)
	_, _ = h.Write([]byte{0})
	if b.lockBefore.Exists {
		_, _ = h.Write([]byte("lock=1:"))
	} else {
		_, _ = h.Write([]byte("lock=0:"))
	}
	_, _ = h.Write(b.lockBefore.Data)
	_, _ = h.Write([]byte{0})
	if b.needsInstall {
		_, _ = h.Write([]byte("install=1"))
	} else {
		_, _ = h.Write([]byte("install=0"))
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return contract.PlanID("runtimes-" + sum[:16]), contract.Digest(sum)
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
