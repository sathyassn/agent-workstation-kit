package packages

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
	CheckPinManifest = "packages.pin_manifest"
	CheckAPTPins     = "packages.apt_pins"
	CheckInstalled   = "packages.installed_pins"
	CheckS5Masks     = "packages.s5_service_masks"
)

const (
	filePerm        fs.FileMode = 0o644
	installTimeout              = 10 * time.Minute
	maxCachedPlans              = 32
	envKeyPath                  = "PATH"
	envKeyDebian                = "DEBIAN_FRONTEND"
	devNullTarget               = "/dev/null"
	pmSubcmdInstall             = "install"
)

// FileState summarises a target file inspected without following symlinks.
type FileState struct {
	Exists  bool
	Regular bool
	Symlink bool
	Mode    fs.FileMode
	Data    []byte
}

// Host abstracts filesystem, package-manager binary lookup, upstream pin
// checks, installed-version probes, and Linux systemd mask operations.
type Host interface {
	OS() string
	StateDir() string
	APTPrefsDir() string
	SystemdDir() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	PackageManagerBinary(ctx context.Context) (string, error)
	VerifyPinAvailability(ctx context.Context, pkg PackageSpec) error
	InstalledVersion(ctx context.Context, pkg PackageSpec) (string, error)
	IsServiceMasked(ctx context.Context, unitName string) (bool, error)
	MaskService(ctx context.Context, unitName string) error
}

// BackupReader is the optional backup-lookup capability supplied by a revert Tx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// PinChecker checks whether the upstream package source still serves pkg at
// its exact pinned version.
type PinChecker func(ctx context.Context, pkg PackageSpec) error

// VersionProbe reports the currently installed version of pkg.
type VersionProbe func(ctx context.Context, pkg PackageSpec) (string, error)

// ServiceMasker controls and inspects Linux systemd service/socket mask and
// effective active state. IsMasked must return true ONLY when the unit is
// effectively masked AND inactive (not running or listening).
type ServiceMasker interface {
	IsMasked(ctx context.Context, unitName string) (bool, error)
	Mask(ctx context.Context, unitName string) error
}

// OSHost is the default Host backed by the local filesystem and optional
// package-manager / pin-checker / version-probe / service-masker hooks.
type OSHost struct {
	osName            string
	stateDir          string
	aptPrefsDir       string
	systemdDir        string
	pmOverride        string
	systemctlOverride string
	pinChecker        PinChecker
	verProbe          VersionProbe
	masker            ServiceMasker
}

// OSHostOption customises an OSHost.
type OSHostOption func(*OSHost)

// WithStateDir overrides the guard manifest directory.
func WithStateDir(dir string) OSHostOption { return func(h *OSHost) { h.stateDir = dir } }

// WithAPTPrefsDir overrides the APT preferences directory (Linux).
func WithAPTPrefsDir(dir string) OSHostOption { return func(h *OSHost) { h.aptPrefsDir = dir } }

// WithSystemdDir overrides the systemd unit directory (Linux).
func WithSystemdDir(dir string) OSHostOption { return func(h *OSHost) { h.systemdDir = dir } }

// WithPackageManagerBinary overrides the apt-get or brew binary path.
func WithPackageManagerBinary(path string) OSHostOption {
	return func(h *OSHost) { h.pmOverride = path }
}

// WithSystemctlBinary enables and overrides the systemctl probe binary used by
// IsServiceMasked to positively confirm masked + inactive unit state.
func WithSystemctlBinary(path string) OSHostOption {
	return func(h *OSHost) { h.systemctlOverride = path }
}

// WithPinChecker supplies the upstream pin-availability check function.
func WithPinChecker(fn PinChecker) OSHostOption { return func(h *OSHost) { h.pinChecker = fn } }

// WithVersionProbe supplies the installed-version probe function.
func WithVersionProbe(fn VersionProbe) OSHostOption { return func(h *OSHost) { h.verProbe = fn } }

// WithServiceMasker overrides Linux systemd service masking/inspection.
func WithServiceMasker(m ServiceMasker) OSHostOption { return func(h *OSHost) { h.masker = m } }

// NewOSHost constructs an OSHost for osName ("linux" or "macos").
func NewOSHost(osName string, opts ...OSHostOption) *OSHost {
	h := &OSHost{
		osName:      osName,
		stateDir:    DefaultStateDir,
		aptPrefsDir: DefaultAPTPrefsDir,
		systemdDir:  DefaultSystemdDir,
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

// StateDir returns the directory holding the guard manifest.
func (h *OSHost) StateDir() string { return h.stateDir }

// APTPrefsDir returns the APT preferences directory.
func (h *OSHost) APTPrefsDir() string { return h.aptPrefsDir }

// SystemdDir returns the systemd unit directory.
func (h *OSHost) SystemdDir() string { return h.systemdDir }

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
	data, err := os.ReadFile(path) //nolint:gosec // owned config/manifest path
	if err != nil {
		return FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	st.Data = data
	return st, nil
}

// PackageManagerBinary locates apt-get (Linux) or brew (macOS).
func (h *OSHost) PackageManagerBinary(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("locate package manager: %w", err)
	}
	if h.pmOverride != "" {
		if info, err := os.Stat(h.pmOverride); err == nil && !info.IsDir() {
			return h.pmOverride, nil
		}
		return "", nil
	}
	binName := "apt-get"
	if h.osName == OSMacOS {
		binName = "brew"
	}
	if found, err := exec.LookPath(binName); err == nil {
		return found, nil
	}
	return "", nil
}

// VerifyPinAvailability fails closed unless a PinChecker confirms pkg is served.
func (h *OSHost) VerifyPinAvailability(ctx context.Context, pkg PackageSpec) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("verify pin %s: %w", pkg.Name, err)
	}
	if h.pinChecker == nil {
		return fmt.Errorf("%w: no pin availability checker configured for %s=%s", ErrPinUnavailable, pkg.Name, pkg.Version)
	}
	return h.pinChecker(ctx, pkg)
}

// InstalledVersion probes the currently installed version of pkg.
func (h *OSHost) InstalledVersion(ctx context.Context, pkg PackageSpec) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("probe installed %s: %w", pkg.Name, err)
	}
	if h.verProbe != nil {
		return h.verProbe(ctx, pkg)
	}
	return "", nil
}

// IsServiceMasked reports whether systemd unitName is effectively masked and
// inactive. When no ServiceMasker is injected, it verifies both the /dev/null
// symlink and (when systemctl is present on Linux) that the unit is masked and
// not active/listening.
func (h *OSHost) IsServiceMasked(ctx context.Context, unitName string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("check mask %s: %w", unitName, err)
	}
	if h.masker != nil {
		masked, err := h.masker.IsMasked(ctx, unitName)
		if err != nil {
			return false, fmt.Errorf("check mask %s: %w", unitName, err)
		}
		return masked, nil
	}
	linkPath := filepath.Join(h.systemdDir, unitName)
	target, err := os.Readlink(linkPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("readlink %s: %w", linkPath, err)
	}
	if target != devNullTarget {
		return false, nil
	}
	// On a real systemd host (DefaultSystemdDir) or when WithSystemctlBinary
	// is set, positively confirm BOTH masked enablement AND inactive/dead
	// runtime state; never treat enabled, failed, or unknown output as safe.
	if h.systemdDir == DefaultSystemdDir || h.systemctlOverride != "" {
		systemctl := h.systemctlOverride
		if systemctl == "" {
			found, lookErr := exec.LookPath("systemctl")
			if lookErr != nil {
				return false, fmt.Errorf("%w: systemctl not found to verify %s", ErrMaskFailed, unitName)
			}
			systemctl = found
		}
		enabledOut, enabledErr := exec.CommandContext(ctx, systemctl, "is-enabled", unitName).CombinedOutput() //nolint:gosec // constant unit query
		enabledState := strings.TrimSpace(string(enabledOut))
		if enabledState != "masked" && enabledState != "masked-runtime" {
			if enabledErr != nil && enabledState == "" {
				return false, fmt.Errorf("%w: systemctl is-enabled %s failed: %w", ErrMaskFailed, unitName, enabledErr)
			}
			return false, nil
		}
		activeOut, activeErr := exec.CommandContext(ctx, systemctl, "is-active", unitName).CombinedOutput() //nolint:gosec // constant unit query
		activeState := strings.TrimSpace(string(activeOut))
		if activeState != "inactive" && activeState != "dead" {
			if activeErr != nil && activeState == "" {
				return false, fmt.Errorf("%w: systemctl is-active %s failed: %w", ErrMaskFailed, unitName, activeErr)
			}
			return false, nil
		}
		// systemctl is-active exits 3 for an existing inactive/dead unit;
		// exit 4 means unit not found (or other unexpected exit status).
		var exitErr *exec.ExitError
		if !errors.As(activeErr, &exitErr) || exitErr.ExitCode() != 3 {
			return false, nil
		}
	}
	return true, nil
}

// MaskService masks unitName by linking <systemdDir>/<unitName> -> /dev/null.
func (h *OSHost) MaskService(ctx context.Context, unitName string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mask %s: %w", unitName, err)
	}
	if h.masker != nil {
		if err := h.masker.Mask(ctx, unitName); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrMaskFailed, unitName, err)
		}
		return nil
	}
	linkPath := filepath.Join(h.systemdDir, unitName)
	if target, err := os.Readlink(linkPath); err == nil && target == devNullTarget {
		return nil
	}
	if err := os.Symlink(devNullTarget, linkPath); err != nil {
		return fmt.Errorf("%w: symlink %s -> %s: %w", ErrMaskFailed, linkPath, devNullTarget, err)
	}
	return nil
}

type planBundle struct {
	osName         string
	pkgs           []PackageSpec
	s5Masked       []string
	maskedBefore   map[string]bool
	pmBin          string
	manifestPath   string
	manifestData   []byte
	manifestBefore FileState
	aptPinsPath    string
	aptPinsData    []byte
	aptPinsBefore  FileState
	needsInstall   bool
}

// Unit implements contract.Unit for contract.UnitPackages (EPC-013).
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a packages Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitPackages.
func (u *Unit) ID() contract.UnitID { return contract.UnitPackages }

// Describe returns static metadata and owned paths for the packages unit.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	deps := []contract.UnitID{contract.UnitBaseline}
	owned := []string{u.manifestPath()}
	env := []string{envKeyPath}
	if u.host.OS() == OSLinux {
		owned = append(owned, u.aptPinsPath())
		env = append(env, envKeyDebian)
	} else {
		deps = []contract.UnitID{contract.UnitPackagesUser}
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      deps,
		Capabilities:   []contract.Capability{},
		OwnedPaths:     owned,
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    env,
	}, nil
}

// Status reports whether the guard manifest (and APT pin file on Linux) exist.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	mState, err := u.host.ReadFile(ctx, u.manifestPath())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	applied := mState.Exists
	drift := []string{}
	if u.host.OS() == OSLinux {
		pState, err := u.host.ReadFile(ctx, u.aptPinsPath())
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		if mState.Exists != pState.Exists {
			if !mState.Exists {
				drift = append(drift, u.manifestPath()+" missing")
			}
			if !pState.Exists {
				drift = append(drift, u.aptPinsPath()+" missing")
			}
		}
		applied = mState.Exists && pState.Exists
	}
	return contract.Status{Unit: u.ID(), Applied: applied, Drift: drift}, nil
}

// Plan validates every package pin, checks upstream pin availability (AC-1),
// identifies Linux S5-guarded services (AC-2), and builds the plan.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	osName := u.host.OS()
	pkgs, err := ParsePackageSpecs(osName, in.Config)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	// AC-1: Fail closed if any upstream source no longer serves the exact pin.
	for _, pkg := range sortedSpecs(pkgs) {
		if err := u.host.VerifyPinAvailability(ctx, pkg); err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: pin %s=%s: %w", u.ID(), pkg.Name, pkg.Version, err)
		}
	}

	pmBin, err := u.host.PackageManagerBinary(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	blockers := []string{}
	if osName == OSMacOS {
		blockers = append(blockers, ErrUnsupportedMacOSRootBrew.Error())
	} else if pmBin == "" {
		blockers = append(blockers, "package manager binary not found")
	}

	s5Masked := S5GuardedServices(osName, pkgs)
	manifestData, err := RenderGuardManifest(osName, pkgs, s5Masked)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	manifestPath := u.manifestPath()
	manifestBefore, err := u.host.ReadFile(ctx, manifestPath)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if manifestBefore.Exists && (manifestBefore.Symlink || !manifestBefore.Regular) {
		return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, manifestPath)
	}

	changes := []contract.Change{fileChange(manifestPath, manifestBefore, manifestData)}
	cannotUndo := []string{}

	var aptPinsPath string
	var aptPinsData []byte
	var aptPinsBefore FileState
	if osName == OSLinux {
		aptPinsPath = u.aptPinsPath()
		aptPinsData, err = RenderAPTPinFile(pkgs)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		aptPinsBefore, err = u.host.ReadFile(ctx, aptPinsPath)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if aptPinsBefore.Exists && (aptPinsBefore.Symlink || !aptPinsBefore.Regular) {
			return contract.Plan{}, fmt.Errorf("plan %s: %w: %s is not a regular file", u.ID(), ErrInvalidConfig, aptPinsPath)
		}
		changes = append(changes, fileChange(aptPinsPath, aptPinsBefore, aptPinsData))

		maskedBefore := make(map[string]bool, len(s5Masked))
		for _, unitName := range s5Masked {
			masked, err := u.host.IsServiceMasked(ctx, unitName)
			if err != nil {
				return contract.Plan{}, fmt.Errorf("plan %s: check mask %s: %w", u.ID(), unitName, err)
			}
			maskedBefore[unitName] = masked
			maskAction := contract.ActionNone
			if !masked {
				maskAction = contract.ActionSet
			}
			changes = append(changes, contract.Change{
				Target: "systemd:mask:" + unitName,
				Action: maskAction,
				Risk:   contract.RiskMedium,
			})
		}
		if len(s5Masked) > 0 {
			cannotUndo = append(cannotUndo, "Linux S5 service masks ("+strings.Join(s5Masked, ", ")+") stay masked after file revert until released in S5")
		}

		// Save maskedBefore on planBundle below.
		b := planBundle{
			osName:         osName,
			pkgs:           pkgs,
			s5Masked:       s5Masked,
			maskedBefore:   maskedBefore,
			pmBin:          pmBin,
			manifestPath:   manifestPath,
			manifestData:   manifestData,
			manifestBefore: manifestBefore,
			aptPinsPath:    aptPinsPath,
			aptPinsData:    aptPinsData,
			aptPinsBefore:  aptPinsBefore,
		}
		return u.finishPlan(ctx, b, changes, blockers, cannotUndo)
	}

	b := planBundle{
		osName:         osName,
		pkgs:           pkgs,
		s5Masked:       s5Masked,
		pmBin:          pmBin,
		manifestPath:   manifestPath,
		manifestData:   manifestData,
		manifestBefore: manifestBefore,
	}
	return u.finishPlan(ctx, b, changes, blockers, cannotUndo)
}

func (u *Unit) finishPlan(
	ctx context.Context,
	b planBundle,
	changes []contract.Change,
	blockers []string,
	cannotUndo []string,
) (contract.Plan, error) {
	needsInstall := false
	for _, pkg := range sortedSpecs(b.pkgs) {
		got, err := u.host.InstalledVersion(ctx, pkg)
		if err != nil {
			return contract.Plan{}, fmt.Errorf("plan %s: probe %s: %w", u.ID(), pkg.Name, err)
		}
		if got != pkg.Version {
			needsInstall = true
		}
	}
	b.needsInstall = needsInstall
	if b.osName == OSLinux {
		installAction := contract.ActionNone
		if needsInstall {
			installAction = contract.ActionSet
			cannotUndo = append(cannotUndo, "installed APT packages remain installed after file revert; remove explicitly via apt-get if needed")
		}
		changes = append(changes, contract.Change{
			Target: "apt:install",
			Action: installAction,
			After:  digestBytes(b.aptPinsData),
			Risk:   contract.RiskMedium,
		})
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
		CannotUndo:  cannotUndo,
	}, nil
}

// Apply re-verifies drift and upstream pins (AC-1), masks Linux SSH/NoMachine
// services BEFORE installation (AC-2), writes managed pin files via tx, runs
// pinned installation, and confirms guarded services remain masked after install.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if b.osName == OSMacOS {
		return fmt.Errorf("apply %s: %w", u.ID(), ErrUnsupportedMacOSRootBrew)
	}
	if b.pmBin == "" {
		return fmt.Errorf("apply %s: %w", u.ID(), ErrPackageManagerMissing)
	}

	if err := verifyPreApplyState(ctx, u.host, b.manifestPath, b.manifestBefore); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if b.osName == OSLinux {
		if err := verifyPreApplyState(ctx, u.host, b.aptPinsPath, b.aptPinsBefore); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}

	// M1: Re-check installed package versions at Apply time so drift cannot
	// flip needsInstall relative to the approved plan.
	curNeedsInstall := false
	for _, pkg := range sortedSpecs(b.pkgs) {
		got, err := u.host.InstalledVersion(ctx, pkg)
		if err != nil {
			return fmt.Errorf("apply %s: probe %s: %w", u.ID(), pkg.Name, err)
		}
		if got != pkg.Version {
			curNeedsInstall = true
		}
	}
	if curNeedsInstall != b.needsInstall {
		return fmt.Errorf("apply %s: %w: installed package state changed since plan", u.ID(), ErrPlanDrifted)
	}

	// M2: Recheck previewed S5 mask states BEFORE mutating anything.
	if b.osName == OSLinux {
		for _, unitName := range b.s5Masked {
			curMasked, err := u.host.IsServiceMasked(ctx, unitName)
			if err != nil {
				return fmt.Errorf("apply %s: pre-apply mask check %s: %w", u.ID(), unitName, err)
			}
			if curMasked != b.maskedBefore[unitName] {
				return fmt.Errorf("apply %s: %w: mask state of %s changed since plan", u.ID(), ErrPlanDrifted, unitName)
			}
		}
	}

	// AC-1: Re-verify every package pin against its source BEFORE mutating.
	for _, pkg := range sortedSpecs(b.pkgs) {
		if err := u.host.VerifyPinAvailability(ctx, pkg); err != nil {
			return fmt.Errorf("apply %s: pin %s=%s: %w", u.ID(), pkg.Name, pkg.Version, err)
		}
	}

	// AC-2: On Linux, mask SSH and NoMachine systemd units BEFORE installing
	// openssh-server / nomachine, and verify every mask holds before tx.Run.
	if b.osName == OSLinux {
		for _, unitName := range b.s5Masked {
			if err := u.host.MaskService(ctx, unitName); err != nil {
				return fmt.Errorf("apply %s: %w", u.ID(), err)
			}
			masked, err := u.host.IsServiceMasked(ctx, unitName)
			if err != nil {
				return fmt.Errorf("apply %s: check mask %s: %w", u.ID(), unitName, err)
			}
			if !masked {
				return fmt.Errorf("apply %s: %w: %s is not masked before install", u.ID(), ErrMaskFailed, unitName)
			}
		}
	}

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}

	if !b.manifestBefore.Exists || !bytes.Equal(b.manifestBefore.Data, b.manifestData) {
		perm := filePerm
		if b.manifestBefore.Exists && b.manifestBefore.Mode != 0 {
			perm = b.manifestBefore.Mode
		}
		if err := tx.WriteFile(ctx, b.manifestPath, b.manifestData, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.manifestPath, err)
		}
	}

	if b.osName == OSLinux && (!b.aptPinsBefore.Exists || !bytes.Equal(b.aptPinsBefore.Data, b.aptPinsData)) {
		perm := filePerm
		if b.aptPinsBefore.Exists && b.aptPinsBefore.Mode != 0 {
			perm = b.aptPinsBefore.Mode
		}
		if err := tx.WriteFile(ctx, b.aptPinsPath, b.aptPinsData, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), b.aptPinsPath, err)
		}
	}

	var installErr error
	if b.needsInstall {
		cmd := buildLinuxAPTInstallCommand(b)
		res, err := tx.Run(ctx, cmd)
		if err != nil {
			installErr = fmt.Errorf("apply %s: install: %w", u.ID(), err)
		} else if res.ExitCode != 0 {
			installErr = fmt.Errorf("apply %s: %w: package manager exited %d", u.ID(), ErrInstallFailed, res.ExitCode)
		}
	}

	// AC-2 post-install check: ALWAYS confirm guarded services stayed effectively
	// masked and inactive after install, EVEN IF apt-get install failed.
	var maskErr error
	if b.osName == OSLinux {
		for _, unitName := range b.s5Masked {
			masked, err := u.host.IsServiceMasked(ctx, unitName)
			if err != nil {
				maskErr = errors.Join(maskErr, fmt.Errorf("apply %s: post-install mask check %s: %w", u.ID(), unitName, err))
				continue
			}
			if !masked {
				maskErr = errors.Join(maskErr, fmt.Errorf("apply %s: %w: %s is unmasked or active after install before S5", u.ID(), ErrMaskFailed, unitName))
			}
		}
	}
	return errors.Join(installErr, maskErr)
}

// Verify checks the guard manifest, APT pins (Linux), installed package
// versions, and that Linux S5-guarded services remain masked (AC-2).
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.lookup(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var manifestIssues, aptIssues, verIssues, maskIssues []string

	mState, err := u.host.ReadFile(ctx, b.manifestPath)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if !mState.Exists || mState.Symlink || !mState.Regular || !bytes.Equal(mState.Data, b.manifestData) {
		manifestIssues = append(manifestIssues, b.manifestPath+" missing or differs from plan")
	}

	if b.osName == OSLinux {
		pState, err := u.host.ReadFile(ctx, b.aptPinsPath)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if !pState.Exists || pState.Symlink || !pState.Regular || !bytes.Equal(pState.Data, b.aptPinsData) {
			aptIssues = append(aptIssues, b.aptPinsPath+" missing or differs from plan")
		}
		for _, unitName := range b.s5Masked {
			masked, err := u.host.IsServiceMasked(ctx, unitName)
			if err != nil {
				return contract.Result{}, fmt.Errorf("verify %s: check mask %s: %w", u.ID(), unitName, err)
			}
			if !masked {
				maskIssues = append(maskIssues, unitName+" is not masked before S5")
			}
		}
	}

	for _, pkg := range sortedSpecs(b.pkgs) {
		got, err := u.host.InstalledVersion(ctx, pkg)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: probe %s: %w", u.ID(), pkg.Name, err)
		}
		if got != pkg.Version {
			verIssues = append(verIssues, fmt.Sprintf("%s=%q (want %q)", pkg.Name, got, pkg.Version))
		}
	}

	checks := []contract.CheckResult{
		{Name: CheckPinManifest, OK: len(manifestIssues) == 0, Detail: detailOrOK(manifestIssues)},
		{Name: CheckInstalled, OK: len(verIssues) == 0, Detail: detailOrOK(verIssues)},
	}
	if b.osName == OSLinux {
		checks = append(checks,
			contract.CheckResult{Name: CheckAPTPins, OK: len(aptIssues) == 0, Detail: detailOrOK(aptIssues)},
			contract.CheckResult{Name: CheckS5Masks, OK: len(maskIssues) == 0, Detail: detailOrOK(maskIssues)},
		)
	}
	outcome := contract.OutcomeVerified
	if len(manifestIssues) > 0 || len(aptIssues) > 0 || len(verIssues) > 0 || len(maskIssues) > 0 {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates post-apply drift and all required backups BEFORE
// mutating any file, then restores managed files byte-for-byte. It is
// retry-safe and idempotent if interrupted mid-revert (AC-3).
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
	return nil
}

func (u *Unit) manifestPath() string { return filepath.Join(u.host.StateDir(), GuardManifestFilename) }
func (u *Unit) aptPinsPath() string  { return filepath.Join(u.host.APTPrefsDir(), APTPinsFilename) }

func buildLinuxAPTInstallCommand(b planBundle) contract.Command {
	argv := []string{b.pmBin, pmSubcmdInstall, "-y", "--no-install-recommends"}
	for _, p := range sortedSpecs(b.pkgs) {
		argv = append(argv, p.Name+"="+p.Version)
	}
	return contract.Command{
		Argv:               argv,
		EnvKeys:            []string{envKeyPath, envKeyDebian},
		Dir:                filepath.Dir(b.manifestPath),
		Timeout:            installTimeout,
		PackageTransaction: true,
	}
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
	_, _ = h.Write([]byte(b.osName + "\x00" + b.manifestPath + "\x00" + b.aptPinsPath + "\x00" + b.pmBin + "\x00"))
	_, _ = h.Write(b.manifestData)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(b.aptPinsData)
	_, _ = h.Write([]byte{0})
	if b.manifestBefore.Exists {
		_, _ = h.Write([]byte("m=1:"))
	} else {
		_, _ = h.Write([]byte("m=0:"))
	}
	_, _ = h.Write(b.manifestBefore.Data)
	_, _ = h.Write([]byte{0})
	if b.aptPinsBefore.Exists {
		_, _ = h.Write([]byte("p=1:"))
	} else {
		_, _ = h.Write([]byte("p=0:"))
	}
	_, _ = h.Write(b.aptPinsBefore.Data)
	_, _ = h.Write([]byte{0})
	for _, unitName := range b.s5Masked {
		if b.maskedBefore[unitName] {
			_, _ = h.Write([]byte(unitName + "=1;"))
		} else {
			_, _ = h.Write([]byte(unitName + "=0;"))
		}
	}
	_, _ = h.Write([]byte{0})
	if b.needsInstall {
		_, _ = h.Write([]byte("install=1"))
	} else {
		_, _ = h.Write([]byte("install=0"))
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return contract.PlanID("packages-" + sum[:16]), contract.Digest(sum)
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
