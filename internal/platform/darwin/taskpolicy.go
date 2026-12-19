package darwin

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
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

	kibBytes = int64(1024)
)

// RenderAgentWorkWrapper renders the macOS agent-work terminal shell wrapper
// script that launches the account's login shell under taskpolicy(8) QoS and
// nice(1). If taskpolicy cannot be applied, it warns on stderr and falls back
// to the plain login shell so a terminal never closes immediately.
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
	b.WriteString("# Start the agent login shell at " + qos.String() + " QoS with nice " + strconv.Itoa(nice) + ".\n")
	b.WriteString("# Set this path as the agent manager's terminal shell so new agent terminals\n")
	b.WriteString("# run inside the macOS priority policy.\n\n")
	b.WriteString("set -u\n\n")
	b.WriteString("shell=${SHELL:-/bin/zsh}\n")
	b.WriteString("self=$0\n")
	b.WriteString("if [ ! -x \"$shell\" ] || [ \"$shell\" = \"$self\" ]; then\n")
	b.WriteString("  shell=/bin/zsh\n")
	b.WriteString("fi\n\n")
	b.WriteString("if [ \"${AGENT_WORK_WRAPPED:-0}\" = \"1\" ]; then\n")
	b.WriteString("  exec \"$shell\" -l \"$@\"\n")
	b.WriteString("fi\n\n")
	b.WriteString("taskpolicy_bin=" + defaultTaskpolicyBin + "\n")
	if nice == 0 {
		b.WriteString("if [ -x \"$taskpolicy_bin\" ]; then\n")
		b.WriteString("  if \"$taskpolicy_bin\" -c " + qos.String() + " /usr/bin/true >/dev/null 2>&1; then\n")
		b.WriteString("    export AGENT_WORK_WRAPPED=1\n")
		b.WriteString("    exec \"$taskpolicy_bin\" -c " + qos.String() + " \"$shell\" -l \"$@\"\n")
		b.WriteString("  fi\n")
		b.WriteString("  printf 'agent-work-shell: cannot apply " + qos.String() + " QoS; this shell runs outside the agent-work priority policy\\n' >&2\n")
		b.WriteString("else\n")
		b.WriteString("  printf 'agent-work-shell: taskpolicy unavailable; this shell runs outside the agent-work priority policy\\n' >&2\n")
		b.WriteString("fi\n")
	} else {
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
	qos, hasClamp := parseTaskinfoQoSClamp(tiRes.Stdout)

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
// It prefers the "effective policy:" section when present and ignores "none".
func parseTaskinfoQoSClamp(out string) (QoSClass, bool) {
	inEffective := false
	var fallback QoSClass
	hasFallback := false

	for line := range strings.Lines(out) {
		lower := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(lower, "effective policy") {
			inEffective = true
			continue
		}
		if strings.HasPrefix(lower, "requested policy") || strings.HasPrefix(lower, "live policy") {
			inEffective = false
			continue
		}
		if !strings.Contains(lower, "qos clamp") {
			continue
		}
		_, val, ok := strings.Cut(lower, ":")
		if !ok {
			continue
		}
		q, valid := parseQoSLabel(strings.TrimSpace(val))
		if !valid {
			continue
		}
		if inEffective {
			return q, true
		}
		if !hasFallback {
			fallback = q
			hasFallback = true
		}
	}
	return fallback, hasFallback
}

func parseQoSLabel(raw string) (QoSClass, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "background", "tier background", "qos_class_background":
		return QoSBackground, true
	case "utility", "tier utility", "qos_class_utility":
		return QoSUtility, true
	case "default", "tier default", "qos_class_default":
		return QoSDefault, true
	case "user-initiated", "user initiated", "qos_class_user_initiated":
		return QoSUserInitiated, true
	default:
		return "", false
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

// BaselineEstimate holds an approximate macOS non-agent memory baseline
// collected from `footprint` (root) or `ps` RSS (non-root) per EPC-010 AC-9.
type BaselineEstimate struct {
	Bytes       int64
	Source      string
	Approximate bool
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

// ReadBaselineEstimate collects an approximate memory baseline using
// `footprint -a` when asRoot is true, or `ps -axo rss=` otherwise (EPC-010 AC-9).
func (r *HostHardwareReader) ReadBaselineEstimate(ctx context.Context, asRoot bool) (BaselineEstimate, error) {
	if err := ctx.Err(); err != nil {
		return BaselineEstimate{}, fmt.Errorf("read macOS baseline: %w", err)
	}
	if asRoot {
		res, err := r.runner().Run(ctx, platform.ExecSpec{
			Argv: []string{r.footprintBin(), "-a", "--bytes"},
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
			Bytes:       total,
			Source:      "footprint (approximate)",
			Approximate: true,
		}, nil
	}

	res, err := r.runner().Run(ctx, platform.ExecSpec{
		Argv: []string{r.psBin(), "-axo", "rss="},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return BaselineEstimate{}, fmt.Errorf("run ps rss: %w", err)
	}
	if res.ExitCode != 0 {
		return BaselineEstimate{}, fmt.Errorf("%w: ps rss exited %d", platform.ErrProviderCommandFailed, res.ExitCode)
	}
	var totalKiB int64
	found := false
	for line := range strings.Lines(res.Stdout) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		v, parseErr := strconv.ParseInt(trimmed, 10, 64)
		if parseErr != nil || v < 0 {
			return BaselineEstimate{}, fmt.Errorf("%w: invalid ps rss line %q", platform.ErrProviderCommandFailed, trimmed)
		}
		totalKiB += v
		found = true
	}
	if !found {
		return BaselineEstimate{}, fmt.Errorf("%w: ps rss output was empty", platform.ErrProviderCommandFailed)
	}
	return BaselineEstimate{
		Bytes:       totalKiB * kibBytes,
		Source:      "ps RSS (approximate)",
		Approximate: true,
	}, nil
}

func parseFootprintTotalBytes(out string) (int64, bool) {
	for line := range strings.Lines(out) {
		lower := strings.ToLower(strings.TrimSpace(line))
		if !strings.HasPrefix(lower, "total") && !strings.Contains(lower, "phys_footprint:") {
			continue
		}
		for _, tok := range strings.Fields(line) {
			clean := strings.Trim(tok, ",:;")
			if v, err := strconv.ParseInt(clean, 10, 64); err == nil && v > 0 {
				return v, true
			}
		}
	}
	return 0, false
}
