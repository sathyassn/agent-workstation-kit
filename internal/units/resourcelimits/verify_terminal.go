package resourcelimits

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	defaultLinuxCgroupPath = "/proc/self/cgroup"
	linuxAgentWorkSlice    = "/agent-work.slice/"
	linuxAgentWorkSliceEnd = "/agent-work.slice"

	defaultDarwinWantQoS = darwin.QoSUtility
	defaultDarwinMinNice = 5
)

// VerifyTerminalOptions configures the agent-manager terminal-shell check on
// Linux (cgroup membership) or macOS (taskpolicy QoS clamp and nice value).
type VerifyTerminalOptions struct {
	OS         string
	CgroupPath string
	PID        int
	WantQoS    darwin.QoSClass
	// MinNice is the minimum nice value required on macOS; nil uses default 5,
	// whereas a pointer to 0 disables the minimum nice requirement.
	MinNice  *int
	Runner   platform.CommandRunner
	Taskinfo string
	PS       string
}

// VerifyTerminalResult reports whether the inspected terminal runs inside the
// expected resource ceiling on the target OS.
type VerifyTerminalResult struct {
	OS     string `json:"os"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// VerifyTerminal checks that a new agent terminal runs inside agent-work.slice
// on Linux or at the configured taskpolicy QoS and nice level on macOS (TSK-032 AC-3).
// On macOS, taskinfo output parsing is currently verified against synthetic
// fixtures pending live macOS 26 output capture.
func VerifyTerminal(ctx context.Context, opts VerifyTerminalOptions) (VerifyTerminalResult, error) {
	if err := ctx.Err(); err != nil {
		return VerifyTerminalResult{}, fmt.Errorf("verify terminal: %w", err)
	}
	normOS, err := normaliseOS(opts.OS)
	if err != nil {
		return VerifyTerminalResult{}, err
	}
	if normOS == osNameLinux {
		return verifyLinuxTerminal(opts.CgroupPath)
	}
	return verifyDarwinTerminal(ctx, opts)
}

func verifyLinuxTerminal(cgroupPath string) (VerifyTerminalResult, error) {
	path := strings.TrimSpace(cgroupPath)
	if path == "" {
		path = defaultLinuxCgroupPath
	}
	data, err := os.ReadFile(path) //nolint:gosec // operator or test supplies cgroup path, defaulting to /proc/self/cgroup
	if err != nil {
		return VerifyTerminalResult{}, fmt.Errorf("read cgroup file %s: %w", path, err)
	}
	return evaluateLinuxCgroup(string(data)), nil
}

func evaluateLinuxCgroup(content string) VerifyTerminalResult {
	var paths []string
	for line := range strings.Lines(content) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		parts := strings.SplitN(trimmed, ":", 3)
		if len(parts) != 3 {
			continue
		}
		cgPath := parts[2]
		paths = append(paths, cgPath)
		if strings.Contains(cgPath, linuxAgentWorkSlice) || strings.HasSuffix(cgPath, linuxAgentWorkSliceEnd) {
			return VerifyTerminalResult{
				OS:     osNameLinux,
				OK:     true,
				Detail: fmt.Sprintf("terminal runs inside agent-work.slice (%s)", cgPath),
			}
		}
	}
	observed := "<empty>"
	if len(paths) > 0 {
		observed = strings.Join(paths, ", ")
	}
	return VerifyTerminalResult{
		OS:     osNameLinux,
		OK:     false,
		Detail: fmt.Sprintf("terminal runs outside agent-work.slice (cgroup: %s); set Orca terminal shell to %s and open a new terminal", observed, LinuxWrapperPath),
	}
}

func verifyDarwinTerminal(ctx context.Context, opts VerifyTerminalOptions) (VerifyTerminalResult, error) {
	pid := opts.PID
	if pid == 0 {
		pid = os.Getpid()
	}
	wantQoS := opts.WantQoS
	if wantQoS == "" {
		wantQoS = defaultDarwinWantQoS
	}
	if !wantQoS.Valid() {
		return VerifyTerminalResult{}, fmt.Errorf("%w: invalid macOS QoS %q", ErrInvalidInput, wantQoS)
	}
	minNice := defaultDarwinMinNice
	if opts.MinNice != nil {
		minNice = *opts.MinNice
	}
	if minNice < 0 || minNice > 20 {
		return VerifyTerminalResult{}, fmt.Errorf("%w: min-nice %d out of range 0..20", ErrInvalidInput, minNice)
	}

	inspector := &darwin.ProcessPolicyInspector{
		Runner:   opts.Runner,
		Taskinfo: opts.Taskinfo,
		PS:       opts.PS,
	}
	pol, err := inspector.InspectPID(ctx, pid)
	if err != nil {
		return VerifyTerminalResult{}, fmt.Errorf("inspect macOS terminal policy: %w", err)
	}

	qosLabel := qosLabelNone
	if pol.HasQoSClamp {
		qosLabel = pol.QoSClamp.String()
	}
	if pol.MeetsCeiling(wantQoS, minNice) {
		return VerifyTerminalResult{
			OS:     osNameDarwin,
			OK:     true,
			Detail: fmt.Sprintf("terminal PID %d runs within macOS policy (QoS clamp: %s, nice: %d; required >= %s, nice >= %d)", pol.PID, qosLabel, pol.Nice, wantQoS, minNice),
		}, nil
	}
	return VerifyTerminalResult{
		OS:     osNameDarwin,
		OK:     false,
		Detail: fmt.Sprintf("terminal PID %d runs outside macOS policy (QoS clamp: %s, nice: %d; required >= %s, nice >= %d); set Orca terminal shell to %s and open a new terminal", pol.PID, qosLabel, pol.Nice, wantQoS, minNice, MacOSWrapperPath),
	}, nil
}
