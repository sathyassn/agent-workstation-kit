package resourcelimits

import (
	"fmt"
	"math"
)

const (
	giBBytes int64 = 1024 * 1024 * 1024
	miBBytes int64 = 1024 * 1024

	// DefaultDesktopFixedReserveGiB is the default fixed reserve on desktop hosts.
	DefaultDesktopFixedReserveGiB = 8.0
	// DefaultHeadlessFixedReserveGiB is the default fixed reserve on headless hosts.
	DefaultHeadlessFixedReserveGiB = 2.0
	// DefaultReserveRAMPercent is the proportional RAM share added to the fixed reserve.
	DefaultReserveRAMPercent = 2
	// DefaultMemoryHighHeadroomPercent is the headroom share below MemoryMax.
	DefaultMemoryHighHeadroomPercent = 10
	// DefaultMemoryHighHeadroomCapGiB caps the gap between MemoryHigh and MemoryMax.
	DefaultMemoryHighHeadroomCapGiB = 8
	// DefaultCPUReservePercent is the default share of logical CPUs reserved.
	DefaultCPUReservePercent = 5
	// DefaultCPUReserveMinCores is the default lower clamp on reserved cores.
	DefaultCPUReserveMinCores = 2
	// DefaultCPUReserveMaxCores is the default upper clamp on reserved cores.
	DefaultCPUReserveMaxCores = 4
	// DefaultMeasuredSafetyMultiplier multiplies measured non-reclaimable p95.
	DefaultMeasuredSafetyMultiplier = 1.5
	// MinAgentMemoryMaxBytes is the smallest permitted agent-work MemoryMax (2 GiB).
	MinAgentMemoryMaxBytes = 2 * giBBytes
)

// SizingInputs captures the host readings and optional overrides used by the
// reserve-based sizing formula (ADR 0005 section 7a, EPC-010 AC-1, AC-6..AC-9).
type SizingInputs struct {
	TotalRAMBytes  int64
	LogicalCPUs    int
	Desktop        bool
	Approximate    bool
	BaselineSource string
	// MeasuredP95Bytes is a real multi-sample non-reclaimable p95 baseline
	// recorded over time by doctor; only non-zero values participate in
	// max(role default, measured p95 x 1.5).
	MeasuredP95Bytes int64
	// SnapshotBytes is an informational point-in-time memory reading (such as
	// macOS footprint or ps RSS) shown side-by-side with the role default
	// without modifying the reserve or claiming a p95 baseline (EPC-010 AC-8).
	SnapshotBytes          int64
	SnapshotSource         string
	OverrideReserveFixed   *float64
	OverrideReservePercent *int
	OverrideReserveCores   *int
}

// SizingResult holds the computed reserve, memory ceilings, CPU quota, and
// human-readable derivations with override and approximate labels.
type SizingResult struct {
	FixedReserveBytes   int64
	RoleDefaultBytes    int64
	MeasuredScaledBytes int64
	TotalReserveBytes   int64
	MemoryMaxBytes      int64
	MemoryHighBytes     int64
	ReservedCores       int
	CPUQuotaPercent     int
	ReserveOverridden   bool
	CoresOverridden     bool
	Approximate         bool
	Derivations         []string
}

// ComputeSizing computes the reserve-based memory and CPU budgets for in.
func ComputeSizing(in SizingInputs) (SizingResult, error) {
	if in.TotalRAMBytes <= 0 {
		return SizingResult{}, fmt.Errorf("%w: total RAM must be positive", ErrInvalidInput)
	}
	if in.LogicalCPUs <= 0 {
		return SizingResult{}, fmt.Errorf("%w: logical CPUs must be positive", ErrInvalidInput)
	}
	if in.OverrideReserveFixed != nil && in.OverrideReservePercent != nil {
		return SizingResult{}, fmt.Errorf("%w: reserve_fixed_gib cannot be combined with os_memory_reserve_percent", ErrInvalidInput)
	}

	roleDefaultGiB := DefaultHeadlessFixedReserveGiB
	roleLabel := "headless"
	if in.Desktop {
		roleDefaultGiB = DefaultDesktopFixedReserveGiB
		roleLabel = "desktop"
	}
	roleDefaultBytes := int64(math.Round(roleDefaultGiB * float64(giBBytes)))

	var measuredScaled int64
	if in.MeasuredP95Bytes > 0 {
		measuredScaled = int64(math.Round(float64(in.MeasuredP95Bytes) * DefaultMeasuredSafetyMultiplier))
	}

	var (
		fixedBytes       int64
		totalReserve     int64
		reserveOverride  bool
		reserveBreakdown string
	)
	approxTag := ""
	if in.Approximate {
		approxTag = " [approximate]"
	}

	switch {
	case in.OverrideReservePercent != nil:
		pct := *in.OverrideReservePercent
		if pct < 5 || pct > 50 {
			return SizingResult{}, fmt.Errorf("%w: os_memory_reserve_percent %d out of range 5..50", ErrInvalidInput, pct)
		}
		reserveOverride = true
		totalReserve = (in.TotalRAMBytes * int64(pct)) / 100
		fixedBytes = totalReserve
		reserveBreakdown = fmt.Sprintf("Memory reserve: %s (%d%% of %s RAM) [override: resources.os_memory_reserve_percent]%s",
			formatGiB(totalReserve), pct, formatGiB(in.TotalRAMBytes), approxTag)
	case in.OverrideReserveFixed != nil:
		gib := *in.OverrideReserveFixed
		if math.IsNaN(gib) || math.IsInf(gib, 0) || gib <= 0 || gib >= 1_000_000 {
			return SizingResult{}, fmt.Errorf("%w: reserve_fixed_gib out of range", ErrInvalidInput)
		}
		reserveOverride = true
		fixedBytes = int64(math.Round(gib * float64(giBBytes)))
		ramShare := (in.TotalRAMBytes * DefaultReserveRAMPercent) / 100
		totalReserve = fixedBytes + ramShare
		reserveBreakdown = fmt.Sprintf("Memory reserve: %s (fixed %s [override: resources.reserve_fixed_gib] + %d%% of %s RAM = %s)%s",
			formatGiB(totalReserve), formatGiB(fixedBytes), DefaultReserveRAMPercent, formatGiB(in.TotalRAMBytes), formatGiB(ramShare), approxTag)
	default:
		fixedBytes = roleDefaultBytes
		sourceNote := fmt.Sprintf("%s default %s", roleLabel, formatGiB(roleDefaultBytes))
		if measuredScaled > fixedBytes {
			fixedBytes = measuredScaled
			src := in.BaselineSource
			if src == "" {
				src = defaultMeasuredP95Label
			}
			sourceNote = fmt.Sprintf("max(%s default %s, %s p95 x 1.5 = %s)", roleLabel, formatGiB(roleDefaultBytes), src, formatGiB(measuredScaled))
		} else if measuredScaled > 0 {
			src := in.BaselineSource
			if src == "" {
				src = defaultMeasuredP95Label
			}
			sourceNote = fmt.Sprintf("%s default %s (measured %s p95 x 1.5 = %s)", roleLabel, formatGiB(roleDefaultBytes), src, formatGiB(measuredScaled))
		}
		ramShare := (in.TotalRAMBytes * DefaultReserveRAMPercent) / 100
		totalReserve = fixedBytes + ramShare
		reserveBreakdown = fmt.Sprintf("Memory reserve: %s (%s + %d%% of %s RAM = %s)%s",
			formatGiB(totalReserve), sourceNote, DefaultReserveRAMPercent, formatGiB(in.TotalRAMBytes), formatGiB(ramShare), approxTag)
	}

	memMax := in.TotalRAMBytes - totalReserve
	if memMax < MinAgentMemoryMaxBytes {
		return SizingResult{}, fmt.Errorf("%w: computed MemoryMax %s is below minimum 2.00 GiB", ErrInvalidInput, formatGiB(memMax))
	}
	headroom := (memMax * DefaultMemoryHighHeadroomPercent) / 100
	headroomCap := int64(DefaultMemoryHighHeadroomCapGiB) * giBBytes
	if headroom > headroomCap {
		headroom = headroomCap
	}
	memHigh := memMax - headroom

	var (
		reservedCores int
		coresOverride bool
		cpuBreakdown  string
	)
	if in.OverrideReserveCores != nil {
		rc := *in.OverrideReserveCores
		if rc < 0 || rc > 1024 {
			return SizingResult{}, fmt.Errorf("%w: reserve_cores %d out of range 0..1024", ErrInvalidInput, rc)
		}
		coresOverride = true
		reservedCores = rc
		if reservedCores >= in.LogicalCPUs {
			reservedCores = in.LogicalCPUs - 1
		}
		quota := (in.LogicalCPUs - reservedCores) * 100
		cpuBreakdown = fmt.Sprintf("CPU budget: %d of %d cores for agent work (CPUQuota=%d%%; reserved %d cores [override: resources.reserve_cores])",
			in.LogicalCPUs-reservedCores, in.LogicalCPUs, quota, reservedCores)
	} else {
		reservedCores = computeDefaultReservedCores(in.LogicalCPUs)
		quota := (in.LogicalCPUs - reservedCores) * 100
		note := "clamp(ceil(cores x 5%), 2, 4)"
		if in.LogicalCPUs <= 2 {
			note = "lowered on 1-2 core host so agent work keeps at least 1 core"
		}
		cpuBreakdown = fmt.Sprintf("CPU budget: %d of %d cores for agent work (CPUQuota=%d%%; reserved %d cores via %s)",
			in.LogicalCPUs-reservedCores, in.LogicalCPUs, quota, reservedCores, note)
	}
	cpuQuota := (in.LogicalCPUs - reservedCores) * 100

	derivations := []string{
		reserveBreakdown,
		fmt.Sprintf("MemoryMax: %s (RAM %s - reserve %s)%s", formatGiB(memMax), formatGiB(in.TotalRAMBytes), formatGiB(totalReserve), approxTag),
		fmt.Sprintf("MemoryHigh: %s (MemoryMax %s - min(10%%, 8 GiB) = %s)%s", formatGiB(memHigh), formatGiB(memMax), formatGiB(headroom), approxTag),
		cpuBreakdown,
	}
	if in.MeasuredP95Bytes == 0 && in.SnapshotBytes > 0 {
		snapScaled := int64(math.Round(float64(in.SnapshotBytes) * DefaultMeasuredSafetyMultiplier))
		snapSrc := in.SnapshotSource
		if snapSrc == "" {
			snapSrc = "point-in-time snapshot (informational)"
		}
		derivations = append(derivations, fmt.Sprintf(
			"Informational memory snapshot: %s (x 1.5 = %s; %s, not applied to reserve until a p95 baseline is recorded)%s",
			formatGiB(in.SnapshotBytes), formatGiB(snapScaled), snapSrc, approxTag))
	}

	return SizingResult{
		FixedReserveBytes:   fixedBytes,
		RoleDefaultBytes:    roleDefaultBytes,
		MeasuredScaledBytes: measuredScaled,
		TotalReserveBytes:   totalReserve,
		MemoryMaxBytes:      memMax,
		MemoryHighBytes:     memHigh,
		ReservedCores:       reservedCores,
		CPUQuotaPercent:     cpuQuota,
		ReserveOverridden:   reserveOverride,
		CoresOverridden:     coresOverride,
		Approximate:         in.Approximate,
		Derivations:         derivations,
	}, nil
}

func computeDefaultReservedCores(cores int) int {
	if cores <= 1 {
		return 0
	}
	if cores == 2 {
		return 1
	}
	reserved := int(math.Ceil(float64(cores) * (float64(DefaultCPUReservePercent) / 100.0)))
	if reserved < DefaultCPUReserveMinCores {
		reserved = DefaultCPUReserveMinCores
	}
	if reserved > DefaultCPUReserveMaxCores {
		reserved = DefaultCPUReserveMaxCores
	}
	if reserved >= cores {
		reserved = cores - 1
	}
	return reserved
}

func formatGiB(bytes int64) string {
	if bytes < giBBytes && bytes >= miBBytes {
		return fmt.Sprintf("%.0f MiB", float64(bytes)/float64(miBBytes))
	}
	return fmt.Sprintf("%.2f GiB", float64(bytes)/float64(giBBytes))
}
