package linux

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	// MinSystemdVersionForOOMD is the earliest systemd version supporting
	// systemd-oomd on user units (ADR 0005 section 7a).
	MinSystemdVersionForOOMD = 248

	agentWorkSliceUnit      = "agent-work.slice"
	agentParentUnit         = "agent.slice"
	agentPrefixSliceDropDir = "agent-.slice.d"
	topLevelSliceDropDir    = "slice.d"
	userSliceDropInFile     = "50-agent-workstation.conf"
	sectionService          = OOMDSectionService
	sectionSlice            = OOMDSectionSlice
	orcaPTYSliceMarker      = "/orca_ptys_"

	systemdActiveStateReloading    = "reloading"
	systemdActiveStateFailed       = "failed"
	systemdActiveStateActivating   = "activating"
	systemdActiveStateDeactivating = "deactivating"
)

var (
	// ErrResourceHostInvalid reports a missing or invalid Linux host fact.
	ErrResourceHostInvalid = errors.New("invalid linux resource host state")
	// ErrInvalidTimespan reports a malformed systemd timespan string.
	ErrInvalidTimespan = errors.New("invalid systemd timespan")

	reTimespanToken = regexp.MustCompile(`^([0-9]{1,12})(?:\.([0-9]{1,6}))?(us|ms|s|min|h|d|w)$`)
	reProcCPU       = regexp.MustCompile(`^processor\s*:`)
)

// AccountInfo holds the resolved account metadata for a target user.
type AccountInfo struct {
	Name    string
	UID     int
	HomeDir string
}

// ResourceHostFacts holds the live Linux facts read at plan/verify time.
type ResourceHostFacts struct {
	SystemdRunning    bool
	SystemdVersion    int
	Controllers       []string
	Delegated         []string
	TotalRAMKiB       uint64
	CPUCores          int
	Desktop           bool
	DesktopReason     string
	Account           AccountInfo
	OOMDAvailable     bool
	OOMDEnabled       bool
	OOMDActive        bool
	OOMDVendorDropIns []OOMDVendorDropIn
	UserManagerActive bool
}

// FileSnapshot describes a path inspected without following symlinks.
type FileSnapshot struct {
	Exists  bool
	Regular bool
	Symlink bool
	Dir     bool
	Mode    fs.FileMode
	Data    []byte
}

// EffectiveSliceState holds the runtime properties reported by systemd for
// agent-work.slice, its parent agent.slice, and the system user-<uid>.slice.
type EffectiveSliceState struct {
	AvailableControllers []string
	DelegatedControllers []string
	WorkProperties       map[string]string
	ParentProperties     map[string]string
	UserSliceProperties  map[string]string
	WorkReadErr          string
	ParentReadErr        string
	UserSliceReadErr     string
}

// ProcessOutsideSlice identifies an agent process running outside
// agent-work.slice.
type ProcessOutsideSlice struct {
	PID    int
	Name   string
	Cgroup string
}

// ResourceAdapter reads Linux resource-policy host facts, inspects /proc and
// user-level systemd overrides, and queries systemd via CommandRunner.
type ResourceAdapter struct {
	// Root redirects every host path under a test root when non-empty.
	Root string
	// CgroupRoot overrides the cgroup v2 hierarchy root (default Root + /sys/fs/cgroup).
	CgroupRoot string
	// Runner executes systemctl; nil uses platform.OSCommandRunner{}.
	Runner platform.CommandRunner
	// Systemctl is the absolute path to systemctl; empty uses /usr/bin/systemctl.
	Systemctl string
	// AccountLookup resolves a Unix account name; nil uses os/user.Lookup.
	AccountLookup func(name string) (AccountInfo, error)
	// AccountLookupByUID resolves a Unix UID; nil uses os/user.LookupId.
	AccountLookupByUID func(uid int) (AccountInfo, error)
	// FileOwner returns the UID/GID to assign when writing unit files.
	FileOwner func() contract.Owner
}

// SystemctlBin returns the configured systemctl binary path.
func (a *ResourceAdapter) SystemctlBin() string {
	if a.Systemctl != "" {
		return a.Systemctl
	}
	return defaultSystemctlBin
}

func (a *ResourceAdapter) runner(ctx context.Context) platform.CommandRunner {
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		return r
	}
	if a.Runner != nil {
		return a.Runner
	}
	return platform.OSCommandRunner{}
}

func (a *ResourceAdapter) real(path string) string {
	if a.Root == "" {
		return path
	}
	return filepath.Join(a.Root, path)
}

// Owner returns the contract.Owner for newly written systemd unit files.
func (a *ResourceAdapter) Owner() contract.Owner {
	if a.FileOwner != nil {
		return a.FileOwner()
	}
	if a.Root != "" {
		return contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	}
	return contract.Owner{UID: 0, GID: 0}
}

// LookupAccount resolves name to its UID and home directory.
func (a *ResourceAdapter) LookupAccount(name string) (AccountInfo, error) {
	if a.AccountLookup != nil {
		return a.AccountLookup(name)
	}
	u, err := user.Lookup(name)
	if err != nil {
		return AccountInfo{}, fmt.Errorf("lookup account %q: %w", name, err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return AccountInfo{}, fmt.Errorf("parse uid %q for %q: %w", u.Uid, name, err)
	}
	return AccountInfo{Name: u.Username, UID: uid, HomeDir: u.HomeDir}, nil
}

// LookupAccountByUID resolves uid to its account name and home directory.
func (a *ResourceAdapter) LookupAccountByUID(uid int) (AccountInfo, error) {
	if a.AccountLookupByUID != nil {
		return a.AccountLookupByUID(uid)
	}
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return AccountInfo{}, fmt.Errorf("lookup uid %d: %w", uid, err)
	}
	return AccountInfo{Name: u.Username, UID: uid, HomeDir: u.HomeDir}, nil
}

// UserManagerActive reports whether user@<uid>.service is currently active.
func (a *ResourceAdapter) UserManagerActive(ctx context.Context, uid int) bool {
	active, err := a.UserManagerState(ctx, uid)
	return err == nil && active
}

// UserManagerState queries the live system manager for user@<uid>.service's
// active state, distinguishing genuine inactivity (inactive, dead, failed,
// deactivating, activating) from a probe failure (runner error, dbus failure,
// or unexpected systemctl output).
func (a *ResourceAdapter) UserManagerState(ctx context.Context, uid int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("probe user@%d.service state: %w", uid, err)
	}
	unit := fmt.Sprintf("user@%d.service", uid)
	res, err := a.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{a.SystemctlBin(), systemctlIsActive, doubleDashArg, unit},
		Env:  systemdEnv(),
	})
	if err != nil {
		return false, fmt.Errorf("systemctl is-active %s: %w", unit, err)
	}
	state := strings.TrimSpace(res.Stdout)
	switch state {
	case systemdActiveStateActive, systemdActiveStateReloading:
		return true, nil
	case systemdActiveStateInactive, "dead", systemdActiveStateFailed, systemdActiveStateDeactivating, systemdActiveStateActivating, "maintenance":
		return false, nil
	default:
		return false, fmt.Errorf("%w: systemctl is-active %s exited %d (stdout=%q stderr=%q)",
			ErrResourceHostInvalid, unit, res.ExitCode, state, strings.TrimSpace(res.Stderr))
	}
}

// DiscoverUserSliceDropIns scans /etc/systemd/system for existing managed
// user-<uid>.slice.d/50-agent-workstation.conf drop-ins without following
// symlinks, returning their sorted logical paths.
func (a *ResourceAdapter) DiscoverUserSliceDropIns(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("discover user slice drop-ins: %w", err)
	}
	const sysDir = "/etc/systemd/system"
	entries, err := os.ReadDir(a.real(sysDir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", sysDir, err)
	}
	var out []string
	for _, ent := range entries {
		name := ent.Name()
		if !isUserSliceDropInDirName(name) {
			continue
		}
		logical := filepath.Join(sysDir, name, userSliceDropInFile)
		if _, err := os.Lstat(a.real(logical)); err == nil {
			out = append(out, logical)
		}
	}
	slices.Sort(out)
	return out, nil
}

func isUserSliceDropInDirName(name string) bool {
	trimmed, ok := strings.CutPrefix(name, "user-")
	if !ok {
		return false
	}
	digits, ok := strings.CutSuffix(trimmed, ".slice.d")
	if !ok || digits == "" {
		return false
	}
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

// DiscoverOOMDVendorDropIns scans vendor systemd directories for oomd drop-ins
// targeting user@.service or -.slice, returning their sorted /etc override paths.
func (a *ResourceAdapter) DiscoverOOMDVendorDropIns(ctx context.Context) ([]OOMDVendorDropIn, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("discover oomd vendor drop-ins: %w", err)
	}
	if !a.oomdAvailable() {
		return nil, nil
	}
	seen := map[string]OOMDVendorDropIn{}
	vendorRoots := []string{vendorSystemdUsr, vendorSystemdLib}
	unitDirs := []struct {
		dir     string
		section string
	}{
		{dir: rootSliceDropDir, section: sectionSlice},
		{dir: userServiceDropDir, section: sectionService},
	}
	for _, vroot := range vendorRoots {
		for _, udir := range unitDirs {
			entries, err := os.ReadDir(a.real(filepath.Join(vroot, udir.dir)))
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("read %s/%s: %w", vroot, udir.dir, err)
			}
			for _, ent := range entries {
				name := ent.Name()
				if ent.IsDir() || !strings.Contains(name, "oomd") || !strings.HasSuffix(name, ".conf") {
					continue
				}
				overridePath := filepath.Join("/etc/systemd/system", udir.dir, name)
				if _, exists := seen[overridePath]; !exists {
					seen[overridePath] = OOMDVendorDropIn{
						OverridePath: overridePath,
						Section:      udir.section,
					}
				}
			}
		}
	}
	out := make([]OOMDVendorDropIn, 0, len(seen))
	for _, item := range seen {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OverridePath < out[j].OverridePath })
	return out, nil
}

func (a *ResourceAdapter) oomdAvailable() bool {
	for _, candidate := range []string{"/usr/lib/systemd/systemd-oomd", "/lib/systemd/systemd-oomd"} {
		info, err := os.Stat(a.real(candidate))
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}

// HostFacts collects the live Linux facts needed to plan and apply resource limits.
func (a *ResourceAdapter) HostFacts(ctx context.Context, agentAccount string) (ResourceHostFacts, error) {
	if err := ctx.Err(); err != nil {
		return ResourceHostFacts{}, fmt.Errorf("host facts: %w", err)
	}
	var facts ResourceHostFacts

	if info, err := os.Stat(a.real("/run/systemd/system")); err == nil && info.IsDir() {
		facts.SystemdRunning = true
	}
	if ver, err := a.readSystemdVersion(ctx); err == nil {
		facts.SystemdVersion = ver
	}
	if ctrls, err := a.readCgroupControllers(); err == nil {
		facts.Controllers = ctrls
	}
	acc, err := a.LookupAccount(agentAccount)
	if err != nil {
		return ResourceHostFacts{}, err
	}
	facts.Account = acc

	if del, err := a.readDelegatedControllers(ctx, acc.UID); err == nil {
		facts.Delegated = del
	}
	ramKiB, err := a.readMemTotalKiB()
	if err != nil {
		return ResourceHostFacts{}, err
	}
	facts.TotalRAMKiB = ramKiB

	cores, err := a.readCPUCores()
	if err != nil {
		return ResourceHostFacts{}, err
	}
	facts.CPUCores = cores

	facts.Desktop, facts.DesktopReason = a.detectDesktop(ctx)
	facts.OOMDAvailable = a.oomdAvailable()
	if facts.OOMDAvailable {
		facts.OOMDEnabled, facts.OOMDActive = a.readOOMDStatus(ctx)
		dropins, err := a.DiscoverOOMDVendorDropIns(ctx)
		if err != nil {
			return ResourceHostFacts{}, err
		}
		facts.OOMDVendorDropIns = dropins
	}
	facts.UserManagerActive = a.unitIsActive(ctx, fmt.Sprintf("user@%d.service", acc.UID))
	return facts, nil
}

func (a *ResourceAdapter) readSystemdVersion(ctx context.Context) (int, error) {
	res, err := a.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{a.SystemctlBin(), "--version"},
		Env:  systemdEnv(),
	})
	if err != nil {
		return 0, fmt.Errorf("systemctl --version: %w", err)
	}
	if res.ExitCode != 0 {
		return 0, fmt.Errorf("%w: systemctl --version exited %d", ErrResourceHostInvalid, res.ExitCode)
	}
	first, _, _ := strings.Cut(res.Stdout, "\n")
	fields := strings.Fields(first)
	if len(fields) < 2 || fields[0] != "systemd" {
		return 0, fmt.Errorf("%w: unexpected systemctl --version %q", ErrResourceHostInvalid, first)
	}
	ver, err := strconv.Atoi(fields[1])
	if err != nil || ver <= 0 {
		return 0, fmt.Errorf("%w: invalid systemd version %q", ErrResourceHostInvalid, fields[1])
	}
	return ver, nil
}

func (a *ResourceAdapter) readCgroupControllers() ([]string, error) {
	path := a.real("/sys/fs/cgroup/cgroup.controllers")
	if a.CgroupRoot != "" {
		path = filepath.Join(a.CgroupRoot, "cgroup.controllers")
	}
	// #nosec G304 -- fixed cgroup path under adapter Root or configured CgroupRoot.
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read cgroup.controllers: %w", err)
	}
	return strings.Fields(string(raw)), nil
}

func (a *ResourceAdapter) readDelegatedControllers(ctx context.Context, uid int) ([]string, error) {
	res, err := a.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{
			a.SystemctlBin(), systemctlShow,
			"--property=DelegateControllers", "--value", "--",
			fmt.Sprintf("user@%d.service", uid),
		},
		Env: systemdEnv(),
	})
	if err != nil {
		return nil, fmt.Errorf("read DelegateControllers: %w", err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("%w: systemctl show DelegateControllers exited %d", ErrResourceHostInvalid, res.ExitCode)
	}
	return strings.Fields(res.Stdout), nil
}

func (a *ResourceAdapter) readMemTotalKiB() (uint64, error) {
	// #nosec G304 -- fixed /proc/meminfo path under adapter Root.
	raw, err := os.ReadFile(a.real("/proc/meminfo"))
	if err != nil {
		return 0, fmt.Errorf("read /proc/meminfo: %w", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			v, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil || v == 0 {
				return 0, fmt.Errorf("%w: invalid MemTotal %q", ErrResourceHostInvalid, fields[1])
			}
			return v, nil
		}
	}
	return 0, fmt.Errorf("%w: MemTotal missing from /proc/meminfo", ErrResourceHostInvalid)
}

func (a *ResourceAdapter) readCPUCores() (int, error) {
	// #nosec G304 -- fixed /proc/cpuinfo path under adapter Root.
	raw, err := os.ReadFile(a.real("/proc/cpuinfo"))
	if err == nil {
		count := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if reProcCPU.MatchString(line) {
				count++
			}
		}
		if count >= 1 {
			return count, nil
		}
	}
	if a.Root == "" {
		if n := runtime.NumCPU(); n >= 1 {
			return n, nil
		}
	}
	return 0, fmt.Errorf("%w: cannot read CPU core count from /proc/cpuinfo", ErrResourceHostInvalid)
}

func (a *ResourceAdapter) detectDesktop(ctx context.Context) (bool, string) {
	if a.unitIsActive(ctx, "graphical.target") {
		return true, "graphical.target active"
	}
	for _, dm := range []string{
		"display-manager.service",
		"gdm.service",
		"gdm3.service",
		"sddm.service",
		"lightdm.service",
	} {
		if a.unitIsActive(ctx, dm) {
			return true, dm + " active"
		}
	}
	return false, "headless (no graphical target or display manager active)"
}

func (a *ResourceAdapter) unitIsActive(ctx context.Context, unit string) bool {
	res, err := a.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{a.SystemctlBin(), systemctlIsActive, quietFlag, unit},
		Env:  systemdEnv(),
	})
	return err == nil && res.ExitCode == 0
}

func (a *ResourceAdapter) readOOMDStatus(ctx context.Context) (bool, bool) {
	res, err := a.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{a.SystemctlBin(), systemctlIsEnabled, oomdUnitName},
		Env:  systemdEnv(),
	})
	enabled := err == nil && isEnabledUnitState(normaliseEnableState(res.Stdout))
	active := a.unitIsActive(ctx, oomdUnitName)
	return enabled, active
}

// ReadFile inspects logical path under Root without following symlinks on the
// target or its immediate parent.
func (a *ResourceAdapter) ReadFile(ctx context.Context, path string) (FileSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return FileSnapshot{}, fmt.Errorf("read %s: %w", path, err)
	}
	target := a.real(path)
	if info, err := os.Lstat(filepath.Dir(target)); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return FileSnapshot{Exists: true, Symlink: true}, nil
	}
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return FileSnapshot{Exists: false}, nil
		}
		return FileSnapshot{}, fmt.Errorf("lstat %s: %w", path, err)
	}
	snap := FileSnapshot{
		Exists:  true,
		Regular: info.Mode().IsRegular(),
		Symlink: info.Mode()&os.ModeSymlink != 0,
		Dir:     info.IsDir(),
		Mode:    info.Mode().Perm(),
	}
	if !snap.Regular || snap.Symlink {
		return snap, nil
	}
	// #nosec G304 -- path is a declared unit path resolved under Root.
	data, err := os.ReadFile(target)
	if err != nil {
		return FileSnapshot{}, fmt.Errorf("read %s: %w", path, err)
	}
	snap.Data = data
	return snap, nil
}

// EnsureDir creates logical dir under Root after verifying no existing
// ancestor component under Root is a symlink.
func (a *ResourceAdapter) EnsureDir(ctx context.Context, dir string, perm fs.FileMode) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ensure dir %s: %w", dir, err)
	}
	target := filepath.Clean(a.real(dir))
	stop := "/"
	if a.Root != "" {
		stop = filepath.Clean(a.Root)
	}
	cur := target
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("%w: %s is a symlink or not a directory", ErrResourceHostInvalid, dir)
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("lstat %s: %w", cur, err)
		}
		if cur == stop {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if err := os.MkdirAll(target, perm); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	return nil
}

// RemoveEmptyDir removes logical dir under Root if it is an empty directory.
// Missing or non-empty directories are left alone without error.
func (a *ResourceAdapter) RemoveEmptyDir(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("remove empty dir %s: %w", dir, err)
	}
	target := a.real(dir)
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

// EffectiveSliceProperties queries cgroup controllers, delegation, and
// effective systemd slice properties for agent-work.slice and agent.slice.
func (a *ResourceAdapter) EffectiveSliceProperties(ctx context.Context, agentAccount string, uid int) (EffectiveSliceState, error) {
	if err := ctx.Err(); err != nil {
		return EffectiveSliceState{}, fmt.Errorf("effective slice properties: %w", err)
	}
	var state EffectiveSliceState
	if ctrls, err := a.readCgroupControllers(); err == nil {
		state.AvailableControllers = ctrls
	}
	if del, err := a.readDelegatedControllers(ctx, uid); err == nil {
		state.DelegatedControllers = del
	}

	workProps, workErr := a.showUserUnit(ctx, agentAccount, agentWorkSliceUnit,
		"MemoryHigh,MemoryMax,TasksMax,CPUQuotaPerSecUSec")
	if workErr != nil {
		state.WorkReadErr = workErr.Error()
	} else {
		state.WorkProperties = workProps
	}

	parentProps, parentErr := a.showUserUnit(ctx, agentAccount, agentParentUnit, "CPUWeight")
	if parentErr != nil {
		state.ParentReadErr = parentErr.Error()
	} else {
		state.ParentProperties = parentProps
	}

	userSliceProps, userSliceErr := a.showSystemUnit(ctx, fmt.Sprintf("user-%d.slice", uid),
		"MemoryHigh,MemoryMax,TasksMax,CPUQuotaPerSecUSec")
	if userSliceErr != nil {
		state.UserSliceReadErr = userSliceErr.Error()
	} else {
		state.UserSliceProperties = userSliceProps
	}
	return state, nil
}

func (a *ResourceAdapter) showSystemUnit(ctx context.Context, unit, propList string) (map[string]string, error) {
	return a.parseShowOutput(ctx, unit, []string{
		a.SystemctlBin(),
		systemctlShow,
		"--property=" + propList,
		doubleDashArg,
		unit,
	})
}

func (a *ResourceAdapter) showUserUnit(ctx context.Context, agentAccount, unit, propList string) (map[string]string, error) {
	return a.parseShowOutput(ctx, unit, []string{
		a.SystemctlBin(),
		flagUser,
		"--machine=" + agentAccount + "@",
		systemctlShow,
		"--property=" + propList,
		doubleDashArg,
		unit,
	})
}

// OfflineEffectiveSliceProperties evaluates on-disk unit and drop-in precedence
// under Root (and cgroup.controllers under CgroupRoot if present) for explicit
// offline verification when no live systemd manager is reachable.
func (a *ResourceAdapter) OfflineEffectiveSliceProperties(ctx context.Context, uid int) (EffectiveSliceState, error) {
	if err := ctx.Err(); err != nil {
		return EffectiveSliceState{}, fmt.Errorf("offline effective slice properties: %w", err)
	}
	var state EffectiveSliceState
	if ctrls, err := a.readCgroupControllers(); err == nil {
		state.AvailableControllers = ctrls
		state.DelegatedControllers = ctrls
	}
	userSlice := fmt.Sprintf("user-%d.slice", uid)
	userSliceProps, err := resolveDiskSliceProperties(a.Root,
		[]string{
			"/usr/lib/systemd/system/" + userSlice + ".d",
			"/lib/systemd/system/" + userSlice + ".d",
			"/etc/systemd/system/" + userSlice + ".d",
		},
		"",
	)
	if err != nil {
		state.UserSliceReadErr = err.Error()
	} else {
		state.UserSliceProperties = userSliceProps
	}
	workProps, err := resolveDiskSliceProperties(a.Root,
		[]string{
			"/usr/lib/systemd/user/" + agentWorkSliceUnit + ".d",
			"/lib/systemd/user/" + agentWorkSliceUnit + ".d",
			"/etc/systemd/user/" + agentWorkSliceUnit + ".d",
		},
		"/etc/systemd/user/"+agentWorkSliceUnit,
	)
	if err != nil {
		state.WorkReadErr = err.Error()
	} else {
		state.WorkProperties = workProps
	}
	parentProps, err := resolveDiskSliceProperties(a.Root,
		[]string{
			"/usr/lib/systemd/user/" + agentParentUnit + ".d",
			"/lib/systemd/user/" + agentParentUnit + ".d",
			"/etc/systemd/user/" + agentParentUnit + ".d",
		},
		"",
	)
	if err != nil {
		state.ParentReadErr = err.Error()
	} else {
		state.ParentProperties = parentProps
	}
	return state, nil
}

func resolveDiskSliceProperties(root string, dropDirs []string, baseUnitPath string) (map[string]string, error) {
	realPath := func(p string) string {
		if root == "" {
			return p
		}
		return filepath.Join(root, p)
	}
	props := make(map[string]string)
	apply := func(data []byte) {
		curSection := ""
		for _, rawLine := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				curSection = strings.TrimSpace(line[1 : len(line)-1])
				continue
			}
			if curSection != sectionSlice {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			switch k {
			case "MemoryHigh", "MemoryMax", "MemorySwapMax", "TasksMax", "CPUWeight":
				props[k] = v
			case "CPUQuota":
				if pctStr, ok := strings.CutSuffix(v, "%"); ok {
					if pct, err := strconv.ParseInt(strings.TrimSpace(pctStr), 10, 64); err == nil {
						props["CPUQuotaPerSecUSec"] = strconv.FormatInt(pct*10_000, 10) + "us"
					}
				} else {
					props["CPUQuotaPerSecUSec"] = v
				}
			}
		}
	}
	if baseUnitPath != "" {
		raw, ok, err := readOptionalCgroupFile(realPath(baseUnitPath))
		if err != nil {
			return nil, err
		}
		if ok {
			apply(raw)
		}
	}
	byName := make(map[string]string)
	for _, dir := range dropDirs {
		entries, err := os.ReadDir(realPath(dir))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read drop-in dir %s: %w", dir, err)
		}
		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".conf") {
				continue
			}
			byName[name] = realPath(filepath.Join(dir, name))
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		raw, ok, err := readOptionalCgroupFile(byName[name])
		if err != nil {
			return nil, err
		}
		if ok {
			apply(raw)
		}
	}
	return props, nil
}

func (a *ResourceAdapter) parseShowOutput(ctx context.Context, unit string, argv []string) (map[string]string, error) {
	res, err := a.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: argv,
		Env:  systemdEnv(),
	})
	if err != nil {
		return nil, fmt.Errorf("systemctl show %s: %w", unit, err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("%w: cannot read effective settings of %s (exit %d)", ErrResourceHostInvalid, unit, res.ExitCode)
	}
	props := make(map[string]string)
	for _, line := range strings.Split(res.Stdout, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return props, nil
}

// AgentProcessesOutsideSlice scans /proc (under Root) for agent processes
// owned by uid that run outside agent-work.slice. Desktop applications outside
// agent-work.slice are ignored; registered agent CLI processes (by comm,
// argv[0] or argv[1]) and processes inside orca_ptys_*.slice are reported.
func (a *ResourceAdapter) AgentProcessesOutsideSlice(ctx context.Context, uid int) ([]ProcessOutsideSlice, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("inspect agent processes: %w", err)
	}
	agentCLIs := platform.RegisteredAgentCLIs()
	procDir := a.real("/proc")
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", procDir, err)
	}
	var out []ProcessOutsideSlice
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || pid <= 0 {
			continue
		}
		pdir := filepath.Join(procDir, ent.Name())
		ownerUID, ok := readProcRealUID(filepath.Join(pdir, "status"))
		if !ok || ownerUID != uid {
			continue
		}
		cgroup, ok := readProcCgroupPath(filepath.Join(pdir, "cgroup"))
		if !ok {
			continue
		}
		if insideAgentWorkSlice(cgroup, uid) {
			continue
		}
		comm := readProcComm(filepath.Join(pdir, "comm"))
		argv0, argv1 := readProcArgv01(filepath.Join(pdir, "cmdline"))
		if !isAgentProcess(comm, argv0, argv1, cgroup, agentCLIs) {
			continue
		}
		name := comm
		if name == "" {
			name = filepath.Base(argv0)
		}
		out = append(out, ProcessOutsideSlice{PID: pid, Name: name, Cgroup: cgroup})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, nil
}

func readProcRealUID(statusPath string) (int, bool) {
	// #nosec G304 -- path is built from /proc/<numeric-pid>/status.
	raw, err := os.ReadFile(statusPath)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, false
		}
		uid, err := strconv.Atoi(fields[1])
		if err != nil {
			return 0, false
		}
		return uid, true
	}
	return 0, false
}

func readProcCgroupPath(cgroupPath string) (string, bool) {
	// #nosec G304 -- path is built from /proc/<numeric-pid>/cgroup.
	raw, err := os.ReadFile(cgroupPath)
	if err != nil {
		return "", false
	}
	first, _, _ := strings.Cut(string(raw), "\n")
	first = strings.TrimSpace(first)
	if first == "" {
		return "", false
	}
	return strings.TrimPrefix(first, "0::"), true
}

func readProcComm(commPath string) string {
	// #nosec G304 -- path is built from /proc/<numeric-pid>/comm.
	raw, err := os.ReadFile(commPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func readProcArgv01(cmdlinePath string) (string, string) {
	// #nosec G304 -- path is built from /proc/<numeric-pid>/cmdline.
	raw, err := os.ReadFile(cmdlinePath)
	if err != nil || len(raw) == 0 {
		return "", ""
	}
	parts := strings.Split(string(raw), "\x00")
	var argv0, argv1 string
	if len(parts) > 0 {
		argv0 = parts[0]
	}
	if len(parts) > 1 {
		argv1 = parts[1]
	}
	return argv0, argv1
}

// insideAgentWorkSlice checks that cgroup is anchored at the canonical user
// manager path for uid's agent-work.slice, rather than matching an arbitrary
// agent-created nested cgroup with the same basename.
func insideAgentWorkSlice(cgroup string, uid int) bool {
	prefix := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/agent.slice/agent-work.slice", uid, uid)
	return cgroup == prefix || strings.HasPrefix(cgroup, prefix+"/")
}

func isAgentProcess(comm, argv0, argv1, cgroup string, agentCLIs []string) bool {
	if strings.Contains(cgroup, orcaPTYSliceMarker) {
		return true
	}
	for _, token := range []string{comm, baseName(argv0), baseName(argv1)} {
		if platform.MatchesAgentCLI(token, agentCLIs) {
			return true
		}
	}
	return false
}

func baseName(p string) string {
	if p == "" {
		return ""
	}
	return filepath.Base(p)
}

// UserSliceOverrides checks user-writable systemd user unit and drop-in
// locations (including transient, generator.early, prefix drop-ins such as
// agent-.slice.d, and top-level slice.d drop-ins) for any entry that can
// override or merge into /etc/systemd/user slice limits for agent-work.slice
// or agent.slice.
func (a *ResourceAdapter) UserSliceOverrides(ctx context.Context, agentHome string, uid int) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("check user slice overrides: %w", err)
	}
	dirs := []string{
		filepath.Join(agentHome, ".config/systemd/user"),
		filepath.Join(agentHome, ".config/systemd/user.control"),
		filepath.Join(agentHome, ".local/share/systemd/user"),
		fmt.Sprintf("/run/user/%d/systemd/user", uid),
		fmt.Sprintf("/run/user/%d/systemd/user.control", uid),
		fmt.Sprintf("/run/user/%d/systemd/transient", uid),
		fmt.Sprintf("/run/user/%d/systemd/generator.early", uid),
	}
	var found []string
	for _, logicalDir := range dirs {
		entries, err := os.ReadDir(a.real(logicalDir))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read %s: %w", logicalDir, err)
		}
		for _, ent := range entries {
			name := ent.Name()
			if isUserSliceOverrideEntry(name) {
				found = append(found, filepath.Join(logicalDir, name))
			}
		}
	}
	slices.Sort(found)
	return found, nil
}

func isUserSliceOverrideEntry(name string) bool {
	return strings.HasPrefix(name, agentWorkSliceUnit) ||
		strings.HasPrefix(name, agentParentUnit) ||
		name == agentPrefixSliceDropDir ||
		name == topLevelSliceDropDir
}

// ParseSystemdTimespanUsec parses a systemd formatted timespan (such as "14s",
// "2min 4s", "1s 500ms", "14000000us", "0", or "infinity") into microseconds.
// When the timespan is "infinity", isInfinity is true and usec is 0.
func ParseSystemdTimespanUsec(raw string) (int64, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false, fmt.Errorf("%w: empty timespan", ErrInvalidTimespan)
	}
	if s == "infinity" {
		return 0, true, nil
	}
	if s == "0" {
		return 0, false, nil
	}
	var total int64
	for _, tok := range strings.Fields(s) {
		m := reTimespanToken.FindStringSubmatch(tok)
		if m == nil {
			return 0, false, fmt.Errorf("%w: malformed token %q", ErrInvalidTimespan, tok)
		}
		whole, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("%w: overflow in %q", ErrInvalidTimespan, tok)
		}
		unitUsec := timespanUnitUsec(m[3])
		part := whole * unitUsec
		if m[2] != "" {
			fracStr := m[2]
			denom := int64(1)
			for range len(fracStr) {
				denom *= 10
			}
			fracNum, err := strconv.ParseInt(fracStr, 10, 64)
			if err != nil {
				return 0, false, fmt.Errorf("%w: invalid fraction in %q", ErrInvalidTimespan, tok)
			}
			scaled := fracNum * unitUsec
			if scaled%denom != 0 {
				return 0, false, fmt.Errorf("%w: sub-microsecond precision in %q", ErrInvalidTimespan, tok)
			}
			part += scaled / denom
		}
		total += part
	}
	return total, false, nil
}

func timespanUnitUsec(unit string) int64 {
	const (
		usecPerMS   int64 = 1_000
		usecPerSec  int64 = 1_000_000
		usecPerMin  int64 = 60 * usecPerSec
		usecPerHour int64 = 3600 * usecPerSec
		usecPerDay  int64 = 86400 * usecPerSec
		usecPerWeek int64 = 7 * usecPerDay
	)
	switch unit {
	case "us":
		return 1
	case "ms":
		return usecPerMS
	case "s":
		return usecPerSec
	case "min":
		return usecPerMin
	case "h":
		return usecPerHour
	case "d":
		return usecPerDay
	case "w":
		return usecPerWeek
	default:
		return 0
	}
}
