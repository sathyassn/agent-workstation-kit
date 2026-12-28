package resourcelimits

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// Names of the checks of files and settings that do not show by themselves.
const (
	CheckLimits    contract.CheckName = "resource-limits.in-effect"
	CheckOverrides contract.CheckName = "resource-limits.own-files-of-the-account"
	CheckOutside   contract.CheckName = "resource-limits.programs-outside"
	CheckDisk      contract.CheckName = "resource-limits.free-space"
	CheckRestart   contract.CheckName = "resource-limits.restart"
)

const (
	systemctl      = "/usr/bin/systemctl"
	oomdKillPolicy = "kill"
	checkDetailOK  = "ok"
	maxNamed       = 5
)

// Host reads the machine. It changes nothing.
type Host interface {
	Probe(ctx context.Context, agentAccount string) (linux.ResourceHostInfo, error)
	UserManagerRunning(ctx context.Context, uid int) (bool, error)
	DiskUsage(ctx context.Context, logicalPaths []string) ([]linux.DiskUsage, error)
	EffectiveSliceProperties(ctx context.Context, agentAccount string, uid int) (linux.SliceProperties, error)
	ProcessesOutsideSlice(ctx context.Context, uid int) ([]linux.OutsideProcess, error)
	UserSliceOverrides(ctx context.Context, agentHome string, uid int) ([]linux.UserOverride, error)
}

// Options are the machine that the part works on.
type Options struct {
	Host Host
	// OOMD, Sysctl and UnitMasks hold the settings of the part.
	OOMD, Sysctl, UnitMasks contract.StateProvider
	// Dir and System are Dir and Host of managed.Options.
	Dir    string
	System platform.HostReader
}

type part struct{ o Options }

// Keys are the options that the part takes. KeyAgentAccount is not one of them:
// the account follows from the accounts of the machine.
func Keys() []contract.ConfigKey {
	return []contract.ConfigKey{
		KeyReserveFixedGiB, KeyMemoryReservePercent, KeyMemoryMaxGiB, KeyMemoryMaxPercent,
		KeyMemoryHighGiB, KeyMemoryHighPercent, KeyAllowSmallReserve, KeyReserveCores, KeyCPUWeight,
		KeyOOMDPressurePercent, KeyOOMDMode, KeySwapMaxGiB, KeySwapMaxPercent, KeySwappiness, KeyZramPercent,
		KeyTmpMode, KeyTmpCacheDir, KeyDiskFreeFloorPercent, KeyDiskFreeFloorGiB,
	}
}

// New returns the part. It limits what all agent work of one account takes
// together, so that the machine stays usable.
func New(o Options) (*managed.Unit, error) {
	if o.Host == nil || o.OOMD == nil || o.Sysctl == nil || o.UnitMasks == nil {
		return nil, fmt.Errorf("%w: the part needs the machine and its three providers", ErrInvalidConfig)
	}
	p := part{o}
	var u *managed.Unit
	u, err := managed.New(managed.Options{
		Unit:      contract.UnitResourceLimits,
		DependsOn: []contract.UnitID{contract.UnitBaseline},
		Paths: []string{
			linux.AgentWorkSlicePath, linux.AgentParentSliceDropInPath,
			linux.OOMDUserServiceDropInPath, linux.OOMDRootSliceDropInPath,
			linux.SwappinessSysctlPath, linux.ZramDropInPath, linux.TmpCacheProfilePath,
		},
		Providers: []contract.StateProvider{o.OOMD, o.Sysctl, o.UnitMasks},
		Keys:      []contract.StateKey{linux.OomdServiceStateKey, linux.SwappinessSysctlStateKey, linux.TmpMountMaskStateKey},
		Want:      p.want,
		// The second command reaches every user manager that runs. Without one it
		// does nothing.
		Reload: [][]string{{systemctl, "daemon-reload"}, {systemctl, "reload", "user@*.service"}},
		Check: func(ctx context.Context) ([]contract.CheckResult, error) {
			in, found, err := u.Remembered()
			if err != nil || !found {
				return nil, err //nolint:wrapcheck // managed names the part
			}
			return p.check(ctx, in)
		},
		Dir:  o.Dir,
		Host: o.System,
	})
	if err != nil {
		return nil, fmt.Errorf("set up %s: %w", contract.UnitResourceLimits, err)
	}
	return u, nil
}

// size reads the machine and computes the limits for it.
func (p part) size(ctx context.Context, in contract.Inputs) (linux.ResourceHostInfo, Ceiling, error) {
	cfg, err := ParseConfig(in.Config, "")
	if err != nil {
		return linux.ResourceHostInfo{}, Ceiling{}, err
	}
	info, err := p.o.Host.Probe(ctx, cfg.AgentAccount)
	if err != nil {
		return linux.ResourceHostInfo{}, Ceiling{}, fmt.Errorf("read the machine: %w", err)
	}
	c, err := ComputeCeiling(HostSpec{
		MemTotalKiB: info.MemTotalKiB, CPUCores: info.CPUCores, Role: info.Role, RoleReason: info.RoleReason,
		OOMDAvailable: info.OOMD.Available, FormFactor: in.FormFactor, AgentHomeDir: info.Account.HomeDir,
		Swap: info.Swap, Tmp: info.Tmp,
	}, cfg)
	return info, c, err
}

func (p part) want(ctx context.Context, in contract.Inputs) (managed.Want, error) {
	if in.Platform.OS != platform.Linux {
		return managed.Want{Skip: "These limits exist on Ubuntu only"}, nil
	}
	info, c, err := p.size(ctx, in)
	if err != nil {
		if settledByPerson(err) {
			return managed.Want{Blocked: []string{err.Error()}}, nil
		}
		return managed.Want{}, err
	}
	w := managed.Want{Files: []managed.File{
		{Path: linux.AgentParentSliceDropInPath, Data: RenderAgentParentDropIn(c)},
		{Path: linux.AgentWorkSlicePath, Data: RenderAgentWorkSlice(info.Account.Name, c)},
	}}
	if c.OOMDEnabled {
		for _, path := range oomdDropIns(info.OOMD.VendorOverrides) {
			w.Files = append(w.Files, managed.File{Path: path, Data: RenderOOMDVendorOverride(path)})
		}
		w.Settings = append(w.Settings, managed.Setting{
			Provider: p.o.OOMD, Key: linux.OomdServiceStateKey, Value: linux.OomdStateEnabledActive,
			Label: "The service that ends agent work before the memory runs out",
		})
	}
	if c.SwappinessManaged {
		w.Files = append(w.Files, managed.File{Path: linux.SwappinessSysctlPath, Data: RenderSwappinessSysctl(c.Swappiness)})
		if info.Swap.SwappinessAvailable {
			w.Settings = append(w.Settings, managed.Setting{
				Provider: p.o.Sysctl, Key: linux.SwappinessSysctlStateKey, Value: strconv.Itoa(c.Swappiness),
				Label: "How early the system uses the swap (vm.swappiness)",
			})
		}
	}
	if c.ZramPercent > 0 {
		w.Files = append(w.Files, managed.File{Path: linux.ZramDropInPath, Data: RenderZramGeneratorConf(c.ZramPercent)})
	}
	switch c.TmpAction {
	case TmpActionMaskTmpMount:
		w.Settings = append(w.Settings, managed.Setting{
			Provider: p.o.UnitMasks, Key: linux.TmpMountMaskStateKey, Value: linux.TmpMaskStateMasked,
			Label: "The mount that keeps /tmp in the memory (tmp.mount)",
		})
	case TmpActionRedirectCaches:
		data, err := RenderTmpCacheProfile(info.Account.Name, c.TmpCacheTmpDir, c.TmpCacheXDGDir)
		if err != nil {
			return managed.Want{}, err
		}
		w.Files = append(w.Files, managed.File{Path: linux.TmpCacheProfilePath, Data: data})
	case TmpActionUnchanged:
	}
	overrides, err := p.overrides(ctx, info.Account)
	if err != nil {
		return managed.Want{}, err
	}
	for _, name := range overrides {
		w.Blocked = append(w.Blocked, name+" would win over the limits of the kit. Move it away first, and keep what you need from it")
	}
	w.Notes = notes(info, c)
	return w, nil
}

// settledByPerson says whether a person can remove the reason of err.
func settledByPerson(err error) bool {
	for _, known := range []error{
		ErrHostTooSmall, ErrSmallReserve, ErrPrecondition, ErrUnsafeTarget, linux.ErrAccountNotFound, linux.ErrSystemdTooOld,
		linux.ErrSystemdUnavailable, linux.ErrCgroupControllerMissing, linux.ErrControllerNotDelegated,
	} {
		if errors.Is(err, known) {
			return true
		}
	}
	return false
}

// oomdDropIns are the files that take back what the system lets the service do
// with every session. Its name sorts after those of the system, so it wins.
func oomdDropIns(vendor []string) []string {
	var out []string
	for _, own := range []string{linux.OOMDRootSliceDropInPath, linux.OOMDUserServiceDropInPath} {
		if slices.ContainsFunc(vendor, func(v string) bool { return filepath.Dir(v) == filepath.Dir(own) }) {
			out = append(out, own)
		}
	}
	return out
}

// notes say for a person what the limits mean on this machine. They belong to the
// approval, so what changes by itself, the programs that run and the free space, is
// left to the check.
func notes(info linux.ResourceHostInfo, c Ceiling) []string {
	notes := []string{
		fmt.Sprintf("All agent work of %s together gets at most %s of %s memory, and is slowed down above %s. The rest stays for the system and for you: %s.",
			info.Account.Name, formatGiB(c.MemoryMaxKiB), formatGiB(c.TotalRAMKiB), formatGiB(c.MemoryHighKiB), c.ReserveNote),
		fmt.Sprintf("It gets %d of %d processor cores, at most %d tasks, and %s of the swap: %s.",
			c.CPUQuotaPercent/100, c.CPUCores, c.TasksMax, formatGiB(c.SwapMaxKiB), c.SwapMaxDerivation),
		"Out of memory: " + c.OOMDDerivation + ".",
		"Swap use of the system (vm.swappiness): " + c.SwappinessDerivation + ".",
		"Compressed swap in the memory (zram): " + c.ZramDerivation + ".",
		"/tmp: " + c.TmpDerivation + ".",
		"Free space: " + c.DiskFloorDerivation + ".",
	}
	if len(c.NonDefaults) > 0 {
		keys := make([]string, len(c.NonDefaults))
		for i, key := range c.NonDefaults {
			keys[i] = string(key)
		}
		notes = append(notes, "From your options: "+strings.Join(keys, ", ")+".")
	}
	return append(notes, "Programs of agents that run already stay without the limits until they start again through the part agent-placement. "+
		"After the apply, `wskit resource-limits verify` names them, and little free space.")
}

func (p part) lowSpace(ctx context.Context, info linux.ResourceHostInfo, c Ceiling) ([]string, error) {
	if !c.DiskFloorEnabled {
		return nil, nil
	}
	usages, err := p.o.Host.DiskUsage(ctx, monitoredDiskPaths(info.Account.HomeDir, info.Tmp.IsTmpfs))
	if err != nil {
		return nil, fmt.Errorf("read the free space: %w", err)
	}
	var out []string
	for _, alert := range EvaluateDiskFloors(usages, c) {
		out = append(out, alert.Message)
	}
	return out, nil
}

func monitoredDiskPaths(agentHome string, tmpIsTmpfs bool) []string {
	paths := []string{"/", "/var"}
	if !tmpIsTmpfs {
		paths = append(paths, tmpDirPrefix)
	}
	if agentHome != "" {
		paths = append(paths, agentHome)
	}
	return paths
}

// outside names programs of agents that run without the limits. That is no
// failure: they started before the apply, or the part agent-placement is not
// applied.
func (p part) outside(ctx context.Context, uid int) (string, error) {
	found, err := p.o.Host.ProcessesOutsideSlice(ctx, uid)
	if err != nil {
		return "", fmt.Errorf("look for programs of agents: %w", err)
	}
	if len(found) == 0 {
		return "", nil
	}
	var names []string
	for _, proc := range found[:min(len(found), maxNamed)] {
		names = append(names, fmt.Sprintf("%s (%d)", proc.Name, proc.PID))
	}
	if more := len(found) - len(names); more > 0 {
		names = append(names, fmt.Sprintf("%d more", more))
	}
	return "These programs run without the limits until they start again through the part agent-placement: " + strings.Join(names, ", ") + ".", nil
}

func (p part) overrides(ctx context.Context, account linux.AccountInfo) ([]string, error) {
	found, err := p.o.Host.UserSliceOverrides(ctx, account.HomeDir, account.UID)
	if err != nil {
		return nil, fmt.Errorf("look for limits of the account: %w", err)
	}
	var out []string
	for _, own := range found {
		out = append(out, own.Path)
	}
	return out, nil
}

// check looks at what the files and settings do not show.
func (p part) check(ctx context.Context, in contract.Inputs) ([]contract.CheckResult, error) {
	info, c, err := p.size(ctx, in)
	if err != nil {
		return nil, err
	}
	say := func(name contract.CheckName, details []string, ok bool) contract.CheckResult {
		if len(details) == 0 {
			return contract.CheckResult{Name: name, OK: true, Detail: checkDetailOK}
		}
		return contract.CheckResult{Name: name, OK: ok, Detail: strings.Join(details, "; ")}
	}
	running, err := p.o.Host.UserManagerRunning(ctx, info.Account.UID)
	if err != nil {
		return nil, fmt.Errorf("look for a session of %s: %w", info.Account.Name, err)
	}
	limits := say(CheckLimits, []string{info.Account.Name + " has no session now. The limits begin with the next one"}, true)
	if running {
		props, err := p.o.Host.EffectiveSliceProperties(ctx, info.Account.Name, info.Account.UID)
		if err != nil {
			return nil, fmt.Errorf("read the limits in effect: %w", err)
		}
		limits = say(CheckLimits, differences(props, c), false)
	}
	overrides, err := p.overrides(ctx, info.Account)
	if err != nil {
		return nil, err
	}
	disk, err := p.lowSpace(ctx, info, c)
	if err != nil {
		return nil, err
	}
	outside, err := p.outside(ctx, info.Account.UID)
	if err != nil {
		return nil, err
	}
	var outsideDetails, restart []string
	if outside != "" {
		outsideDetails = []string{outside}
	}
	if c.TmpAction == TmpActionMaskTmpMount && info.Tmp.IsTmpfs {
		restart = append(restart, "/tmp moves to the disk with the next restart")
	}
	if c.ZramPercent > 0 && info.Swap.ZramSwapCount == 0 {
		restart = append(restart, "zram begins with the next restart")
	}
	return []contract.CheckResult{
		limits, say(CheckOverrides, overrides, false), say(CheckOutside, outsideDetails, true),
		say(CheckDisk, disk, true), say(CheckRestart, restart, true),
	}, nil
}

// differences names each limit that is not in effect.
func differences(got linux.SliceProperties, c Ceiling) []string {
	var out []string
	number := func(name string, got, want uint64) {
		if got == want {
			return
		}
		shown := strconv.FormatUint(got, 10)
		if got == math.MaxUint64 {
			shown = "no limit"
		}
		out = append(out, fmt.Sprintf("%s is %s, not %d", name, shown, want))
	}
	number("MemoryMax", got.MemoryMaxBytes, c.MemoryMaxKiB*1024)
	number("MemoryHigh", got.MemoryHighBytes, c.MemoryHighKiB*1024)
	number("MemorySwapMax", got.MemorySwapMaxBytes, c.SwapMaxKiB*1024)
	number("TasksMax", got.TasksMax, uint64(c.TasksMax))                                   //nolint:gosec // at least 4096
	number("CPUQuotaPerSecUSec", got.CPUQuotaPerSecUSec, uint64(c.CPUQuotaPercent)*10_000) //nolint:gosec // at least 100
	number("CPUWeight", got.CPUWeight, uint64(c.CPUWeight))                                //nolint:gosec // at least 1
	if c.OOMDEnabled {
		text := func(name, got, want string) {
			if got != want {
				out = append(out, fmt.Sprintf("%s is %q, not %q", name, got, want))
			}
		}
		text("ManagedOOMMemoryPressure", got.ManagedOOMMemoryPressure, oomdKillPolicy)
		text("ManagedOOMMemoryPressureLimit", got.ManagedOOMPressureLimit, strconv.Itoa(c.OOMDPressurePercent)+"%")
	}
	return out
}
