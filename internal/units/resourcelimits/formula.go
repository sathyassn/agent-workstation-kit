package resourcelimits

import (
	"fmt"
	"math"
	"path/filepath"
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
	KeySwapMaxGiB           contract.ConfigKey = "resources.swap_max_gib"
	KeySwapMaxPercent       contract.ConfigKey = "resources.swap_max_percent"
	KeySwappiness           contract.ConfigKey = "resources.swappiness"
	KeyZramPercent          contract.ConfigKey = "resources.zram_percent"
	KeyTmpMode              contract.ConfigKey = "resources.tmp"
	KeyTmpCacheDir          contract.ConfigKey = "resources.tmp_cache_dir"
	KeyDiskFreeFloorPercent contract.ConfigKey = "resources.disk_free_floor_percent"
	KeyDiskFreeFloorGiB     contract.ConfigKey = "resources.disk_free_floor_gib"
)

// Sizing constants matching ADR 0005 section 7a, registry/presets.toml and TSK-034.
const (
	KiBPerGiB               uint64 = 1024 * 1024
	BytesPerGiB             uint64 = 1024 * 1024 * 1024
	MinMemoryMaxKiB         uint64 = 2 * KiBPerGiB
	HighMarginCapKiB        uint64 = 8 * KiBPerGiB
	SwapMaxCapKiB           uint64 = 8 * KiBPerGiB
	DesktopFixedReserveGiB  uint64 = 8
	HeadlessFixedReserveGiB uint64 = 2
	DefaultCPUWeight               = 50
	DefaultOOMDPressurePct         = 60
	DefaultPortableZramPct         = 25
	DefaultFixedZramPct            = 0
	DefaultDiskFreeFloorPct        = 10
	SwappinessZramDefault          = 100
	SwappinessDiskDefault          = 10
	MinTasksMax                    = 4096
	MaxTasksMax                    = 16384
	TasksPerGiB             uint64 = 128

	minReservePercent       = 5
	maxReservePercent       = 50
	minMemoryHighPercent    = 10
	maxMemoryHighPercent    = 90
	minMemoryMaxPercent     = 20
	maxMemoryMaxPercent     = 95
	minSwapMaxPercent       = 0
	maxSwapMaxPercent       = 50
	minZramPercent          = 0
	maxZramPercent          = 100
	minDiskFreeFloorPercent = 0
	maxDiskFreeFloorPercent = 50
	minCPUWeight            = 1
	maxCPUWeight            = 10000
	minReserveCores         = 0
	maxReserveCores         = 1024
	minOOMDPressurePercent  = 10
	maxOOMDPressurePercent  = 99
)

// DiskCleanupGuidance is the advisory cache-cleanup guidance surfaced when a
// monitored filesystem drops below its free-space floor.
const DiskCleanupGuidance = "cleanup guidance (run manually after review): go clean -cache, npm cache clean --force, pip cache purge, uv cache clean, journalctl --vacuum-size=500M, sudo apt-get clean"

// OOMDMode selects whether systemd-oomd is used when available.
type OOMDMode string

// Supported systemd-oomd modes.
const (
	OOMDModeAuto OOMDMode = "auto"
	OOMDModeOff  OOMDMode = "off"
)

// SwappinessMode selects how vm.swappiness is managed.
type SwappinessMode string

// Supported vm.swappiness modes.
const (
	SwappinessModeAuto     SwappinessMode = "auto"
	SwappinessModeKeep     SwappinessMode = "keep"
	SwappinessModeExplicit SwappinessMode = "explicit"
)

// TmpMode selects how the /tmp policy is applied.
type TmpMode string

// Supported /tmp policy modes.
const (
	TmpModeAuto           TmpMode = "auto"
	TmpModeDisk           TmpMode = "disk"
	TmpModeRedirectCaches TmpMode = "redirect-caches"
	TmpModeKeep           TmpMode = "keep"
)

// TmpAction records the concrete host action selected by the /tmp policy.
type TmpAction string

// Concrete /tmp policy actions.
const (
	TmpActionUnchanged      TmpAction = "unchanged"
	TmpActionMaskTmpMount   TmpAction = "mask-tmp-mount"
	TmpActionRedirectCaches TmpAction = "redirect-caches"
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
	defaultFallbackCacheDir = "/var/tmp/agent-workstation-kit"
	zeroLiteral             = "0"
	tmpDirPrefix            = "/tmp"
)

var (
	strictIntRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})$`)
	strictGiBRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,5})(?:\.([0-9]{1,6}))?$`)
	safePathRE  = regexp.MustCompile(`^/[A-Za-z0-9/_.-]+$`)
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
	SwapMaxGiB           *string
	SwapMaxPercent       *int
	SwappinessMode       SwappinessMode
	SwappinessExplicit   *int
	ZramPercent          *int
	TmpMode              TmpMode
	TmpCacheDir          string
	DiskFreeFloorPercent *int
	DiskFreeFloorGiB     *string
}

// HostSpec holds the runtime host readings used to compute a Ceiling.
type HostSpec struct {
	MemTotalKiB   uint64
	CPUCores      int
	Role          linux.HostRole
	RoleReason    string
	OOMDAvailable bool
	FormFactor    contract.FormFactor
	AgentHomeDir  string
	Swap          linux.SwapInfo
	Tmp           linux.TmpInfo
}

// DiskFloorAlert reports one filesystem that is currently below the configured
// disk free-space floor, together with advisory cache-cleanup guidance.
type DiskFloorAlert struct {
	Path        string
	Covered     []string
	TotalBytes  uint64
	AvailBytes  uint64
	FreePercent float64
	FloorLabel  string
	Guidance    string
	Message     string
}

// Ceiling holds every computed memory, CPU, task, oomd, swap, zram, /tmp and
// disk-floor parameter together with its derivation and source (formula,
// default, or explicit override).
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

	// Swap and zram (TSK-031).
	ZramPercent          int
	ZramPlannedKiB       uint64
	ZramSource           ValueSource
	ZramDerivation       string
	SwapMaxKiB           uint64
	SwapMaxSource        ValueSource
	SwapMaxDerivation    string
	SwappinessManaged    bool
	Swappiness           int
	SwappinessSource     ValueSource
	SwappinessDerivation string

	// /tmp policy (TSK-031).
	TmpAction       TmpAction
	TmpSource       ValueSource
	TmpDerivation   string
	TmpCacheBaseDir string
	TmpCacheTmpDir  string
	TmpCacheXDGDir  string
	TmpWarning      string

	// Disk free-space floors (TSK-031).
	DiskFloorEnabled    bool
	DiskFloorPercent    int
	DiskFloorBytes      uint64
	DiskFloorGiBText    string
	DiskFloorSource     ValueSource
	DiskFloorDerivation string

	NonDefaults []contract.ConfigKey
}

// ParseConfig validates and parses raw configuration keys into a typed Config.
func ParseConfig(raw map[contract.ConfigKey]string, defaultAgent string) (Config, error) {
	cfg := Config{
		AgentAccount:   defaultAgent,
		OOMDMode:       OOMDModeAuto,
		SwappinessMode: SwappinessModeAuto,
		TmpMode:        TmpModeAuto,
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

	if v, ok := raw[KeySwapMaxGiB]; ok && v != "" {
		if v == zeroLiteral {
			zero := zeroLiteral
			cfg.SwapMaxGiB = &zero
		} else {
			norm, _, err := parseStrictGiB(v)
			if err != nil {
				return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeySwapMaxGiB, err)
			}
			cfg.SwapMaxGiB = &norm
		}
	}
	if v, ok := raw[KeySwapMaxPercent]; ok && v != "" {
		n, err := parseStrictInt(v, minSwapMaxPercent, maxSwapMaxPercent)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeySwapMaxPercent, err)
		}
		cfg.SwapMaxPercent = &n
	}
	if cfg.SwapMaxGiB != nil && cfg.SwapMaxPercent != nil {
		return Config{}, fmt.Errorf("%w: cannot combine %s with %s", ErrInvalidConfig, KeySwapMaxGiB, KeySwapMaxPercent)
	}

	if v, ok := raw[KeySwappiness]; ok && v != "" {
		switch SwappinessMode(v) {
		case SwappinessModeAuto, SwappinessModeKeep:
			cfg.SwappinessMode = SwappinessMode(v)
		default:
			n, err := parseStrictInt(v, linux.MinSwappiness, linux.MaxSwappiness)
			if err != nil {
				return Config{}, fmt.Errorf("%w: %s must be auto, keep, or %d..%d: %w", ErrInvalidConfig, KeySwappiness, linux.MinSwappiness, linux.MaxSwappiness, err)
			}
			cfg.SwappinessMode = SwappinessModeExplicit
			cfg.SwappinessExplicit = &n
		}
	}

	if v, ok := raw[KeyZramPercent]; ok && v != "" {
		n, err := parseStrictInt(v, minZramPercent, maxZramPercent)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyZramPercent, err)
		}
		cfg.ZramPercent = &n
	}

	if v, ok := raw[KeyTmpMode]; ok && v != "" {
		switch TmpMode(v) {
		case TmpModeAuto, TmpModeDisk, TmpModeRedirectCaches, TmpModeKeep:
			cfg.TmpMode = TmpMode(v)
		default:
			return Config{}, fmt.Errorf("%w: %s must be auto, disk, redirect-caches or keep (got %q)", ErrInvalidConfig, KeyTmpMode, v)
		}
	}

	if v, ok := raw[KeyTmpCacheDir]; ok && v != "" {
		if err := validateTmpCacheDir(v); err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyTmpCacheDir, err)
		}
		cfg.TmpCacheDir = v
	}

	if v, ok := raw[KeyDiskFreeFloorPercent]; ok && v != "" {
		n, err := parseStrictInt(v, minDiskFreeFloorPercent, maxDiskFreeFloorPercent)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyDiskFreeFloorPercent, err)
		}
		cfg.DiskFreeFloorPercent = &n
	}
	if v, ok := raw[KeyDiskFreeFloorGiB]; ok && v != "" {
		norm, _, err := parseStrictGiB(v)
		if err != nil {
			return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyDiskFreeFloorGiB, err)
		}
		cfg.DiskFreeFloorGiB = &norm
	}
	if cfg.DiskFreeFloorPercent != nil && cfg.DiskFreeFloorGiB != nil {
		return Config{}, fmt.Errorf("%w: cannot combine %s with %s", ErrInvalidConfig, KeyDiskFreeFloorPercent, KeyDiskFreeFloorGiB)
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

	// 8. zram sizing (portable default 25%, fixed default 0%, explicit override or opt-out).
	if err := computeZramPolicy(spec, cfg, &c, addNonDefault); err != nil {
		return Ceiling{}, err
	}

	// 9. Agent-work swap (MemorySwapMax = min(25% of swap device, 8 GiB), never from RAM unless overridden).
	if err := computeSwapMaxPolicy(spec, cfg, &c, addNonDefault); err != nil {
		return Ceiling{}, err
	}

	// 10. Swappiness (auto: 100 with zram, 10 with disk swap only, unchanged without swap; keep or explicit 0..200).
	computeSwappinessPolicy(spec, cfg, &c, addNonDefault)

	// 11. /tmp policy (disk-backed via tmp.mount mask, or agent caches redirected off tmpfs, or keep opt-out).
	if err := computeTmpPolicy(spec, cfg, &c, addNonDefault); err != nil {
		return Ceiling{}, err
	}

	// 12. Disk free-space floors (default 10%, explicit % or GiB override, or 0 opt-out).
	if err := computeDiskFloorPolicy(cfg, &c, addNonDefault); err != nil {
		return Ceiling{}, err
	}

	slices.Sort(nonDefaults)
	c.NonDefaults = nonDefaults
	return c, nil
}

func computeZramPolicy(spec HostSpec, cfg Config, c *Ceiling, addNonDefault func(contract.ConfigKey)) error {
	if cfg.ZramPercent != nil {
		pct := *cfg.ZramPercent
		c.ZramPercent = pct
		c.ZramSource = SourceOverride
		addNonDefault(KeyZramPercent)
		if pct == 0 {
			c.ZramPlannedKiB = 0
			c.ZramDerivation = fmt.Sprintf("0%% (opt-out: %s=0; zram unchanged)", KeyZramPercent)
		} else {
			c.ZramPlannedKiB = percentOfKiB(spec.MemTotalKiB, pct)
			c.ZramDerivation = fmt.Sprintf("%d%% of %s RAM = %s (override: %s=%d; takes effect at next boot)",
				pct, formatGiB(spec.MemTotalKiB), formatGiB(c.ZramPlannedKiB), KeyZramPercent, pct)
		}
	} else if spec.FormFactor == contract.FormFactorPortable {
		c.ZramPercent = DefaultPortableZramPct
		c.ZramPlannedKiB = percentOfKiB(spec.MemTotalKiB, DefaultPortableZramPct)
		c.ZramSource = SourceDefault
		c.ZramDerivation = fmt.Sprintf("%d%% of %s RAM = %s (portable form-factor default; takes effect at next boot)",
			DefaultPortableZramPct, formatGiB(spec.MemTotalKiB), formatGiB(c.ZramPlannedKiB))
	} else {
		c.ZramPercent = DefaultFixedZramPct
		c.ZramPlannedKiB = 0
		c.ZramSource = SourceDefault
		c.ZramDerivation = "0% (default: zram unchanged)"
	}

	if c.ZramPercent > 0 && !spec.Swap.ZramGeneratorAvail {
		return fmt.Errorf("%w: zram (%d%%) requires systemd-zram-generator; install it through the %s unit first or opt out with %s=0",
			ErrPrecondition, c.ZramPercent, contract.UnitPackages, KeyZramPercent)
	}
	return nil
}

func computeSwapMaxPolicy(spec HostSpec, cfg Config, c *Ceiling, addNonDefault func(contract.ConfigKey)) error {
	// Whenever zram is planned, its planned size replaces any active zram in
	// the swap total so MemorySwapMax is sized for the swap active after reboot.
	swapBasisKiB := spec.Swap.TotalSwapKiB
	if c.ZramPlannedKiB > 0 {
		swapBasisKiB = spec.Swap.DiskSwapKiB + c.ZramPlannedKiB
	}

	switch {
	case cfg.SwapMaxGiB != nil:
		addNonDefault(KeySwapMaxGiB)
		c.SwapMaxSource = SourceOverride
		if *cfg.SwapMaxGiB == zeroLiteral {
			c.SwapMaxKiB = 0
			c.SwapMaxDerivation = fmt.Sprintf("0.0 GiB (opt-out: %s=0)", KeySwapMaxGiB)
			return nil
		}
		norm, kib, err := parseStrictGiB(*cfg.SwapMaxGiB)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeySwapMaxGiB, err)
		}
		c.SwapMaxKiB = kib
		c.SwapMaxDerivation = fmt.Sprintf("%s GiB (override: %s)", norm, KeySwapMaxGiB)
	case cfg.SwapMaxPercent != nil:
		addNonDefault(KeySwapMaxPercent)
		pct := *cfg.SwapMaxPercent
		c.SwapMaxKiB = percentOfKiB(spec.MemTotalKiB, pct)
		c.SwapMaxSource = SourceOverride
		if pct == 0 {
			c.SwapMaxDerivation = fmt.Sprintf("0%% of RAM (opt-out: %s=0)", KeySwapMaxPercent)
		} else {
			c.SwapMaxDerivation = fmt.Sprintf("%d%% of %s RAM (override: %s)", pct, formatGiB(spec.MemTotalKiB), KeySwapMaxPercent)
		}
	default:
		c.SwapMaxKiB = calculateSwapMaxKiB(swapBasisKiB)
		c.SwapMaxSource = SourceFormula
		switch {
		case swapBasisKiB == 0:
			c.SwapMaxDerivation = "no swap configured (formula: min(25% of swap device, 8 GiB))"
		case c.ZramPlannedKiB > 0 && spec.Swap.ZramSwapKiB > 0:
			c.SwapMaxDerivation = fmt.Sprintf("min(25%% of (%s disk swap + %s planned zram at %d%% of RAM, replacing %s active zram), 8 GiB)",
				formatGiB(spec.Swap.DiskSwapKiB), formatGiB(c.ZramPlannedKiB), c.ZramPercent, formatGiB(spec.Swap.ZramSwapKiB))
		case c.ZramPlannedKiB > 0:
			c.SwapMaxDerivation = fmt.Sprintf("min(25%% of (%s disk swap + %s planned zram at %d%% of RAM), 8 GiB)",
				formatGiB(spec.Swap.DiskSwapKiB), formatGiB(c.ZramPlannedKiB), c.ZramPercent)
		default:
			c.SwapMaxDerivation = fmt.Sprintf("min(25%% of %s swap device, 8 GiB)", formatGiB(spec.Swap.TotalSwapKiB))
		}
	}
	return nil
}

func computeSwappinessPolicy(spec HostSpec, cfg Config, c *Ceiling, addNonDefault func(contract.ConfigKey)) {
	switch cfg.SwappinessMode {
	case SwappinessModeKeep:
		c.SwappinessManaged = false
		c.SwappinessSource = SourceOverride
		c.SwappinessDerivation = fmt.Sprintf("unchanged (opt-out: %s=keep)", KeySwappiness)
		addNonDefault(KeySwappiness)
	case SwappinessModeExplicit:
		c.SwappinessManaged = true
		c.Swappiness = *cfg.SwappinessExplicit
		c.SwappinessSource = SourceOverride
		c.SwappinessDerivation = fmt.Sprintf("%d (override: %s=%d; takes effect at once)", c.Swappiness, KeySwappiness, c.Swappiness)
		addNonDefault(KeySwappiness)
	default:
		c.SwappinessSource = SourceDefault
		switch {
		case c.ZramPercent > 0 || spec.Swap.ZramSwapCount > 0:
			c.SwappinessManaged = true
			c.Swappiness = SwappinessZramDefault
			c.SwappinessDerivation = "100 (auto default with zram; takes effect at once)"
		case spec.Swap.DiskSwapCount > 0:
			c.SwappinessManaged = true
			c.Swappiness = SwappinessDiskDefault
			c.SwappinessDerivation = "10 (auto default with disk swap only; takes effect at once)"
		default:
			c.SwappinessManaged = false
			c.SwappinessDerivation = "unchanged (auto default: no swap configured)"
		}
	}
}

func computeTmpPolicy(spec HostSpec, cfg Config, c *Ceiling, addNonDefault func(contract.ConfigKey)) error {
	if spec.Tmp.UnsafeLink && cfg.TmpMode != TmpModeKeep {
		return fmt.Errorf("%w: %s is an unexpected symbolic link", ErrUnsafeTarget, linux.TmpMountMaskPath)
	}
	baseDir := defaultFallbackCacheDir
	if cfg.TmpCacheDir != "" {
		if err := validateTmpCacheDir(cfg.TmpCacheDir); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyTmpCacheDir, err)
		}
		baseDir = cfg.TmpCacheDir
		addNonDefault(KeyTmpCacheDir)
	} else if spec.AgentHomeDir != "" {
		baseDir = filepath.Join(spec.AgentHomeDir, ".cache", "agent-workstation-kit")
	}
	setRedirectCacheDirs := func() error {
		if err := validateTmpCacheDir(baseDir); err != nil {
			return fmt.Errorf("%w: tmp cache base directory %q: %w (override with %s)", ErrUnsafeTarget, baseDir, err, KeyTmpCacheDir)
		}
		c.TmpCacheBaseDir = baseDir
		c.TmpCacheTmpDir = filepath.Join(baseDir, "tmp")
		c.TmpCacheXDGDir = filepath.Join(baseDir, "xdg")
		return nil
	}

	switch cfg.TmpMode {
	case TmpModeKeep:
		c.TmpAction = TmpActionUnchanged
		c.TmpSource = SourceOverride
		c.TmpDerivation = fmt.Sprintf("unchanged (opt-out: %s=keep)", KeyTmpMode)
		addNonDefault(KeyTmpMode)
	case TmpModeRedirectCaches:
		if err := setRedirectCacheDirs(); err != nil {
			return err
		}
		c.TmpAction = TmpActionRedirectCaches
		c.TmpSource = SourceOverride
		c.TmpDerivation = fmt.Sprintf("redirect agent TMPDIR=%s and XDG_CACHE_HOME=%s off tmpfs (override: %s=%s; takes effect in new sessions)",
			c.TmpCacheTmpDir, c.TmpCacheXDGDir, KeyTmpMode, TmpModeRedirectCaches)
		addNonDefault(KeyTmpMode)
	case TmpModeDisk:
		addNonDefault(KeyTmpMode)
		c.TmpSource = SourceOverride
		switch {
		case !spec.Tmp.IsTmpfs:
			c.TmpAction = TmpActionUnchanged
			c.TmpDerivation = "unchanged (/tmp is already disk-backed)"
		case spec.Tmp.Source == linux.TmpSourceTmpMount:
			c.TmpAction = TmpActionMaskTmpMount
			c.TmpDerivation = fmt.Sprintf("mask tmp.mount so /tmp is disk-backed (override: %s=%s; takes effect at next boot)", KeyTmpMode, TmpModeDisk)
		default:
			return fmt.Errorf("%w: /tmp is tmpfs from %s; %s=%s only masks packaged tmp.mount; use %s=%s or edit %s by hand",
				ErrPrecondition, spec.Tmp.Source, KeyTmpMode, TmpModeDisk, KeyTmpMode, TmpModeRedirectCaches, spec.Tmp.Source)
		}
	default:
		c.TmpSource = SourceDefault
		switch {
		case !spec.Tmp.IsTmpfs:
			c.TmpAction = TmpActionUnchanged
			c.TmpDerivation = "unchanged (default: /tmp is already disk-backed)"
		case spec.Tmp.Source == linux.TmpSourceTmpMount:
			c.TmpAction = TmpActionMaskTmpMount
			c.TmpDerivation = "mask tmp.mount so /tmp is disk-backed (default: auto; takes effect at next boot)"
		default:
			if err := setRedirectCacheDirs(); err != nil {
				return err
			}
			c.TmpAction = TmpActionRedirectCaches
			c.TmpDerivation = fmt.Sprintf("/tmp is tmpfs from %s (mount left intact); redirect agent TMPDIR=%s and XDG_CACHE_HOME=%s off tmpfs (default: auto; takes effect in new sessions)",
				spec.Tmp.Source, c.TmpCacheTmpDir, c.TmpCacheXDGDir)
			c.TmpWarning = fmt.Sprintf("/tmp is tmpfs from %s; leaving mount intact and redirecting agent caches to %s", spec.Tmp.Source, c.TmpCacheBaseDir)
		}
	}
	return nil
}

func computeDiskFloorPolicy(cfg Config, c *Ceiling, addNonDefault func(contract.ConfigKey)) error {
	switch {
	case cfg.DiskFreeFloorGiB != nil:
		norm, kib, err := parseStrictGiB(*cfg.DiskFreeFloorGiB)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, KeyDiskFreeFloorGiB, err)
		}
		c.DiskFloorEnabled = true
		c.DiskFloorBytes = kib * 1024
		c.DiskFloorGiBText = norm
		c.DiskFloorSource = SourceOverride
		c.DiskFloorDerivation = fmt.Sprintf("warn below %s GiB free (override: %s=%s)", norm, KeyDiskFreeFloorGiB, norm)
		addNonDefault(KeyDiskFreeFloorGiB)
	case cfg.DiskFreeFloorPercent != nil:
		pct := *cfg.DiskFreeFloorPercent
		addNonDefault(KeyDiskFreeFloorPercent)
		c.DiskFloorSource = SourceOverride
		if pct == 0 {
			c.DiskFloorEnabled = false
			c.DiskFloorPercent = 0
			c.DiskFloorDerivation = fmt.Sprintf("disabled (opt-out: %s=0)", KeyDiskFreeFloorPercent)
		} else {
			c.DiskFloorEnabled = true
			c.DiskFloorPercent = pct
			c.DiskFloorDerivation = fmt.Sprintf("warn below %d%% free (override: %s=%d)", pct, KeyDiskFreeFloorPercent, pct)
		}
	default:
		c.DiskFloorEnabled = true
		c.DiskFloorPercent = DefaultDiskFreeFloorPct
		c.DiskFloorSource = SourceDefault
		c.DiskFloorDerivation = fmt.Sprintf("warn below %d%% free (default: %d%%)", DefaultDiskFreeFloorPct, DefaultDiskFreeFloorPct)
	}
	return nil
}

// DiskFloorLabel returns the human-readable threshold description for c.
func (c Ceiling) DiskFloorLabel() string {
	if !c.DiskFloorEnabled {
		return "disabled"
	}
	if c.DiskFloorBytes > 0 {
		return fmt.Sprintf("%s GiB free floor", c.DiskFloorGiBText)
	}
	return fmt.Sprintf("%d%% free floor", c.DiskFloorPercent)
}

// EvaluateDiskFloors checks filesystem space readings against the configured
// floor and returns one alert per distinct filesystem below the threshold,
// including advisory cache-cleanup guidance.
func EvaluateDiskFloors(usages []linux.DiskUsage, c Ceiling) []DiskFloorAlert {
	if !c.DiskFloorEnabled || len(usages) == 0 {
		return nil
	}
	type groupedFS struct {
		usage linux.DiskUsage
		paths []string
	}
	var groups []*groupedFS
	byFSID := map[string]*groupedFS{}
	for _, u := range usages {
		if u.FSID != "" {
			if existing, ok := byFSID[u.FSID]; ok {
				if !slices.Contains(existing.paths, u.Path) {
					existing.paths = append(existing.paths, u.Path)
				}
				continue
			}
			g := &groupedFS{usage: u, paths: []string{u.Path}}
			byFSID[u.FSID] = g
			groups = append(groups, g)
			continue
		}
		groups = append(groups, &groupedFS{usage: u, paths: []string{u.Path}})
	}

	floorLabel := c.DiskFloorLabel()
	var alerts []DiskFloorAlert
	for _, g := range groups {
		u := g.usage
		below := false
		switch {
		case c.DiskFloorBytes > 0:
			below = u.AvailBytes < c.DiskFloorBytes
		case c.DiskFloorPercent > 0:
			below = u.TotalBytes > 0 && u.FreePercent < float64(c.DiskFloorPercent)
		}
		if !below {
			continue
		}
		pathDesc := g.paths[0]
		if len(g.paths) > 1 {
			pathDesc = fmt.Sprintf("%s (also %s)", g.paths[0], strings.Join(g.paths[1:], ", "))
		}
		msg := fmt.Sprintf("WARN: %s has %.1f%% (%s of %s) free, below %s; %s",
			pathDesc, u.FreePercent, formatBytesGiB(u.AvailBytes), formatBytesGiB(u.TotalBytes), floorLabel, DiskCleanupGuidance)
		alerts = append(alerts, DiskFloorAlert{
			Path:        g.paths[0],
			Covered:     g.paths,
			TotalBytes:  u.TotalBytes,
			AvailBytes:  u.AvailBytes,
			FreePercent: u.FreePercent,
			FloorLabel:  floorLabel,
			Guidance:    DiskCleanupGuidance,
			Message:     msg,
		})
	}
	return alerts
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

func calculateSwapMaxKiB(swapBasisKiB uint64) uint64 {
	if swapBasisKiB == 0 {
		return 0
	}
	swapMax := swapBasisKiB * 25 / 100
	if swapMax > SwapMaxCapKiB {
		swapMax = SwapMaxCapKiB
	}
	return swapMax
}

func validateTmpCacheDir(raw string) error {
	if !filepath.IsAbs(raw) || filepath.Clean(raw) != raw {
		return fmt.Errorf("must be a clean absolute path (got %q)", raw)
	}
	if raw == "/" || raw == tmpDirPrefix || strings.HasPrefix(raw, tmpDirPrefix+"/") {
		return fmt.Errorf("must not be / or inside /tmp (got %q)", raw)
	}
	if !safePathRE.MatchString(raw) {
		return fmt.Errorf("contains unsupported characters (got %q)", raw)
	}
	return nil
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

func formatBytesGiB(b uint64) string {
	return fmt.Sprintf("%.1f GiB", float64(b)/float64(BytesPerGiB))
}

// FormatPlan renders a deterministic human-readable summary of the planned
// ceiling, showing every derivation, explicit override label, and oomd status
// or fallback.
func (c Ceiling) FormatPlan(agentAccount string, vendorOverrideCount int) string {
	return c.FormatPlanWithAlerts(agentAccount, vendorOverrideCount, nil)
}

// FormatPlanWithAlerts renders the deterministic human-readable plan summary
// including swap, zram, /tmp, disk free-space floor settings and any low-space
// alerts with cleanup guidance.
func (c Ceiling) FormatPlanWithAlerts(agentAccount string, vendorOverrideCount int, alerts []DiskFloorAlert) string {
	lines := []string{
		fmt.Sprintf("Agent work ceiling for %s", agentAccount),
		fmt.Sprintf("  Slice:              %s under %s", linux.AgentWorkSliceName, linux.AgentParentSliceName),
		fmt.Sprintf("  Host memory:        %s", formatGiB(c.TotalRAMKiB)),
		fmt.Sprintf("  Host CPUs:          %d", c.CPUCores),
		fmt.Sprintf("  Host role:          %s (%s)", c.Role, c.RoleReason),
		fmt.Sprintf("  Reserve:            %s [%s] = %s", formatGiB(c.ReserveKiB), c.ReserveSource, c.ReserveDerivation),
		fmt.Sprintf("  MemoryMax:          %s [%s] = %s", formatGiB(c.MemoryMaxKiB), c.MemoryMaxSource, c.MemoryMaxDerivation),
		fmt.Sprintf("  MemoryHigh:         %s [%s] = %s", formatGiB(c.MemoryHighKiB), c.MemoryHighSource, c.MemoryHighDerivation),
		fmt.Sprintf("  MemorySwapMax:      %s [%s] = %s", formatGiB(c.SwapMaxKiB), c.SwapMaxSource, c.SwapMaxDerivation),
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
	lines = append(lines,
		fmt.Sprintf("  vm.swappiness:      [%s] %s", c.SwappinessSource, c.SwappinessDerivation),
		fmt.Sprintf("  zram:               [%s] %s", c.ZramSource, c.ZramDerivation),
		fmt.Sprintf("  /tmp policy:        [%s] %s", c.TmpSource, c.TmpDerivation),
		fmt.Sprintf("  Disk free floor:    [%s] %s", c.DiskFloorSource, c.DiskFloorDerivation),
	)
	for _, a := range alerts {
		lines = append(lines, "  Disk space alert:   "+a.Message)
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
		fmt.Sprintf("MemorySwapMax=%dK", c.SwapMaxKiB),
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

// RenderSwappinessSysctl renders /etc/sysctl.d/60-agent-workstation-swap.conf.
func RenderSwappinessSysctl(swappiness int) []byte {
	lines := []string{
		managedFileHeader,
		fmt.Sprintf("vm.swappiness = %d", swappiness),
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// RenderZramGeneratorConf renders /etc/systemd/zram-generator.conf for a zram0
// device sized to zramPercent% of RAM with zstd compression.
func RenderZramGeneratorConf(zramPercent int) []byte {
	lines := []string{
		managedFileHeader,
		"[zram0]",
		fmt.Sprintf("zram-size = ram * %d / 100", zramPercent),
		"compression-algorithm = zstd",
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// RenderTmpCacheProfile renders /etc/profile.d/60-agent-workstation-tmp-cache.sh
// redirecting TMPDIR and XDG_CACHE_HOME off tmpfs for agentAccount only.
func RenderTmpCacheProfile(agentAccount, tmpDir, xdgCacheDir string) ([]byte, error) {
	if err := linux.ValidateUnixAccount(agentAccount); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	if err := validateTmpCacheDir(tmpDir); err != nil {
		return nil, fmt.Errorf("%w: TMPDIR path: %w", ErrUnsafeTarget, err)
	}
	if err := validateTmpCacheDir(xdgCacheDir); err != nil {
		return nil, fmt.Errorf("%w: XDG_CACHE_HOME path: %w", ErrUnsafeTarget, err)
	}
	lines := []string{
		managedFileHeader,
		"# Redirects agent scratch and XDG caches off a tmpfs /tmp mount.",
		fmt.Sprintf("if [ \"$(id -un 2>/dev/null)\" = '%s' ]; then", agentAccount),
		fmt.Sprintf("  mkdir -p '%s' '%s' 2>/dev/null || true", tmpDir, xdgCacheDir),
		fmt.Sprintf("  export TMPDIR='%s'", tmpDir),
		fmt.Sprintf("  export XDG_CACHE_HOME='%s'", xdgCacheDir),
		"fi",
	}
	return []byte(strings.Join(lines, "\n") + "\n"), nil
}

// RenderResourceFloorsConf renders /etc/agent-workstation-kit/resource-floors.conf
// recording the approved disk free-space floor for Verify and doctor.
func RenderResourceFloorsConf(c Ceiling) []byte {
	lines := []string{
		managedFileHeader,
	}
	if c.DiskFloorBytes > 0 {
		lines = append(lines, fmt.Sprintf("disk_free_floor_gib=%s", c.DiskFloorGiBText))
	} else {
		lines = append(lines, fmt.Sprintf("disk_free_floor_percent=%d", c.DiskFloorPercent))
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}
