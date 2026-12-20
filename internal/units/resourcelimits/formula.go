package resourcelimits

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// Configuration keys accepted by the resource-limits unit.
const (
	KeyAgentAccount         contract.ConfigKey = "accounts.agent"
	KeyReserveFixedGiB      contract.ConfigKey = "resources.reserve_fixed_gib"
	KeyMemoryReservePercent contract.ConfigKey = "resources.os_memory_reserve_percent"
	KeyMemoryMaxGiB         contract.ConfigKey = "resources.memory_max_gib"
	KeyMemoryMaxPercent     contract.ConfigKey = "resources.memory_max_percent"
	KeyMemoryHighGiB        contract.ConfigKey = "resources.memory_high_gib"
	KeyMemoryHighPercent    contract.ConfigKey = "resources.memory_high_percent"
	KeyAllowSmallReserve    contract.ConfigKey = "resources.allow_small_reserve"
	KeyReserveCores         contract.ConfigKey = "resources.reserve_cores"
	KeyCPUWeight            contract.ConfigKey = "resources.cpu_weight"
	KeyOOMDPressurePercent  contract.ConfigKey = "resources.oomd_pressure_percent"
	KeyOOMDMode             contract.ConfigKey = "resources.oomd"
)

// Sizing constants matching ADR 0005 section 7a and TSK-034.
const (
	KiBPerGiB               uint64 = 1024 * 1024
	MinMemoryMaxKiB         uint64 = 2 * KiBPerGiB
	HighMarginCapKiB        uint64 = 8 * KiBPerGiB
	DesktopFixedReserveGiB  uint64 = 8
	HeadlessFixedReserveGiB uint64 = 2
	DefaultCPUWeight               = 50
	DefaultOOMDPressurePct         = 60
	MinTasksMax                    = 4096
	MaxTasksMax                    = 16384
	TasksPerGiB             uint64 = 128

	minReservePercent      = 5
	maxReservePercent      = 50
	minMemoryHighPercent   = 10
	maxMemoryHighPercent   = 90
	minMemoryMaxPercent    = 20
	maxMemoryMaxPercent    = 95
	minCPUWeight           = 1
	maxCPUWeight           = 10000
	minReserveCores        = 0
	maxReserveCores        = 1024
	minOOMDPressurePercent = 10
	maxOOMDPressurePercent = 99
)

// OOMDMode selects whether systemd-oomd is used when available.
type OOMDMode string

// Supported systemd-oomd modes.
const (
	OOMDModeAuto OOMDMode = "auto"
	OOMDModeOff  OOMDMode = "off"
)

// ValueSource records whether a planned value came from the formula, default,
// or an explicit override.
type ValueSource string

// Value sources shown in plan output.
const (
	SourceFormula  ValueSource = "formula"
	SourceDefault  ValueSource = "default"
	SourceOverride ValueSource = "override"
)

const (
	oomdFallbackUnavailable = "systemd-oomd is unavailable; MemoryHigh throttles agent work under pressure and MemoryMax runs the kernel OOM killer inside agent-work.slice only"
	oomdFallbackOptOut      = "disabled by resources.oomd=off; MemoryHigh throttles agent work under pressure and MemoryMax runs the kernel OOM killer inside agent-work.slice only"
	managedFileHeader       = "# Managed by agent-workstation-kit (resource-limits); undo with wskit revert."
	unitSectionHeader       = "[Unit]"
	sliceSectionHeader      = "[Slice]"
)

var (
	strictIntRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})$`)
	strictGiBRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})(?:\.([0-9]{1,6}))?$`)
)

// Config holds the parsed resource-limits configuration and explicit overrides.
type Config struct {
	AgentAccount         string
	ReserveFixedGiB      *string
	MemoryReservePercent *int
	MemoryMaxGiB         *string
	MemoryMaxPercent     *int
	MemoryHighGiB        *string
	MemoryHighPercent    *int
	AllowSmallReserve    bool
	ReserveCores         *int
	CPUWeight            *int
	OOMDPressurePercent  *int
	OOMDMode             OOMDMode
}

// HostSpec holds the runtime host readings used to compute a Ceiling.
type HostSpec struct {
	MemTotalKiB   uint64
	CPUCores      int
	Role          linux.HostRole
	RoleReason    string
	OOMDAvailable bool
}

// Ceiling holds every computed memory, CPU, task and oomd parameter together
// with its derivation and source (formula, default, or explicit override).
type Ceiling struct {
	TotalRAMKiB          uint64
	CPUCores             int
	Role                 linux.HostRole
	RoleReason           string
	ReserveKiB           uint64
	ReserveSource        ValueSource
	ReserveDerivation    string
	ReserveNote          string
	MemoryMaxKiB         uint64
	MemoryMaxSource      ValueSource
	MemoryMaxDerivation  string
	MemoryHighKiB        uint64
	MemoryHighSource     ValueSource
	MemoryHighDerivation string
	CPUWeight            int
	CPUWeightSource      ValueSource
	CPUWeightDerivation  string
	ReservedCores        int
	ReservedCoresSource  ValueSource
	CPUQuotaPercent      int
	CPUQuotaSource       ValueSource
	CPUQuotaDerivation   string
	TasksMax             int
	TasksMaxDerivation   string
	OOMDEnabled          bool
	OOMDPressurePercent  int
	OOMDPressureSource   ValueSource
	OOMDDerivation       string
	OOMDFallback         string
	NonDefaults          []contract.ConfigKey
}

// ParseConfig validates and parses raw configuration keys into a typed Config.
func ParseConfig(raw map[contract.ConfigKey]string, defaultAgent string) (Config, error) {
	cfg := Config{
		AgentAccount: defaultAgent,
		OOMDMode:     OOMDModeAuto,
	}
	if v, ok := raw[KeyAgentAccount]; ok && strings.TrimSpace(v) != "" {
		cfg.AgentAccount = strings.TrimSpace(v)
	}
	if cfg.AgentAccount == "" {
		return Config{}, fmt.Errorf("%w: %s is required", ErrInvalidConfig, KeyAgentAccount)
	}
	if err := linux.ValidateUnixAccount(cfg.AgentAccount); err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	if v, ok := raw[KeyReserveFixedGiB]; ok && v != "" {
		norm, _, err := parseStrictGiB(v)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyReserveFixedGiB, err)
		}
		cfg.ReserveFixedGiB = &norm
	}
	if v, ok := raw[KeyMemoryReservePercent]; ok && v != "" {
		n, err := parseStrictInt(v, minReservePercent, maxReservePercent)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyMemoryReservePercent, err)
		}
		cfg.MemoryReservePercent = &n
	}
	if cfg.ReserveFixedGiB != nil && cfg.MemoryReservePercent != nil {
		return Config{}, fmt.Errorf("%w: cannot combine %s with %s", ErrInvalidConfig, KeyReserveFixedGiB, KeyMemoryReservePercent)
	}

	if v, ok := raw[KeyMemoryMaxGiB]; ok && v != "" {
		norm, _, err := parseStrictGiB(v)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyMemoryMaxGiB, err)
		}
		cfg.MemoryMaxGiB = &norm
	}
	if v, ok := raw[KeyMemoryMaxPercent]; ok && v != "" {
		n, err := parseStrictInt(v, minMemoryMaxPercent, maxMemoryMaxPercent)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyMemoryMaxPercent, err)
		}
		cfg.MemoryMaxPercent = &n
	}
	if cfg.MemoryMaxGiB != nil && cfg.MemoryMaxPercent != nil {
		return Config{}, fmt.Errorf("%w: cannot combine %s with %s", ErrInvalidConfig, KeyMemoryMaxGiB, KeyMemoryMaxPercent)
	}

	if v, ok := raw[KeyMemoryHighGiB]; ok && v != "" {
		norm, _, err := parseStrictGiB(v)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyMemoryHighGiB, err)
		}
		cfg.MemoryHighGiB = &norm
	}
	if v, ok := raw[KeyMemoryHighPercent]; ok && v != "" {
		n, err := parseStrictInt(v, minMemoryHighPercent, maxMemoryHighPercent)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyMemoryHighPercent, err)
		}
		cfg.MemoryHighPercent = &n
	}
	if cfg.MemoryHighGiB != nil && cfg.MemoryHighPercent != nil {
		return Config{}, fmt.Errorf("%w: cannot combine %s with %s", ErrInvalidConfig, KeyMemoryHighGiB, KeyMemoryHighPercent)
	}
	if cfg.MemoryHighPercent != nil && cfg.MemoryMaxPercent != nil && *cfg.MemoryMaxPercent <= *cfg.MemoryHighPercent {
		return Config{}, fmt.Errorf("%w: %s must be greater than %s", ErrInvalidConfig, KeyMemoryMaxPercent, KeyMemoryHighPercent)
	}

	if v, ok := raw[KeyAllowSmallReserve]; ok && v != "" {
		switch v {
		case "true":
			cfg.AllowSmallReserve = true
		case "false":
			cfg.AllowSmallReserve = false
		default:
			return Config{}, fmt.Errorf("%w: %s must be true or false (got %q)", ErrInvalidConfig, KeyAllowSmallReserve, v)
		}
	}

	if v, ok := raw[KeyReserveCores]; ok && v != "" {
		n, err := parseStrictInt(v, minReserveCores, maxReserveCores)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyReserveCores, err)
		}
		cfg.ReserveCores = &n
	}
	if v, ok := raw[KeyCPUWeight]; ok && v != "" {
		n, err := parseStrictInt(v, minCPUWeight, maxCPUWeight)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyCPUWeight, err)
		}
		cfg.CPUWeight = &n
	}
	if v, ok := raw[KeyOOMDPressurePercent]; ok && v != "" {
		n, err := parseStrictInt(v, minOOMDPressurePercent, maxOOMDPressurePercent)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyOOMDPressurePercent, err)
		}
		cfg.OOMDPressurePercent = &n
	}
	if v, ok := raw[KeyOOMDMode]; ok && v != "" {
		switch OOMDMode(v) {
		case OOMDModeAuto, OOMDModeOff:
			cfg.OOMDMode = OOMDMode(v)
		default:
			return Config{}, fmt.Errorf("%w: %s must be auto or off (got %q)", ErrInvalidConfig, KeyOOMDMode, v)
		}
	}
	return cfg, nil
}

// ComputeCeiling derives the agent-work ceiling from runtime host facts and
// configuration overrides using ADR 0005 section 7a and TSK-034's formula.
func ComputeCeiling(spec HostSpec, cfg Config) (Ceiling, error) {
	if spec.MemTotalKiB == 0 {
		return Ceiling{}, fmt.Errorf("%w: total RAM must be positive", ErrInvalidConfig)
	}
	if spec.CPUCores < 1 {
		return Ceiling{}, fmt.Errorf("%w: CPU core count must be at least 1", ErrInvalidConfig)
	}
	role := spec.Role
	if role != linux.RoleDesktop && role != linux.RoleHeadless {
		return Ceiling{}, fmt.Errorf("%w: unknown host role %q", ErrInvalidConfig, spec.Role)
	}

	c := Ceiling{
		TotalRAMKiB: spec.MemTotalKiB,
		CPUCores:    spec.CPUCores,
		Role:        role,
		RoleReason:  spec.RoleReason,
	}
	nonDefaults := []contract.ConfigKey{}
	addNonDefault := func(k contract.ConfigKey) {
		if !slices.Contains(nonDefaults, k) {
			nonDefaults = append(nonDefaults, k)
		}
	}

	// 1. Reserve = fixed part + 2% of RAM, or explicit override.
	roleDefaultGiB := HeadlessFixedReserveGiB
	if role == linux.RoleDesktop {
		roleDefaultGiB = DesktopFixedReserveGiB
	}
	switch {
	case cfg.MemoryReservePercent != nil:
		pct := *cfg.MemoryReservePercent
		c.ReserveKiB = percentOfKiB(spec.MemTotalKiB, pct)
		c.ReserveSource = SourceOverride
		c.ReserveDerivation = fmt.Sprintf("%d%% of RAM (override: %s)", pct, KeyMemoryReservePercent)
		addNonDefault(KeyMemoryReservePercent)
	case cfg.ReserveFixedGiB != nil:
		norm, fixedKiB, err := parseStrictGiB(*cfg.ReserveFixedGiB)
		if err != nil {
			return Ceiling{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyReserveFixedGiB, err)
		}
		c.ReserveKiB = calculateReserveKiB(spec.MemTotalKiB, fixedKiB)
		c.ReserveSource = SourceOverride
		c.ReserveDerivation = fmt.Sprintf("%s GiB override (%s) + 2%% of RAM", norm, KeyReserveFixedGiB)
		addNonDefault(KeyReserveFixedGiB)
	default:
		fixedKiB := roleDefaultGiB * KiBPerGiB
		c.ReserveKiB = calculateReserveKiB(spec.MemTotalKiB, fixedKiB)
		c.ReserveSource = SourceFormula
		c.ReserveDerivation = fmt.Sprintf("%d GiB %s default + 2%% of RAM", roleDefaultGiB, role)
	}
	c.ReserveNote = fmt.Sprintf("reserve %s: %s", formatGiB(c.ReserveKiB), c.ReserveDerivation)

	// 2. MemoryMax = RAM - reserve, or explicit GiB / percent override.
	switch {
	case cfg.MemoryMaxGiB != nil:
		norm, maxKiB, err := parseStrictGiB(*cfg.MemoryMaxGiB)
		if err != nil {
			return Ceiling{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyMemoryMaxGiB, err)
		}
		if maxKiB < MinMemoryMaxKiB {
			return Ceiling{}, fmt.Errorf("%w: MemoryMax (%s, override %s=%s) is below 2.0 GiB", ErrHostTooSmall, formatGiB(maxKiB), KeyMemoryMaxGiB, norm)
		}
		if maxKiB >= spec.MemTotalKiB {
			return Ceiling{}, fmt.Errorf("%w: MemoryMax (%s, override %s=%s) must be below host RAM (%s)", ErrInvalidConfig, formatGiB(maxKiB), KeyMemoryMaxGiB, norm, formatGiB(spec.MemTotalKiB))
		}
		if err := checkOverrideReserve(spec.MemTotalKiB, maxKiB, c.ReserveKiB, c.ReserveDerivation, KeyMemoryMaxGiB, cfg.AllowSmallReserve, &c.ReserveNote, addNonDefault); err != nil {
			return Ceiling{}, err
		}
		c.MemoryMaxKiB = maxKiB
		c.MemoryMaxSource = SourceOverride
		c.MemoryMaxDerivation = fmt.Sprintf("%s GiB (override: %s)", norm, KeyMemoryMaxGiB)
		addNonDefault(KeyMemoryMaxGiB)
	case cfg.MemoryMaxPercent != nil:
		pct := *cfg.MemoryMaxPercent
		maxKiB := percentOfKiB(spec.MemTotalKiB, pct)
		if maxKiB < MinMemoryMaxKiB {
			return Ceiling{}, fmt.Errorf("%w: MemoryMax (%s, override %s=%d%%) is below 2.0 GiB", ErrHostTooSmall, formatGiB(maxKiB), KeyMemoryMaxPercent, pct)
		}
		if err := checkOverrideReserve(spec.MemTotalKiB, maxKiB, c.ReserveKiB, c.ReserveDerivation, KeyMemoryMaxPercent, cfg.AllowSmallReserve, &c.ReserveNote, addNonDefault); err != nil {
			return Ceiling{}, err
		}
		c.MemoryMaxKiB = maxKiB
		c.MemoryMaxSource = SourceOverride
		c.MemoryMaxDerivation = fmt.Sprintf("%d%% of %s RAM (override: %s)", pct, formatGiB(spec.MemTotalKiB), KeyMemoryMaxPercent)
		addNonDefault(KeyMemoryMaxPercent)
	default:
		if spec.MemTotalKiB <= c.ReserveKiB || spec.MemTotalKiB-c.ReserveKiB < MinMemoryMaxKiB {
			return Ceiling{}, fmt.Errorf("%w: host RAM (%s) minus reserve (%s) is below 2.0 GiB",
				ErrHostTooSmall, formatGiB(spec.MemTotalKiB), formatGiB(c.ReserveKiB))
		}
		c.MemoryMaxKiB = spec.MemTotalKiB - c.ReserveKiB
		c.MemoryMaxSource = SourceFormula
		c.MemoryMaxDerivation = fmt.Sprintf("%s RAM - %s reserve (%s)", formatGiB(spec.MemTotalKiB), formatGiB(c.ReserveKiB), c.ReserveDerivation)
	}

	// 3. MemoryHigh = MemoryMax - min(10% of MemoryMax, 8 GiB), or explicit override.
	switch {
	case cfg.MemoryHighGiB != nil:
		norm, highKiB, err := parseStrictGiB(*cfg.MemoryHighGiB)
		if err != nil {
			return Ceiling{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyMemoryHighGiB, err)
		}
		if highKiB == 0 || highKiB >= c.MemoryMaxKiB {
			return Ceiling{}, fmt.Errorf("%w: MemoryHigh (%s, override %s=%s) must be positive and below MemoryMax (%s)",
				ErrInvalidConfig, formatGiB(highKiB), KeyMemoryHighGiB, norm, formatGiB(c.MemoryMaxKiB))
		}
		c.MemoryHighKiB = highKiB
		c.MemoryHighSource = SourceOverride
		c.MemoryHighDerivation = fmt.Sprintf("%s GiB (override: %s)", norm, KeyMemoryHighGiB)
		addNonDefault(KeyMemoryHighGiB)
	case cfg.MemoryHighPercent != nil:
		pct := *cfg.MemoryHighPercent
		highKiB := percentOfKiB(spec.MemTotalKiB, pct)
		if highKiB == 0 || highKiB >= c.MemoryMaxKiB {
			return Ceiling{}, fmt.Errorf("%w: MemoryHigh (%s, override %s=%d%%) must be positive and below MemoryMax (%s)",
				ErrInvalidConfig, formatGiB(highKiB), KeyMemoryHighPercent, pct, formatGiB(c.MemoryMaxKiB))
		}
		c.MemoryHighKiB = highKiB
		c.MemoryHighSource = SourceOverride
		c.MemoryHighDerivation = fmt.Sprintf("%d%% of %s RAM (override: %s)", pct, formatGiB(spec.MemTotalKiB), KeyMemoryHighPercent)
		addNonDefault(KeyMemoryHighPercent)
	default:
		highKiB := calculateMemoryHighKiB(c.MemoryMaxKiB)
		if highKiB == 0 || highKiB >= c.MemoryMaxKiB {
			return Ceiling{}, fmt.Errorf("%w: cannot compute MemoryHigh below MemoryMax (%s)", ErrHostTooSmall, formatGiB(c.MemoryMaxKiB))
		}
		margin := c.MemoryMaxKiB - highKiB
		c.MemoryHighKiB = highKiB
		c.MemoryHighSource = SourceFormula
		c.MemoryHighDerivation = fmt.Sprintf("%s MemoryMax - %s (min(10%% of MemoryMax, 8 GiB))", formatGiB(c.MemoryMaxKiB), formatGiB(margin))
	}

	// 4. CPUWeight on parent agent.slice (default 50).
	if cfg.CPUWeight != nil {
		c.CPUWeight = *cfg.CPUWeight
		c.CPUWeightSource = SourceOverride
		c.CPUWeightDerivation = fmt.Sprintf("override: %s=%d on agent.slice", KeyCPUWeight, c.CPUWeight)
		addNonDefault(KeyCPUWeight)
	} else {
		c.CPUWeight = DefaultCPUWeight
		c.CPUWeightSource = SourceDefault
		c.CPUWeightDerivation = "default: 50 on agent.slice; app.slice and session.slice keep 100"
	}

	// 5. Reserved CPU cores and CPUQuota on agent-work.slice.
	if cfg.ReserveCores != nil {
		reserved := *cfg.ReserveCores
		if reserved >= spec.CPUCores {
			return Ceiling{}, fmt.Errorf("%w: %s (%d) must be less than host CPU cores (%d)", ErrInvalidConfig, KeyReserveCores, reserved, spec.CPUCores)
		}
		c.ReservedCores = reserved
		c.ReservedCoresSource = SourceOverride
		c.CPUQuotaPercent = (spec.CPUCores - reserved) * 100
		c.CPUQuotaSource = SourceOverride
		c.CPUQuotaDerivation = fmt.Sprintf("(%d cores - %d reserved) x 100%% (override: %s=%d)", spec.CPUCores, reserved, KeyReserveCores, reserved)
		addNonDefault(KeyReserveCores)
	} else {
		reserved := calculateCPUReserveCores(spec.CPUCores)
		c.ReservedCores = reserved
		c.ReservedCoresSource = SourceFormula
		c.CPUQuotaPercent = (spec.CPUCores - reserved) * 100
		c.CPUQuotaSource = SourceFormula
		if reserved < 2 {
			c.CPUQuotaDerivation = fmt.Sprintf("(%d cores - %d reserved) x 100%% (formula: clamp(ceil(%d x 0.05), 2, 4), lowered to %d so agent work keeps one core)",
				spec.CPUCores, reserved, spec.CPUCores, reserved)
		} else {
			c.CPUQuotaDerivation = fmt.Sprintf("(%d cores - %d reserved) x 100%% (formula: clamp(ceil(%d x 0.05), 2, 4))",
				spec.CPUCores, reserved, spec.CPUCores)
		}
	}

	// 6. TasksMax scaled with RAM.
	c.TasksMax = calculateTasksMax(spec.MemTotalKiB)
	c.TasksMaxDerivation = "formula: clamp(RAM GiB x 128, 4096, 16384)"

	// 7. systemd-oomd pressure settings or documented fallback.
	pressure := DefaultOOMDPressurePct
	c.OOMDPressureSource = SourceDefault
	pressureLabel := "default: 60%"
	if cfg.OOMDPressurePercent != nil {
		pressure = *cfg.OOMDPressurePercent
		c.OOMDPressureSource = SourceOverride
		pressureLabel = fmt.Sprintf("override: %s=%d%%", KeyOOMDPressurePercent, pressure)
		addNonDefault(KeyOOMDPressurePercent)
	}
	c.OOMDPressurePercent = pressure

	switch {
	case cfg.OOMDMode == OOMDModeOff:
		c.OOMDEnabled = false
		c.OOMDFallback = oomdFallbackOptOut
		c.OOMDDerivation = oomdFallbackOptOut
		addNonDefault(KeyOOMDMode)
	case !spec.OOMDAvailable:
		c.OOMDEnabled = false
		c.OOMDFallback = oomdFallbackUnavailable
		c.OOMDDerivation = oomdFallbackUnavailable
	default:
		c.OOMDEnabled = true
		c.OOMDDerivation = fmt.Sprintf("kill in %s above %d%% memory pressure (%s)", linux.AgentWorkSliceName, pressure, pressureLabel)
	}

	slices.Sort(nonDefaults)
	c.NonDefaults = nonDefaults
	return c, nil
}

func checkOverrideReserve(
	totalKiB, maxKiB, reserveKiB uint64,
	reserveDerivation string,
	overrideKey contract.ConfigKey,
	allowSmall bool,
	reserveNote *string,
	addNonDefault func(contract.ConfigKey),
) error {
	outsideKiB := totalKiB - maxKiB
	*reserveNote = fmt.Sprintf("reserve overridden by %s; formula reserve would be %s: %s", overrideKey, formatGiB(reserveKiB), reserveDerivation)
	if outsideKiB < reserveKiB || outsideKiB < MinMemoryMaxKiB {
		if !allowSmall {
			return fmt.Errorf("%w: %s leaves %s outside agent work, less than reserve (%s: %s) or 2.0 GiB",
				ErrSmallReserve, overrideKey, formatGiB(outsideKiB), formatGiB(reserveKiB), reserveDerivation)
		}
		*reserveNote += fmt.Sprintf("; less than reserve, accepted with %s=true", KeyAllowSmallReserve)
		addNonDefault(KeyAllowSmallReserve)
	}
	return nil
}

func percentOfKiB(totalKiB uint64, pct int) uint64 {
	if pct <= 0 {
		return 0
	}
	return totalKiB * uint64(pct) / 100
}

func calculateReserveKiB(totalKiB, fixedKiB uint64) uint64 {
	return fixedKiB + totalKiB*2/100
}

func calculateMemoryHighKiB(memoryMaxKiB uint64) uint64 {
	margin := memoryMaxKiB * 10 / 100
	if margin > HighMarginCapKiB {
		margin = HighMarginCapKiB
	}
	return memoryMaxKiB - margin
}

func calculateCPUReserveCores(cores int) int {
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

func calculateTasksMax(totalKiB uint64) int {
	// #nosec G115 -- clamped to [4096, 16384].
	tasks := (totalKiB / KiBPerGiB) * TasksPerGiB
	if tasks < MinTasksMax {
		return MinTasksMax
	}
	if tasks > MaxTasksMax {
		return MaxTasksMax
	}
	return int(tasks)
}

func parseStrictInt(raw string, lower, upper int) (int, error) {
	if !strictIntRE.MatchString(raw) {
		return 0, fmt.Errorf("must be a whole number from %d through %d with at most six digits and no leading zeros (got %q)", lower, upper, raw)
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lower || n > upper {
		return 0, fmt.Errorf("must be from %d through %d (got %q)", lower, upper, raw)
	}
	return n, nil
}

func parseStrictGiB(raw string) (normalised string, kib uint64, err error) {
	m := strictGiBRE.FindStringSubmatch(raw)
	if m == nil {
		return "", 0, fmt.Errorf("must be a positive number with at most six integer and decimal digits and no leading zeros (got %q)", raw)
	}
	whole := m[1]
	frac := strings.TrimRight(m[2], "0")
	if whole == "0" && frac == "" {
		return "", 0, fmt.Errorf("must be greater than zero (got %q)", raw)
	}
	norm := whole
	if frac != "" {
		norm += "." + frac
	}
	val, parseErr := strconv.ParseFloat(norm, 64)
	if parseErr != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return "", 0, fmt.Errorf("invalid GiB number %q", raw)
	}
	rounded := math.Round(val * float64(KiBPerGiB))
	if rounded < 1 || rounded > float64(math.MaxUint64/2) {
		return "", 0, fmt.Errorf("GiB value %q out of range", raw)
	}
	return norm, uint64(rounded), nil
}

func formatGiB(kib uint64) string {
	return fmt.Sprintf("%.1f GiB", float64(kib)/float64(KiBPerGiB))
}

// FormatPlan renders a deterministic human-readable summary of the planned
// ceiling, showing every derivation, explicit override label, and oomd status
// or fallback.
func (c Ceiling) FormatPlan(agentAccount string, vendorOverrideCount int) string {
	lines := []string{
		fmt.Sprintf("Agent work ceiling for %s", agentAccount),
		fmt.Sprintf("  Slice:              %s under %s", linux.AgentWorkSliceName, linux.AgentParentSliceName),
		fmt.Sprintf("  Host memory:        %s", formatGiB(c.TotalRAMKiB)),
		fmt.Sprintf("  Host CPUs:          %d", c.CPUCores),
		fmt.Sprintf("  Host role:          %s (%s)", c.Role, c.RoleReason),
		fmt.Sprintf("  Reserve:            %s [%s] = %s", formatGiB(c.ReserveKiB), c.ReserveSource, c.ReserveDerivation),
		fmt.Sprintf("  MemoryMax:          %s [%s] = %s", formatGiB(c.MemoryMaxKiB), c.MemoryMaxSource, c.MemoryMaxDerivation),
		fmt.Sprintf("  MemoryHigh:         %s [%s] = %s", formatGiB(c.MemoryHighKiB), c.MemoryHighSource, c.MemoryHighDerivation),
		fmt.Sprintf("  Outside the slice:  %s (%s)", formatGiB(c.TotalRAMKiB-c.MemoryMaxKiB), c.ReserveNote),
		fmt.Sprintf("  CPUWeight:          %d [%s] = %s", c.CPUWeight, c.CPUWeightSource, c.CPUWeightDerivation),
		fmt.Sprintf("  CPUQuota:           %d%% [%s] = %s", c.CPUQuotaPercent, c.CPUQuotaSource, c.CPUQuotaDerivation),
		fmt.Sprintf("  TasksMax:           %d (%s)", c.TasksMax, c.TasksMaxDerivation),
	}
	if c.OOMDEnabled {
		lines = append(lines, fmt.Sprintf("  oomd:               %s; overrides %d vendor default drop-in(s)", c.OOMDDerivation, vendorOverrideCount))
	} else {
		lines = append(lines, fmt.Sprintf("  oomd:               fallback: %s", c.OOMDFallback))
	}
	return strings.Join(lines, "\n") + "\n"
}

// RenderAgentWorkSlice renders /etc/systemd/user/agent-work.slice for the
// target agent account and computed ceiling.
func RenderAgentWorkSlice(agentAccount string, c Ceiling) []byte {
	lines := []string{
		managedFileHeader,
		unitSectionHeader,
		fmt.Sprintf("Description=Agent work ceiling for %s", agentAccount),
		fmt.Sprintf("ConditionUser=%s", agentAccount),
		"",
		sliceSectionHeader,
		fmt.Sprintf("CPUQuota=%d%%", c.CPUQuotaPercent),
		fmt.Sprintf("TasksMax=%d", c.TasksMax),
		fmt.Sprintf("MemoryHigh=%dK", c.MemoryHighKiB),
		fmt.Sprintf("MemoryMax=%dK", c.MemoryMaxKiB),
	}
	if c.OOMDEnabled {
		lines = append(lines,
			"ManagedOOMMemoryPressure=kill",
			fmt.Sprintf("ManagedOOMMemoryPressureLimit=%d%%", c.OOMDPressurePercent),
		)
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// RenderAgentParentDropIn renders
// /etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf. ConditionUser=
// is omitted so CPUWeight applies to every user's implicit agent.slice.
func RenderAgentParentDropIn(c Ceiling) []byte {
	lines := []string{
		managedFileHeader,
		sliceSectionHeader,
		fmt.Sprintf("CPUWeight=%d", c.CPUWeight),
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// RenderOOMDVendorOverride renders the /etc/systemd/system drop-in that
// neutralises a vendor oomd default drop-in so oomd acts only on
// agent-work.slice.
func RenderOOMDVendorOverride(overridePath string) []byte {
	section := "Slice"
	if strings.Contains(overridePath, "/user@.service.d/") {
		section = "Service"
	}
	lines := []string{
		managedFileHeader,
		"# Replaces the vendor oomd default so oomd acts only on agent-work.slice.",
		fmt.Sprintf("[%s]", section),
		"ManagedOOMMemoryPressure=auto",
		"ManagedOOMSwap=auto",
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}
