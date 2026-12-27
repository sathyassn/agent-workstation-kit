package resourcelimits_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	limits "github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

const gib = limits.KiBPerGiB

type options = map[contract.ConfigKey]string

func size(t *testing.T, spec limits.HostSpec, raw options) (limits.Ceiling, error) {
	t.Helper()
	cfg, err := limits.ParseConfig(raw, "agent-01")
	if err != nil {
		t.Fatalf("options %v: %v", raw, err)
	}
	return limits.ComputeCeiling(spec, cfg)
}

func mustSize(t *testing.T, spec limits.HostSpec, raw options) limits.Ceiling {
	t.Helper()
	c, err := size(t, spec, raw)
	if err != nil {
		t.Fatalf("limits with %v: %v", raw, err)
	}
	return c
}

// desktop has 60 GiB, 16 cores, 16 GiB of swap on the disk, and /tmp in the
// memory.
func desktop() limits.HostSpec {
	return limits.HostSpec{
		MemTotalKiB: 60 * gib, CPUCores: 16, Role: linux.RoleDesktop, RoleReason: "graphical.target active", OOMDAvailable: true,
		AgentHomeDir: "/srv/agents/agent-01",
		Swap: linux.SwapInfo{
			DiskSwapCount: 1, DiskSwapKiB: 16 * gib, TotalSwapKiB: 16 * gib, Swappiness: 60, SwappinessAvailable: true, ZramGeneratorAvail: true,
		},
		Tmp: linux.TmpInfo{FSType: "tmpfs", IsTmpfs: true, Source: linux.TmpSourceTmpMount},
	}
}

func TestTheReserveComesFirst(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		ram, fixed            uint64
		cores                 int
		role                  linux.HostRole
		reserved, quota, task int
		// highBelow is how far MemoryHigh is below MemoryMax; zero is a tenth.
		highBelow uint64
	}{
		{ram: 16, fixed: 8, cores: 4, role: linux.RoleDesktop, reserved: 2, quota: 200, task: 4096},
		{ram: 16, fixed: 2, cores: 2, role: linux.RoleHeadless, reserved: 1, quota: 100, task: 4096},
		{ram: 60, fixed: 8, cores: 16, role: linux.RoleDesktop, reserved: 2, quota: 1400, task: 7680},
		{ram: 60, fixed: 2, cores: 1, role: linux.RoleHeadless, reserved: 0, quota: 100, task: 7680},
		{ram: 128, fixed: 8, cores: 48, role: linux.RoleDesktop, reserved: 3, quota: 4500, task: 16384, highBelow: 8 * gib},
		{ram: 128, fixed: 2, cores: 64, role: linux.RoleHeadless, reserved: 4, quota: 6000, task: 16384, highBelow: 8 * gib},
		{ram: 512, fixed: 8, cores: 128, role: linux.RoleDesktop, reserved: 4, quota: 12400, task: 16384, highBelow: 8 * gib},
		{ram: 512, fixed: 2, cores: 128, role: linux.RoleHeadless, reserved: 4, quota: 12400, task: 16384, highBelow: 8 * gib},
	} {
		c := mustSize(t, limits.HostSpec{MemTotalKiB: tc.ram * gib, CPUCores: tc.cores, Role: tc.role, OOMDAvailable: true}, nil)
		reserve := tc.fixed*gib + tc.ram*gib*2/100
		maximum := tc.ram*gib - reserve
		below := tc.highBelow
		if below == 0 {
			below = maximum * 10 / 100
		}
		if c.ReserveKiB != reserve || c.MemoryMaxKiB != maximum || c.MemoryHighKiB != maximum-below {
			t.Errorf("%d GiB %s: reserve %d, max %d, high %d", tc.ram, tc.role, c.ReserveKiB, c.MemoryMaxKiB, c.MemoryHighKiB)
		}
		if c.ReservedCores != tc.reserved || c.CPUQuotaPercent != tc.quota || c.TasksMax != tc.task || c.CPUWeight != limits.DefaultCPUWeight {
			t.Errorf("%d GiB %s: %d cores kept, quota %d, tasks %d, weight %d", tc.ram, tc.role, c.ReservedCores, c.CPUQuotaPercent, c.TasksMax, c.CPUWeight)
		}
		if len(c.NonDefaults) != 0 || c.ReserveSource != limits.SourceFormula || c.MemoryMaxSource != limits.SourceFormula {
			t.Errorf("%d GiB %s: from options %v", tc.ram, tc.role, c.NonDefaults)
		}
	}
}

func TestOptionsWinOverTheFormula(t *testing.T) {
	t.Parallel()
	c := mustSize(t, desktop(), options{
		limits.KeyMemoryMaxGiB: "42", limits.KeyMemoryHighGiB: "36.5", limits.KeyReserveCores: "4", limits.KeyCPUWeight: "25",
		limits.KeyOOMDPressurePercent: "70", limits.KeySwapMaxGiB: "6", limits.KeySwappiness: "30", limits.KeyZramPercent: "50",
		limits.KeyTmpMode: "redirect-caches", limits.KeyTmpCacheDir: "/srv/cache/agent", limits.KeyDiskFreeFloorGiB: "25",
	})
	if c.MemoryMaxKiB != 42*gib || c.MemoryHighKiB != 36*gib+gib/2 || c.CPUQuotaPercent != 1200 || c.CPUWeight != 25 ||
		c.OOMDPressurePercent != 70 || c.SwapMaxKiB != 6*gib || c.Swappiness != 30 || c.ZramPercent != 50 ||
		c.TmpAction != limits.TmpActionRedirectCaches || c.TmpCacheBaseDir != "/srv/cache/agent" || c.DiskFloorBytes != 25*limits.BytesPerGiB {
		t.Errorf("with options = %+v", c)
	}
	want := []contract.ConfigKey{
		limits.KeyCPUWeight, limits.KeyDiskFreeFloorGiB, limits.KeyMemoryHighGiB, limits.KeyMemoryMaxGiB, limits.KeyOOMDPressurePercent,
		limits.KeyReserveCores, limits.KeySwapMaxGiB, limits.KeySwappiness, limits.KeyTmpMode, limits.KeyTmpCacheDir, limits.KeyZramPercent,
	}
	slices.Sort(want)
	if !slices.Equal(c.NonDefaults, want) {
		t.Errorf("options named = %v, want %v", c.NonDefaults, want)
	}

	// An option that leaves less than the reserve needs a second one.
	if _, err := size(t, desktop(), options{limits.KeyMemoryMaxPercent: "92"}); !errors.Is(err, limits.ErrSmallReserve) {
		t.Errorf("a small reserve = %v", err)
	}
	c = mustSize(t, desktop(), options{limits.KeyMemoryMaxPercent: "92", limits.KeyAllowSmallReserve: "true"})
	if !strings.Contains(c.ReserveNote, string(limits.KeyAllowSmallReserve)) {
		t.Errorf("an accepted small reserve is not named: %q", c.ReserveNote)
	}
	tiny := limits.HostSpec{MemTotalKiB: 9 * gib, CPUCores: 4, Role: linux.RoleDesktop}
	if _, err := size(t, tiny, nil); !errors.Is(err, limits.ErrHostTooSmall) {
		t.Errorf("a machine with 9 GiB = %v", err)
	}
}

func TestOptionsThatAreRefused(t *testing.T) {
	t.Parallel()
	for _, raw := range []options{
		{limits.KeyReserveFixedGiB: "08"},
		{limits.KeyReserveFixedGiB: "-2"},
		{limits.KeyReserveFixedGiB: "0"},
		{limits.KeyCPUWeight: "050"},
		{limits.KeyCPUWeight: "10001"},
		{limits.KeyReserveFixedGiB: "4", limits.KeyMemoryReservePercent: "15"},
		{limits.KeyMemoryMaxGiB: "40", limits.KeyMemoryMaxPercent: "70"},
		{limits.KeyMemoryHighPercent: "80", limits.KeyMemoryMaxPercent: "70"},
		{limits.KeyOOMDMode: "bogus"},
		{limits.KeySwapMaxGiB: "04"},
		{limits.KeySwapMaxGiB: "-1"},
		{limits.KeySwapMaxPercent: "51"},
		{limits.KeySwapMaxGiB: "4", limits.KeySwapMaxPercent: "10"},
		{limits.KeySwappiness: "201"},
		{limits.KeySwappiness: "010"},
		{limits.KeySwappiness: "bogus"},
		{limits.KeyZramPercent: "101"},
		{limits.KeyZramPercent: "025"},
		{limits.KeyTmpMode: "tmpfs"},
		{limits.KeyTmpCacheDir: "/tmp"},
		{limits.KeyTmpCacheDir: "/tmp/sub"},
		{limits.KeyTmpCacheDir: "/"},
		{limits.KeyTmpCacheDir: "relative/cache"},
		{limits.KeyTmpCacheDir: "/srv/cache;rm"},
		{limits.KeyDiskFreeFloorPercent: "51"},
		{limits.KeyDiskFreeFloorPercent: "010"},
		{limits.KeyDiskFreeFloorGiB: "0"},
		{limits.KeyDiskFreeFloorPercent: "10", limits.KeyDiskFreeFloorGiB: "20"},
		{limits.KeyAgentAccount: "bad'user"},
	} {
		if _, err := limits.ParseConfig(raw, "agent-01"); !errors.Is(err, limits.ErrInvalidConfig) {
			t.Errorf("%v = %v, want it refused", raw, err)
		}
	}
	if _, err := limits.ParseConfig(nil, ""); !errors.Is(err, limits.ErrInvalidConfig) {
		t.Errorf("no account = %v, want it refused", err)
	}
}

// The part of the swap follows the swap, never the memory.
func TestSwap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ ram, disk, want uint64 }{
		{60, 0, 0},
		{16, 8 * gib, 2 * gib},
		{512, 8 * gib, 2 * gib},
		{60, 16 * gib, 4 * gib},
		{60, 32 * gib, 8 * gib},
		{128, 64 * gib, 8 * gib},
	} {
		spec := desktop()
		spec.MemTotalKiB = tc.ram * gib
		spec.Swap = linux.SwapInfo{DiskSwapKiB: tc.disk, TotalSwapKiB: tc.disk}
		if c := mustSize(t, spec, nil); c.SwapMaxKiB != tc.want {
			t.Errorf("%d GiB with %d KiB swap: %d, want %d", tc.ram, tc.disk, c.SwapMaxKiB, tc.want)
		}
	}
	// A planned zram takes the place of the present one, so the limit is the same
	// before and after the restart.
	spec := desktop()
	spec.Swap.ZramSwapCount, spec.Swap.ZramSwapKiB, spec.Swap.TotalSwapKiB = 1, 4*gib, 20*gib
	c := mustSize(t, spec, options{limits.KeyZramPercent: "25"})
	if want := (16*gib + 15*gib) * 25 / 100; c.SwapMaxKiB != want || !strings.Contains(c.SwapMaxDerivation, "replacing 4.0 GiB active zram") {
		t.Errorf("with zram: %d, want %d (%s)", c.SwapMaxKiB, want, c.SwapMaxDerivation)
	}
}

func TestZramSwappinessAndFreeSpace(t *testing.T) {
	t.Parallel()
	fixed, portable := desktop(), desktop()
	fixed.FormFactor, portable.FormFactor = contract.FormFactorFixed, contract.FormFactorPortable
	if c := mustSize(t, fixed, nil); c.ZramPercent != 0 || !c.SwappinessManaged || c.Swappiness != 10 || c.DiskFloorPercent != 10 {
		t.Errorf("a fixed machine: zram %d, swappiness %d, free space %d", c.ZramPercent, c.Swappiness, c.DiskFloorPercent)
	}
	if c := mustSize(t, portable, nil); c.ZramPercent != 25 || c.Swappiness != 100 {
		t.Errorf("a notebook: zram %d, swappiness %d", c.ZramPercent, c.Swappiness)
	}
	portable.Swap.ZramGeneratorAvail = false
	if _, err := size(t, portable, nil); !errors.Is(err, limits.ErrPrecondition) || !strings.Contains(err.Error(), string(contract.UnitPackages)) {
		t.Errorf("zram without its program = %v", err)
	}
	c := mustSize(t, portable, options{
		limits.KeySwapMaxGiB: "0", limits.KeySwappiness: "keep", limits.KeyZramPercent: "0", limits.KeyTmpMode: "keep",
		limits.KeyDiskFreeFloorPercent: "0", limits.KeyOOMDMode: "off",
	})
	if c.SwapMaxKiB != 0 || c.SwappinessManaged || c.ZramPercent != 0 || c.TmpAction != limits.TmpActionUnchanged || c.DiskFloorEnabled || c.OOMDEnabled {
		t.Errorf("everything switched off = %+v", c)
	}
}

func TestTmp(t *testing.T) {
	t.Parallel()
	own, fstab, restarted := desktop(), desktop(), desktop()
	fstab.Tmp.Source = linux.TmpSourceFstab
	restarted.Tmp = linux.TmpInfo{FSType: "ext4", Masked: true}
	disk := options{limits.KeyTmpMode: "disk"}
	for name, tc := range map[string]struct {
		spec limits.HostSpec
		raw  options
		want limits.TmpAction
	}{
		"from the system":                    {own, nil, limits.TmpActionMaskTmpMount},
		"from the system, asked for":         {own, disk, limits.TmpActionMaskTmpMount},
		"from a line of a person":            {fstab, nil, limits.TmpActionRedirectCaches},
		"after the restart":                  {restarted, nil, limits.TmpActionMaskTmpMount},
		"after the restart, asked for":       {restarted, disk, limits.TmpActionMaskTmpMount},
		"after the restart, no longer asked": {restarted, options{limits.KeyTmpMode: "keep"}, limits.TmpActionUnchanged},
	} {
		if c := mustSize(t, tc.spec, tc.raw); c.TmpAction != tc.want {
			t.Errorf("/tmp %s: %s, want %s", name, c.TmpAction, tc.want)
		}
	}
	if _, err := size(t, fstab, disk); !errors.Is(err, limits.ErrPrecondition) {
		t.Errorf("a line of a person in fstab = %v, want it left alone", err)
	}
	link := desktop()
	link.Tmp.UnsafeLink = true
	if _, err := size(t, link, nil); !errors.Is(err, limits.ErrUnsafeTarget) {
		t.Errorf("a foreign link at tmp.mount = %v", err)
	}
}

// The home folder goes into a file that a shell reads.
func TestTheHomeFolderIsNoCode(t *testing.T) {
	t.Parallel()
	const redirect = "redirect-caches"
	for _, home := range []string{
		"/srv/agents/agent'01", "/srv/agents/agent\nexport PWN=1", "/srv/agents/$(id)", "/srv/agents/agent 01", "/tmp/agent-01", "srv/agents/agent-01",
	} {
		spec := desktop()
		spec.AgentHomeDir, spec.Tmp.Source = home, linux.TmpSourceFstab
		for _, raw := range []options{nil, {limits.KeyTmpMode: redirect}} {
			if _, err := size(t, spec, raw); !errors.Is(err, limits.ErrUnsafeTarget) {
				t.Errorf("home %q with %v = %v, want it refused", home, raw, err)
			}
		}
		if _, err := limits.RenderTmpCacheProfile("agent-01", home+"/tmp", "/srv/cache"); !errors.Is(err, limits.ErrUnsafeTarget) {
			t.Errorf("a file with %q = %v, want it refused", home, err)
		}
		if c := mustSize(t, spec, options{limits.KeyTmpMode: redirect, limits.KeyTmpCacheDir: "/srv/cache"}); c.TmpCacheBaseDir != "/srv/cache" {
			t.Errorf("a named folder = %q", c.TmpCacheBaseDir)
		}
	}
	if _, err := limits.RenderTmpCacheProfile("bad'user", "/srv/a", "/srv/b"); !errors.Is(err, limits.ErrInvalidConfig) {
		t.Errorf("a bad account = %v", err)
	}
}

func TestEachDiskIsNamedOnce(t *testing.T) {
	t.Parallel()
	disk := func(path, id string, free float64) linux.DiskUsage {
		return linux.DiskUsage{Path: path, FSID: id, FreePercent: free, TotalBytes: 500 * limits.BytesPerGiB, AvailBytes: uint64(free * 5 * float64(limits.BytesPerGiB))}
	}
	usages := []linux.DiskUsage{disk("/", "a", 6), disk("/var", "b", 50), disk("/srv/agents/agent-01", "a", 6)}
	got := limits.EvaluateDiskFloors(usages, mustSize(t, desktop(), nil))
	if len(got) != 1 || !strings.Contains(got[0].Message, "/ (also /srv/agents/agent-01) has 6.0%") || !strings.Contains(got[0].Message, "go clean -cache") {
		t.Errorf("little free space = %+v", got)
	}
	if got := limits.EvaluateDiskFloors(usages, mustSize(t, desktop(), options{limits.KeyDiskFreeFloorPercent: "0"})); len(got) != 0 {
		t.Errorf("switched off = %+v", got)
	}
	if got := limits.EvaluateDiskFloors(usages, mustSize(t, desktop(), options{limits.KeyDiskFreeFloorGiB: "300"})); len(got) != 2 {
		t.Errorf("below 300 GiB = %+v", got)
	}
}
