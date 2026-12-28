package resourcelimits

import (
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// KeyHeavyJobs sets how many heavy jobs run at the same time on macOS.
const KeyHeavyJobs contract.ConfigKey = "resources.heavy_jobs"

// Planning sizes for one heavy job, such as a full test run. They are
// assumptions, not measurements: EPC-010 AC-6 replaces them once job sizes
// have been measured.
const (
	HeavyJobMemoryKiB = 8 * KiBPerGiB
	HeavyJobCores     = 4
)

// HeavyJobConfig holds the profile values that shape the heavy-job limit.
// Nil values are unset.
type HeavyJobConfig struct {
	Jobs                 *int
	ReserveFixedGiB      *float64
	MemoryReservePercent *int
	ReserveCores         *int
}

// HeavyJobLimit is how many heavy jobs run at the same time, and why.
type HeavyJobLimit struct {
	Jobs   int
	Source ValueSource
	Reason string
}

// ComputeHeavyJobLimit derives the limit from the machine's memory and cores
// with the reserve rule of ADR 0005 section 7a, or takes the profile's
// explicit value and names the default next to it. The limit is at least 1,
// so a heavy job can always run on its own.
func ComputeHeavyJobLimit(totalKiB uint64, cores int, cfg HeavyJobConfig) HeavyJobLimit {
	jobs, reason := defaultHeavyJobs(totalKiB, cores, cfg)
	if cfg.Jobs != nil && *cfg.Jobs > 0 {
		return HeavyJobLimit{
			Jobs:   *cfg.Jobs,
			Source: SourceOverride,
			Reason: fmt.Sprintf("set by %s; the default here is %d: %s", KeyHeavyJobs, jobs, reason),
		}
	}
	return HeavyJobLimit{Jobs: jobs, Source: SourceFormula, Reason: reason}
}

func defaultHeavyJobs(totalKiB uint64, cores int, cfg HeavyJobConfig) (jobs int, reason string) {
	if totalKiB == 0 || cores < 1 {
		return 1, "the memory size or core count could not be read, so jobs run one at a time"
	}

	fixedKiB := DesktopFixedReserveGiB * KiBPerGiB
	if cfg.ReserveFixedGiB != nil && *cfg.ReserveFixedGiB > 0 {
		fixedKiB = uint64(*cfg.ReserveFixedGiB * float64(KiBPerGiB))
	}
	reserveKiB := calculateReserveKiB(totalKiB, fixedKiB)
	if cfg.MemoryReservePercent != nil {
		reserveKiB = percentOfKiB(totalKiB, *cfg.MemoryReservePercent)
	}
	var freeKiB uint64
	if reserveKiB < totalKiB {
		freeKiB = totalKiB - reserveKiB
	}

	reservedCores := calculateCPUReserveCores(cores)
	if cfg.ReserveCores != nil {
		reservedCores = *cfg.ReserveCores
	}
	freeCores := max(cores-reservedCores, 1)

	byMemory := int(freeKiB / HeavyJobMemoryKiB) // #nosec G115 -- a job count far below the int range
	byCores := freeCores / HeavyJobCores
	jobs = max(min(byMemory, byCores), 1)
	return jobs, fmt.Sprintf(
		"memory allows %d (%s minus a reserve of %s, %s for each job), cores allow %d (%d minus %d reserved, %d for each job); the smaller number counts, and at least 1",
		byMemory, formatGiB(totalKiB), formatGiB(min(reserveKiB, totalKiB)), formatGiB(HeavyJobMemoryKiB),
		byCores, cores, min(reservedCores, cores), HeavyJobCores,
	)
}
