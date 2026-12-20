package resourcelimits

import (
	"fmt"
	"slices"
	"strconv"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

const (
	bytesPerKiB uint64 = 1024
	bytesPerGiB uint64 = 1024 * 1024 * 1024

	desktopDefaultFixedBytes  uint64 = 8 * bytesPerGiB
	headlessDefaultFixedBytes uint64 = 2 * bytesPerGiB
	minSliceMemoryBytes       uint64 = 2 * bytesPerGiB
	maxHighGapBytes           uint64 = 8 * bytesPerGiB
	maxSwapMaxBytes           uint64 = 8 * bytesPerGiB
	minJobMemoryBytes         uint64 = 1 * bytesPerGiB
	maxJobHighGapBytes        uint64 = 2 * bytesPerGiB

	defaultCPUWeight          = 50
	defaultOOMDPressurePct    = 60
	defaultSessionLowSharePct = 40
	defaultAppLowSharePct     = 60
	defaultJobShareOfHighPct  = 60
	minTasksMax               = 4096
	maxTasksMax               = 16384
)

// HostRole selects the role default for the fixed part of the memory reserve.
type HostRole string

// Host roles recognised by the reserve rule.
const (
	RoleDesktop  HostRole = "desktop"
	RoleHeadless HostRole = "headless"
)

// Valid reports whether r is a supported HostRole.
func (r HostRole) Valid() bool {
	return r == RoleDesktop || r == RoleHeadless
}

// DefaultFixedReserveBytes returns the role default fixed reserve (8 GiB for
// desktop, 2 GiB for headless).
func (r HostRole) DefaultFixedReserveBytes() uint64 {
	if r == RoleDesktop {
		return desktopDefaultFixedBytes
	}
	return headlessDefaultFixedBytes
}

// BaselineSource records how the non-agent memory baseline was collected.
type BaselineSource string

// Supported baseline measurement sources.
const (
	BaselineNone            BaselineSource = "none"
	BaselineLinuxCgroup     BaselineSource = "linux-cgroup-non-reclaimable"
	BaselineDarwinFootprint BaselineSource = "darwin-footprint"
	BaselineDarwinPSApprox  BaselineSource = "darwin-ps-rss-approximate"
)

// IsApproximate reports whether the measurement is an approximate user-level
// estimate (macOS ps RSS).
func (s BaselineSource) IsApproximate() bool {
	return s == BaselineDarwinPSApprox
}

// Baseline carries historical non-agent non-reclaimable memory samples in bytes.
type Baseline struct {
	Samples []uint64
	Source  BaselineSource
}

// ReserveSource records which rule produced the fixed reserve part.
type ReserveSource string

// Fixed reserve derivation sources.
const (
	SourceRoleDefault      ReserveSource = "role-default"
	SourceMeasuredP95      ReserveSource = "measured-p95"
	SourceExplicitOverride ReserveSource = "explicit-override"
)

// SizingInputs holds all inputs needed to derive softer memory and CPU limits.
type SizingInputs struct {
	TotalRAMBytes          uint64
	TotalSwapBytes         uint64
	PageSize               uint64
	CPUCores               int
	Role                   HostRole
	Baseline               Baseline
	ExplicitFixedReserve   *uint64
	ExplicitReservePercent *int
	DesktopProtection      *bool
	ExplicitJobMemoryMax   *uint64
	AgentOOMScoreAdjust    *int
	CPUWeight              *int
	ReserveCores           *int
	OOMDPressurePercent    *int
}

// DerivedLimits holds every derived memory, protection, job-scope, swap, and
// CPU value along with provenance for plan explanation.
type DerivedLimits struct {
	TotalRAMBytes          uint64
	Role                   HostRole
	RoleDefaultFixedBytes  uint64
	HasBaseline            bool
	BaselineSource         BaselineSource
	BaselineApproximate    bool
	MeasuredP95Bytes       uint64
	MeasuredScaledBytes    uint64
	FixedReserveBytes      uint64
	FixedReserveSource     ReserveSource
	ReservePercentOverride int
	ReserveBytes           uint64
	MemoryMaxBytes         uint64
	MemoryHighBytes        uint64
	MemoryHighGapBytes     uint64
	MemorySwapMaxBytes     uint64
	DesktopProtectionOn    bool
	SessionMemoryLowBytes  uint64
	AppMemoryLowBytes      uint64
	AncestorMemoryLowBytes uint64
	JobMemoryMaxBytes      uint64
	JobMemoryHighBytes     uint64
	AgentOOMScoreAdjust    int
	JobOOMScoreAdjust      int
	CPUWeight              int
	ReservedCores          int
	CPUQuotaPercent        int
	TasksMax               int
	OOMDPressurePercent    int
}

// Percentile95 computes the 95th percentile of samples using the nearest-rank
// method (ceil(0.95*n)-1 on a sorted copy) so transient peaks do not shrink
// the memory limit.
func Percentile95(samples []uint64) (uint64, bool) {
	if len(samples) == 0 {
		return 0, false
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	idx := (95*len(sorted)+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx], true
}

// ComputeLimits applies the reserve-based sizing formula (ADR 0005 section 7a,
// EPC-010 AC-1/AC-8, TSK-045 AC-1/AC-2/AC-3/AC-6).
func ComputeLimits(in SizingInputs) (DerivedLimits, error) {
	if in.TotalRAMBytes == 0 {
		return DerivedLimits{}, fmt.Errorf("%w: total RAM must be positive", ErrInvalidConfig)
	}
	role := in.Role
	if role == "" {
		role = RoleHeadless
	}
	if !role.Valid() {
		return DerivedLimits{}, fmt.Errorf("%w: unknown host role %q", ErrInvalidConfig, role)
	}
	if in.ExplicitFixedReserve != nil && in.ExplicitReservePercent != nil {
		return DerivedLimits{}, fmt.Errorf("%w: cannot combine explicit fixed reserve with reserve percentage", ErrInvalidConfig)
	}

	out := DerivedLimits{
		TotalRAMBytes:         in.TotalRAMBytes,
		Role:                  role,
		RoleDefaultFixedBytes: role.DefaultFixedReserveBytes(),
		BaselineSource:        in.Baseline.Source,
		BaselineApproximate:   in.Baseline.Source.IsApproximate(),
		JobOOMScoreAdjust:     linux.DefaultJobOOMScoreAdjust,
		CPUWeight:             defaultCPUWeight,
		OOMDPressurePercent:   defaultOOMDPressurePct,
	}
	if out.BaselineSource == "" {
		out.BaselineSource = BaselineNone
	}

	if p95, ok := Percentile95(in.Baseline.Samples); ok {
		out.HasBaseline = true
		out.MeasuredP95Bytes = p95
		// 1.5x p95 using exact integer arithmetic.
		out.MeasuredScaledBytes = (p95 * 3) / 2
	}

	switch {
	case in.ExplicitReservePercent != nil:
		pct := *in.ExplicitReservePercent
		if pct < 5 || pct > 50 {
			return DerivedLimits{}, fmt.Errorf("%w: explicit reserve percent %d out of range [5, 50]", ErrInvalidConfig, pct)
		}
		out.ReservePercentOverride = pct
		out.ReserveBytes = (in.TotalRAMBytes * uint64(pct)) / 100
		out.FixedReserveBytes = out.ReserveBytes
		out.FixedReserveSource = SourceExplicitOverride
	case in.ExplicitFixedReserve != nil:
		if *in.ExplicitFixedReserve == 0 {
			return DerivedLimits{}, fmt.Errorf("%w: explicit fixed reserve must be positive", ErrInvalidConfig)
		}
		out.FixedReserveBytes = *in.ExplicitFixedReserve
		out.FixedReserveSource = SourceExplicitOverride
		out.ReserveBytes = out.FixedReserveBytes + (in.TotalRAMBytes*2)/100
	default:
		out.FixedReserveBytes = out.RoleDefaultFixedBytes
		out.FixedReserveSource = SourceRoleDefault
		if out.HasBaseline && out.MeasuredScaledBytes > out.FixedReserveBytes {
			out.FixedReserveBytes = out.MeasuredScaledBytes
			out.FixedReserveSource = SourceMeasuredP95
		}
		out.ReserveBytes = out.FixedReserveBytes + (in.TotalRAMBytes*2)/100
	}

	pageSize := in.PageSize
	if pageSize == 0 {
		pageSize = linux.HostPageSize()
	}

	if in.TotalRAMBytes <= out.ReserveBytes || in.TotalRAMBytes-out.ReserveBytes < minSliceMemoryBytes {
		return DerivedLimits{}, fmt.Errorf("%w: RAM %s minus reserve %s is below 2.0 GiB", ErrHostTooSmall, formatGiB(in.TotalRAMBytes), formatGiB(out.ReserveBytes))
	}
	out.MemoryMaxBytes = linux.AlignDownPageSize(in.TotalRAMBytes-out.ReserveBytes, pageSize)
	if out.MemoryMaxBytes < minSliceMemoryBytes {
		return DerivedLimits{}, fmt.Errorf("%w: aligned MemoryMax %s is below 2.0 GiB", ErrHostTooSmall, formatGiB(out.MemoryMaxBytes))
	}

	gap := min((out.MemoryMaxBytes*10)/100, maxHighGapBytes)
	high := linux.AlignDownPageSize(out.MemoryMaxBytes-gap, pageSize)
	if high == 0 || high >= out.MemoryMaxBytes {
		return DerivedLimits{}, fmt.Errorf("%w: cannot compute MemoryHigh below MemoryMax", ErrHostTooSmall)
	}
	out.MemoryHighBytes = high
	out.MemoryHighGapBytes = out.MemoryMaxBytes - out.MemoryHighBytes

	if in.TotalSwapBytes > 0 {
		out.MemorySwapMaxBytes = linux.AlignDownPageSize(min((in.TotalSwapBytes*25)/100, maxSwapMaxBytes), pageSize)
	}

	// AC-2: MemoryLow on session.slice, app.slice, and their ancestors, sized
	// from the reserve and aligned down to target page granularity to match
	// Linux page_counter (4 KiB on x86_64/arm64-4k, 64 KiB on arm64-64k).
	protect := true
	if in.DesktopProtection != nil {
		protect = *in.DesktopProtection
	}
	out.DesktopProtectionOn = protect
	if protect {
		budget := min(out.FixedReserveBytes, out.ReserveBytes)
		out.SessionMemoryLowBytes = linux.AlignDownPageSize((budget*defaultSessionLowSharePct)/100, pageSize)
		out.AppMemoryLowBytes = linux.AlignDownPageSize((budget*defaultAppLowSharePct)/100, pageSize)
		out.AncestorMemoryLowBytes = out.SessionMemoryLowBytes + out.AppMemoryLowBytes
	}

	// AC-3: Per-job scope limits and OOMScoreAdjust.
	agentAdj := linux.DefaultAgentOOMScoreAdjust
	if in.AgentOOMScoreAdjust != nil {
		agentAdj = *in.AgentOOMScoreAdjust
	}
	if err := linux.ValidateSessionOOMScoreAdjust(agentAdj); err != nil {
		return DerivedLimits{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	out.AgentOOMScoreAdjust = agentAdj

	var jobMax uint64
	if in.ExplicitJobMemoryMax != nil {
		jobMax = linux.AlignDownPageSize(*in.ExplicitJobMemoryMax, pageSize)
		if jobMax < minJobMemoryBytes || jobMax > out.MemoryMaxBytes {
			return DerivedLimits{}, fmt.Errorf("%w: job MemoryMax %s must be between 1.0 GiB and slice MemoryMax %s", ErrInvalidConfig, formatGiB(jobMax), formatGiB(out.MemoryMaxBytes))
		}
	} else {
		jobMax = linux.AlignDownPageSize((out.MemoryHighBytes*defaultJobShareOfHighPct)/100, pageSize)
		if jobMax < minJobMemoryBytes {
			jobMax = min(minJobMemoryBytes, out.MemoryHighBytes)
		}
		if jobMax >= out.MemoryMaxBytes {
			jobMax = out.MemoryHighBytes
		}
	}
	jobGap := min((jobMax*10)/100, maxJobHighGapBytes)
	jobHigh := linux.AlignDownPageSize(jobMax-jobGap, pageSize)
	if jobHigh >= jobMax && jobMax > pageSize {
		jobHigh = jobMax - pageSize
	}
	out.JobMemoryMaxBytes = jobMax
	out.JobMemoryHighBytes = jobHigh

	if in.CPUWeight != nil {
		if *in.CPUWeight < 1 || *in.CPUWeight > 10000 {
			return DerivedLimits{}, fmt.Errorf("%w: cpu_weight %d out of range [1, 10000]", ErrInvalidConfig, *in.CPUWeight)
		}
		out.CPUWeight = *in.CPUWeight
	}
	if in.OOMDPressurePercent != nil {
		if *in.OOMDPressurePercent < 10 || *in.OOMDPressurePercent > 99 {
			return DerivedLimits{}, fmt.Errorf("%w: oomd_pressure_percent %d out of range [10, 99]", ErrInvalidConfig, *in.OOMDPressurePercent)
		}
		out.OOMDPressurePercent = *in.OOMDPressurePercent
	}

	cores := in.CPUCores
	if cores < 1 {
		cores = 1
	}
	if in.ReserveCores != nil {
		if *in.ReserveCores < 0 || *in.ReserveCores >= cores {
			return DerivedLimits{}, fmt.Errorf("%w: reserve_cores %d must be in [0, %d)", ErrInvalidConfig, *in.ReserveCores, cores)
		}
		out.ReservedCores = *in.ReserveCores
	} else {
		out.ReservedCores = reservedCoresFor(cores)
	}
	out.CPUQuotaPercent = (cores - out.ReservedCores) * 100
	out.TasksMax = tasksMaxFor(in.TotalRAMBytes)
	return out, nil
}

func reservedCoresFor(cores int) int {
	reserved := (cores + 19) / 20
	if reserved < 2 {
		reserved = 2
	}
	if reserved > 4 {
		reserved = 4
	}
	if cores <= reserved {
		reserved = cores - 1
	}
	return reserved
}

func tasksMaxFor(totalRAMBytes uint64) int {
	gib := totalRAMBytes / bytesPerGiB
	tasks := int(gib * 128) //nolint:gosec // bounded immediately below
	if tasks < minTasksMax {
		return minTasksMax
	}
	if tasks > maxTasksMax {
		return maxTasksMax
	}
	return tasks
}

func formatGiB(bytes uint64) string {
	return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(bytesPerGiB))
}

func formatUint(v uint64) string {
	return strconv.FormatUint(v, 10)
}

// ReserveAssessment summarises how the effective reserve compares to the
// measured non-agent p95 baseline for doctor reporting (EPC-010 AC-8).
type ReserveAssessment struct {
	HasBaseline     bool
	BelowNeed       bool
	FarAboveNeed    bool
	Detail          string
	MeasuredNeedGiB float64
	EffectiveGiB    float64
}

// AssessReserveAgainstBaseline checks whether the derived fixed reserve covers
// the measured non-agent non-reclaimable need (p95 x 1.5). Only an explicit
// override can fall below need (flagged as a fault); a role default or explicit
// override more than 2x above need is noted without flagging a fault.
func AssessReserveAgainstBaseline(lim DerivedLimits) ReserveAssessment {
	if !lim.HasBaseline {
		return ReserveAssessment{
			HasBaseline: false,
			Detail:      "no non-agent baseline yet; using role default",
		}
	}
	need := lim.MeasuredScaledBytes
	eff := lim.FixedReserveBytes
	out := ReserveAssessment{
		HasBaseline:     true,
		MeasuredNeedGiB: float64(need) / float64(bytesPerGiB),
		EffectiveGiB:    float64(eff) / float64(bytesPerGiB),
	}
	if eff < need {
		out.BelowNeed = true
		out.Detail = fmt.Sprintf("explicit reserve %s is below measured non-agent need %s (p95 %s x 1.5)",
			formatGiB(eff), formatGiB(need), formatGiB(lim.MeasuredP95Bytes))
		return out
	}
	if need > 0 && eff > need*2 {
		out.FarAboveNeed = true
		out.Detail = fmt.Sprintf("note: reserve %s is well above measured non-agent need %s (no fault)",
			formatGiB(eff), formatGiB(need))
		return out
	}
	out.Detail = fmt.Sprintf("reserve %s covers measured non-agent need %s", formatGiB(eff), formatGiB(need))
	return out
}
