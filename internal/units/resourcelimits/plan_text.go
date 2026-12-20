package resourcelimits

import (
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// PlanSummary holds the structured explanation data rendered by plan text.
type PlanSummary struct {
	OS                string
	Limits            DerivedLimits
	DesktopProtection bool
	OOMDEnabled       bool
	PressureFreezeOn  bool
}

// FormatPlanExplanation renders the human-readable plan explanation for
// resource-limits on Linux and macOS (TSK-045 AC-1, AC-2, AC-3, AC-4, AC-6, AC-7, AC-8).
func FormatPlanExplanation(s PlanSummary) string {
	var b strings.Builder
	lim := s.Limits

	// Reserve derivation with measured and default numbers side by side (AC-6).
	b.WriteString("Memory reserve: ")
	b.WriteString(formatGiB(lim.ReserveBytes))
	switch lim.FixedReserveSource {
	case SourceExplicitOverride:
		if lim.ReservePercentOverride > 0 {
			_, _ = fmt.Fprintf(&b, " (%d%% of RAM, explicit override)", lim.ReservePercentOverride) //nolint:forbidigo // writes to strings.Builder
		} else {
			_, _ = fmt.Fprintf(&b, " (%s fixed explicit override + 2%% of RAM)", formatGiB(lim.FixedReserveBytes)) //nolint:forbidigo // writes to strings.Builder
		}
	default:
		_, _ = fmt.Fprintf(&b, " (%s fixed + 2%% of RAM)", formatGiB(lim.FixedReserveBytes)) //nolint:forbidigo // writes to strings.Builder
	}
	b.WriteString("\n")

	b.WriteString("Reserve comparison: ")
	_, _ = fmt.Fprintf(&b, "%s role default = %s | ", lim.Role, formatGiB(lim.RoleDefaultFixedBytes)) //nolint:forbidigo // writes to strings.Builder
	if lim.HasBaseline {
		approx := ""
		if lim.BaselineApproximate {
			approx = " (approximate)"
		}
		_, _ = fmt.Fprintf(&b, "measured non-reclaimable p95 = %s (p95 x 1.5 = %s)%s", formatGiB(lim.MeasuredP95Bytes), formatGiB(lim.MeasuredScaledBytes), approx) //nolint:forbidigo // writes to strings.Builder
	} else {
		b.WriteString("measured non-reclaimable p95 = no baseline yet (using role default)")
	}
	b.WriteString("\n")

	if s.OS == osDarwin || s.OS == osMacOS {
		// AC-8: explicit non-goal for macOS group memory limits.
		b.WriteString("macOS platform boundary: no group memory limit exists on macOS; heavy jobs are admitted by memory pressure instead (stop admitting at warn, stop newest heavy job at critical and surface with resume command).\n")
		b.WriteString("Pressure-based freeze of largest job scope: " + FreezeOffReason + "\n")
		return b.String()
	}

	// AC-1: MemoryHigh as working limit + real gap to MemoryMax.
	_, _ = fmt.Fprintf(&b, "Linux ceiling (%s): MemoryHigh = %s (working limit: work above MemoryHigh is slowed and reclaimed, not killed), MemoryMax = %s (hard limit, %s gap above MemoryHigh), MemorySwapMax = %s.\n", //nolint:forbidigo // writes to strings.Builder
		linux.AgentWorkSliceName,
		formatGiB(lim.MemoryHighBytes),
		formatGiB(lim.MemoryMaxBytes),
		formatGiB(lim.MemoryHighGapBytes),
		formatGiB(lim.MemorySwapMaxBytes),
	)

	// AC-2: Desktop MemoryLow protection (including ancestor propagation).
	if s.DesktopProtection {
		_, _ = fmt.Fprintf(&b, "Desktop protection (MemoryLow, on by default): %s = %s, %s = %s (ancestor protection = %s on user.slice, user-<uid>.slice, and user@<uid>.service); %s keeps MemoryLow = 0 so agent work is reclaimed first.\n", //nolint:forbidigo // writes to strings.Builder
			linux.SessionSliceName, formatGiB(lim.SessionMemoryLowBytes),
			linux.AppSliceName, formatGiB(lim.AppMemoryLowBytes),
			formatGiB(lim.AncestorMemoryLowBytes),
			linux.AgentWorkSliceName,
		)
	} else {
		b.WriteString("Desktop protection (MemoryLow): off (explicit opt-out).\n")
	}

	// AC-3 & AC-4: Per-job scopes, user@<uid>.service OOMScoreAdjust floor, memory.oom.group, and oomd targeting.
	_, _ = fmt.Fprintf(&b, "Job scopes (%s): per-job MemoryHigh = %s, MemoryMax = %s, choom oom_score_adj = %d; agent CLI sessions run as transient services under %s with OOMScoreAdjust = %d (floor set on user@<uid>.service, never immune), OOMPolicy = continue (memory.oom.group = 0), and ManagedOOMPreference = avoid.\n", //nolint:forbidigo // writes to strings.Builder
		linux.AgentJobsSliceName,
		formatGiB(lim.JobMemoryHighBytes),
		formatGiB(lim.JobMemoryMaxBytes),
		lim.JobOOMScoreAdjust,
		linux.AgentWorkSliceName,
		lim.AgentOOMScoreAdjust,
	)
	if s.OOMDEnabled {
		_, _ = fmt.Fprintf(&b, "systemd-oomd targeting: systemd-oomd.service enabled+active, targeting only %s (ManagedOOMMemoryPressure=kill at %d%%); %s stays auto so oomd targets job scopes before session scopes.\n", //nolint:forbidigo // writes to strings.Builder
			linux.AgentJobsSliceName, lim.OOMDPressurePercent, linux.AgentWorkSliceName)
	} else {
		b.WriteString("systemd-oomd targeting: systemd-oomd not installed; MemoryHigh throttles and kernel OOM acts within each job scope.\n")
	}

	// AC-7: Pressure-based freeze setting.
	if s.PressureFreezeOn {
		b.WriteString("Pressure-based freeze of largest job scope: on (explicit opt-in persisted to " + PathResourcePolicyConf + "; hang risks recorded in " + ResearchNotePath + ").\n")
	} else {
		b.WriteString("Pressure-based freeze of largest job scope: " + FreezeOffReason + "\n")
	}
	return b.String()
}
