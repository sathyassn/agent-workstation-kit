package darwin

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	// DefaultAgentWorkWrapperPath is the unit-owned macOS agent-work terminal
	// wrapper installed outside the staged /opt/agent-workstation-kit tree so
	// re-staging the kit never removes or disrupts Orca terminals.
	DefaultAgentWorkWrapperPath = "/usr/local/libexec/agent-workstation-kit/agent-work-shell"

	defaultTaskpolicyBin = "/usr/sbin/taskpolicy"
	defaultNiceBin       = "/usr/bin/nice"
	defaultTaskinfoBin   = "/usr/bin/taskinfo"
	defaultPSBin         = "/bin/ps"
	defaultSysctlBin     = "/usr/sbin/sysctl"
	defaultFootprintBin  = "/usr/bin/footprint"

	sysctlMemSize       = "hw.memsize"
	sysctlLogicalCPU    = "hw.logicalcpu"
	sysctlPressureLevel = "kern.memorystatus_vm_pressure_level"

	pressureCodeNormal   = 1
	pressureCodeWarn     = 2
	pressureCodeCritical = 4

	kibBytes  = int64(1024)
	unitBytes = "bytes"
)

// RenderAgentWorkWrapper renders the macOS agent-work terminal shell wrapper
// script that launches the account's login shell under taskpolicy(8) QoS and
// nice(1). When qos is QoSDefault, taskpolicy -c is omitted while nice is
// still applied if non-zero. If policy tools cannot be applied, the wrapper
// warns on stderr and falls back to the plain login shell so a terminal never
// closes immediately.
func RenderAgentWorkWrapper(qos QoSClass, nice int) ([]byte, error) {
	if !qos.Valid() {
		return nil, fmt.Errorf("%w: unsupported macOS QoS tier %q", ErrInvalidResourceConfig, qos)
	}
	if nice < minNiceValue || nice > maxNiceValue {
		return nil, fmt.Errorf("%w: nice must be in %d..%d", ErrInvalidResourceConfig, minNiceValue, maxNiceValue)
	}

	var b bytes.Buffer
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# Managed by wskit resource-limits (macOS).\n")
	if qos.IsTaskpolicyClamp() {
		b.WriteString("# Start the agent login shell at " + qos.String() + " QoS with nice " + strconv.Itoa(nice) + ".\n")
	} else {
		b.WriteString("# Start the agent login shell without QoS clamping (default) and nice " + strconv.Itoa(nice) + ".\n")
	}
	b.WriteString("# Set this path as the agent manager's terminal shell so new agent terminals\n")
	b.WriteString("# run inside the macOS priority policy.\n\n")
	b.WriteString("set -u\n\n")
	b.WriteString("installed_wrapper=" + DefaultAgentWorkWrapperPath + "\n")
	b.WriteString("shell=${SHELL:-/bin/zsh}\n")
	b.WriteString("self=${0#-}\n\n")
	b.WriteString("resolve_path() {\n")
	b.WriteString("  p=$1\n")
	b.WriteString("  case \"$p\" in\n")
	b.WriteString("    */*)\n")
	b.WriteString("      dir=$(dirname \"$p\")\n")
	b.WriteString("      base=$(basename \"$p\")\n")
	b.WriteString("      if [ -d \"$dir\" ]; then\n")
	b.WriteString("        resolved_dir=$(CDPATH='' cd -- \"$dir\" 2>/dev/null && pwd -P) || resolved_dir=$dir\n")
	b.WriteString("        printf '%s/%s\\n' \"$resolved_dir\" \"$base\"\n")
	b.WriteString("        return\n")
	b.WriteString("      fi\n")
	b.WriteString("      ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("  printf '%s\\n' \"$p\"\n")
	b.WriteString("}\n\n")
	b.WriteString("is_self_shell() {\n")
	b.WriteString("  cand=$1\n")
	b.WriteString("  [ -n \"$cand\" ] || return 0\n")
	b.WriteString("  [ \"$cand\" = \"$installed_wrapper\" ] && return 0\n")
	b.WriteString("  [ \"$cand\" = \"$self\" ] && return 0\n")
	b.WriteString("  cand_base=$(basename \"$cand\")\n")
	b.WriteString("  self_base=$(basename \"$self\")\n")
	b.WriteString("  [ \"$cand_base\" = \"agent-work-shell\" ] && return 0\n")
	b.WriteString("  [ \"$cand_base\" = \"$self_base\" ] && return 0\n")
	b.WriteString("  if [ -e \"$cand\" ] && [ -e \"$self\" ] && [ \"$cand\" -ef \"$self\" ] 2>/dev/null; then\n")
	b.WriteString("    return 0\n")
	b.WriteString("  fi\n")
	b.WriteString("  if [ -e \"$cand\" ] && [ -e \"$installed_wrapper\" ] && [ \"$cand\" -ef \"$installed_wrapper\" ] 2>/dev/null; then\n")
	b.WriteString("    return 0\n")
	b.WriteString("  fi\n")
	b.WriteString("  cand_real=$(resolve_path \"$cand\")\n")
	b.WriteString("  self_real=$(resolve_path \"$self\")\n")
	b.WriteString("  [ \"$cand_real\" = \"$installed_wrapper\" ] && return 0\n")
	b.WriteString("  [ \"$cand_real\" = \"$self_real\" ] && return 0\n")
	b.WriteString("  return 1\n")
	b.WriteString("}\n\n")
	b.WriteString("if [ ! -x \"$shell\" ] || is_self_shell \"$shell\"; then\n")
	b.WriteString("  shell=/bin/zsh\n")
	b.WriteString("fi\n")
	b.WriteString("if [ ! -x \"$shell\" ]; then\n")
	b.WriteString("  shell=/bin/sh\n")
	b.WriteString("fi\n\n")
	b.WriteString("if [ \"${AGENT_WORK_WRAPPED:-0}\" = \"1\" ]; then\n")
	b.WriteString("  exec \"$shell\" -l \"$@\"\n")
	b.WriteString("fi\n\n")

	switch {
	case !qos.IsTaskpolicyClamp() && nice == 0:
		b.WriteString("export AGENT_WORK_WRAPPED=1\n")
	case !qos.IsTaskpolicyClamp() && nice > 0:
		b.WriteString("nice_bin=" + defaultNiceBin + "\n")
		b.WriteString("if [ -x \"$nice_bin\" ]; then\n")
		b.WriteString("  if \"$nice_bin\" -n " + strconv.Itoa(nice) + " /usr/bin/true >/dev/null 2>&1; then\n")
		b.WriteString("    export AGENT_WORK_WRAPPED=1\n")
		b.WriteString("    exec \"$nice_bin\" -n " + strconv.Itoa(nice) + " \"$shell\" -l \"$@\"\n")
		b.WriteString("  fi\n")
		b.WriteString("  printf 'agent-work-shell: cannot apply nice " + strconv.Itoa(nice) + "; this shell runs outside the agent-work priority policy\\n' >&2\n")
		b.WriteString("else\n")
		b.WriteString("  printf 'agent-work-shell: nice unavailable; this shell runs outside the agent-work priority policy\\n' >&2\n")
		b.WriteString("fi\n")
	case nice == 0:
		b.WriteString("taskpolicy_bin=" + defaultTaskpolicyBin + "\n")
		b.WriteString("if [ -x \"$taskpolicy_bin\" ]; then\n")
		b.WriteString("  if \"$taskpolicy_bin\" -c " + qos.String() + " /usr/bin/true >/dev/null 2>&1; then\n")
		b.WriteString("    export AGENT_WORK_WRAPPED=1\n")
		b.WriteString("    exec \"$taskpolicy_bin\" -c " + qos.String() + " \"$shell\" -l \"$@\"\n")
		b.WriteString("  fi\n")
		b.WriteString("  printf 'agent-work-shell: cannot apply " + qos.String() + " QoS; this shell runs outside the agent-work priority policy\\n' >&2\n")
		b.WriteString("else\n")
		b.WriteString("  printf 'agent-work-shell: taskpolicy unavailable; this shell runs outside the agent-work priority policy\\n' >&2\n")
		b.WriteString("fi\n")
	default:
		b.WriteString("taskpolicy_bin=" + defaultTaskpolicyBin + "\n")
		b.WriteString("nice_bin=" + defaultNiceBin + "\n")
		b.WriteString("if [ -x \"$taskpolicy_bin\" ] && [ -x \"$nice_bin\" ]; then\n")
		b.WriteString("  if \"$taskpolicy_bin\" -c " + qos.String() + " \"$nice_bin\" -n " + strconv.Itoa(nice) + " /usr/bin/true >/dev/null 2>&1; then\n")
		b.WriteString("    export AGENT_WORK_WRAPPED=1\n")
		b.WriteString("    exec \"$taskpolicy_bin\" -c " + qos.String() + " \"$nice_bin\" -n " + strconv.Itoa(nice) + " \"$shell\" -l \"$@\"\n")
		b.WriteString("  fi\n")
		b.WriteString("  printf 'agent-work-shell: cannot apply " + qos.String() + " QoS and nice " + strconv.Itoa(nice) + "; this shell runs outside the agent-work priority policy\\n' >&2\n")
		b.WriteString("else\n")
		b.WriteString("  printf 'agent-work-shell: taskpolicy or nice unavailable; this shell runs outside the agent-work priority policy\\n' >&2\n")
		b.WriteString("fi\n")
	}
	b.WriteString("exec \"$shell\" -l \"$@\"\n")
	return b.Bytes(), nil
}

// ProcessPolicy describes the live macOS scheduling policy observed for a PID.
type ProcessPolicy struct {
	PID         int
	QoSClamp    QoSClass
	HasQoSClamp bool
	Nice        int
}

// MeetsCeiling reports whether the process satisfies the requested QoS clamp
// and minimum nice value.
func (p ProcessPolicy) MeetsCeiling(wantQoS QoSClass, minNice int) bool {
	if !wantQoS.Valid() {
		return false
	}
	if wantQoS != QoSDefault {
		if !p.HasQoSClamp || !p.QoSClamp.AtLeastAsConstrained(wantQoS) {
			return false
		}
	}
	return p.Nice >= minNice
}

// ProcessPolicyInspector inspects a macOS process's QoS clamp and nice value
// via taskinfo(1) and ps(1).
type ProcessPolicyInspector struct {
	Runner   platform.CommandRunner
	Taskinfo string
	PS       string
}

func (i *ProcessPolicyInspector) runner() platform.CommandRunner {
	if i != nil && i.Runner != nil {
		return i.Runner
	}
	return platform.OSCommandRunner{}
}

func (i *ProcessPolicyInspector) taskinfoBin() string {
	if i != nil && i.Taskinfo != "" {
		return i.Taskinfo
	}
	return defaultTaskinfoBin
}

func (i *ProcessPolicyInspector) psBin() string {
	if i != nil && i.PS != "" {
		return i.PS
	}
	return defaultPSBin
}

// InspectPID reads the effective QoS clamp and nice value for pid.
func (i *ProcessPolicyInspector) InspectPID(ctx context.Context, pid int) (ProcessPolicy, error) {
	if err := ctx.Err(); err != nil {
		return ProcessPolicy{}, fmt.Errorf("inspect pid %d: %w", pid, err)
	}
	if pid <= 0 {
		return ProcessPolicy{}, fmt.Errorf("%w: pid must be positive", ErrInvalidResourceConfig)
	}
	pidStr := strconv.Itoa(pid)

	tiRes, err := i.runner().Run(ctx, platform.ExecSpec{
		Argv: []string{i.taskinfoBin(), pidStr},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return ProcessPolicy{}, fmt.Errorf("run taskinfo for pid %d: %w", pid, err)
	}
	if tiRes.ExitCode != 0 {
		return ProcessPolicy{}, fmt.Errorf("%w: taskinfo %d exited %d: %s",
			platform.ErrProviderCommandFailed, pid, tiRes.ExitCode, strings.TrimSpace(tiRes.Stderr))
	}
	qos, hasClamp, recognised := parseTaskinfoQoSClamp(tiRes.Stdout)
	if !recognised {
		return ProcessPolicy{}, fmt.Errorf("%w: taskinfo %d produced unrecognised policy output", platform.ErrProviderCommandFailed, pid)
	}

	psRes, err := i.runner().Run(ctx, platform.ExecSpec{
		Argv: []string{i.psBin(), "-o", "ni=", "-p", pidStr},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return ProcessPolicy{}, fmt.Errorf("run ps for pid %d: %w", pid, err)
	}
	if psRes.ExitCode != 0 {
		return ProcessPolicy{}, fmt.Errorf("%w: ps for pid %d exited %d: %s",
			platform.ErrProviderCommandFailed, pid, psRes.ExitCode, strings.TrimSpace(psRes.Stderr))
	}
	niceVal, err := strconv.Atoi(strings.TrimSpace(psRes.Stdout))
	if err != nil {
		return ProcessPolicy{}, fmt.Errorf("%w: parse nice for pid %d: %w", platform.ErrProviderCommandFailed, pid, err)
	}

	return ProcessPolicy{
		PID:         pid,
		QoSClamp:    qos,
		HasQoSClamp: hasClamp,
		Nice:        niceVal,
	}, nil
}

// parseTaskinfoQoSClamp extracts the effective QoS clamp from `taskinfo <pid>`.
//
// Fixture-only assumption note (H1): this parser has been validated only against
// synthetic fixtures on Linux and awaits live macOS 26 `taskinfo` capture
// (tracked under pending live-Mac qualification in docs/03-macos-setup.md).
// It requires an explicit, unambiguous "Effective policy:" section (at any
// indentation level), accepts "qos clamp" or "qos_clamp" with ":" or "=", and
// recognises plain tier names, "tier <name>", "QOS_CLASS_*", and "THREAD_QOS_*"
// tokens with optional parenthetical suffixes (for example "THREAD_QOS_UTILITY (2)").
// Positive clamp results come solely from inside that Effective policy section;
// Requested policy, Live policy, unrelated sections, nested sub-headers,
// sectionless output, duplicate Effective policy sections, conflicting clamp
// lines, and unrecognised clamp tokens never establish an effective clamp.
func parseTaskinfoQoSClamp(out string) (QoSClass, bool, bool) {
	inEffective := false
	effectiveIndent := 0
	effectiveSections := 0
	sawEffectiveClampLine := false
	var effectiveQoS QoSClass
	effectiveHasClamp := false

	for rawLine := range strings.Lines(out) {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		indent := leadingIndentWidth(rawLine)

		if strings.HasSuffix(lower, ":") {
			header := strings.TrimSpace(strings.TrimSuffix(lower, ":"))
			if header == "effective policy" {
				effectiveSections++
				if effectiveSections > 1 {
					return "", false, false
				}
				inEffective = true
				effectiveIndent = indent
			} else {
				inEffective = false
			}
			continue
		}

		if inEffective && indent <= effectiveIndent {
			inEffective = false
		}
		if !inEffective {
			continue
		}

		val, ok := extractQoSClampValue(lower)
		if !ok {
			continue
		}
		q, clamped, validToken := parseQoSLabel(val)
		if !validToken {
			return "", false, false
		}
		if sawEffectiveClampLine && (q != effectiveQoS || clamped != effectiveHasClamp) {
			return "", false, false
		}
		sawEffectiveClampLine = true
		effectiveQoS = q
		effectiveHasClamp = clamped
	}

	if effectiveSections != 1 {
		return "", false, false
	}
	if sawEffectiveClampLine {
		return effectiveQoS, effectiveHasClamp, true
	}
	return "", false, true
}

func leadingIndentWidth(line string) int {
	width := 0
	for i := range len(line) {
		switch line[i] {
		case ' ':
			width++
		case '\t':
			width = (width/8 + 1) * 8
		default:
			return width
		}
	}
	return width
}

func extractQoSClampValue(lowerLine string) (string, bool) {
	var key, val string
	var ok bool
	switch {
	case strings.Contains(lowerLine, ":"):
		key, val, ok = strings.Cut(lowerLine, ":")
	case strings.Contains(lowerLine, "="):
		key, val, ok = strings.Cut(lowerLine, "=")
	default:
		return "", false
	}
	if !ok {
		return "", false
	}
	normKey := strings.ReplaceAll(strings.TrimSpace(key), "_", " ")
	if !strings.Contains(normKey, "qos clamp") {
		return "", false
	}
	return strings.TrimSpace(val), true
}

// parseQoSLabel parses a macOS taskinfo QoS clamp token and reports
// (qosClass, hasDownwardClamp, recognisedToken).
// Fixture-only assumption note (H1): token aliases cover known Apple XNU
// taskinfo / THREAD_QOS_* / QOS_CLASS_* spellings pending live macOS 26 capture.
func parseQoSLabel(raw string) (QoSClass, bool, bool) {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	if idx := strings.IndexByte(cleaned, '('); idx >= 0 {
		cleaned = strings.TrimSpace(cleaned[:idx])
	}
	cleaned = strings.Trim(cleaned, ",;")
	switch cleaned {
	case "maintenance", "tier maintenance", "qos_class_maintenance", "thread_qos_maintenance", "bg_maintenance":
		return QoSMaintenance, true, true
	case "background", "tier background", "qos_class_background", "thread_qos_background":
		return QoSBackground, true, true
	case "utility", "tier utility", "qos_class_utility", "thread_qos_utility":
		return QoSUtility, true, true
	case "default", "tier default", "qos_class_default", "thread_qos_default":
		return QoSDefault, false, true
	case "none", "unspecified", "thread_qos_unspecified", "0", "disabled", "off",
		"user-initiated", "user initiated", "qos_class_user_initiated", "thread_qos_user_initiated",
		"user-interactive", "user interactive", "qos_class_user_interactive", "thread_qos_user_interactive":
		return "", false, true
	default:
		return "", false, false
	}
}

// MemoryPressureReader reads kern.memorystatus_vm_pressure_level via sysctl(8).
type MemoryPressureReader struct {
	Runner platform.CommandRunner
	Sysctl string
}

func (r *MemoryPressureReader) runner() platform.CommandRunner {
	if r != nil && r.Runner != nil {
		return r.Runner
	}
	return platform.OSCommandRunner{}
}

func (r *MemoryPressureReader) sysctlBin() string {
	if r != nil && r.Sysctl != "" {
		return r.Sysctl
	}
	return defaultSysctlBin
}

// ReadLevel returns the live macOS memory-pressure level, or PressureUnknown
// when sysctl fails or returns an unrecognised value.
func (r *MemoryPressureReader) ReadLevel(ctx context.Context) PressureLevel {
	res, err := r.runner().Run(ctx, platform.ExecSpec{
		Argv: []string{r.sysctlBin(), "-n", sysctlPressureLevel},
		Env:  launchctlEnv(),
	})
	if err != nil || res.ExitCode != 0 {
		return PressureUnknown
	}
	code, err := strconv.Atoi(strings.TrimSpace(res.Stdout))
	if err != nil {
		return PressureUnknown
	}
	switch code {
	case pressureCodeNormal:
		return PressureNormal
	case pressureCodeWarn:
		return PressureWarn
	case pressureCodeCritical:
		return PressureCritical
	default:
		return PressureUnknown
	}
}

// PressureDecision summarises the macOS admission and stop decision for a
// given memory-pressure reading (EPC-010 AC-12).
type PressureDecision struct {
	Level           PressureLevel `json:"level"`
	AdmitHeavy      bool          `json:"admit_heavy"`
	AdmitLight      bool          `json:"admit_light"`
	StopNewestHeavy bool          `json:"stop_newest_heavy"`
	Degraded        bool          `json:"degraded"`
	Reason          string        `json:"reason"`
}

// EvaluatePressure applies the configured warn and critical policies to level.
// An unknown/unreadable pressure reading is treated conservatively as warn
// (heavy jobs wait, light jobs still run, nothing is stopped).
func EvaluatePressure(level PressureLevel, warnAction PressureWarnAction, criticalAction PressureCriticalAction) PressureDecision {
	switch level {
	case PressureNormal:
		return PressureDecision{
			Level:      PressureNormal,
			AdmitHeavy: true,
			AdmitLight: true,
			Reason:     "macOS memory pressure is normal; heavy and light jobs may start.",
		}
	case PressureWarn:
		admitHeavy := warnAction == PressureWarnNone
		reason := "macOS memory pressure is warn; deferring new heavy jobs while allowing light jobs."
		if admitHeavy {
			reason = "macOS memory pressure is warn, but warn action is set to none; heavy jobs remain admitted."
		}
		return PressureDecision{
			Level:      PressureWarn,
			AdmitHeavy: admitHeavy,
			AdmitLight: true,
			Reason:     reason,
		}
	case PressureCritical:
		stopNewest := criticalAction == PressureCriticalStopNewest
		reason := "macOS memory pressure is critical; pausing all new jobs and directing runner to stop the newest heavy job."
		if !stopNewest {
			reason = "macOS memory pressure is critical; pausing all new jobs (critical stop action is none)."
		}
		return PressureDecision{
			Level:           PressureCritical,
			AdmitHeavy:      false,
			AdmitLight:      false,
			StopNewestHeavy: stopNewest,
			Reason:          reason,
		}
	default:
		return PressureDecision{
			Level:      PressureUnknown,
			AdmitHeavy: false,
			AdmitLight: true,
			Degraded:   true,
			Reason:     "macOS pressure level unreadable, treated as warn; deferring heavy jobs, allowing light jobs, and stopping nothing.",
		}
	}
}

// HostHardware holds hardware facts read from a macOS host.
type HostHardware struct {
	TotalRAMBytes int64
	LogicalCPUs   int
}

// BaselineEstimate holds a point-in-time approximate macOS memory snapshot
// collected from `footprint` (root) or `ps` RSS (non-root) per EPC-010 AC-8/AC-9.
// Single snapshots are informational only and must not be treated as a
// multi-sample p95 baseline.
type BaselineEstimate struct {
	Bytes         int64
	Source        string
	Approximate   bool
	Informational bool
}

// HostHardwareReader reads RAM, logical CPUs, and approximate memory baseline
// facts on macOS using sysctl(8), footprint(1), and ps(1).
type HostHardwareReader struct {
	Runner    platform.CommandRunner
	Sysctl    string
	Footprint string
	PS        string
}

func (r *HostHardwareReader) runner() platform.CommandRunner {
	if r != nil && r.Runner != nil {
		return r.Runner
	}
	return platform.OSCommandRunner{}
}

func (r *HostHardwareReader) sysctlBin() string {
	if r != nil && r.Sysctl != "" {
		return r.Sysctl
	}
	return defaultSysctlBin
}

func (r *HostHardwareReader) footprintBin() string {
	if r != nil && r.Footprint != "" {
		return r.Footprint
	}
	return defaultFootprintBin
}

func (r *HostHardwareReader) psBin() string {
	if r != nil && r.PS != "" {
		return r.PS
	}
	return defaultPSBin
}

// ReadHardware reads hw.memsize and hw.logicalcpu via sysctl(8).
func (r *HostHardwareReader) ReadHardware(ctx context.Context) (HostHardware, error) {
	if err := ctx.Err(); err != nil {
		return HostHardware{}, fmt.Errorf("read macOS hardware: %w", err)
	}
	memRes, err := r.runner().Run(ctx, platform.ExecSpec{
		Argv: []string{r.sysctlBin(), "-n", sysctlMemSize},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return HostHardware{}, fmt.Errorf("sysctl %s: %w", sysctlMemSize, err)
	}
	if memRes.ExitCode != 0 {
		return HostHardware{}, fmt.Errorf("%w: sysctl %s exited %d", platform.ErrProviderCommandFailed, sysctlMemSize, memRes.ExitCode)
	}
	ramBytes, err := strconv.ParseInt(strings.TrimSpace(memRes.Stdout), 10, 64)
	if err != nil || ramBytes <= 0 {
		return HostHardware{}, fmt.Errorf("%w: invalid %s value", platform.ErrProviderCommandFailed, sysctlMemSize)
	}

	cpuRes, err := r.runner().Run(ctx, platform.ExecSpec{
		Argv: []string{r.sysctlBin(), "-n", sysctlLogicalCPU},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return HostHardware{}, fmt.Errorf("sysctl %s: %w", sysctlLogicalCPU, err)
	}
	if cpuRes.ExitCode != 0 {
		return HostHardware{}, fmt.Errorf("%w: sysctl %s exited %d", platform.ErrProviderCommandFailed, sysctlLogicalCPU, cpuRes.ExitCode)
	}
	cpus, err := strconv.Atoi(strings.TrimSpace(cpuRes.Stdout))
	if err != nil || cpus <= 0 {
		return HostHardware{}, fmt.Errorf("%w: invalid %s value", platform.ErrProviderCommandFailed, sysctlLogicalCPU)
	}
	return HostHardware{TotalRAMBytes: ramBytes, LogicalCPUs: cpus}, nil
}

// ReadBaselineEstimate collects an informational, approximate point-in-time
// memory snapshot using `footprint -a -f bytes` when asRoot is true, or
// `ps -axo user=,rss=` otherwise (EPC-010 AC-8, AC-9).
func (r *HostHardwareReader) ReadBaselineEstimate(ctx context.Context, asRoot bool) (BaselineEstimate, error) {
	return r.ReadBaselineEstimateExcluding(ctx, asRoot, "")
}

// ReadBaselineEstimateExcluding collects an informational, approximate
// point-in-time memory snapshot, excluding processes owned by excludeUser when
// non-empty in non-root `ps` RSS mode (EPC-010 AC-8, AC-9).
//
// Fixture-only assumption note (H1): the `footprint -a -f bytes` flag and
// parser have been verified only against synthetic fixtures on Linux and await
// live macOS 26 capture (tracked in docs/03-macos-setup.md).
func (r *HostHardwareReader) ReadBaselineEstimateExcluding(ctx context.Context, asRoot bool, excludeUser string) (BaselineEstimate, error) {
	if err := ctx.Err(); err != nil {
		return BaselineEstimate{}, fmt.Errorf("read macOS baseline: %w", err)
	}
	if asRoot {
		res, err := r.runner().Run(ctx, platform.ExecSpec{
			Argv: []string{r.footprintBin(), "-a", "-f", unitBytes},
			Env:  launchctlEnv(),
		})
		if err != nil {
			return BaselineEstimate{}, fmt.Errorf("run footprint: %w", err)
		}
		if res.ExitCode != 0 {
			return BaselineEstimate{}, fmt.Errorf("%w: footprint exited %d", platform.ErrProviderCommandFailed, res.ExitCode)
		}
		total, ok := parseFootprintTotalBytes(res.Stdout)
		if !ok {
			return BaselineEstimate{}, fmt.Errorf("%w: cannot parse footprint output", platform.ErrProviderCommandFailed)
		}
		return BaselineEstimate{
			Bytes:         total,
			Source:        "footprint snapshot (approximate, informational)",
			Approximate:   true,
			Informational: true,
		}, nil
	}

	res, err := r.runner().Run(ctx, platform.ExecSpec{
		Argv: []string{r.psBin(), "-axo", "user=,rss="},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return BaselineEstimate{}, fmt.Errorf("run ps rss: %w", err)
	}
	if res.ExitCode != 0 {
		return BaselineEstimate{}, fmt.Errorf("%w: ps rss exited %d", platform.ErrProviderCommandFailed, res.ExitCode)
	}
	trimmedExclude := strings.TrimSpace(excludeUser)
	totalKiB, found, err := parsePSUserRSSKiB(res.Stdout, trimmedExclude)
	if err != nil {
		return BaselineEstimate{}, err
	}
	if !found {
		return BaselineEstimate{}, fmt.Errorf("%w: ps rss output had no non-excluded processes", platform.ErrProviderCommandFailed)
	}
	source := "ps RSS snapshot (approximate, informational)"
	if trimmedExclude != "" {
		source = fmt.Sprintf("ps RSS snapshot excluding %s (approximate, informational)", trimmedExclude)
	}
	return BaselineEstimate{
		Bytes:         totalKiB * kibBytes,
		Source:        source,
		Approximate:   true,
		Informational: true,
	}, nil
}

func parsePSUserRSSKiB(out, excludeUser string) (int64, bool, error) {
	var totalKiB int64
	found := false
	for line := range strings.Lines(out) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) != 2 {
			return 0, false, fmt.Errorf("%w: invalid ps user/rss line %q", platform.ErrProviderCommandFailed, trimmed)
		}
		user := fields[0]
		v, parseErr := strconv.ParseInt(fields[1], 10, 64)
		if parseErr != nil || v < 0 {
			return 0, false, fmt.Errorf("%w: invalid ps rss line %q", platform.ErrProviderCommandFailed, trimmed)
		}
		if excludeUser != "" && user == excludeUser {
			continue
		}
		totalKiB += v
		found = true
	}
	return totalKiB, found, nil
}

// parseFootprintTotalBytes parses total physical memory footprint in bytes from
// macOS `footprint -a [-f bytes]` output.
//
// Fixture-only assumption note (H1): verified against synthetic fixtures on
// Linux pending live macOS 26 `footprint` output capture. It prefers the final
// explicit grand-total / phys_footprint summary line (ignoring metadata lines
// such as "Total processes:" and per-process table "TOTAL" rows), and falls
// back to summing per-process "Footprint: <size>" headers when no summary line
// is present.
func parseFootprintTotalBytes(out string) (int64, bool) {
	var lastSummary int64
	hasSummary := false
	var summedProcs int64
	hasProc := false

	for rawLine := range strings.Lines(out) {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)

		if v, ok := parseFootprintSummaryLine(trimmed, lower); ok {
			lastSummary = v
			hasSummary = true
			continue
		}
		if v, ok := parseFootprintProcessHeader(trimmed, lower); ok {
			summedProcs += v
			hasProc = true
		}
	}

	if hasSummary {
		return lastSummary, true
	}
	if hasProc {
		return summedProcs, true
	}
	return 0, false
}

func parseFootprintSummaryLine(line, lower string) (int64, bool) {
	if strings.Contains(lower, "processes") || strings.Contains(lower, "regions") {
		return 0, false
	}
	var valPart string
	switch {
	case strings.Contains(lower, "phys_footprint:"):
		_, valPart, _ = strings.Cut(line, ":")
	case strings.Contains(lower, "grand total") && strings.Contains(lower, ":"):
		_, valPart, _ = strings.Cut(line, ":")
	case strings.HasPrefix(lower, "total footprint") && strings.Contains(lower, ":"):
		_, valPart, _ = strings.Cut(line, ":")
	case strings.HasPrefix(lower, "total phys_footprint") && strings.Contains(lower, ":"):
		_, valPart, _ = strings.Cut(line, ":")
	default:
		return 0, false
	}
	return parseMemorySizeBytes(valPart)
}

func parseFootprintProcessHeader(line, lower string) (int64, bool) {
	idx := strings.Index(lower, "footprint:")
	if idx < 0 {
		return 0, false
	}
	// Avoid re-matching summary lines handled above.
	prefix := strings.TrimSpace(lower[:idx])
	if strings.HasSuffix(prefix, "total") || strings.HasSuffix(prefix, "phys_") {
		return 0, false
	}
	valPart := line[idx+len("footprint:"):]
	return parseMemorySizeBytes(valPart)
}

// parseMemorySizeBytes parses a leading byte size token (with optional unit
// suffix such as B, KB/KiB, MB/MiB, GB/GiB, TB/TiB) from raw, ignoring any
// trailing parenthetical annotation such as "(16384 bytes per page)".
func parseMemorySizeBytes(raw string) (int64, bool) {
	cleaned := strings.TrimSpace(raw)
	if idx := strings.IndexByte(cleaned, '('); idx >= 0 {
		cleaned = strings.TrimSpace(cleaned[:idx])
	}
	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		return 0, false
	}
	numToken := strings.Trim(fields[0], ",:;")
	unitToken := ""
	if len(fields) >= 2 {
		unitToken = strings.Trim(fields[1], ",:;")
	}

	// Split inline suffix such as "6144MB" or "6.0GB".
	splitIdx := len(numToken)
	for i := len(numToken) - 1; i >= 0; i-- {
		c := numToken[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			splitIdx = i
			continue
		}
		break
	}
	if splitIdx < len(numToken) {
		unitToken = numToken[splitIdx:]
		numToken = numToken[:splitIdx]
	}

	val, err := strconv.ParseFloat(numToken, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, false
	}
	mult, ok := memoryUnitMultiplier(unitToken)
	if !ok {
		return 0, false
	}
	bytesVal := math.Round(val * mult)
	if bytesVal <= 0 || bytesVal > float64(math.MaxInt64) {
		return 0, false
	}
	return int64(bytesVal), true
}

func memoryUnitMultiplier(unit string) (float64, bool) {
	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "", "b", "byte", unitBytes:
		return 1, true
	case "k", "kb", "kib":
		return 1024, true
	case "m", "mb", "mib":
		return 1024 * 1024, true
	case "g", "gb", "gib":
		return 1024 * 1024 * 1024, true
	case "t", "tb", "tib":
		return 1024 * 1024 * 1024 * 1024, true
	default:
		return 0, false
	}
}
