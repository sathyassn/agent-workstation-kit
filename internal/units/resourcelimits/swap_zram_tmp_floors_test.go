package resourcelimits_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

// Compile-time check that resourcelimits.Unit satisfies engine.RootUnit.
var _ engine.RootUnit = (*resourcelimits.Unit)(nil)

func seedSwapAndTmpFixture(
	t *testing.T,
	root string,
	swapsContent string,
	swappiness string,
	withZramGen bool,
	mountsContent string,
	withVendorTmpMount bool,
	fstabContent string,
) (*linux.SysctlProvider, *linux.UnitMaskProvider) {
	t.Helper()
	if swapsContent != "" {
		mustWrite(t, filepath.Join(root, "proc", "swaps"), swapsContent, 0o644)
	}
	if swappiness != "" {
		mustWrite(t, filepath.Join(root, "proc", "sys", "vm", "swappiness"), swappiness+"\n", 0o644)
	}
	if withZramGen {
		mustWrite(t, filepath.Join(root, "usr", "lib", "systemd", "system-generators", "zram-generator"), "#!/bin/sh\n", 0o755)
	}
	if mountsContent != "" {
		mustWrite(t, filepath.Join(root, "proc", "mounts"), mountsContent, 0o644)
	}
	if withVendorTmpMount {
		mustWrite(t, filepath.Join(root, "usr", "lib", "systemd", "system", "tmp.mount"), "[Mount]\nWhat=tmpfs\nWhere=/tmp\n", 0o644)
	}
	if fstabContent != "" {
		mustWrite(t, filepath.Join(root, "etc", "fstab"), fstabContent, 0o644)
	}
	sysctlProv, err := linux.NewSysctlProvider(root)
	if err != nil {
		t.Fatalf("NewSysctlProvider: %v", err)
	}
	maskProv, err := linux.NewUnitMaskProvider(root)
	if err != nil {
		t.Fatalf("NewUnitMaskProvider: %v", err)
	}
	return sysctlProv, maskProv
}

func TestSwapFormulaFromSwapDeviceNeverRAM(t *testing.T) {
	const gib = resourcelimits.KiBPerGiB

	cases := []struct {
		name      string
		ramGiB    uint64
		diskSwap  uint64
		zramSwap  uint64
		zramPct   *int
		wantKiB   uint64
		wantLabel string
	}{
		{name: "no swap at 60 GiB RAM", ramGiB: 60, diskSwap: 0, wantKiB: 0},
		{name: "8 GiB disk swap at 16 GiB RAM", ramGiB: 16, diskSwap: 8 * gib, wantKiB: 2 * gib},
		{name: "8 GiB disk swap at 512 GiB RAM (identical, never from RAM)", ramGiB: 512, diskSwap: 8 * gib, wantKiB: 2 * gib},
		{name: "16 GiB disk swap -> 4 GiB", ramGiB: 60, diskSwap: 16 * gib, wantKiB: 4 * gib},
		{name: "32 GiB disk swap -> 8 GiB cap", ramGiB: 60, diskSwap: 32 * gib, wantKiB: 8 * gib},
		{name: "64 GiB disk swap -> capped at 8 GiB", ramGiB: 128, diskSwap: 64 * gib, wantKiB: 8 * gib},
	}

	cfg, err := resourcelimits.ParseConfig(nil, "agent-01")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			swap := linux.SwapInfo{
				DiskSwapKiB:  tc.diskSwap,
				ZramSwapKiB:  tc.zramSwap,
				TotalSwapKiB: tc.diskSwap + tc.zramSwap,
			}
			if tc.diskSwap > 0 {
				swap.DiskSwapCount = 1
			}
			if tc.zramSwap > 0 {
				swap.ZramSwapCount = 1
			}
			c, err := resourcelimits.ComputeCeiling(resourcelimits.HostSpec{
				MemTotalKiB:   tc.ramGiB * gib,
				CPUCores:      16,
				Role:          linux.RoleDesktop,
				OOMDAvailable: true,
				Swap:          swap,
			}, cfg)
			if err != nil {
				t.Fatalf("ComputeCeiling: %v", err)
			}
			if c.SwapMaxKiB != tc.wantKiB {
				t.Fatalf("SwapMaxKiB = %d, want %d", c.SwapMaxKiB, tc.wantKiB)
			}
			if c.SwapMaxSource != resourcelimits.SourceFormula {
				t.Fatalf("SwapMaxSource = %q, want %q", c.SwapMaxSource, resourcelimits.SourceFormula)
			}
		})
	}

	// Planned zram replaces active zram rather than adding to it.
	cfgZram, err := resourcelimits.ParseConfig(map[contract.ConfigKey]string{
		resourcelimits.KeyZramPercent: "25",
	}, "agent-01")
	if err != nil {
		t.Fatalf("ParseConfig zram: %v", err)
	}
	cPlanned, err := resourcelimits.ComputeCeiling(resourcelimits.HostSpec{
		MemTotalKiB:   60 * gib,
		CPUCores:      16,
		Role:          linux.RoleDesktop,
		OOMDAvailable: true,
		Swap: linux.SwapInfo{
			DiskSwapCount:      1,
			DiskSwapKiB:        8 * gib,
			ZramSwapCount:      1,
			ZramSwapKiB:        4 * gib,
			TotalSwapKiB:       12 * gib,
			ZramGeneratorAvail: true,
		},
	}, cfgZram)
	if err != nil {
		t.Fatalf("ComputeCeiling planned zram: %v", err)
	}
	// Planned zram = 25% of 60 GiB = 15 GiB; basis = 8 + 15 = 23 GiB; 25% of 23 GiB = 5.75 GiB.
	wantBasisSwap := (8*gib + 15*gib) * 25 / 100
	if cPlanned.SwapMaxKiB != wantBasisSwap {
		t.Fatalf("SwapMaxKiB with planned zram = %d, want %d", cPlanned.SwapMaxKiB, wantBasisSwap)
	}
	if !strings.Contains(cPlanned.SwapMaxDerivation, "replacing 4.0 GiB active zram") {
		t.Fatalf("expected derivation to mention replacing active zram, got %q", cPlanned.SwapMaxDerivation)
	}
}

func TestZramSwappinessTmpAndDiskFloorDefaultsAndOptOuts(t *testing.T) {
	const gib = resourcelimits.KiBPerGiB

	baseSpec := resourcelimits.HostSpec{
		MemTotalKiB:   60 * gib,
		CPUCores:      16,
		Role:          linux.RoleDesktop,
		RoleReason:    "graphical.target active",
		OOMDAvailable: true,
		AgentHomeDir:  "/srv/agents/agent-01",
		Swap: linux.SwapInfo{
			DiskSwapCount:       1,
			DiskSwapKiB:         16 * gib,
			TotalSwapKiB:        16 * gib,
			Swappiness:          60,
			SwappinessAvailable: true,
			ZramGeneratorAvail:  true,
		},
		Tmp: linux.TmpInfo{
			FSType:  "tmpfs",
			IsTmpfs: true,
			Source:  linux.TmpSourceTmpMount,
		},
	}

	t.Run("defaults when unset on fixed host", func(t *testing.T) {
		cfg, err := resourcelimits.ParseConfig(nil, "agent-01")
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		spec := baseSpec
		spec.FormFactor = contract.FormFactorFixed
		c, err := resourcelimits.ComputeCeiling(spec, cfg)
		if err != nil {
			t.Fatalf("ComputeCeiling: %v", err)
		}
		if c.ZramPercent != 0 || c.ZramSource != resourcelimits.SourceDefault {
			t.Fatalf("fixed zram = %d (%s), want 0 (default)", c.ZramPercent, c.ZramSource)
		}
		if !c.SwappinessManaged || c.Swappiness != 10 || c.SwappinessSource != resourcelimits.SourceDefault {
			t.Fatalf("disk-only swappiness = managed:%v val:%d src:%s, want managed=true val=10 default", c.SwappinessManaged, c.Swappiness, c.SwappinessSource)
		}
		if c.TmpAction != resourcelimits.TmpActionMaskTmpMount || c.TmpSource != resourcelimits.SourceDefault {
			t.Fatalf("tmp action = %q (%s), want mask-tmp-mount (default)", c.TmpAction, c.TmpSource)
		}
		if !c.DiskFloorEnabled || c.DiskFloorPercent != 10 || c.DiskFloorSource != resourcelimits.SourceDefault {
			t.Fatalf("disk floor = enabled:%v pct:%d src:%s, want enabled=true pct=10 default", c.DiskFloorEnabled, c.DiskFloorPercent, c.DiskFloorSource)
		}
		if len(c.NonDefaults) != 0 {
			t.Fatalf("expected empty NonDefaults, got %v", c.NonDefaults)
		}
	})

	t.Run("portable form-factor default enables 25% zram and swappiness 100", func(t *testing.T) {
		cfg, err := resourcelimits.ParseConfig(nil, "agent-01")
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		spec := baseSpec
		spec.FormFactor = contract.FormFactorPortable
		c, err := resourcelimits.ComputeCeiling(spec, cfg)
		if err != nil {
			t.Fatalf("ComputeCeiling portable: %v", err)
		}
		if c.ZramPercent != 25 || c.ZramSource != resourcelimits.SourceDefault {
			t.Fatalf("portable zram = %d (%s), want 25 (default)", c.ZramPercent, c.ZramSource)
		}
		if !c.SwappinessManaged || c.Swappiness != 100 {
			t.Fatalf("portable swappiness with zram = managed:%v val:%d, want 100", c.SwappinessManaged, c.Swappiness)
		}
	})

	t.Run("missing systemd-zram-generator refuses with pointer to packages unit", func(t *testing.T) {
		cfg, err := resourcelimits.ParseConfig(map[contract.ConfigKey]string{
			resourcelimits.KeyZramPercent: "25",
		}, "agent-01")
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		spec := baseSpec
		spec.Swap.ZramGeneratorAvail = false
		_, err = resourcelimits.ComputeCeiling(spec, cfg)
		if !errors.Is(err, resourcelimits.ErrPrecondition) || !strings.Contains(err.Error(), string(contract.UnitPackages)) {
			t.Fatalf("err = %v, want ErrPrecondition mentioning %q", err, contract.UnitPackages)
		}
	})

	t.Run("all opt-outs disable their policies cleanly", func(t *testing.T) {
		cfg, err := resourcelimits.ParseConfig(map[contract.ConfigKey]string{
			resourcelimits.KeySwapMaxGiB:           "0",
			resourcelimits.KeySwappiness:           "keep",
			resourcelimits.KeyZramPercent:          "0",
			resourcelimits.KeyTmpMode:              "keep",
			resourcelimits.KeyDiskFreeFloorPercent: "0",
		}, "agent-01")
		if err != nil {
			t.Fatalf("ParseConfig opt-outs: %v", err)
		}
		spec := baseSpec
		spec.FormFactor = contract.FormFactorPortable
		spec.Swap.ZramGeneratorAvail = false // Opt-out must not require zram-generator.
		c, err := resourcelimits.ComputeCeiling(spec, cfg)
		if err != nil {
			t.Fatalf("ComputeCeiling opt-outs: %v", err)
		}
		if c.SwapMaxKiB != 0 || c.SwappinessManaged || c.ZramPercent != 0 || c.TmpAction != resourcelimits.TmpActionUnchanged || c.DiskFloorEnabled {
			t.Fatalf("opt-outs did not disable policies: %+v", c)
		}
		summary := c.FormatPlan("agent-01", 0)
		for _, want := range []string{"[override]", "opt-out", "resources.zram_percent=0", "resources.swappiness=keep", "resources.tmp=keep", "resources.disk_free_floor_percent=0"} {
			if !strings.Contains(summary, want) {
				t.Errorf("opt-out plan missing %q:\n%s", want, summary)
			}
		}
	})

	t.Run("explicit overrides are labelled in plan", func(t *testing.T) {
		cfg, err := resourcelimits.ParseConfig(map[contract.ConfigKey]string{
			resourcelimits.KeySwapMaxGiB:       "6",
			resourcelimits.KeySwappiness:       "30",
			resourcelimits.KeyZramPercent:      "50",
			resourcelimits.KeyTmpMode:          "redirect-caches",
			resourcelimits.KeyTmpCacheDir:      "/srv/cache/agent",
			resourcelimits.KeyDiskFreeFloorGiB: "25",
		}, "agent-01")
		if err != nil {
			t.Fatalf("ParseConfig overrides: %v", err)
		}
		c, err := resourcelimits.ComputeCeiling(baseSpec, cfg)
		if err != nil {
			t.Fatalf("ComputeCeiling overrides: %v", err)
		}
		if c.SwapMaxKiB != 6*gib || c.Swappiness != 30 || c.ZramPercent != 50 ||
			c.TmpAction != resourcelimits.TmpActionRedirectCaches || c.TmpCacheBaseDir != "/srv/cache/agent" ||
			c.DiskFloorBytes != 25*resourcelimits.BytesPerGiB {
			t.Fatalf("unexpected override ceiling: %+v", c)
		}
		summary := c.FormatPlan("agent-01", 0)
		for _, key := range []contract.ConfigKey{
			resourcelimits.KeySwapMaxGiB,
			resourcelimits.KeySwappiness,
			resourcelimits.KeyZramPercent,
			resourcelimits.KeyTmpMode,
			resourcelimits.KeyDiskFreeFloorGiB,
		} {
			if !strings.Contains(summary, string(key)) {
				t.Errorf("plan summary missing override label %q:\n%s", key, summary)
			}
		}
	})

	t.Run("tmp=disk refuses fstab tmpfs while tmp=auto redirects caches", func(t *testing.T) {
		fstabSpec := baseSpec
		fstabSpec.Tmp = linux.TmpInfo{FSType: "tmpfs", IsTmpfs: true, Source: linux.TmpSourceFstab}

		cfgDisk, err := resourcelimits.ParseConfig(map[contract.ConfigKey]string{
			resourcelimits.KeyTmpMode: "disk",
		}, "agent-01")
		if err != nil {
			t.Fatalf("ParseConfig tmp=disk: %v", err)
		}
		if _, err := resourcelimits.ComputeCeiling(fstabSpec, cfgDisk); !errors.Is(err, resourcelimits.ErrPrecondition) {
			t.Fatalf("tmp=disk on fstab err = %v, want ErrPrecondition", err)
		}

		cfgAuto, err := resourcelimits.ParseConfig(nil, "agent-01")
		if err != nil {
			t.Fatalf("ParseConfig auto: %v", err)
		}
		cAuto, err := resourcelimits.ComputeCeiling(fstabSpec, cfgAuto)
		if err != nil {
			t.Fatalf("ComputeCeiling auto on fstab: %v", err)
		}
		if cAuto.TmpAction != resourcelimits.TmpActionRedirectCaches || cAuto.TmpWarning == "" {
			t.Fatalf("expected auto on fstab to redirect caches with warning, got action=%q warn=%q", cAuto.TmpAction, cAuto.TmpWarning)
		}
	})
}

func TestTSK031ConfigValidation(t *testing.T) {
	badCases := []map[contract.ConfigKey]string{
		{resourcelimits.KeySwapMaxGiB: "04"},
		{resourcelimits.KeySwapMaxGiB: "-1"},
		{resourcelimits.KeySwapMaxPercent: "51"},
		{resourcelimits.KeySwapMaxGiB: "4", resourcelimits.KeySwapMaxPercent: "10"},
		{resourcelimits.KeySwappiness: "201"},
		{resourcelimits.KeySwappiness: "010"},
		{resourcelimits.KeySwappiness: "bogus"},
		{resourcelimits.KeyZramPercent: "101"},
		{resourcelimits.KeyZramPercent: "025"},
		{resourcelimits.KeyTmpMode: "tmpfs"},
		{resourcelimits.KeyTmpCacheDir: "/tmp"},
		{resourcelimits.KeyTmpCacheDir: "/tmp/sub"},
		{resourcelimits.KeyTmpCacheDir: "/"},
		{resourcelimits.KeyTmpCacheDir: "relative/cache"},
		{resourcelimits.KeyTmpCacheDir: "/srv/cache;rm"},
		{resourcelimits.KeyDiskFreeFloorPercent: "51"},
		{resourcelimits.KeyDiskFreeFloorPercent: "010"},
		{resourcelimits.KeyDiskFreeFloorGiB: "0"},
		{resourcelimits.KeyDiskFreeFloorPercent: "10", resourcelimits.KeyDiskFreeFloorGiB: "20"},
	}
	for i, raw := range badCases {
		if _, err := resourcelimits.ParseConfig(raw, "agent-01"); !errors.Is(err, resourcelimits.ErrInvalidConfig) {
			t.Errorf("case %d (%v): err = %v, want ErrInvalidConfig", i, raw, err)
		}
	}
}

func TestTmpCacheRefusesUnsafePasswdHomeDir(t *testing.T) {
	const gib = resourcelimits.KiBPerGiB

	unsafeHomes := []struct {
		name string
		home string
	}{
		{name: "single quote injection", home: "/srv/agents/agent'01"},
		{name: "newline injection", home: "/srv/agents/agent\nexport PWN=1"},
		{name: "shell metacharacters", home: "/srv/agents/$(id)"},
		{name: "space in path", home: "/srv/agents/agent 01"},
		{name: "inside /tmp", home: "/tmp/agent-01"},
		{name: "relative path", home: "srv/agents/agent-01"},
	}

	for _, tc := range unsafeHomes {
		t.Run("redirect-caches/"+tc.name, func(t *testing.T) {
			cfg, err := resourcelimits.ParseConfig(map[contract.ConfigKey]string{
				resourcelimits.KeyTmpMode: "redirect-caches",
			}, "agent-01")
			if err != nil {
				t.Fatalf("ParseConfig: %v", err)
			}
			spec := resourcelimits.HostSpec{
				MemTotalKiB:   60 * gib,
				CPUCores:      8,
				Role:          linux.RoleDesktop,
				OOMDAvailable: true,
				AgentHomeDir:  tc.home,
				Tmp:           linux.TmpInfo{FSType: "tmpfs", IsTmpfs: true, Source: linux.TmpSourceFstab},
			}
			if _, err := resourcelimits.ComputeCeiling(spec, cfg); !errors.Is(err, resourcelimits.ErrUnsafeTarget) {
				t.Fatalf("ComputeCeiling(%q) err = %v, want ErrUnsafeTarget", tc.home, err)
			}
		})

		t.Run("auto-fstab/"+tc.name, func(t *testing.T) {
			cfg, err := resourcelimits.ParseConfig(nil, "agent-01")
			if err != nil {
				t.Fatalf("ParseConfig: %v", err)
			}
			spec := resourcelimits.HostSpec{
				MemTotalKiB:   60 * gib,
				CPUCores:      8,
				Role:          linux.RoleDesktop,
				OOMDAvailable: true,
				AgentHomeDir:  tc.home,
				Tmp:           linux.TmpInfo{FSType: "tmpfs", IsTmpfs: true, Source: linux.TmpSourceFstab},
			}
			if _, err := resourcelimits.ComputeCeiling(spec, cfg); !errors.Is(err, resourcelimits.ErrUnsafeTarget) {
				t.Fatalf("ComputeCeiling auto(%q) err = %v, want ErrUnsafeTarget", tc.home, err)
			}
		})
	}

	t.Run("explicit safe tmp_cache_dir overrides unsafe passwd home", func(t *testing.T) {
		cfg, err := resourcelimits.ParseConfig(map[contract.ConfigKey]string{
			resourcelimits.KeyTmpMode:     "redirect-caches",
			resourcelimits.KeyTmpCacheDir: "/srv/cache/agent-01",
		}, "agent-01")
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		spec := resourcelimits.HostSpec{
			MemTotalKiB:   60 * gib,
			CPUCores:      8,
			Role:          linux.RoleDesktop,
			OOMDAvailable: true,
			AgentHomeDir:  "/srv/agents/agent'01",
			Tmp:           linux.TmpInfo{FSType: "tmpfs", IsTmpfs: true, Source: linux.TmpSourceFstab},
		}
		c, err := resourcelimits.ComputeCeiling(spec, cfg)
		if err != nil {
			t.Fatalf("ComputeCeiling with safe override: %v", err)
		}
		if c.TmpCacheBaseDir != "/srv/cache/agent-01" {
			t.Fatalf("TmpCacheBaseDir = %q, want /srv/cache/agent-01", c.TmpCacheBaseDir)
		}
	})

	t.Run("RenderTmpCacheProfile refuses unsafe paths directly", func(t *testing.T) {
		if _, err := resourcelimits.RenderTmpCacheProfile("agent-01", "/srv/agents/agent'01/tmp", "/srv/agents/agent-01/xdg"); !errors.Is(err, resourcelimits.ErrUnsafeTarget) {
			t.Fatalf("RenderTmpCacheProfile single-quote tmpDir = %v, want ErrUnsafeTarget", err)
		}
		if _, err := resourcelimits.RenderTmpCacheProfile("agent-01", "/srv/agents/agent-01/tmp", "/srv/agents/agent\n01/xdg"); !errors.Is(err, resourcelimits.ErrUnsafeTarget) {
			t.Fatalf("RenderTmpCacheProfile newline xdgDir = %v, want ErrUnsafeTarget", err)
		}
		if _, err := resourcelimits.RenderTmpCacheProfile("bad'user", "/srv/agents/agent-01/tmp", "/srv/agents/agent-01/xdg"); !errors.Is(err, resourcelimits.ErrInvalidConfig) {
			t.Fatalf("RenderTmpCacheProfile bad account = %v, want ErrInvalidConfig", err)
		}
	})

	t.Run("unit Plan refuses passwd home with single quote before profile drop-in", func(t *testing.T) {
		root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 8, false, false, false)
		mustWrite(t, filepath.Join(root, "etc", "passwd"),
			"root:x:0:0:root:/root:/bin/bash\nagent-01:x:1001:1001:Agent:/srv/agents/agent'01:/bin/zsh\n", 0o644)
		sysctlProv, maskProv := seedSwapAndTmpFixture(
			t, root, "", "60", false,
			"/dev/nvme0n1p2 / ext4 rw 0 0\ntmpfs /tmp tmpfs rw 0 0\n",
			false, "tmpfs /tmp tmpfs defaults 0 0\n",
		)
		eng, _, _ := newTestEngineWithOptions(t, root, contract.ScopeUser, sysd, oomdProv, sysctlProv, maskProv)
		unit, err := resourcelimits.New(resourcelimits.Options{
			AgentAccount:     "agent-01",
			Host:             adapter,
			OOMDProvider:     oomdProv,
			SysctlProvider:   sysctlProv,
			UnitMaskProvider: maskProv,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := eng.Plan(t.Context(), unit, contract.Inputs{
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		}); !errors.Is(err, resourcelimits.ErrUnsafeTarget) {
			t.Fatalf("unit Plan with single-quoted home = %v, want ErrUnsafeTarget", err)
		}
	})
}

func TestSwapZramTmpAndFloorsApplyVerifyRevertByteIdentical(t *testing.T) {
	t.Run("fresh root portable defaults apply, verify, revert with reboot notice", func(t *testing.T) {
		root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 16, true, true, false)
		sysctlProv, maskProv := seedSwapAndTmpFixture(
			t, root,
			"Filename\tType\tSize\tUsed\tPriority\n/swapfile\tfile\t16777216\t0\t-2\n",
			"60", true,
			"/dev/nvme0n1p2 / ext4 rw 0 0\ntmpfs /tmp tmpfs rw 0 0\n",
			true, "",
		)
		eng, journalDir, sink := newTestEngineWithOptions(t, root, contract.ScopeUser, sysd, oomdProv, sysctlProv, maskProv)
		unit, err := resourcelimits.New(resourcelimits.Options{
			AgentAccount:     "agent-01",
			Host:             adapter,
			OOMDProvider:     oomdProv,
			SysctlProvider:   sysctlProv,
			UnitMaskProvider: maskProv,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
			Platform:   contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
			FormFactor: contract.FormFactorPortable,
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := eng.Apply(t.Context(), unit, plan); err != nil {
			t.Fatalf("Apply: %v", err)
		}

		// Confirm live swappiness, sysctl file, zram-generator.conf, tmp.mount mask, and resource-floors.conf.
		swState, err := sysctlProv.Read(t.Context(), linux.SwappinessSysctlStateKey)
		if err != nil || swState.Value != "100" {
			t.Fatalf("live swappiness = %+v (err=%v), want 100", swState, err)
		}
		maskState, err := maskProv.Read(t.Context(), linux.TmpMountMaskStateKey)
		if err != nil || maskState.Value != linux.TmpMaskStateMasked {
			t.Fatalf("tmp.mount mask = %+v (err=%v), want masked", maskState, err)
		}
		for _, p := range []string{
			linux.SwappinessSysctlPath,
			linux.ZramGeneratorConfPath,
			linux.ResourceFloorsConfPath,
		} {
			if _, statErr := os.Lstat(filepath.Join(root, p)); statErr != nil {
				t.Fatalf("expected %s to exist after apply: %v", p, statErr)
			}
		}

		res, err := unit.Verify(t.Context(), plan)
		if err != nil || res.Outcome != contract.OutcomeVerified {
			t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
		}
		swapCh := findCheck(t, res.Checks, resourcelimits.CheckSwapAndZram)
		if !swapCh.OK || !strings.Contains(swapCh.Detail, "zram0") || !strings.Contains(swapCh.Detail, "next boot") {
			t.Fatalf("unexpected CheckSwapAndZram: %+v", swapCh)
		}
		tmpCh := findCheck(t, res.Checks, resourcelimits.CheckTmpPolicy)
		if !tmpCh.OK || !strings.Contains(tmpCh.Detail, "next boot") {
			t.Fatalf("unexpected CheckTmpPolicy: %+v", tmpCh)
		}

		// Revert and confirm everything is removed/restored and reboot-required items are stated.
		receipt := readLastReceipt(t, journalDir)
		runRevertInEngine(t, eng, unit, receipt)

		swAfter, err := sysctlProv.Read(t.Context(), linux.SwappinessSysctlStateKey)
		if err != nil || swAfter.Value != "60" {
			t.Fatalf("swappiness after revert = %+v (err=%v), want 60", swAfter, err)
		}
		maskAfter, err := maskProv.Read(t.Context(), linux.TmpMountMaskStateKey)
		if err != nil || maskAfter.Value != linux.TmpMaskStateUnmasked {
			t.Fatalf("tmp.mount after revert = %+v (err=%v), want unmasked", maskAfter, err)
		}
		for _, p := range []string{
			linux.AgentWorkSlicePath,
			linux.AgentParentSliceDropInPath,
			linux.SwappinessSysctlPath,
			linux.ZramGeneratorConfPath,
			linux.ResourceFloorsConfPath,
			linux.ResourceFloorsDir,
		} {
			if _, statErr := os.Lstat(filepath.Join(root, p)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("expected %s removed after revert, got err=%v", p, statErr)
			}
		}

		// Check that Revert emitted an event stating what takes effect only after a reboot.
		foundRebootMsg := false
		for _, ev := range sink.snapshot() {
			if ev.Kind == contract.EventOutput &&
				strings.Contains(ev.Text, "reverted resource policy") &&
				strings.Contains(ev.Text, "zram") &&
				strings.Contains(ev.Text, "/tmp") &&
				strings.Contains(ev.Text, "reboot") {
				foundRebootMsg = true
				break
			}
		}
		if !foundRebootMsg {
			t.Fatalf("expected Revert to emit event stating zram and /tmp take effect only after a reboot; events=%+v", sink.snapshot())
		}

		// Interrupted/repeat revert is idempotent.
		runRevertInEngine(t, eng, unit, receipt)
	})

	t.Run("pre-existing swap, zram and floor files restored byte-identically", func(t *testing.T) {
		root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 16, true, false, false)
		sysctlProv, maskProv := seedSwapAndTmpFixture(
			t, root,
			"Filename\tType\tSize\tUsed\tPriority\n/swapfile\tfile\t16777216\t0\t-2\n",
			"45", true,
			"/dev/nvme0n1p2 / ext4 rw 0 0\n",
			false, "",
		)
		origSysctl := []byte("# operator custom swappiness\nvm.swappiness = 45\n")
		origZram := []byte("# operator custom zram\n[zram0]\nzram-size = ram / 8\n")
		origFloors := []byte("# operator custom floors\ndisk_free_floor_percent=15\n")
		mustWrite(t, filepath.Join(root, linux.SwappinessSysctlPath), string(origSysctl), 0o644)
		mustWrite(t, filepath.Join(root, linux.ZramGeneratorConfPath), string(origZram), 0o644)
		mustWrite(t, filepath.Join(root, linux.ResourceFloorsConfPath), string(origFloors), 0o644)

		eng, journalDir, _ := newTestEngineWithOptions(t, root, contract.ScopeUser, sysd, oomdProv, sysctlProv, maskProv)
		unit, err := resourcelimits.New(resourcelimits.Options{
			AgentAccount:     "agent-01",
			Host:             adapter,
			OOMDProvider:     oomdProv,
			SysctlProvider:   sysctlProv,
			UnitMaskProvider: maskProv,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
			Config: map[contract.ConfigKey]string{
				resourcelimits.KeyZramPercent: "25",
			},
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := eng.Apply(t.Context(), unit, plan); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		receipt := readLastReceipt(t, journalDir)

		// Simulate an interrupted revert by restoring one file early, then run Revert to completion.
		mustWrite(t, filepath.Join(root, linux.ResourceFloorsConfPath), string(origFloors), 0o600)
		runRevertInEngine(t, eng, unit, receipt)

		for path, want := range map[string][]byte{
			linux.SwappinessSysctlPath:   origSysctl,
			linux.ZramGeneratorConfPath:  origZram,
			linux.ResourceFloorsConfPath: origFloors,
		} {
			// #nosec G304 -- path is a fixed logical path inside t.TempDir().
			got, readErr := os.ReadFile(filepath.Join(root, path))
			if readErr != nil {
				t.Fatalf("read restored %s: %v", path, readErr)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("%s not byte-identical after revert:\ngot:  %q\nwant: %q", path, got, want)
			}
		}
		swAfter, err := sysctlProv.Read(t.Context(), linux.SwappinessSysctlStateKey)
		if err != nil || swAfter.Value != "45" {
			t.Fatalf("swappiness after revert = %+v (err=%v), want 45", swAfter, err)
		}
	})
}

func TestTmpFstabCacheRedirectApplyVerifyRevert(t *testing.T) {
	root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 8, false, false, false)
	origFstab := "UUID=1234 / ext4 errors=remount-ro 0 1\ntmpfs /tmp tmpfs defaults,size=8G 0 0\n"
	sysctlProv, maskProv := seedSwapAndTmpFixture(
		t, root, "", "60", false,
		"/dev/nvme0n1p2 / ext4 rw 0 0\ntmpfs /tmp tmpfs rw 0 0\n",
		true, origFstab,
	)
	eng, journalDir, sink := newTestEngineWithOptions(t, root, contract.ScopeUser, sysd, oomdProv, sysctlProv, maskProv)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount:     "agent-01",
		Host:             adapter,
		OOMDProvider:     oomdProv,
		SysctlProvider:   sysctlProv,
		UnitMaskProvider: maskProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := eng.Apply(t.Context(), unit, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// /etc/fstab must remain untouched and tmp.mount must NOT be masked.
	// #nosec G304 -- root belongs to t.TempDir().
	fstabAfter, err := os.ReadFile(filepath.Join(root, "etc", "fstab"))
	if err != nil || string(fstabAfter) != origFstab {
		t.Fatalf("fstab modified: got %q (err=%v)", string(fstabAfter), err)
	}
	maskState, err := maskProv.Read(t.Context(), linux.TmpMountMaskStateKey)
	if err != nil || maskState.Value != linux.TmpMaskStateUnmasked {
		t.Fatalf("tmp.mount should remain unmasked for fstab tmpfs, got %+v (err=%v)", maskState, err)
	}
	// #nosec G304 -- root belongs to t.TempDir().
	profileRaw, err := os.ReadFile(filepath.Join(root, linux.TmpCacheProfilePath))
	if err != nil {
		t.Fatalf("read cache redirect profile: %v", err)
	}
	for _, want := range []string{"agent-01", "TMPDIR='/srv/agents/agent-01/.cache/agent-workstation-kit/tmp'", "XDG_CACHE_HOME='/srv/agents/agent-01/.cache/agent-workstation-kit/xdg'"} {
		if !strings.Contains(string(profileRaw), want) {
			t.Errorf("cache redirect profile missing %q:\n%s", want, string(profileRaw))
		}
	}

	res, err := unit.Verify(t.Context(), plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}
	if !strings.Contains(findCheck(t, res.Checks, resourcelimits.CheckTmpPolicy).Detail, "redirected off tmpfs") {
		t.Fatalf("unexpected CheckTmpPolicy: %+v", findCheck(t, res.Checks, resourcelimits.CheckTmpPolicy))
	}

	// Revert removes the profile script and states no reboot is required.
	receipt := readLastReceipt(t, journalDir)
	runRevertInEngine(t, eng, unit, receipt)
	if _, err := os.Lstat(filepath.Join(root, linux.TmpCacheProfilePath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s removed after revert, got err=%v", linux.TmpCacheProfilePath, err)
	}
	foundNoReboot := false
	for _, ev := range sink.snapshot() {
		if ev.Kind == contract.EventOutput && strings.Contains(ev.Text, "no reboot required") {
			foundNoReboot = true
			break
		}
	}
	if !foundNoReboot {
		t.Fatalf("expected revert event stating no reboot required; events=%+v", sink.snapshot())
	}
}

func TestLowDiskSpaceFlagsAlertAndCleanupGuidance(t *testing.T) {
	root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 8, false, false, false)
	// Simulate 6% free space on / (30 GiB of 500 GiB) and 50% on /var.
	adapter.SetStatfsFunc(func(logicalPath string) (linux.DiskUsage, error) {
		if logicalPath == "/var" {
			return linux.DiskUsage{
				Path:        logicalPath,
				TotalBytes:  200 * resourcelimits.BytesPerGiB,
				AvailBytes:  100 * resourcelimits.BytesPerGiB,
				FreePercent: 50.0,
				FSID:        "fs-var",
			}, nil
		}
		return linux.DiskUsage{
			Path:        logicalPath,
			TotalBytes:  500 * resourcelimits.BytesPerGiB,
			AvailBytes:  30 * resourcelimits.BytesPerGiB,
			FreePercent: 6.0,
			FSID:        "fs-root",
		}, nil
	})
	eng, _, sink := newTestEngineWithOptions(t, root, contract.ScopeUser, sysd, oomdProv)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	details, ok := unit.PlanDetails(plan.ID)
	if !ok || len(details.DiskAlerts) != 1 {
		t.Fatalf("expected 1 deduplicated disk alert, got ok=%v alerts=%+v", ok, details.DiskAlerts)
	}
	if !strings.Contains(details.Summary, "WARN:") || !strings.Contains(details.Summary, "go clean -cache") {
		t.Fatalf("expected low disk alert and cleanup guidance in plan summary:\n%s", details.Summary)
	}

	// Apply succeeds (warn-only, never rolls back policy) and emits EventWarning.
	if err := eng.Apply(t.Context(), unit, plan); err != nil {
		t.Fatalf("Apply on low disk: %v", err)
	}
	foundWarn := false
	for _, ev := range sink.snapshot() {
		if ev.Kind == contract.EventWarning && strings.Contains(ev.Text, "6.0%") && strings.Contains(ev.Text, "go clean -cache") {
			foundWarn = true
			break
		}
	}
	if !foundWarn {
		t.Fatalf("expected Apply EventWarning with disk floor alert and cleanup guidance; events=%+v", sink.snapshot())
	}

	// Verify surfaces the warning and cleanup guidance in CheckDiskFreeFloors.
	res, err := unit.Verify(t.Context(), plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify on low disk: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}
	floorCh := findCheck(t, res.Checks, resourcelimits.CheckDiskFreeFloors)
	if !floorCh.OK || !strings.Contains(floorCh.Detail, "WARN:") || !strings.Contains(floorCh.Detail, "npm cache clean") {
		t.Fatalf("unexpected CheckDiskFreeFloors on low disk: %+v", floorCh)
	}

	// Opt-out resources.disk_free_floor_percent=0 disables the alert and floor file.
	optOutPlan, err := eng.Plan(t.Context(), unit, contract.Inputs{
		Config: map[contract.ConfigKey]string{
			resourcelimits.KeyDiskFreeFloorPercent: "0",
		},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan opt-out floor: %v", err)
	}
	optDetails, ok := unit.PlanDetails(optOutPlan.ID)
	if !ok || len(optDetails.DiskAlerts) != 0 {
		t.Fatalf("expected 0 disk alerts when opted out, got %+v", optDetails.DiskAlerts)
	}
}

func TestRootAdmissionFreshUnitPersistenceAndSymlinkedTempRoot(t *testing.T) {
	// Exercise symlinked root canonicalisation (mirroring macOS /var -> /private/var t.TempDir).
	outer := t.TempDir()
	realRoot := filepath.Join(outer, "real-root")
	symlinkRoot := filepath.Join(outer, "link-root")
	mustMkdir(t, realRoot)
	if err := os.Symlink(realRoot, symlinkRoot); err != nil {
		t.Fatalf("symlink root: %v", err)
	}

	// Populate Linux fixture inside realRoot, construct adapter and providers via symlinkRoot.
	mustMkdir(t, filepath.Join(realRoot, "run", "systemd", "system"))
	mustMkdir(t, filepath.Join(realRoot, "sys", "fs", "cgroup"))
	mustMkdir(t, filepath.Join(realRoot, "proc"))
	mustMkdir(t, filepath.Join(realRoot, "etc", "systemd", "user"))
	mustMkdir(t, filepath.Join(realRoot, "etc", "systemd", "system"))
	mustMkdir(t, filepath.Join(realRoot, "srv", "agents", "agent-01"))
	mustWrite(t, filepath.Join(realRoot, "etc", "passwd"),
		"root:x:0:0:root:/root:/bin/bash\nagent-01:x:1001:1001:Agent:/srv/agents/agent-01:/bin/zsh\n", 0o644)
	mustWrite(t, filepath.Join(realRoot, "sys", "fs", "cgroup", "cgroup.controllers"), "cpuset cpu io memory pids\n", 0o644)
	mustWrite(t, filepath.Join(realRoot, "proc", "meminfo"), fmt.Sprintf("MemTotal:       %d kB\n", 60*resourcelimits.KiBPerGiB), 0o644)
	mustWrite(t, filepath.Join(realRoot, "proc", "cpuinfo"), "processor\t: 0\nprocessor\t: 1\nprocessor\t: 2\nprocessor\t: 3\n", 0o644)
	sysctlProv, maskProv := seedSwapAndTmpFixture(
		t, symlinkRoot,
		"Filename\tType\tSize\tUsed\tPriority\n/swapfile\tfile\t16777216\t0\t-2\n",
		"60", true,
		"/dev/nvme0n1p2 / ext4 rw 0 0\ntmpfs /tmp tmpfs rw 0 0\n",
		true, "",
	)

	sysd := newFakeSystemd(symlinkRoot, true, false, false)
	adapter, err := linux.NewResourceAdapter(symlinkRoot, sysd, linux.DefaultResourceBinaries())
	if err != nil {
		t.Fatalf("NewResourceAdapter symlinkRoot: %v", err)
	}
	adapter.SetStatfsFunc(healthyDiskUsage)
	oomdProv := linux.NewOomdServiceProvider(sysd, "")

	inputs := contract.Inputs{
		Config: map[contract.ConfigKey]string{
			resourcelimits.KeyAgentAccount: "agent-01",
			resourcelimits.KeyZramPercent:  "25",
		},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	}

	// 1. Root-scope admission checks: ScopeRoot refuses unapproved Apply and non-root ApplyRoot.
	planUnit, err := resourcelimits.New(resourcelimits.Options{
		Host:             adapter,
		OOMDProvider:     oomdProv,
		SysctlProvider:   sysctlProv,
		UnitMaskProvider: maskProv,
	})
	if err != nil {
		t.Fatalf("New planUnit: %v", err)
	}
	rootEng, rootJournalDir, _ := newTestEngineWithOptions(t, symlinkRoot, contract.ScopeRoot, sysd, oomdProv, sysctlProv, maskProv)
	rootPlan, err := rootEng.Plan(t.Context(), planUnit, inputs)
	if err != nil {
		t.Fatalf("rootEng.Plan: %v", err)
	}
	phrase := engine.ApprovalPhrase(rootPlan.Digest)
	if len(phrase) != 12 {
		t.Fatalf("ApprovalPhrase(%q) = %q (len %d), want 12 chars", rootPlan.Digest, phrase, len(phrase))
	}
	if err := rootEng.Apply(t.Context(), planUnit, rootPlan); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
		t.Fatalf("ScopeRoot Apply err = %v (exit %d), want ErrRootApprovalRequired (exit 3)", err, engine.ExitCode(err))
	}
	if os.Geteuid() != 0 {
		if err := rootEng.ApplyRoot(t.Context(), planUnit, rootPlan, phrase); !errors.Is(err, engine.ErrRootApprovalRequired) || engine.ExitCode(err) != contract.ExitPersonMustAct {
			t.Fatalf("non-root ApplyRoot err = %v (exit %d), want ErrRootApprovalRequired (exit 3)", err, engine.ExitCode(err))
		}
		entries, err := os.ReadDir(filepath.Join(rootJournalDir, "handovers"))
		if err != nil || len(entries) == 0 {
			t.Fatalf("expected recorded root handover in %s/handovers, got entries=%d err=%v", rootJournalDir, len(entries), err)
		}
	}

	// 2. Fresh-Unit CheckPreconditions with StagedInputs (empty plan cache!).
	freshApplyUnit, err := resourcelimits.New(resourcelimits.Options{
		Host:             adapter,
		OOMDProvider:     oomdProv,
		SysctlProvider:   sysctlProv,
		UnitMaskProvider: maskProv,
	})
	if err != nil {
		t.Fatalf("New freshApplyUnit: %v", err)
	}
	// Without StagedInputs and empty cache, CheckPreconditions must fail with ErrPlanUnknown.
	if err := freshApplyUnit.CheckPreconditions(t.Context(), rootPlan); !errors.Is(err, resourcelimits.ErrPlanUnknown) {
		t.Fatalf("CheckPreconditions without StagedInputs = %v, want ErrPlanUnknown", err)
	}

	// Drift in live vm.swappiness is detected by fresh-Unit CheckPreconditions.
	stagedPlan := rootPlan
	inputsCopy := inputs
	stagedPlan.StagedInputs = &inputsCopy
	if err := sysctlProv.Write(t.Context(), linux.SwappinessSysctlStateKey, contract.State{Value: "55"}); err != nil {
		t.Fatalf("drift swappiness: %v", err)
	}
	if err := freshApplyUnit.CheckPreconditions(t.Context(), stagedPlan); !errors.Is(err, resourcelimits.ErrPlanDrifted) {
		t.Fatalf("CheckPreconditions on drifted swappiness = %v, want ErrPlanDrifted", err)
	}
	if err := sysctlProv.Write(t.Context(), linux.SwappinessSysctlStateKey, contract.State{Value: "60"}); err != nil {
		t.Fatalf("restore swappiness: %v", err)
	}

	// With clean state and StagedInputs, fresh Unit passes CheckPreconditions and applies cleanly.
	if err := freshApplyUnit.CheckPreconditions(t.Context(), stagedPlan); err != nil {
		t.Fatalf("CheckPreconditions clean: %v", err)
	}
	eng, journalDir, sink := newTestEngineWithOptions(t, symlinkRoot, contract.ScopeUser, sysd, oomdProv, sysctlProv, maskProv)
	if err := eng.Apply(t.Context(), freshApplyUnit, stagedPlan); err != nil {
		t.Fatalf("fresh-unit Apply via StagedInputs: %v", err)
	}

	// 3. Brand-new Unit (empty cache, no default agent) verifies cleanly AND catches live drift.
	freshVerifyUnit, err := resourcelimits.New(resourcelimits.Options{
		Host:             adapter,
		OOMDProvider:     oomdProv,
		SysctlProvider:   sysctlProv,
		UnitMaskProvider: maskProv,
	})
	if err != nil {
		t.Fatalf("New freshVerifyUnit: %v", err)
	}
	res, err := freshVerifyUnit.Verify(t.Context(), rootPlan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("fresh Verify: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// Drift live swappiness and confirm fresh-Unit Verify catches it.
	if err := sysctlProv.Write(t.Context(), linux.SwappinessSysctlStateKey, contract.State{Value: "10"}); err != nil {
		t.Fatalf("drift live swappiness: %v", err)
	}
	driftRes, err := freshVerifyUnit.Verify(t.Context(), rootPlan)
	if err != nil || driftRes.Outcome != contract.OutcomeFailed || findCheck(t, driftRes.Checks, resourcelimits.CheckSwapAndZram).OK {
		t.Fatalf("expected fresh Verify to fail on drifted swappiness, got outcome=%q checks=%+v (err=%v)", driftRes.Outcome, driftRes.Checks, err)
	}
	if err := sysctlProv.Write(t.Context(), linux.SwappinessSysctlStateKey, contract.State{Value: "100"}); err != nil {
		t.Fatalf("restore live swappiness: %v", err)
	}

	// 4. Brand-new Unit (empty cache, no default agent) reverts cleanly and states reboot items.
	freshRevertUnit, err := resourcelimits.New(resourcelimits.Options{
		Host:             adapter,
		OOMDProvider:     oomdProv,
		SysctlProvider:   sysctlProv,
		UnitMaskProvider: maskProv,
	})
	if err != nil {
		t.Fatalf("New freshRevertUnit: %v", err)
	}
	receipt := readLastReceipt(t, journalDir)
	runRevertInEngine(t, eng, freshRevertUnit, receipt)

	swAfter, err := sysctlProv.Read(t.Context(), linux.SwappinessSysctlStateKey)
	if err != nil || swAfter.Value != "60" {
		t.Fatalf("fresh revert swappiness = %+v (err=%v), want 60", swAfter, err)
	}
	maskAfter, err := maskProv.Read(t.Context(), linux.TmpMountMaskStateKey)
	if err != nil || maskAfter.Value != linux.TmpMaskStateUnmasked {
		t.Fatalf("fresh revert tmp.mount = %+v (err=%v), want unmasked", maskAfter, err)
	}
	foundReboot := false
	for _, ev := range sink.snapshot() {
		if ev.Kind == contract.EventOutput && strings.Contains(ev.Text, "zram") && strings.Contains(ev.Text, "/tmp") && strings.Contains(ev.Text, "reboot") {
			foundReboot = true
			break
		}
	}
	if !foundReboot {
		t.Fatalf("expected fresh-unit revert reboot notice; events=%+v", sink.snapshot())
	}
}
