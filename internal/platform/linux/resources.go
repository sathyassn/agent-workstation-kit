package linux

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Provider and state key constants for Linux systemd-oomd, sysctl and unit masks.
const (
	// ProviderOOMD is the StateProviderName for systemd-oomd service state.
	ProviderOOMD contract.StateProviderName = "systemd-oomd"
	// OomdServiceStateKey is the StateKey for systemd-oomd.service.
	OomdServiceStateKey contract.StateKey = "systemd-oomd.service"

	// SwappinessSysctlStateKey is the StateKey for live vm.swappiness under ProviderSysctl.
	SwappinessSysctlStateKey contract.StateKey = "sysctl.vm.swappiness"
	// TmpMountMaskStateKey is the StateKey for /etc/systemd/system/tmp.mount under ProviderUnitMasks.
	TmpMountMaskStateKey contract.StateKey = "unit-masks.tmp.mount"

	// OomdStateEnabledActive indicates systemd-oomd is enabled and active.
	OomdStateEnabledActive = "enabled,active"
	// OomdStateEnabledInactive indicates systemd-oomd is enabled and inactive.
	OomdStateEnabledInactive = "enabled,inactive"
	// OomdStateDisabledActive indicates systemd-oomd is disabled and active.
	OomdStateDisabledActive = "disabled,active"
	// OomdStateDisabledInactive indicates systemd-oomd is disabled and inactive.
	OomdStateDisabledInactive = "disabled,inactive"

	// TmpMaskStateMasked indicates /etc/systemd/system/tmp.mount is symlinked to /dev/null.
	TmpMaskStateMasked = "masked"
	// TmpMaskStateUnmasked indicates /etc/systemd/system/tmp.mount is absent.
	TmpMaskStateUnmasked = "unmasked"

	// MinSwappiness and MaxSwappiness bound Linux vm.swappiness values.
	MinSwappiness = 0
	MaxSwappiness = 200
)

// Canonical systemd slice, drop-in, swap, zram, /tmp and floor paths managed by resource-limits.
const (
	AgentWorkSliceName         = "agent-work.slice"
	AgentParentSliceName       = "agent.slice"
	AgentWorkSlicePath         = "/etc/systemd/user/agent-work.slice"
	AgentParentSliceDir        = "/etc/systemd/user/agent.slice.d"
	AgentParentSliceDropInPath = "/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf"
	SwappinessSysctlPath       = "/etc/sysctl.d/60-agent-workstation-swap.conf"
	ZramGeneratorConfPath      = "/etc/systemd/zram-generator.conf"
	TmpMountMaskPath           = "/etc/systemd/system/tmp.mount"
	TmpCacheProfilePath        = "/etc/profile.d/60-agent-workstation-tmp-cache.sh"
	ResourceFloorsDir          = "/etc/agent-workstation-kit"
	ResourceFloorsConfPath     = "/etc/agent-workstation-kit/resource-floors.conf"

	// MinSystemdVersion is the earliest systemd version supporting
	// systemd-oomd on user slices.
	MinSystemdVersion = 248
)

// TmpMountSource classifies where a tmpfs /tmp mount comes from.
type TmpMountSource string

// /tmp tmpfs mount sources.
const (
	TmpSourceNone      TmpMountSource = "none"
	TmpSourceTmpMount  TmpMountSource = "tmp.mount"
	TmpSourceFstab     TmpMountSource = "fstab"
	TmpSourceLocalUnit TmpMountSource = "local-unit"
	TmpSourceUnknown   TmpMountSource = "unknown"
)

// HostRole classifies whether a Linux host runs a graphical desktop session.
type HostRole string

// Host roles for reserve sizing.
const (
	RoleDesktop  HostRole = "desktop"
	RoleHeadless HostRole = "headless"
)

// Sentinel errors returned by the Linux resource adapter.
var (
	ErrSystemdUnavailable      = errors.New("linux resources: systemd is not the running init system")
	ErrSystemdTooOld           = errors.New("linux resources: systemd version is too old")
	ErrCgroupControllerMissing = errors.New("linux resources: required cgroup v2 controller is unavailable")
	ErrControllerNotDelegated  = errors.New("linux resources: required cgroup v2 controller is not delegated to user manager")
	ErrAccountNotFound         = errors.New("linux resources: unix account not found")
	ErrInvalidAccountName      = errors.New("linux resources: invalid unix account name")
	ErrUnsafePath              = errors.New("linux resources: unsafe path or symbolic link")
	ErrParseHostFact           = errors.New("linux resources: could not parse host fact")
)

const (
	defaultSystemctlBin = "/usr/bin/systemctl"
	defaultLoginctlBin  = "/usr/bin/loginctl"
	oomdUnitName        = "systemd-oomd.service"
	tmpMountUnitName    = "tmp.mount"
	devNullTarget       = "/dev/null"
	oomdSnapshotVer     = 1
	sysctlSnapshotVer   = 1
	unitMaskSnapshotVer = 1
	maxReadBytes        = 4 << 20
	maxLineEntries      = 1 << 16
	etcSystemdSystem    = "/etc/systemd/system"
	etcFstabPath        = "/etc/fstab"
	procRootPath        = "/proc"
	procMeminfoPath     = "/proc/meminfo"
	procCPUInfoPath     = "/proc/cpuinfo"
	procSwapsPath       = "/proc/swaps"
	procMountsPath      = "/proc/mounts"
	procSelfMountsPath  = "/proc/self/mounts"
	procSwappinessPath  = "/proc/sys/vm/swappiness"
	cgroupControllers   = "/sys/fs/cgroup/cgroup.controllers"
	runSystemdDir       = "/run/systemd/system"
	etcPasswdPath       = "/etc/passwd"
	tmpMountPoint       = "/tmp"
	fsTypeTmpfs         = "tmpfs"
	zramDevPrefix       = "/dev/zram"
	unitDirUserService  = "user@.service.d"
	unitDirRootSlice    = "-.slice.d"
	oomdMarker          = "oomd"
	confSuffix          = ".conf"
	orcaPtySliceMarker  = "/orca_ptys_"
	slicePathMarker     = "/agent-work.slice"
	agentWorkPrefix     = "agent-work.slice"
	agentParentPrefix   = "agent.slice"
	stateActive         = "active"
	stateEnabled        = "enabled"
	stateEnabledRuntime = "enabled-runtime"
	stateStatic         = "static"
	stateAlias          = "alias"
	stateDisabled       = "disabled"
	cmdIsActive         = "is-active"
	cmdIsEnabled        = "is-enabled"
	cmdShow             = "show"
	cmdDaemonReload     = "daemon-reload"
	cmdEnable           = "enable"
	cmdDisable          = "disable"
	cmdStart            = "start"
	cmdStop             = "stop"
	flagQuiet           = "--quiet"
	flagNow             = "--now"
	flagValue           = "--value"
	ctrlMemory          = "memory"
	ctrlCPU             = "cpu"
	infinityLiteral     = "infinity"
)

var (
	validUnixAccount = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,30}$`)
	displayManagers  = []string{
		"display-manager.service",
		"gdm.service",
		"gdm3.service",
		"sddm.service",
		"lightdm.service",
	}
	oomdBinaryCandidates = []string{
		"/usr/lib/systemd/systemd-oomd",
		"/lib/systemd/systemd-oomd",
	}
	zramGeneratorCandidates = []string{
		"/usr/lib/systemd/system-generators/zram-generator",
		"/lib/systemd/system-generators/zram-generator",
	}
	vendorTmpMountCandidates = []string{
		"/usr/lib/systemd/system/tmp.mount",
		"/lib/systemd/system/tmp.mount",
	}
	vendorSystemdRoots = []string{
		"/usr/lib/systemd/system",
		"/lib/systemd/system",
	}
	vendorOOMDUnitDirs = []string{
		unitDirUserService,
		unitDirRootSlice,
	}
)

// ValidateUnixAccount checks that name is a valid Linux account name.
func ValidateUnixAccount(name string) error {
	if !validUnixAccount.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrInvalidAccountName, name)
	}
	return nil
}

// ResourceBinaries holds the absolute binary paths used by ResourceAdapter.
type ResourceBinaries struct {
	Systemctl string
	Loginctl  string
}

// DefaultResourceBinaries returns the default Ubuntu binary paths.
func DefaultResourceBinaries() ResourceBinaries {
	return ResourceBinaries{
		Systemctl: defaultSystemctlBin,
		Loginctl:  defaultLoginctlBin,
	}
}

// ResourceFileState summarises a managed path inspected without following links.
type ResourceFileState struct {
	Exists  bool
	Regular bool
	Symlink bool
	Mode    fs.FileMode
	Data    []byte
}

// AccountInfo holds the resolved Unix identity of the target agent account.
type AccountInfo struct {
	Name    string
	UID     int
	GID     int
	HomeDir string
}

// OomdInfo summarises systemd-oomd availability and vendor drop-in overrides.
type OomdInfo struct {
	Available       bool
	Enabled         bool
	Active          bool
	EnabledState    string
	VendorOverrides []string
}

// SwapInfo summarises active swap devices, vm.swappiness and zram-generator
// availability.
type SwapInfo struct {
	DiskSwapCount       int
	DiskSwapKiB         uint64
	ZramSwapCount       int
	ZramSwapKiB         uint64
	TotalSwapKiB        uint64
	Swappiness          int
	SwappinessAvailable bool
	ZramGeneratorAvail  bool
}

// TmpInfo summarises how /tmp is currently mounted and whether tmp.mount is
// masked.
type TmpInfo struct {
	FSType     string
	IsTmpfs    bool
	Source     TmpMountSource
	Masked     bool
	UnsafeLink bool
}

// DiskUsage summarises available space on the filesystem backing Path.
type DiskUsage struct {
	Path        string
	TotalBytes  uint64
	AvailBytes  uint64
	FreePercent float64
	FSID        string
}

// ResourceHostInfo holds the host readings required to size and apply the
// Linux agent-work resource ceiling, swap, zram and /tmp policies.
type ResourceHostInfo struct {
	Account        AccountInfo
	MemTotalKiB    uint64
	CPUCores       int
	Role           HostRole
	RoleReason     string
	SystemdVersion int
	OOMD           OomdInfo
	Swap           SwapInfo
	Tmp            TmpInfo
}

// SliceProperties holds the live effective systemd properties of
// agent-work.slice and agent.slice.
type SliceProperties struct {
	MemoryHighBytes          uint64
	MemoryMaxBytes           uint64
	MemorySwapMaxBytes       uint64
	TasksMax                 uint64
	CPUQuotaPerSecUSec       uint64
	CPUWeight                uint64
	ManagedOOMMemoryPressure string
	ManagedOOMPressureLimit  string
}

// OutsideProcess describes an agent process running outside agent-work.slice.
type OutsideProcess struct {
	PID    int
	Name   string
	Cgroup string
}

// UserOverride describes a user-level systemd override that outranks
// /etc/systemd/user/.
type UserOverride struct {
	Path string
	Unit string
}

// ResourceAdapter inspects and configures Linux resource-ceiling state under an
// optional test root. All path walks use O_NOFOLLOW inside the canonical root.
type ResourceAdapter struct {
	canonRoot string
	runner    platform.CommandRunner
	bin       ResourceBinaries

	statfsMu sync.RWMutex
	statfsFn func(logicalPath string) (DiskUsage, error)
}

// SetStatfsFunc installs a deterministic disk-usage reader for tests. Passing
// nil restores real unix.Statfs inspection.
func (a *ResourceAdapter) SetStatfsFunc(fn func(logicalPath string) (DiskUsage, error)) {
	a.statfsMu.Lock()
	defer a.statfsMu.Unlock()
	a.statfsFn = fn
}

// NewResourceAdapter creates a ResourceAdapter. When root is non-empty, root
// must be a clean absolute directory; its own symlinks (such as macOS /var ->
// /private/var on t.TempDir) are resolved once while every component below root
// is walked strictly with O_NOFOLLOW.
func NewResourceAdapter(root string, runner platform.CommandRunner, bin ResourceBinaries) (*ResourceAdapter, error) {
	var canon string
	if root != "" {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root {
			return nil, fmt.Errorf("%w: root %q must be a clean absolute path", ErrUnsafePath, root)
		}
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			return nil, fmt.Errorf("resolve root %q: %w", root, err)
		}
		info, err := os.Lstat(resolved)
		if err != nil {
			return nil, fmt.Errorf("stat root %q: %w", resolved, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: root %q is not a directory", ErrUnsafePath, resolved)
		}
		canon = resolved
	}
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	defaults := DefaultResourceBinaries()
	if bin.Systemctl == "" {
		bin.Systemctl = defaults.Systemctl
	}
	if bin.Loginctl == "" {
		bin.Loginctl = defaults.Loginctl
	}
	return &ResourceAdapter{
		canonRoot: canon,
		runner:    runner,
		bin:       bin,
	}, nil
}

// CanonicalRoot returns the canonical test root, or empty string for the real host.
func (a *ResourceAdapter) CanonicalRoot() string {
	return a.canonRoot
}

func (a *ResourceAdapter) resolve(logicalPath string) (string, error) {
	if !filepath.IsAbs(logicalPath) || filepath.Clean(logicalPath) != logicalPath {
		return "", fmt.Errorf("%w: %q must be a clean absolute path", ErrUnsafePath, logicalPath)
	}
	if a.canonRoot == "" {
		return logicalPath, nil
	}
	return filepath.Join(a.canonRoot, logicalPath), nil
}

func (a *ResourceAdapter) systemctlEnv() []string {
	return []string{supervisorPath, hostnamectlLocaleEnv}
}

func (a *ResourceAdapter) runSystemctl(ctx context.Context, args ...string) (platform.ExecResult, error) {
	argv := append([]string{a.bin.Systemctl}, args...)
	res, err := a.runner.Run(ctx, platform.ExecSpec{
		Argv: argv,
		Env:  a.systemctlEnv(),
	})
	if err != nil {
		return res, fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
	}
	return res, nil
}

// Owner returns the effective process UID and GID as a contract.Owner.
func (a *ResourceAdapter) Owner(ctx context.Context) (contract.Owner, error) {
	if err := ctx.Err(); err != nil {
		return contract.Owner{}, fmt.Errorf("owner: %w", err)
	}
	return contract.Owner{UID: os.Geteuid(), GID: os.Getegid()}, nil
}

// ReadFile inspects logicalPath without following links and reads its bytes if
// it is a regular single-link file.
func (a *ResourceAdapter) ReadFile(ctx context.Context, logicalPath string) (ResourceFileState, error) {
	if err := ctx.Err(); err != nil {
		return ResourceFileState{}, fmt.Errorf("read %q: %w", logicalPath, err)
	}
	realPath, err := a.resolve(logicalPath)
	if err != nil {
		return ResourceFileState{}, err
	}
	dir, err := platform.OpenDirNoFollow(filepath.Dir(realPath))
	if errors.Is(err, fs.ErrNotExist) {
		return ResourceFileState{Exists: false}, nil
	}
	if errors.Is(err, platform.ErrPathLink) {
		return ResourceFileState{}, fmt.Errorf("%w: %s: %w", ErrUnsafePath, logicalPath, err)
	}
	if err != nil {
		return ResourceFileState{}, fmt.Errorf("open parent of %q: %w", logicalPath, err)
	}
	defer func() { _ = dir.Close() }()

	base := filepath.Base(realPath)
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return ResourceFileState{Exists: false}, nil
		}
		return ResourceFileState{}, fmt.Errorf("stat %q: %w", logicalPath, err)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return ResourceFileState{Exists: true, Symlink: true}, nil
	case unix.S_IFREG:
	default:
		return ResourceFileState{Exists: true, Regular: false}, nil
	}
	fd, err := unix.Openat(int(dir.Fd()), base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return ResourceFileState{Exists: true, Symlink: true}, nil
		}
		return ResourceFileState{}, fmt.Errorf("open %q: %w", logicalPath, err)
	}
	f := os.NewFile(uintptr(fd), realPath)
	defer func() { _ = f.Close() }()

	var fst unix.Stat_t
	if err := unix.Fstat(fd, &fst); err != nil {
		return ResourceFileState{}, fmt.Errorf("fstat %q: %w", logicalPath, err)
	}
	if fst.Mode&unix.S_IFMT != unix.S_IFREG || fst.Nlink > 1 {
		return ResourceFileState{}, fmt.Errorf("%w: %q must be a single-link regular file", ErrUnsafePath, logicalPath)
	}
	data, err := readBounded(f, maxReadBytes)
	if err != nil {
		return ResourceFileState{}, fmt.Errorf("read %q: %w", logicalPath, err)
	}
	return ResourceFileState{
		Exists:  true,
		Regular: true,
		Mode:    fs.FileMode(fst.Mode) & fs.ModePerm,
		Data:    data,
	}, nil
}

// readVirtualFile reads a regular or kernel pseudo-file (such as /proc/meminfo
// or /sys/fs/cgroup/cgroup.controllers) without following symlinks and without
// requiring st.Size to match read length.
func (a *ResourceAdapter) readVirtualFile(logicalPath string) ([]byte, error) {
	realPath, err := a.resolve(logicalPath)
	if err != nil {
		return nil, err
	}
	dir, err := platform.OpenDirNoFollow(filepath.Dir(realPath))
	if err != nil {
		if errors.Is(err, platform.ErrPathLink) {
			return nil, fmt.Errorf("%w: %s: %w", ErrUnsafePath, logicalPath, err)
		}
		return nil, fmt.Errorf("open dir %q: %w", filepath.Dir(logicalPath), err)
	}
	defer func() { _ = dir.Close() }()
	return readFileInDir(int(dir.Fd()), filepath.Base(realPath), logicalPath)
}

func readFileInDir(dirFD int, name, label string) ([]byte, error) {
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: %s is a symbolic link", ErrUnsafePath, label)
		}
		if errors.Is(err, unix.ENOENT) {
			return nil, fmt.Errorf("open %q: %w", label, fs.ErrNotExist)
		}
		return nil, fmt.Errorf("open %q: %w", label, err)
	}
	f := os.NewFile(uintptr(fd), label)
	defer func() { _ = f.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("fstat %q: %w", label, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrUnsafePath, label)
	}
	data, err := readBounded(f, maxReadBytes)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", label, err)
	}
	return data, nil
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read bounded: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: file exceeds %d bytes", ErrUnsafePath, limit)
	}
	return data, nil
}

// EnsureDir creates logicalDir and any missing parents inside the adapter root
// without following symlinks.
func (a *ResourceAdapter) EnsureDir(ctx context.Context, logicalDir string, perm fs.FileMode) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ensure dir %q: %w", logicalDir, err)
	}
	realDir, err := a.resolve(logicalDir)
	if err != nil {
		return err
	}
	// Walk up from realDir until an existing directory is reached.
	var missing []string
	cur := realDir
	stop := a.canonRoot
	if stop == "" {
		stop = "/"
	}
	for {
		dir, openErr := platform.OpenDirNoFollow(cur)
		if openErr == nil {
			_ = dir.Close()
			break
		}
		if errors.Is(openErr, platform.ErrPathLink) {
			return fmt.Errorf("%w: %s: %w", ErrUnsafePath, logicalDir, openErr)
		}
		if !errors.Is(openErr, fs.ErrNotExist) {
			return fmt.Errorf("inspect %q: %w", cur, openErr)
		}
		if cur == stop || cur == "/" {
			return fmt.Errorf("base root %q does not exist: %w", cur, openErr)
		}
		missing = append(missing, filepath.Base(cur))
		cur = filepath.Dir(cur)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		parent, err := platform.OpenDirNoFollow(cur)
		if err != nil {
			return fmt.Errorf("open parent %q: %w", cur, err)
		}
		name := missing[i]
		mkErr := unix.Mkdirat(int(parent.Fd()), name, uint32(perm&fs.ModePerm))
		if mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
			_ = parent.Close()
			return fmt.Errorf("mkdir %q in %q: %w", name, cur, mkErr)
		}
		_ = parent.Sync()
		_ = parent.Close()
		cur = filepath.Join(cur, name)
		created, err := platform.OpenDirNoFollow(cur)
		if err != nil {
			return fmt.Errorf("verify created dir %q: %w", cur, err)
		}
		_ = created.Sync()
		_ = created.Close()
	}
	return nil
}

// RemoveEmptyDir removes logicalDir if it is an empty real directory. Missing
// or non-empty directories are left alone without error.
func (a *ResourceAdapter) RemoveEmptyDir(ctx context.Context, logicalDir string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("remove empty dir %q: %w", logicalDir, err)
	}
	realDir, err := a.resolve(logicalDir)
	if err != nil {
		return err
	}
	parent, err := platform.OpenDirNoFollow(filepath.Dir(realDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open parent of %q: %w", logicalDir, err)
	}
	defer func() { _ = parent.Close() }()

	base := filepath.Base(realDir)
	var st unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("stat %q: %w", logicalDir, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%w: %q is not a directory", ErrUnsafePath, logicalDir)
	}
	if err := unix.Unlinkat(int(parent.Fd()), base, unix.AT_REMOVEDIR); err != nil {
		if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("rmdir %q: %w", logicalDir, err)
	}
	_ = parent.Sync()
	return nil
}

// Probe gathers Linux host facts and verifies systemd and cgroup v2
// prerequisites for agentAccount.
func (a *ResourceAdapter) Probe(ctx context.Context, agentAccount string) (ResourceHostInfo, error) {
	if err := ctx.Err(); err != nil {
		return ResourceHostInfo{}, fmt.Errorf("probe linux resources: %w", err)
	}
	if err := ValidateUnixAccount(agentAccount); err != nil {
		return ResourceHostInfo{}, err
	}
	acct, err := a.lookupAccount(agentAccount)
	if err != nil {
		return ResourceHostInfo{}, err
	}
	if err := a.checkSystemdRunning(); err != nil {
		return ResourceHostInfo{}, err
	}
	ver, err := a.systemdVersion(ctx)
	if err != nil {
		return ResourceHostInfo{}, err
	}
	if ver < MinSystemdVersion {
		return ResourceHostInfo{}, fmt.Errorf("%w: got systemd %d, require %d or newer", ErrSystemdTooOld, ver, MinSystemdVersion)
	}
	if err := a.checkCgroupControllers(ctx, acct.UID); err != nil {
		return ResourceHostInfo{}, err
	}
	memKiB, err := a.readMemTotalKiB()
	if err != nil {
		return ResourceHostInfo{}, err
	}
	cores, err := a.readCPUCores()
	if err != nil {
		return ResourceHostInfo{}, err
	}
	role, roleReason, err := a.detectHostRole(ctx)
	if err != nil {
		return ResourceHostInfo{}, err
	}
	oomd, err := a.probeOOMD(ctx)
	if err != nil {
		return ResourceHostInfo{}, err
	}
	swap, err := a.probeSwap()
	if err != nil {
		return ResourceHostInfo{}, err
	}
	tmpInfo, err := a.probeTmp()
	if err != nil {
		return ResourceHostInfo{}, err
	}
	return ResourceHostInfo{
		Account:        acct,
		MemTotalKiB:    memKiB,
		CPUCores:       cores,
		Role:           role,
		RoleReason:     roleReason,
		SystemdVersion: ver,
		OOMD:           oomd,
		Swap:           swap,
		Tmp:            tmpInfo,
	}, nil
}

// LookupAccount resolves the Unix identity of agentAccount under the adapter root.
func (a *ResourceAdapter) LookupAccount(ctx context.Context, agentAccount string) (AccountInfo, error) {
	if err := ctx.Err(); err != nil {
		return AccountInfo{}, fmt.Errorf("lookup account %q: %w", agentAccount, err)
	}
	if err := ValidateUnixAccount(agentAccount); err != nil {
		return AccountInfo{}, err
	}
	return a.lookupAccount(agentAccount)
}

func (a *ResourceAdapter) lookupAccount(name string) (AccountInfo, error) {
	data, err := a.readVirtualFile(etcPasswdPath)
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Split(line, ":")
			if len(fields) < 6 || fields[0] != name {
				continue
			}
			uid, uidErr := strconv.Atoi(fields[2])
			gid, gidErr := strconv.Atoi(fields[3])
			if uidErr != nil || gidErr != nil || uid < 0 || gid < 0 {
				return AccountInfo{}, fmt.Errorf("%w: malformed passwd entry for %q", ErrParseHostFact, name)
			}
			return AccountInfo{
				Name:    name,
				UID:     uid,
				GID:     gid,
				HomeDir: filepath.Clean(fields[5]),
			}, nil
		}
		return AccountInfo{}, fmt.Errorf("%w: %q not in %s", ErrAccountNotFound, name, etcPasswdPath)
	}
	if a.canonRoot != "" {
		return AccountInfo{}, fmt.Errorf("%w: read %s: %w", ErrAccountNotFound, etcPasswdPath, err)
	}
	u, lookupErr := user.Lookup(name)
	if lookupErr != nil {
		return AccountInfo{}, fmt.Errorf("%w: %q: %w", ErrAccountNotFound, name, lookupErr)
	}
	uid, uidErr := strconv.Atoi(u.Uid)
	gid, gidErr := strconv.Atoi(u.Gid)
	if uidErr != nil || gidErr != nil || uid < 0 || gid < 0 {
		return AccountInfo{}, fmt.Errorf("%w: invalid uid/gid for %q", ErrParseHostFact, name)
	}
	return AccountInfo{
		Name:    name,
		UID:     uid,
		GID:     gid,
		HomeDir: filepath.Clean(u.HomeDir),
	}, nil
}

func (a *ResourceAdapter) checkSystemdRunning() error {
	realDir, err := a.resolve(runSystemdDir)
	if err != nil {
		return err
	}
	dir, err := platform.OpenDirNoFollow(realDir)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrSystemdUnavailable, runSystemdDir, err)
	}
	_ = dir.Close()
	return nil
}

func (a *ResourceAdapter) systemdVersion(ctx context.Context) (int, error) {
	res, err := a.runSystemctl(ctx, "--version")
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrSystemdUnavailable, err)
	}
	if res.ExitCode != 0 {
		return 0, fmt.Errorf("%w: systemctl --version exited %d", ErrSystemdUnavailable, res.ExitCode)
	}
	firstLine, _, _ := strings.Cut(res.Stdout, "\n")
	fields := strings.Fields(firstLine)
	if len(fields) < 2 || fields[0] != "systemd" {
		return 0, fmt.Errorf("%w: unexpected systemctl --version output %q", ErrParseHostFact, strings.TrimSpace(firstLine))
	}
	ver, err := strconv.Atoi(fields[1])
	if err != nil || ver <= 0 {
		return 0, fmt.Errorf("%w: invalid systemd version %q", ErrParseHostFact, fields[1])
	}
	return ver, nil
}

func (a *ResourceAdapter) checkCgroupControllers(ctx context.Context, uid int) error {
	raw, err := a.readVirtualFile(cgroupControllers)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCgroupControllerMissing, err)
	}
	avail := tokenSet(string(raw))
	for _, ctrl := range []string{ctrlMemory, ctrlCPU} {
		if !avail[ctrl] {
			return fmt.Errorf("%w: %s not in %s", ErrCgroupControllerMissing, ctrl, cgroupControllers)
		}
	}
	unit := fmt.Sprintf("user@%d.service", uid)
	res, err := a.runSystemctl(ctx, cmdShow, "--property=DelegateControllers", flagValue, unit)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrControllerNotDelegated, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: systemctl show %s exited %d", ErrControllerNotDelegated, unit, res.ExitCode)
	}
	delegated := tokenSet(res.Stdout)
	for _, ctrl := range []string{ctrlMemory, ctrlCPU} {
		if !delegated[ctrl] {
			return fmt.Errorf("%w: %s does not delegate %s", ErrControllerNotDelegated, unit, ctrl)
		}
	}
	return nil
}

func (a *ResourceAdapter) readMemTotalKiB() (uint64, error) {
	raw, err := a.readVirtualFile(procMeminfoPath)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrParseHostFact, err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			v, parseErr := strconv.ParseUint(fields[1], 10, 64)
			if parseErr != nil || v == 0 {
				return 0, fmt.Errorf("%w: invalid MemTotal %q", ErrParseHostFact, fields[1])
			}
			return v, nil
		}
	}
	return 0, fmt.Errorf("%w: MemTotal missing from %s", ErrParseHostFact, procMeminfoPath)
}

func (a *ResourceAdapter) readCPUCores() (int, error) {
	raw, err := a.readVirtualFile(procCPUInfoPath)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrParseHostFact, err)
	}
	cores := 0
	for _, line := range strings.Split(string(raw), "\n") {
		k, _, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) == "processor" {
			cores++
		}
	}
	if cores < 1 {
		return 0, fmt.Errorf("%w: no processor entries in %s", ErrParseHostFact, procCPUInfoPath)
	}
	return cores, nil
}

func (a *ResourceAdapter) detectHostRole(ctx context.Context) (HostRole, string, error) {
	res, err := a.runSystemctl(ctx, cmdIsActive, flagQuiet, "graphical.target")
	if err != nil {
		return "", "", err
	}
	if res.ExitCode == 0 {
		return RoleDesktop, "graphical.target active", nil
	}
	for _, dm := range displayManagers {
		dmRes, dmErr := a.runSystemctl(ctx, cmdIsActive, flagQuiet, dm)
		if dmErr != nil {
			return "", "", dmErr
		}
		if dmRes.ExitCode == 0 {
			return RoleDesktop, dm + " active", nil
		}
	}
	return RoleHeadless, "headless (no graphical target or display manager active)", nil
}

func (a *ResourceAdapter) probeOOMD(ctx context.Context) (OomdInfo, error) {
	available, err := a.oomdBinaryAvailable()
	if err != nil {
		return OomdInfo{}, err
	}
	if !available {
		return OomdInfo{Available: false}, nil
	}
	enRes, err := a.runSystemctl(ctx, cmdIsEnabled, oomdUnitName)
	if err != nil {
		return OomdInfo{}, err
	}
	enState := strings.TrimSpace(enRes.Stdout)
	enabled := isOOMDEnabledState(enState)

	actRes, err := a.runSystemctl(ctx, cmdIsActive, flagQuiet, oomdUnitName)
	if err != nil {
		return OomdInfo{}, err
	}
	active := actRes.ExitCode == 0

	overrides, err := a.DiscoverOOMDVendorOverrides(ctx)
	if err != nil {
		return OomdInfo{}, err
	}
	return OomdInfo{
		Available:       true,
		Enabled:         enabled,
		Active:          active,
		EnabledState:    enState,
		VendorOverrides: overrides,
	}, nil
}

func (a *ResourceAdapter) oomdBinaryAvailable() (bool, error) {
	return a.executableAvailable(oomdBinaryCandidates)
}

func (a *ResourceAdapter) executableAvailable(candidates []string) (bool, error) {
	for _, candidate := range candidates {
		realPath, err := a.resolve(candidate)
		if err != nil {
			return false, err
		}
		dir, err := platform.OpenDirNoFollow(filepath.Dir(realPath))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			continue
		}
		var st unix.Stat_t
		statErr := unix.Fstatat(int(dir.Fd()), filepath.Base(realPath), &st, unix.AT_SYMLINK_NOFOLLOW)
		_ = dir.Close()
		if statErr != nil {
			continue
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG && st.Mode&0o111 != 0 {
			return true, nil
		}
	}
	return false, nil
}

func (a *ResourceAdapter) regularFileAvailable(candidates []string) (bool, error) {
	for _, candidate := range candidates {
		realPath, err := a.resolve(candidate)
		if err != nil {
			return false, err
		}
		dir, err := platform.OpenDirNoFollow(filepath.Dir(realPath))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			continue
		}
		var st unix.Stat_t
		statErr := unix.Fstatat(int(dir.Fd()), filepath.Base(realPath), &st, unix.AT_SYMLINK_NOFOLLOW)
		_ = dir.Close()
		if statErr != nil {
			continue
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			return true, nil
		}
	}
	return false, nil
}

func (a *ResourceAdapter) probeSwap() (SwapInfo, error) {
	var info SwapInfo
	rawSwaps, err := a.readVirtualFile(procSwapsPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return SwapInfo{}, fmt.Errorf("%w: %w", ErrParseHostFact, err)
	}
	if err == nil {
		for _, line := range strings.Split(string(rawSwaps), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 3 || fields[0] == "Filename" {
				continue
			}
			sizeKiB, parseErr := strconv.ParseUint(fields[2], 10, 64)
			if parseErr != nil {
				return SwapInfo{}, fmt.Errorf("%w: invalid swap size %q in %s", ErrParseHostFact, fields[2], procSwapsPath)
			}
			if strings.HasPrefix(fields[0], zramDevPrefix) {
				info.ZramSwapCount++
				info.ZramSwapKiB += sizeKiB
			} else {
				info.DiskSwapCount++
				info.DiskSwapKiB += sizeKiB
			}
		}
	}
	info.TotalSwapKiB = info.DiskSwapKiB + info.ZramSwapKiB

	swappiness, avail, err := a.readSwappiness()
	if err != nil {
		return SwapInfo{}, err
	}
	info.Swappiness = swappiness
	info.SwappinessAvailable = avail

	zramAvail, err := a.executableAvailable(zramGeneratorCandidates)
	if err != nil {
		return SwapInfo{}, err
	}
	info.ZramGeneratorAvail = zramAvail
	return info, nil
}

// ReadSwappiness reads the live vm.swappiness integer from
// /proc/sys/vm/swappiness under the adapter root.
func (a *ResourceAdapter) ReadSwappiness(ctx context.Context) (int, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, fmt.Errorf("read vm.swappiness: %w", err)
	}
	return a.readSwappiness()
}

func (a *ResourceAdapter) readSwappiness() (int, bool, error) {
	raw, err := a.readVirtualFile(procSwappinessPath)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("%w: %w", ErrParseHostFact, err)
	}
	v, parseErr := parseSwappinessValue(strings.TrimSpace(string(raw)))
	if parseErr != nil {
		return 0, false, fmt.Errorf("%w: %w", ErrParseHostFact, parseErr)
	}
	return v, true, nil
}

func parseSwappinessValue(raw string) (int, error) {
	v, err := strconv.Atoi(raw)
	if err != nil || v < MinSwappiness || v > MaxSwappiness {
		return 0, fmt.Errorf("vm.swappiness must be %d..%d (got %q)", MinSwappiness, MaxSwappiness, raw)
	}
	return v, nil
}

func (a *ResourceAdapter) readProcMounts() ([]byte, error) {
	// On real Linux both /proc/mounts (-> self/mounts) and /proc/self (-> <pid>)
	// are symlinks, whereas /proc/<pid>/mounts is a real regular file with no
	// symlink components. Try /proc/<pid>/mounts first, then /proc/self/mounts
	// for fixtures with a concrete proc/self directory, and finally /proc/mounts
	// for synthetic fixtures that seed a plain file.
	candidates := []string{
		fmt.Sprintf("%s/%d/mounts", procRootPath, os.Getpid()),
		procSelfMountsPath,
		procMountsPath,
	}
	var lastErr error
	for _, path := range candidates {
		raw, err := a.readVirtualFile(path)
		if err == nil {
			return raw, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

func (a *ResourceAdapter) probeTmp() (TmpInfo, error) {
	info := TmpInfo{Source: TmpSourceNone}

	rawMounts, err := a.readProcMounts()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return TmpInfo{}, fmt.Errorf("%w: %w", ErrParseHostFact, err)
	}
	if err == nil {
		for _, line := range strings.Split(string(rawMounts), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 3 && fields[1] == tmpMountPoint {
				info.FSType = fields[2]
			}
		}
	}

	masked, localUnit, unsafeLink, err := inspectTmpMountMaskPath(a.canonRoot)
	if err != nil {
		return TmpInfo{}, err
	}
	info.Masked = masked
	info.UnsafeLink = unsafeLink

	if info.FSType != fsTypeTmpfs {
		return info, nil
	}
	info.IsTmpfs = true

	fstabHasTmp, err := a.fstabHasMount(tmpMountPoint)
	if err != nil {
		return TmpInfo{}, err
	}
	switch {
	case fstabHasTmp:
		info.Source = TmpSourceFstab
	case localUnit:
		info.Source = TmpSourceLocalUnit
	default:
		vendorTmp, vendErr := a.regularFileAvailable(vendorTmpMountCandidates)
		if vendErr != nil {
			return TmpInfo{}, vendErr
		}
		if vendorTmp {
			info.Source = TmpSourceTmpMount
		} else {
			info.Source = TmpSourceUnknown
		}
	}
	return info, nil
}

func (a *ResourceAdapter) fstabHasMount(mountPoint string) (bool, error) {
	raw, err := a.readVirtualFile(etcFstabPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrParseHostFact, err)
	}
	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == mountPoint {
			return true, nil
		}
	}
	return false, nil
}

// ReadTmpMaskState returns TmpMaskStateMasked when /etc/systemd/system/tmp.mount
// is symlinked to /dev/null, TmpMaskStateUnmasked when absent, or ErrUnsafePath
// when a local unit file or unexpected symlink exists at that path.
func (a *ResourceAdapter) ReadTmpMaskState(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("read tmp.mount mask state: %w", err)
	}
	masked, localUnit, unsafeLink, err := inspectTmpMountMaskPath(a.canonRoot)
	if err != nil {
		return "", err
	}
	if localUnit || unsafeLink {
		return "", fmt.Errorf("%w: %s is a local unit or unexpected symbolic link", ErrUnsafePath, TmpMountMaskPath)
	}
	if masked {
		return TmpMaskStateMasked, nil
	}
	return TmpMaskStateUnmasked, nil
}

func inspectTmpMountMaskPath(canonRoot string) (masked, localUnit, unsafeLink bool, err error) {
	realDir := etcSystemdSystem
	if canonRoot != "" {
		realDir = filepath.Join(canonRoot, etcSystemdSystem)
	}
	dir, openErr := platform.OpenDirNoFollow(realDir)
	if errors.Is(openErr, fs.ErrNotExist) {
		return false, false, false, nil
	}
	if errors.Is(openErr, platform.ErrPathLink) {
		return false, false, false, fmt.Errorf("%w: %s: %w", ErrUnsafePath, etcSystemdSystem, openErr)
	}
	if openErr != nil {
		return false, false, false, fmt.Errorf("open %s: %w", etcSystemdSystem, openErr)
	}
	defer func() { _ = dir.Close() }()

	var st unix.Stat_t
	if statErr := unix.Fstatat(int(dir.Fd()), tmpMountUnitName, &st, unix.AT_SYMLINK_NOFOLLOW); statErr != nil {
		if errors.Is(statErr, unix.ENOENT) {
			return false, false, false, nil
		}
		return false, false, false, fmt.Errorf("stat %s: %w", TmpMountMaskPath, statErr)
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		target, linkErr := readlinkAt(int(dir.Fd()), tmpMountUnitName)
		if linkErr != nil {
			return false, false, false, fmt.Errorf("readlink %s: %w", TmpMountMaskPath, linkErr)
		}
		if target == devNullTarget {
			return true, false, false, nil
		}
		return false, false, true, nil
	}
	return false, true, false, nil
}

func readlinkAt(dirFD int, name string) (string, error) {
	buf := make([]byte, 256)
	for {
		n, err := unix.Readlinkat(dirFD, name, buf)
		if err != nil {
			return "", fmt.Errorf("readlinkat %q: %w", name, err)
		}
		if n < len(buf) {
			return string(buf[:n]), nil
		}
		if len(buf) >= 4096 {
			return "", fmt.Errorf("%w: symlink target too long for %q", ErrUnsafePath, name)
		}
		buf = make([]byte, len(buf)*2)
	}
}

// DiskUsage returns filesystem space readings for each logical path. When a
// custom statfs function is installed via SetStatfsFunc, it is used instead of
// live unix.Statfs calls.
func (a *ResourceAdapter) DiskUsage(ctx context.Context, logicalPaths []string) ([]DiskUsage, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read disk usage: %w", err)
	}
	a.statfsMu.RLock()
	fn := a.statfsFn
	a.statfsMu.RUnlock()

	out := make([]DiskUsage, 0, len(logicalPaths))
	for _, p := range logicalPaths {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("read disk usage: %w", err)
		}
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return nil, fmt.Errorf("%w: %q must be a clean absolute path", ErrUnsafePath, p)
		}
		if fn != nil {
			u, err := fn(p)
			if err != nil {
				return nil, fmt.Errorf("disk usage %q: %w", p, err)
			}
			u.Path = p
			if u.TotalBytes > 0 && u.FreePercent == 0 && u.AvailBytes > 0 {
				u.FreePercent = float64(u.AvailBytes) * 100.0 / float64(u.TotalBytes)
			}
			out = append(out, u)
			continue
		}
		u, err := a.statfsPath(p)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

func (a *ResourceAdapter) statfsPath(logicalPath string) (DiskUsage, error) {
	realPath, err := a.resolve(logicalPath)
	if err != nil {
		return DiskUsage{}, err
	}
	target := realPath
	stop := a.canonRoot
	if stop == "" {
		stop = "/"
	}
	for {
		if _, statErr := os.Lstat(target); statErr == nil {
			break
		}
		if target == stop || target == "/" {
			break
		}
		target = filepath.Dir(target)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(target, &st); err != nil {
		return DiskUsage{}, fmt.Errorf("statfs %q: %w", logicalPath, err)
	}
	if st.Bsize <= 0 {
		return DiskUsage{}, fmt.Errorf("%w: non-positive block size for %q", ErrParseHostFact, logicalPath)
	}
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	avail := st.Bavail * bsize
	var freePct float64
	if total > 0 {
		freePct = float64(avail) * 100.0 / float64(total)
	}
	return DiskUsage{
		Path:        logicalPath,
		TotalBytes:  total,
		AvailBytes:  avail,
		FreePercent: freePct,
		FSID:        fmt.Sprintf("%v", st.Fsid),
	}, nil
}

// DiscoverOOMDVendorOverrides scans vendor systemd drop-in directories for
// *oomd*.conf files and returns the deduplicated sorted /etc/systemd/system
// override paths that replace them.
func (a *ResourceAdapter) DiscoverOOMDVendorOverrides(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("discover oomd vendor overrides: %w", err)
	}
	seen := map[string]bool{}
	var out []string
	for _, vendorRoot := range vendorSystemdRoots {
		for _, unitDir := range vendorOOMDUnitDirs {
			logicalDir := filepath.Join(vendorRoot, unitDir)
			realDir, err := a.resolve(logicalDir)
			if err != nil {
				return nil, err
			}
			dir, err := platform.OpenDirNoFollow(realDir)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if errors.Is(err, platform.ErrPathLink) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("open vendor dir %q: %w", logicalDir, err)
			}
			entries, readErr := dir.ReadDir(maxLineEntries)
			_ = dir.Close()
			if readErr != nil {
				return nil, fmt.Errorf("read vendor dir %q: %w", logicalDir, readErr)
			}
			for _, ent := range entries {
				name := ent.Name()
				if !strings.Contains(name, oomdMarker) || !strings.HasSuffix(name, confSuffix) {
					continue
				}
				if ent.Type()&fs.ModeSymlink != 0 || ent.IsDir() {
					continue
				}
				override := filepath.Join(etcSystemdSystem, unitDir, name)
				if !seen[override] {
					seen[override] = true
					out = append(out, override)
				}
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// ReloadManagers reloads the system systemd manager and, when active, the
// agent account's user manager.
func (a *ResourceAdapter) ReloadManagers(ctx context.Context, agentAccount string, uid int) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("reload systemd managers: %w", err)
	}
	if err := ValidateUnixAccount(agentAccount); err != nil {
		return err
	}
	res, err := a.runSystemctl(ctx, cmdDaemonReload)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: systemctl daemon-reload exited %d: %s",
			platform.ErrProviderCommandFailed, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	userSvc := fmt.Sprintf("user@%d.service", uid)
	activeRes, err := a.runSystemctl(ctx, cmdIsActive, flagQuiet, userSvc)
	if err != nil {
		return err
	}
	if activeRes.ExitCode != 0 {
		return nil
	}
	userRes, err := a.runSystemctl(ctx, flagUser, "--machine="+agentAccount+"@", cmdDaemonReload)
	if err != nil {
		return err
	}
	if userRes.ExitCode != 0 {
		return fmt.Errorf("%w: user manager daemon-reload for %s exited %d: %s",
			platform.ErrProviderCommandFailed, agentAccount, userRes.ExitCode, strings.TrimSpace(userRes.Stderr))
	}
	return nil
}

// EffectiveSliceProperties reads the effective systemd properties of
// agent-work.slice and agent.slice from the agent account's user manager.
func (a *ResourceAdapter) EffectiveSliceProperties(ctx context.Context, agentAccount string, uid int) (SliceProperties, error) {
	if err := ctx.Err(); err != nil {
		return SliceProperties{}, fmt.Errorf("read effective slice properties: %w", err)
	}
	if err := ValidateUnixAccount(agentAccount); err != nil {
		return SliceProperties{}, err
	}
	if err := a.checkCgroupControllers(ctx, uid); err != nil {
		return SliceProperties{}, err
	}
	workRes, err := a.runSystemctl(ctx, flagUser, "--machine="+agentAccount+"@", cmdShow, AgentWorkSliceName,
		"--property=MemoryHigh,MemoryMax,MemorySwapMax,TasksMax,CPUQuotaPerSecUSec,ManagedOOMMemoryPressure,ManagedOOMMemoryPressureLimit")
	if err != nil {
		return SliceProperties{}, err
	}
	if workRes.ExitCode != 0 {
		return SliceProperties{}, fmt.Errorf("%w: systemctl show %s exited %d", platform.ErrProviderCommandFailed, AgentWorkSliceName, workRes.ExitCode)
	}
	workProps := parseKeyValues(workRes.Stdout)

	parentRes, err := a.runSystemctl(ctx, flagUser, "--machine="+agentAccount+"@", cmdShow, AgentParentSliceName, "--property=CPUWeight")
	if err != nil {
		return SliceProperties{}, err
	}
	if parentRes.ExitCode != 0 {
		return SliceProperties{}, fmt.Errorf("%w: systemctl show %s exited %d", platform.ErrProviderCommandFailed, AgentParentSliceName, parentRes.ExitCode)
	}
	parentProps := parseKeyValues(parentRes.Stdout)

	memHigh, err := strconv.ParseUint(workProps["MemoryHigh"], 10, 64)
	if err != nil {
		return SliceProperties{}, fmt.Errorf("%w: MemoryHigh=%q", ErrParseHostFact, workProps["MemoryHigh"])
	}
	memMax, err := strconv.ParseUint(workProps["MemoryMax"], 10, 64)
	if err != nil {
		return SliceProperties{}, fmt.Errorf("%w: MemoryMax=%q", ErrParseHostFact, workProps["MemoryMax"])
	}
	var swapMax uint64
	switch rawSwap := workProps["MemorySwapMax"]; rawSwap {
	case "", infinityLiteral:
		swapMax = math.MaxUint64
	default:
		swapMax, err = strconv.ParseUint(rawSwap, 10, 64)
		if err != nil {
			return SliceProperties{}, fmt.Errorf("%w: MemorySwapMax=%q", ErrParseHostFact, rawSwap)
		}
	}
	tasksMax, err := strconv.ParseUint(workProps["TasksMax"], 10, 64)
	if err != nil {
		return SliceProperties{}, fmt.Errorf("%w: TasksMax=%q", ErrParseHostFact, workProps["TasksMax"])
	}
	quotaUSec, err := ParseSystemdTimespanUSec(workProps["CPUQuotaPerSecUSec"])
	if err != nil {
		return SliceProperties{}, fmt.Errorf("%w: CPUQuotaPerSecUSec=%q: %w", ErrParseHostFact, workProps["CPUQuotaPerSecUSec"], err)
	}
	cpuWeight, err := strconv.ParseUint(parentProps["CPUWeight"], 10, 64)
	if err != nil {
		return SliceProperties{}, fmt.Errorf("%w: CPUWeight=%q", ErrParseHostFact, parentProps["CPUWeight"])
	}
	return SliceProperties{
		MemoryHighBytes:          memHigh,
		MemoryMaxBytes:           memMax,
		MemorySwapMaxBytes:       swapMax,
		TasksMax:                 tasksMax,
		CPUQuotaPerSecUSec:       quotaUSec,
		CPUWeight:                cpuWeight,
		ManagedOOMMemoryPressure: workProps["ManagedOOMMemoryPressure"],
		ManagedOOMPressureLimit:  workProps["ManagedOOMMemoryPressureLimit"],
	}, nil
}

// ProcessesOutsideSlice scans /proc (under the adapter root) and returns every
// agent process owned by uid running outside agent-work.slice: claude, codex or
// grok* processes (by comm or first two cmdline arguments), or any process in
// an agent manager's pty slice (orca_ptys_*.slice).
func (a *ResourceAdapter) ProcessesOutsideSlice(ctx context.Context, uid int) ([]OutsideProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("inspect processes outside slice: %w", err)
	}
	realProc, err := a.resolve(procRootPath)
	if err != nil {
		return nil, err
	}
	procDir, err := platform.OpenDirNoFollow(realProc)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", procRootPath, err)
	}
	defer func() { _ = procDir.Close() }()

	entries, err := procDir.ReadDir(maxLineEntries)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", procRootPath, err)
	}
	var outside []OutsideProcess
	for _, ent := range entries {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("inspect processes outside slice: %w", err)
		}
		pid, parseErr := strconv.Atoi(ent.Name())
		if parseErr != nil || pid <= 0 {
			continue
		}
		proc, matched, inspectErr := inspectProcOutsideSlice(int(procDir.Fd()), ent.Name(), pid, uid)
		if inspectErr != nil {
			return nil, inspectErr
		}
		if matched {
			outside = append(outside, proc)
		}
	}
	slices.SortFunc(outside, func(x, y OutsideProcess) int {
		return x.PID - y.PID
	})
	return outside, nil
}

func inspectProcOutsideSlice(procDirFD int, pidName string, pid, wantUID int) (OutsideProcess, bool, error) {
	pidFD, err := unix.Openat(procDirFD, pidName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENOTDIR) {
			return OutsideProcess{}, false, nil
		}
		return OutsideProcess{}, false, nil
	}
	defer func() { _ = unix.Close(pidFD) }()

	statusRaw, err := readFileInDir(pidFD, "status", "/proc/"+pidName+"/status")
	if err != nil {
		return OutsideProcess{}, false, nil
	}
	realUID, ok := parseProcRealUID(string(statusRaw))
	if !ok || realUID != wantUID {
		return OutsideProcess{}, false, nil
	}
	cgroupRaw, err := readFileInDir(pidFD, "cgroup", "/proc/"+pidName+"/cgroup")
	if err != nil {
		return OutsideProcess{}, false, nil
	}
	cgroupPath := parseProcCgroupPath(string(cgroupRaw))
	if isInsideAgentWorkSlice(cgroupPath) {
		return OutsideProcess{}, false, nil
	}
	commRaw, _ := readFileInDir(pidFD, "comm", "/proc/"+pidName+"/comm")
	comm := strings.TrimSpace(string(commRaw))
	cmdlineRaw, _ := readFileInDir(pidFD, "cmdline", "/proc/"+pidName+"/cmdline")
	argv0, argv1 := parseFirstTwoArgv(cmdlineRaw)

	if !isAgentWorkProcess(comm, argv0, argv1, cgroupPath) {
		return OutsideProcess{}, false, nil
	}
	name := comm
	if name == "" {
		name = filepath.Base(argv0)
	}
	return OutsideProcess{
		PID:    pid,
		Name:   name,
		Cgroup: cgroupPath,
	}, true, nil
}

func parseProcRealUID(status string) (int, bool) {
	for _, line := range strings.Split(status, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "Uid:" {
			uid, err := strconv.Atoi(fields[1])
			if err != nil {
				return 0, false
			}
			return uid, true
		}
	}
	return 0, false
}

func parseProcCgroupPath(cgroup string) string {
	first, _, _ := strings.Cut(cgroup, "\n")
	first = strings.TrimSpace(first)
	if idx := strings.Index(first, "::"); idx >= 0 {
		return first[idx+2:]
	}
	parts := strings.SplitN(first, ":", 3)
	if len(parts) == 3 {
		return parts[2]
	}
	return first
}

func isInsideAgentWorkSlice(cgroupPath string) bool {
	return strings.Contains(cgroupPath, slicePathMarker+"/") || strings.HasSuffix(cgroupPath, slicePathMarker)
}

func parseFirstTwoArgv(cmdline []byte) (string, string) {
	parts := bytes.Split(cmdline, []byte{0})
	var argv0, argv1 string
	if len(parts) > 0 {
		argv0 = string(parts[0])
	}
	if len(parts) > 1 {
		argv1 = string(parts[1])
	}
	return argv0, argv1
}

func isAgentWorkProcess(comm, argv0, argv1, cgroupPath string) bool {
	if strings.Contains(cgroupPath, orcaPtySliceMarker) {
		return true
	}
	for _, candidate := range []string{comm, baseNameOrEmpty(argv0), baseNameOrEmpty(argv1)} {
		if candidate == "claude" || candidate == "codex" || strings.HasPrefix(candidate, "grok") {
			return true
		}
	}
	return false
}

func baseNameOrEmpty(s string) string {
	if s == "" {
		return ""
	}
	return filepath.Base(s)
}

// UserSliceOverrides inspects the user-level systemd unit and runtime control
// directories that outrank /etc/systemd/user/ and returns every override
// targeting agent-work.slice or agent.slice.
func (a *ResourceAdapter) UserSliceOverrides(ctx context.Context, agentHome string, uid int) ([]UserOverride, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("inspect user slice overrides: %w", err)
	}
	if !filepath.IsAbs(agentHome) || filepath.Clean(agentHome) != agentHome {
		return nil, fmt.Errorf("%w: agent home %q must be a clean absolute path", ErrUnsafePath, agentHome)
	}
	searchDirs := []string{
		filepath.Join(agentHome, ".config", "systemd", "user"),
		filepath.Join(agentHome, ".config", "systemd", "user.control"),
		filepath.Join(defaultRunUser, strconv.Itoa(uid), "systemd", "user"),
		filepath.Join(defaultRunUser, strconv.Itoa(uid), "systemd", "user.control"),
	}
	var found []UserOverride
	for _, logicalDir := range searchDirs {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("inspect user slice overrides: %w", err)
		}
		realDir, err := a.resolve(logicalDir)
		if err != nil {
			return nil, err
		}
		dir, err := platform.OpenDirNoFollow(realDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if errors.Is(err, platform.ErrPathLink) {
			found = append(found, UserOverride{Path: logicalDir, Unit: AgentWorkSliceName})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("open user override dir %q: %w", logicalDir, err)
		}
		entries, readErr := dir.ReadDir(maxLineEntries)
		_ = dir.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read user override dir %q: %w", logicalDir, readErr)
		}
		for _, ent := range entries {
			name := ent.Name()
			switch {
			case strings.HasPrefix(name, agentWorkPrefix):
				found = append(found, UserOverride{
					Path: filepath.Join(logicalDir, name),
					Unit: AgentWorkSliceName,
				})
			case strings.HasPrefix(name, agentParentPrefix):
				found = append(found, UserOverride{
					Path: filepath.Join(logicalDir, name),
					Unit: AgentParentSliceName,
				})
			}
		}
	}
	slices.SortFunc(found, func(x, y UserOverride) int {
		return strings.Compare(x.Path, y.Path)
	})
	return found, nil
}

// ParseOomdState decodes a canonical systemd-oomd state value into enabled and
// active booleans.
func ParseOomdState(val string) (enabled, active, ok bool) {
	switch val {
	case OomdStateEnabledActive:
		return true, true, true
	case OomdStateEnabledInactive:
		return true, false, true
	case OomdStateDisabledActive:
		return false, true, true
	case OomdStateDisabledInactive:
		return false, false, true
	default:
		return false, false, false
	}
}

// CanonicalOomdState formats enabled and active booleans as a canonical state string.
func CanonicalOomdState(enabled, active bool) string {
	switch {
	case enabled && active:
		return OomdStateEnabledActive
	case enabled && !active:
		return OomdStateEnabledInactive
	case !enabled && active:
		return OomdStateDisabledActive
	default:
		return OomdStateDisabledInactive
	}
}

func isOOMDEnabledState(raw string) bool {
	switch raw {
	case stateEnabled, stateEnabledRuntime, stateStatic, stateAlias:
		return true
	default:
		return false
	}
}

// OomdServiceProvider manages systemd-oomd.service enablement and running state
// as a contract.StateProvider.
type OomdServiceProvider struct {
	Runner    platform.CommandRunner
	Systemctl string
}

var _ contract.StateProvider = (*OomdServiceProvider)(nil)

// NewOomdServiceProvider creates an OomdServiceProvider wired to runner and
// systemctlBin (defaulting to /usr/bin/systemctl).
func NewOomdServiceProvider(runner platform.CommandRunner, systemctlBin string) *OomdServiceProvider {
	if systemctlBin == "" {
		systemctlBin = defaultSystemctlBin
	}
	return &OomdServiceProvider{
		Runner:    runner,
		Systemctl: systemctlBin,
	}
}

// Name returns ProviderOOMD.
func (p *OomdServiceProvider) Name() contract.StateProviderName {
	return ProviderOOMD
}

func (p *OomdServiceProvider) bin() string {
	if p.Systemctl != "" {
		return p.Systemctl
	}
	return defaultSystemctlBin
}

func (p *OomdServiceProvider) runner(ctx context.Context) platform.CommandRunner {
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		return r
	}
	if p.Runner != nil {
		return p.Runner
	}
	return platform.OSCommandRunner{}
}

func (p *OomdServiceProvider) run(ctx context.Context, args ...string) (platform.ExecResult, error) {
	argv := append([]string{p.bin()}, args...)
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: argv,
		Env:  []string{supervisorPath, hostnamectlLocaleEnv},
	})
	if err != nil {
		return res, fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
	}
	return res, nil
}

// Read returns the canonical enabled/active state of systemd-oomd.service.
func (p *OomdServiceProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if err := ctx.Err(); err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	if key != OomdServiceStateKey {
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	enRes, err := p.run(ctx, cmdIsEnabled, oomdUnitName)
	if err != nil {
		return contract.State{}, err
	}
	enabled := isOOMDEnabledState(strings.TrimSpace(enRes.Stdout))
	actRes, err := p.run(ctx, cmdIsActive, flagQuiet, oomdUnitName)
	if err != nil {
		return contract.State{}, err
	}
	active := actRes.ExitCode == 0
	return contract.State{Value: CanonicalOomdState(enabled, active)}, nil
}

// Write sets systemd-oomd.service to the requested enabled/active state.
func (p *OomdServiceProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	if key != OomdServiceStateKey {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	wantEnabled, wantActive, ok := ParseOomdState(want.Value)
	if !ok {
		return fmt.Errorf("%w: unsupported systemd-oomd state %q", platform.ErrInvalidStateValue, want.Value)
	}
	return p.applyState(ctx, wantEnabled, wantActive)
}

func (p *OomdServiceProvider) applyState(ctx context.Context, wantEnabled, wantActive bool) error {
	switch {
	case wantEnabled && wantActive:
		res, err := p.run(ctx, cmdEnable, flagNow, oomdUnitName)
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("%w: systemctl enable --now %s exited %d: %s",
				platform.ErrProviderCommandFailed, oomdUnitName, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
	case !wantEnabled && !wantActive:
		res, err := p.run(ctx, cmdDisable, flagNow, oomdUnitName)
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("%w: systemctl disable --now %s exited %d: %s",
				platform.ErrProviderCommandFailed, oomdUnitName, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
	case wantEnabled && !wantActive:
		if res, err := p.run(ctx, cmdEnable, oomdUnitName); err != nil {
			return err
		} else if res.ExitCode != 0 {
			return fmt.Errorf("%w: systemctl enable %s exited %d", platform.ErrProviderCommandFailed, oomdUnitName, res.ExitCode)
		}
		if res, err := p.run(ctx, cmdStop, oomdUnitName); err != nil {
			return err
		} else if res.ExitCode != 0 {
			return fmt.Errorf("%w: systemctl stop %s exited %d", platform.ErrProviderCommandFailed, oomdUnitName, res.ExitCode)
		}
	case !wantEnabled && wantActive:
		if res, err := p.run(ctx, cmdDisable, oomdUnitName); err != nil {
			return err
		} else if res.ExitCode != 0 {
			return fmt.Errorf("%w: systemctl disable %s exited %d", platform.ErrProviderCommandFailed, oomdUnitName, res.ExitCode)
		}
		if res, err := p.run(ctx, cmdStart, oomdUnitName); err != nil {
			return err
		} else if res.ExitCode != 0 {
			return fmt.Errorf("%w: systemctl start %s exited %d", platform.ErrProviderCommandFailed, oomdUnitName, res.ExitCode)
		}
	}
	return nil
}

type oomdSnapshot struct {
	Version int    `json:"version"`
	State   string `json:"state"`
}

// Snapshot captures the current systemd-oomd.service state for Restore.
func (p *OomdServiceProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", p.Name(), err)
	}
	cur, err := p.Read(ctx, OomdServiceStateKey)
	if err != nil {
		return contract.Snapshot{}, err
	}
	data, err := json.Marshal(oomdSnapshot{
		Version: oomdSnapshotVer,
		State:   cur.Value,
	})
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal %s snapshot: %w", p.Name(), err)
	}
	return contract.Snapshot{Provider: p.Name(), Data: data}, nil
}

// Restore returns systemd-oomd.service to the state captured in s.
func (p *OomdServiceProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("restore %s: %w", p.Name(), err)
	}
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	var snap oomdSnapshot
	dec := json.NewDecoder(bytes.NewReader(s.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if snap.Version != oomdSnapshotVer {
		return fmt.Errorf("%w: unsupported snapshot version %d", platform.ErrCorruptSnapshot, snap.Version)
	}
	enabled, active, ok := ParseOomdState(snap.State)
	if !ok {
		return fmt.Errorf("%w: invalid snapshot state %q", platform.ErrCorruptSnapshot, snap.State)
	}
	return p.applyState(ctx, enabled, active)
}

// ParseSystemdTimespanUSec parses a systemd timespan string (such as "14s",
// "1min", "2min 4s", "500ms", "250us") into microseconds.
func ParseSystemdTimespanUSec(raw string) (uint64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == infinityLiteral {
		return 0, fmt.Errorf("%w: invalid systemd timespan %q", ErrParseHostFact, raw)
	}
	var total uint64
	tokens := strings.Fields(s)
	for _, tok := range tokens {
		split := 0
		hasDot := false
		for split < len(tok) {
			r := rune(tok[split])
			if unicode.IsDigit(r) {
				split++
				continue
			}
			if r == '.' && !hasDot {
				hasDot = true
				split++
				continue
			}
			break
		}
		if split == 0 || split == len(tok) {
			return 0, fmt.Errorf("%w: malformed timespan token %q", ErrParseHostFact, tok)
		}
		numStr := tok[:split]
		unit := tok[split:]
		mult, ok := systemdTimeUnitUSec(unit)
		if !ok {
			return 0, fmt.Errorf("%w: unknown timespan unit %q", ErrParseHostFact, unit)
		}
		val, err := parseDecimalTimespan(numStr, mult)
		if err != nil {
			return 0, fmt.Errorf("%w: %q: %w", ErrParseHostFact, tok, err)
		}
		if total > ^uint64(0)-val {
			return 0, fmt.Errorf("%w: timespan overflow %q", ErrParseHostFact, raw)
		}
		total += val
	}
	return total, nil
}

func systemdTimeUnitUSec(unit string) (uint64, bool) {
	switch unit {
	case "us", "usec":
		return 1, true
	case "ms", "msec":
		return 1_000, true
	case "s", "sec", "second", "seconds":
		return 1_000_000, true
	case "m", "min", "minute", "minutes":
		return 60_000_000, true
	case "h", "hr", "hour", "hours":
		return 3_600_000_000, true
	default:
		return 0, false
	}
}

func parseDecimalTimespan(numStr string, mult uint64) (uint64, error) {
	intPart, fracPart, hasDot := strings.Cut(numStr, ".")
	if intPart == "" {
		return 0, fmt.Errorf("missing integer digits in %q", numStr)
	}
	whole, err := strconv.ParseUint(intPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse integer %q: %w", intPart, err)
	}
	if whole > ^uint64(0)/mult {
		return 0, fmt.Errorf("integer overflow in %q", numStr)
	}
	out := whole * mult
	if !hasDot || fracPart == "" {
		return out, nil
	}
	scale := mult
	for _, r := range fracPart {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("invalid fraction %q", fracPart)
		}
		digit := uint64(r - '0')
		if scale < 10 {
			break
		}
		scale /= 10
		add := digit * scale
		if out > ^uint64(0)-add {
			return 0, fmt.Errorf("fraction overflow in %q", numStr)
		}
		out += add
	}
	return out, nil
}

func tokenSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, tok := range strings.Fields(s) {
		out[tok] = true
	}
	return out
}

func parseKeyValues(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			out[k] = v
		}
	}
	return out
}

func canonicaliseOptionalRoot(root string) (string, error) {
	if root == "" {
		return "", nil
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return "", fmt.Errorf("%w: root %q must be a clean absolute path", ErrUnsafePath, root)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve root %q: %w", root, err)
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat root %q: %w", resolved, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: root %q is not a directory", ErrUnsafePath, resolved)
	}
	return resolved, nil
}

// SysctlProvider manages live Linux vm.swappiness kernel state through
// /proc/sys/vm/swappiness as a contract.StateProvider under contract.ProviderSysctl.
type SysctlProvider struct {
	canonRoot string
}

var _ contract.StateProvider = (*SysctlProvider)(nil)

// NewSysctlProvider creates a SysctlProvider rooted at root (or the real host
// when root is empty).
func NewSysctlProvider(root string) (*SysctlProvider, error) {
	canon, err := canonicaliseOptionalRoot(root)
	if err != nil {
		return nil, err
	}
	return &SysctlProvider{canonRoot: canon}, nil
}

// Name returns contract.ProviderSysctl.
func (*SysctlProvider) Name() contract.StateProviderName {
	return contract.ProviderSysctl
}

func (p *SysctlProvider) swappinessPath() string {
	if p.canonRoot == "" {
		return procSwappinessPath
	}
	return filepath.Join(p.canonRoot, procSwappinessPath)
}

// Read returns the current live vm.swappiness value.
func (p *SysctlProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if err := ctx.Err(); err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	if key != SwappinessSysctlStateKey {
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	realPath := p.swappinessPath()
	dir, err := platform.OpenDirNoFollow(filepath.Dir(realPath))
	if err != nil {
		if errors.Is(err, platform.ErrPathLink) {
			return contract.State{}, fmt.Errorf("%w: %s: %w", ErrUnsafePath, procSwappinessPath, err)
		}
		return contract.State{}, fmt.Errorf("open %s: %w", filepath.Dir(procSwappinessPath), err)
	}
	defer func() { _ = dir.Close() }()

	raw, err := readFileInDir(int(dir.Fd()), filepath.Base(realPath), procSwappinessPath)
	if err != nil {
		return contract.State{}, err
	}
	v, err := parseSwappinessValue(strings.TrimSpace(string(raw)))
	if err != nil {
		return contract.State{}, fmt.Errorf("%w: %w", ErrParseHostFact, err)
	}
	return contract.State{Value: strconv.Itoa(v)}, nil
}

// Write sets the live vm.swappiness kernel parameter without following symlinks.
func (p *SysctlProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	if key != SwappinessSysctlStateKey {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	v, err := parseSwappinessValue(strings.TrimSpace(want.Value))
	if err != nil {
		return fmt.Errorf("%w: %w", platform.ErrInvalidStateValue, err)
	}
	realPath := p.swappinessPath()
	dir, err := platform.OpenDirNoFollow(filepath.Dir(realPath))
	if err != nil {
		if errors.Is(err, platform.ErrPathLink) {
			return fmt.Errorf("%w: %s: %w", ErrUnsafePath, procSwappinessPath, err)
		}
		return fmt.Errorf("open %s: %w", filepath.Dir(procSwappinessPath), err)
	}
	defer func() { _ = dir.Close() }()

	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(realPath),
		unix.O_WRONLY|unix.O_TRUNC|unix.O_NOFOLLOW|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return fmt.Errorf("%w: %s is a symbolic link", ErrUnsafePath, procSwappinessPath)
		}
		return fmt.Errorf("open %s for write: %w", procSwappinessPath, err)
	}
	f := os.NewFile(uintptr(fd), realPath)
	defer func() { _ = f.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("fstat %s: %w", procSwappinessPath, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("%w: %s is not a regular file", ErrUnsafePath, procSwappinessPath)
	}
	if _, err := io.WriteString(f, strconv.Itoa(v)+"\n"); err != nil {
		return fmt.Errorf("write %s: %w", procSwappinessPath, err)
	}
	return nil
}

type sysctlSnapshot struct {
	Version int               `json:"version"`
	Key     contract.StateKey `json:"key"`
	Value   string            `json:"value"`
}

// Snapshot captures the current live vm.swappiness value for Restore.
func (p *SysctlProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", p.Name(), err)
	}
	cur, err := p.Read(ctx, SwappinessSysctlStateKey)
	if err != nil {
		return contract.Snapshot{}, err
	}
	data, err := json.Marshal(sysctlSnapshot{
		Version: sysctlSnapshotVer,
		Key:     SwappinessSysctlStateKey,
		Value:   cur.Value,
	})
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal %s snapshot: %w", p.Name(), err)
	}
	return contract.Snapshot{Provider: p.Name(), Data: data}, nil
}

// Restore returns live vm.swappiness to the value captured in s.
func (p *SysctlProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("restore %s: %w", p.Name(), err)
	}
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	var snap sysctlSnapshot
	dec := json.NewDecoder(bytes.NewReader(s.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if snap.Version != sysctlSnapshotVer || snap.Key != SwappinessSysctlStateKey {
		return fmt.Errorf("%w: unsupported sysctl snapshot version %d key %q", platform.ErrCorruptSnapshot, snap.Version, snap.Key)
	}
	if _, err := parseSwappinessValue(snap.Value); err != nil {
		return fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	return p.Write(ctx, SwappinessSysctlStateKey, contract.State{Value: snap.Value})
}

// UnitMaskProvider manages systemd unit masks (specifically /etc/systemd/system/tmp.mount
// symlinked to /dev/null) as a contract.StateProvider under contract.ProviderUnitMasks.
type UnitMaskProvider struct {
	canonRoot string
}

var _ contract.StateProvider = (*UnitMaskProvider)(nil)

// NewUnitMaskProvider creates a UnitMaskProvider rooted at root (or the real
// host when root is empty).
func NewUnitMaskProvider(root string) (*UnitMaskProvider, error) {
	canon, err := canonicaliseOptionalRoot(root)
	if err != nil {
		return nil, err
	}
	return &UnitMaskProvider{canonRoot: canon}, nil
}

// Name returns contract.ProviderUnitMasks.
func (*UnitMaskProvider) Name() contract.StateProviderName {
	return contract.ProviderUnitMasks
}

// Read returns TmpMaskStateMasked or TmpMaskStateUnmasked for tmp.mount.
func (p *UnitMaskProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if err := ctx.Err(); err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	if key != TmpMountMaskStateKey {
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	masked, localUnit, unsafeLink, err := inspectTmpMountMaskPath(p.canonRoot)
	if err != nil {
		return contract.State{}, err
	}
	if localUnit || unsafeLink {
		return contract.State{}, fmt.Errorf("%w: %s is a local unit or unexpected symbolic link", ErrUnsafePath, TmpMountMaskPath)
	}
	if masked {
		return contract.State{Value: TmpMaskStateMasked}, nil
	}
	return contract.State{Value: TmpMaskStateUnmasked}, nil
}

// Write masks or unmasks tmp.mount without disturbing local unit files or
// unexpected symlinks.
func (p *UnitMaskProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	if key != TmpMountMaskStateKey {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	if want.Value != TmpMaskStateMasked && want.Value != TmpMaskStateUnmasked {
		return fmt.Errorf("%w: unsupported unit mask state %q", platform.ErrInvalidStateValue, want.Value)
	}
	masked, localUnit, unsafeLink, err := inspectTmpMountMaskPath(p.canonRoot)
	if err != nil {
		return err
	}
	if localUnit || unsafeLink {
		return fmt.Errorf("%w: %s is a local unit or unexpected symbolic link", ErrUnsafePath, TmpMountMaskPath)
	}

	realDir := etcSystemdSystem
	if p.canonRoot != "" {
		realDir = filepath.Join(p.canonRoot, etcSystemdSystem)
	}

	if want.Value == TmpMaskStateMasked {
		if masked {
			return nil
		}
		helper := &ResourceAdapter{canonRoot: p.canonRoot}
		if err := helper.EnsureDir(ctx, etcSystemdSystem, 0o755); err != nil {
			return fmt.Errorf("ensure %s: %w", etcSystemdSystem, err)
		}
		dir, err := platform.OpenDirNoFollow(realDir)
		if err != nil {
			return fmt.Errorf("open %s: %w", etcSystemdSystem, err)
		}
		defer func() { _ = dir.Close() }()
		if err := unix.Symlinkat(devNullTarget, int(dir.Fd()), tmpMountUnitName); err != nil {
			return fmt.Errorf("mask %s: %w", TmpMountMaskPath, err)
		}
		_ = dir.Sync()
		return nil
	}

	// Unmask: remove the /dev/null symlink.
	if !masked {
		return nil
	}
	dir, err := platform.OpenDirNoFollow(realDir)
	if err != nil {
		return fmt.Errorf("open %s: %w", etcSystemdSystem, err)
	}
	defer func() { _ = dir.Close() }()
	if err := unix.Unlinkat(int(dir.Fd()), tmpMountUnitName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("unmask %s: %w", TmpMountMaskPath, err)
	}
	_ = dir.Sync()
	return nil
}

type unitMaskSnapshot struct {
	Version int    `json:"version"`
	Unit    string `json:"unit"`
	State   string `json:"state"`
}

// Snapshot captures the current tmp.mount mask state for Restore.
func (p *UnitMaskProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", p.Name(), err)
	}
	cur, err := p.Read(ctx, TmpMountMaskStateKey)
	if err != nil {
		return contract.Snapshot{}, err
	}
	data, err := json.Marshal(unitMaskSnapshot{
		Version: unitMaskSnapshotVer,
		Unit:    tmpMountUnitName,
		State:   cur.Value,
	})
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal %s snapshot: %w", p.Name(), err)
	}
	return contract.Snapshot{Provider: p.Name(), Data: data}, nil
}

// Restore returns tmp.mount to the mask state captured in s.
func (p *UnitMaskProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("restore %s: %w", p.Name(), err)
	}
	if s.Provider != p.Name() {
		return fmt.Errorf("%w: snapshot for %q cannot restore %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, p.Name())
	}
	var snap unitMaskSnapshot
	dec := json.NewDecoder(bytes.NewReader(s.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if snap.Version != unitMaskSnapshotVer || snap.Unit != tmpMountUnitName {
		return fmt.Errorf("%w: unsupported unit-mask snapshot version %d unit %q", platform.ErrCorruptSnapshot, snap.Version, snap.Unit)
	}
	if snap.State != TmpMaskStateMasked && snap.State != TmpMaskStateUnmasked {
		return fmt.Errorf("%w: invalid unit-mask snapshot state %q", platform.ErrCorruptSnapshot, snap.State)
	}
	return p.Write(ctx, TmpMountMaskStateKey, contract.State{Value: snap.State})
}
