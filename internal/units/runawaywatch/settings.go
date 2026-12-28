package runawaywatch

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Configuration keys this unit reads.
const (
	ConfigRole            contract.ConfigKey = "runaway_watch.role"
	ConfigProgramMemory   contract.ConfigKey = "runaway_watch.program_memory_gib"
	ConfigFreeMemoryFloor contract.ConfigKey = "runaway_watch.free_memory_floor_gib"
	ConfigFreeDiskFloor   contract.ConfigKey = "runaway_watch.free_disk_floor_gib"
)

// Role says what the Mac is used for. It selects the default memory limit.
type Role string

// Roles of a watched Mac.
const (
	RoleWorker  Role = "worker"
	RoleDesktop Role = "desktop"
)

// Default limits in GiB. They are the defaults of the watch program itself,
// except that the free-memory floor is lower on a Mac with little memory.
const (
	defaultWorkerMemory  = 6
	defaultDesktopMemory = 4
	defaultFreeDiskFloor = 25
	// The free-memory floor is this part of the installed memory, up to the
	// maximum.
	freeMemoryPart         = 8
	maxDefaultMemoryFloor  = 4
	freeMemoryDefaultRule  = "The default is one eighth of the Mac's memory, at most 4 GiB."
	freeMemoryUnknownText  = " The memory of this Mac could not be read, so 4 GiB is used."
	freeMemoryKnownPattern = " This Mac has %s GiB of memory."

	maxMemoryGiB = 1024
	maxDiskGiB   = 1 << 20
	bytesPerGiB  = 1 << 30
	// largeFloorShare is the share of the installed memory from which the
	// free-memory floor gets a warning in the preview.
	largeFloorShare = 0.2
)

// Limits are the requested limits. A nil value selects the default.
type Limits struct {
	Role            Role
	ProgramMemory   *float64
	FreeMemoryFloor *float64
	FreeDiskFloor   *float64
}

// Setting is one limit as the preview shows it.
type Setting struct {
	Key     contract.ConfigKey `json:"key"`
	Value   string             `json:"value"`
	Default bool               `json:"default"`
	Reason  string             `json:"reason"`
}

type limits struct {
	role                                Role
	programMemory, freeMemory, freeDisk float64
	settings                            []Setting
}

const reasonExplicit = "Set in your configuration file."

// freeMemoryDefault returns the default free-memory floor for a Mac with
// installed GiB of memory, and why. Zero means that the size is not known.
func freeMemoryDefault(installed float64) (floor float64, reason string) {
	if installed <= 0 {
		return maxDefaultMemoryFloor, freeMemoryDefaultRule + freeMemoryUnknownText
	}
	floor = min(twoDecimals(installed/freeMemoryPart), maxDefaultMemoryFloor)
	return floor, freeMemoryDefaultRule + fmt.Sprintf(freeMemoryKnownPattern, number(twoDecimals(installed)))
}

func twoDecimals(v float64) float64 { return math.Round(v*100) / 100 }

// resolve checks the limits and fills in the defaults. installed is the Mac's
// memory in GiB, or 0 if it is not known.
func (l Limits) resolve(installed float64) (limits, error) {
	out := limits{role: l.Role}
	roleReason := reasonExplicit
	switch l.Role {
	case "":
		out.role = RoleWorker
		roleReason = "The watch is meant for a Mac that runs agents. Use desktop for a Mac where a person also works."
	case RoleWorker, RoleDesktop:
	default:
		return limits{}, fmt.Errorf("%w: %s must be %s or %s", ErrConfig, ConfigRole, RoleWorker, RoleDesktop)
	}
	out.settings = append(out.settings, Setting{Key: ConfigRole, Value: string(out.role), Default: l.Role == "", Reason: roleReason})

	memory, memoryReason := float64(defaultWorkerMemory),
		"One build or test program rarely needs more, and a larger one leaves too little for the other agents."
	if out.role == RoleDesktop {
		memory, memoryReason = defaultDesktopMemory, "A person works on this Mac too, so one program may use less."
	}
	freeMemory, freeMemoryReason := freeMemoryDefault(installed)
	for _, v := range []struct {
		key      contract.ConfigKey
		asked    *float64
		fallback float64
		max      float64
		zero     bool // whether 0 is allowed and switches the limit off
		reason   string
		target   *float64
	}{
		{
			ConfigProgramMemory, l.ProgramMemory, memory, maxMemoryGiB, false,
			"A program that uses more memory than this, twice in a row, is stopped. " + memoryReason, &out.programMemory,
		},
		{
			ConfigFreeMemoryFloor, l.FreeMemoryFloor, freeMemory, maxMemoryGiB, true,
			"With less free memory than this, the largest watched program of 1 GiB or more is stopped, one every 30 seconds at most, " +
				"so that the Mac stays usable. " + freeMemoryReason + " 0 turns this off; the Mac's own critical memory alarm still counts.",
			&out.freeMemory,
		},
		{
			ConfigFreeDiskFloor, l.FreeDiskFloor, defaultFreeDiskFloor, maxDiskGiB, false,
			"With less free disk space than this, the watch writes a warning, at most once an hour. It stops nothing for this reason and never deletes anything.",
			&out.freeDisk,
		},
	} {
		value, reason := v.fallback, v.reason
		if v.asked != nil {
			value = *v.asked
			if math.IsNaN(value) || value < 0 || value > v.max || (value == 0 && !v.zero) {
				return limits{}, fmt.Errorf("%w: %s must be a number of GiB above 0 and at most %s", ErrConfig, v.key, number(v.max))
			}
			reason = reasonExplicit + " " + reason
		}
		*v.target = value
		out.settings = append(out.settings, Setting{Key: v.key, Value: number(value), Default: v.asked == nil, Reason: reason})
	}
	return out, nil
}

func number(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// fixedRules are the limits of the watch program that have no setting.
func fixedRules() []string {
	return []string{
		"The Mac moves more than 1 GiB of memory to disk within 30 seconds, or more than 8 GiB in total while memory is short: " +
			"the fastest-growing watched program of 1 GiB or more is stopped, one every 30 seconds at most. Heavy swapping makes the whole Mac unusable.",
		"When the whole Mac is short of memory, a heavy job started with `wskit resource-limits run` is left alone for the first 60 seconds, " +
			"because that command stops the newest heavy job itself. If the shortage lasts longer, or that command does not run any more, the watch stops the job like any other program.",
		"One program uses more than 380 percent of a processor core for 20 minutes: it is stopped. A build is over sooner; a loop that never ends is not.",
		"One program group has more than 256 programs: its first program is stopped. A program that keeps starting copies of itself blocks the account.",
		"One program writes more than 10 GiB in a minute, or more than 500 MiB a second for 15 seconds: it is stopped. So is the busiest writer " +
			"when less than 40 GiB is free and more than 5 GiB vanishes in a minute. Such a program fills the disk within minutes.",
	}
}

var quoted = regexp.MustCompile(`"([^"]+)"`)

// programList reads one list of program names from the watch program itself,
// so the preview cannot name other programs than the ones it acts on.
func programList(script []byte, name string) ([]string, error) {
	_, rest, ok := strings.Cut(string(script), "\n"+name+": tuple[str, ...] = (\n")
	body, _, closed := strings.Cut(rest, "\n)")
	if !ok || !closed {
		return nil, fmt.Errorf("%w: the watch program has no list %s", ErrProgram, name)
	}
	var out []string
	for _, m := range quoted.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: list %s in the watch program is empty", ErrProgram, name)
	}
	return out, nil
}

// watchedPrograms returns the programs the watch may stop and the ones it
// never stops.
func watchedPrograms(script []byte) (stops, spares []string, err error) {
	for _, name := range []string{"ELIGIBLE_WORKER_PATTERNS", "DARWIN_ELIGIBLE_WORKER_PATTERNS", "ELIGIBLE_SHELL_PATTERNS"} {
		list, err := programList(script, name)
		if err != nil {
			return nil, nil, err
		}
		stops = append(stops, list...)
	}
	if spares, err = programList(script, "DARWIN_PROTECTED_PATTERNS"); err != nil {
		return nil, nil, err
	}
	return stops, spares, nil
}

// Settings returns the limits with their values and reasons.
func (u *Unit) Settings() []Setting { return append([]Setting(nil), u.limits.settings...) }

// LimitsText renders the limits, and the programs the watch stops and spares.
func (u *Unit) LimitsText() string {
	var b strings.Builder
	b.WriteString("Limits:\n")
	for _, s := range u.limits.settings {
		origin := "default"
		if !s.Default {
			origin = "yours"
		}
		b.WriteString("  " + string(s.Key) + " = " + s.Value + " (" + origin + "). " + s.Reason + "\n")
	}
	b.WriteString("Rules without a setting:\n")
	for _, rule := range fixedRules() {
		b.WriteString("  " + rule + "\n")
	}
	b.WriteString("Stopped means: the program is asked to end, and ended by force after 3 seconds. The programs in its group end with it, " +
		"unless one of them must be left alone.\n")
	b.WriteString("Can be stopped, only in this account (* stands for any ending):\n  " + strings.Join(u.stops, ", ") + "\n")
	b.WriteString("Always left alone:\n")
	b.WriteString("  every program of another account\n")
	b.WriteString("  every program that is not in the list above\n")
	b.WriteString("  everything inside the Orca app\n")
	b.WriteString("  " + strings.Join(u.spares, ", ") + "\n")
	return b.String()
}
