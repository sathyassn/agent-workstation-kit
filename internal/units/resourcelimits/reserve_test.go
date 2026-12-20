package resourcelimits

import (
	"errors"
	"strings"
	"testing"
)

const giB uint64 = 1024 * 1024 * 1024

func TestComputeLimitsStandardRAMPoints(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		ramGiB       float64
		role         HostRole
		swapGiB      uint64
		cores        int
		wantMaxMin   float64
		wantMaxMax   float64
		wantGapMinGi float64
		wantGapMaxGi float64
	}{
		{name: "16GiB headless", ramGiB: 16, role: RoleHeadless, swapGiB: 8, cores: 4, wantMaxMin: 13.5, wantMaxMax: 13.8, wantGapMinGi: 1.3, wantGapMaxGi: 1.4},
		{name: "60GiB desktop", ramGiB: 60, role: RoleDesktop, swapGiB: 16, cores: 16, wantMaxMin: 50.7, wantMaxMax: 50.9, wantGapMinGi: 5.0, wantGapMaxGi: 5.2},
		{name: "128GiB desktop", ramGiB: 128, role: RoleDesktop, swapGiB: 64, cores: 32, wantMaxMin: 117.3, wantMaxMax: 117.6, wantGapMinGi: 7.9, wantGapMaxGi: 8.1},
		{name: "512GiB headless", ramGiB: 512, role: RoleHeadless, swapGiB: 64, cores: 64, wantMaxMin: 499.6, wantMaxMax: 499.9, wantGapMinGi: 7.9, wantGapMaxGi: 8.1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lim, err := ComputeLimits(SizingInputs{
				TotalRAMBytes:  uint64(tc.ramGiB * float64(giB)),
				TotalSwapBytes: tc.swapGiB * giB,
				CPUCores:       tc.cores,
				Role:           tc.role,
			})
			if err != nil {
				t.Fatalf("ComputeLimits: %v", err)
			}
			gotMax := float64(lim.MemoryMaxBytes) / float64(giB)
			gotGap := float64(lim.MemoryMaxBytes-lim.MemoryHighBytes) / float64(giB)
			if gotMax < tc.wantMaxMin || gotMax > tc.wantMaxMax {
				t.Errorf("MemoryMax = %.2f GiB, want [%.2f, %.2f]", gotMax, tc.wantMaxMin, tc.wantMaxMax)
			}
			if gotGap < tc.wantGapMinGi || gotGap > tc.wantGapMaxGi {
				t.Errorf("MemoryMax-MemoryHigh gap = %.2f GiB, want [%.2f, %.2f]", gotGap, tc.wantGapMinGi, tc.wantGapMaxGi)
			}
			if lim.MemoryHighBytes == 0 || lim.MemoryHighBytes >= lim.MemoryMaxBytes {
				t.Errorf("MemoryHigh=%d must be strictly between 0 and MemoryMax=%d", lim.MemoryHighBytes, lim.MemoryMaxBytes)
			}
			if lim.SessionMemoryLowBytes == 0 || lim.AppMemoryLowBytes == 0 {
				t.Errorf("desktop MemoryLow protection should be on by default: session=%d app=%d", lim.SessionMemoryLowBytes, lim.AppMemoryLowBytes)
			}
			if lim.SessionMemoryLowBytes+lim.AppMemoryLowBytes > lim.ReserveBytes {
				t.Errorf("MemoryLow sum (%d) exceeds reserve (%d)", lim.SessionMemoryLowBytes+lim.AppMemoryLowBytes, lim.ReserveBytes)
			}
		})
	}
}

func TestMeasuredReserveRuleAC6(t *testing.T) {
	t.Parallel()

	t.Run("measurement below role default keeps role default", func(t *testing.T) {
		t.Parallel()
		// p95 = 4.0 GiB -> 4.0 * 1.5 = 6.0 GiB < 8.0 GiB desktop default
		samples := make([]uint64, 20)
		for i := range samples {
			samples[i] = 4 * giB
		}
		lim, err := ComputeLimits(SizingInputs{
			TotalRAMBytes: 64 * giB,
			CPUCores:      16,
			Role:          RoleDesktop,
			Baseline:      Baseline{Samples: samples, Source: BaselineLinuxCgroup},
		})
		if err != nil {
			t.Fatalf("ComputeLimits: %v", err)
		}
		if lim.FixedReserveBytes != 8*giB {
			t.Fatalf("FixedReserveBytes = %d, want 8 GiB", lim.FixedReserveBytes)
		}
		if lim.FixedReserveSource != SourceRoleDefault || !lim.HasBaseline {
			t.Fatalf("source=%s hasBaseline=%v", lim.FixedReserveSource, lim.HasBaseline)
		}
		text := FormatPlanExplanation(PlanSummary{OS: "linux", Limits: lim, DesktopProtection: true})
		if !strings.Contains(text, "8.0 GiB") || !strings.Contains(text, "6.0 GiB") {
			t.Fatalf("plan must show default and measured numbers side by side:\n%s", text)
		}
	})

	t.Run("measurement above role default raises fixed reserve", func(t *testing.T) {
		t.Parallel()
		// p95 = 7.0 GiB -> 7.0 * 1.5 = 10.5 GiB > 8.0 GiB desktop default
		samples := make([]uint64, 20)
		for i := range samples {
			samples[i] = 7 * giB
		}
		lim, err := ComputeLimits(SizingInputs{
			TotalRAMBytes: 64 * giB,
			CPUCores:      16,
			Role:          RoleDesktop,
			Baseline:      Baseline{Samples: samples, Source: BaselineLinuxCgroup},
		})
		if err != nil {
			t.Fatalf("ComputeLimits: %v", err)
		}
		want := uint64(10.5 * float64(giB))
		if lim.FixedReserveBytes != want {
			t.Fatalf("FixedReserveBytes = %d, want %d (10.5 GiB)", lim.FixedReserveBytes, want)
		}
		if lim.FixedReserveSource != SourceMeasuredP95 {
			t.Fatalf("source = %s, want %s", lim.FixedReserveSource, SourceMeasuredP95)
		}
	})

	t.Run("missing baseline falls back to role default", func(t *testing.T) {
		t.Parallel()
		lim, err := ComputeLimits(SizingInputs{
			TotalRAMBytes: 64 * giB,
			CPUCores:      16,
			Role:          RoleHeadless,
		})
		if err != nil {
			t.Fatalf("ComputeLimits: %v", err)
		}
		if lim.FixedReserveBytes != 2*giB || lim.HasBaseline {
			t.Fatalf("expected 2 GiB headless default without baseline, got fixed=%d hasBaseline=%v", lim.FixedReserveBytes, lim.HasBaseline)
		}
		text := FormatPlanExplanation(PlanSummary{OS: "linux", Limits: lim, DesktopProtection: true})
		if !strings.Contains(text, "no baseline") || !strings.Contains(text, "2.0 GiB") {
			t.Fatalf("plan must explain missing baseline beside role default:\n%s", text)
		}
	})

	t.Run("explicit override always wins and is labelled", func(t *testing.T) {
		t.Parallel()
		override := 5 * giB
		samples := []uint64{10 * giB, 10 * giB, 10 * giB}
		lim, err := ComputeLimits(SizingInputs{
			TotalRAMBytes:        64 * giB,
			CPUCores:             16,
			Role:                 RoleDesktop,
			Baseline:             Baseline{Samples: samples, Source: BaselineLinuxCgroup},
			ExplicitFixedReserve: &override,
		})
		if err != nil {
			t.Fatalf("ComputeLimits: %v", err)
		}
		if lim.FixedReserveBytes != override || lim.FixedReserveSource != SourceExplicitOverride {
			t.Fatalf("explicit override did not win: fixed=%d source=%s", lim.FixedReserveBytes, lim.FixedReserveSource)
		}
		text := FormatPlanExplanation(PlanSummary{OS: "linux", Limits: lim, DesktopProtection: true})
		if !strings.Contains(strings.ToLower(text), "explicit override") {
			t.Fatalf("plan did not label explicit override:\n%s", text)
		}
	})

	t.Run("macOS approximate baseline uses same rule and labels approximate", func(t *testing.T) {
		t.Parallel()
		samples := make([]uint64, 20)
		for i := range samples {
			samples[i] = 6 * giB // 6 * 1.5 = 9.0 GiB > 8.0 GiB desktop default
		}
		lim, err := ComputeLimits(SizingInputs{
			TotalRAMBytes: 64 * giB,
			CPUCores:      12,
			Role:          RoleDesktop,
			Baseline:      Baseline{Samples: samples, Source: BaselineDarwinPSApprox},
		})
		if err != nil {
			t.Fatalf("ComputeLimits: %v", err)
		}
		if lim.FixedReserveBytes != 9*giB || !lim.BaselineApproximate {
			t.Fatalf("macOS approximate: fixed=%d approx=%v", lim.FixedReserveBytes, lim.BaselineApproximate)
		}
		text := FormatPlanExplanation(PlanSummary{OS: "darwin", Limits: lim})
		if !strings.Contains(strings.ToLower(text), "approximate") || !strings.Contains(text, "9.0 GiB") || !strings.Contains(text, "8.0 GiB") {
			t.Fatalf("macOS plan must label approximate and show measured and default side by side:\n%s", text)
		}
	})

	t.Run("59.5 GiB desktop data point keeps accepted 45 and 50 GiB", func(t *testing.T) {
		t.Parallel()
		ramBytes := uint64(59.5 * float64(giB))
		// 19 normal non-reclaimable samples around 4.5-4.8 GiB (with 12 GiB file cache
		// excluded before sampling), plus 1 transient app peak of 16.0 GiB.
		// Counting cache (16.5 GiB) or taking the peak (16.0 GiB) would give:
		// 16.0 * 1.5 = 24.0 GiB fixed + 1.19 GiB = 25.19 GiB reserve -> MemoryMax ~34.3 GiB.
		samples := make([]uint64, 20)
		for i := range 19 {
			samples[i] = uint64((4.4 + float64(i)*0.02) * float64(giB))
		}
		samples[19] = 16 * giB // single transient peak (p100)

		lim, err := ComputeLimits(SizingInputs{
			TotalRAMBytes: ramBytes,
			CPUCores:      16,
			Role:          RoleDesktop,
			Baseline:      Baseline{Samples: samples, Source: BaselineLinuxCgroup},
		})
		if err != nil {
			t.Fatalf("ComputeLimits: %v", err)
		}
		gotHighGiB := float64(lim.MemoryHighBytes) / float64(giB)
		gotMaxGiB := float64(lim.MemoryMaxBytes) / float64(giB)
		if gotMaxGiB < 49.5 || gotMaxGiB > 51.0 {
			t.Errorf("59.5 GiB desktop MemoryMax = %.2f GiB, want ~50 GiB (must not shrink to ~34 GiB)", gotMaxGiB)
		}
		if gotHighGiB < 44.5 || gotHighGiB > 46.0 {
			t.Errorf("59.5 GiB desktop MemoryHigh = %.2f GiB, want ~45 GiB", gotHighGiB)
		}

		// Sanity check the counterexample: if the peak were used instead of p95,
		// MemoryMax would shrink to ~34.3 GiB.
		peakOnly, err := ComputeLimits(SizingInputs{
			TotalRAMBytes: ramBytes,
			CPUCores:      16,
			Role:          RoleDesktop,
			Baseline:      Baseline{Samples: []uint64{16 * giB}, Source: BaselineLinuxCgroup},
		})
		if err != nil {
			t.Fatalf("peak-only sanity check: %v", err)
		}
		peakMaxGiB := float64(peakOnly.MemoryMaxBytes) / float64(giB)
		if peakMaxGiB < 33.5 || peakMaxGiB > 35.0 {
			t.Errorf("peak-only counterexample MemoryMax = %.2f GiB, expected ~34.3 GiB", peakMaxGiB)
		}
	})
}

func TestComputeLimitsValidation(t *testing.T) {
	t.Parallel()
	if _, err := ComputeLimits(SizingInputs{TotalRAMBytes: 4 * giB, CPUCores: 4, Role: RoleDesktop}); !errors.Is(err, ErrHostTooSmall) {
		t.Fatalf("4 GiB desktop should fail with ErrHostTooSmall, got %v", err)
	}
	disable := false
	lim, err := ComputeLimits(SizingInputs{
		TotalRAMBytes:     64 * giB,
		CPUCores:          8,
		Role:              RoleDesktop,
		DesktopProtection: &disable,
	})
	if err != nil {
		t.Fatalf("opt-out desktop protection: %v", err)
	}
	if lim.SessionMemoryLowBytes != 0 || lim.AppMemoryLowBytes != 0 {
		t.Fatalf("expected MemoryLow=0 when opted out, got session=%d app=%d", lim.SessionMemoryLowBytes, lim.AppMemoryLowBytes)
	}
}
