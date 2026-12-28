package darwin

import (
	"context"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	sysctlPressureLevel = "kern.memorystatus_vm_pressure_level"
	sysctlMemorySize    = "hw.memsize"
	sysctlAllProcesses  = "kern.proc.all"

	bytesPerKiB = 1024
	// statZombie is SZOMB in <sys/proc.h>.
	statZombie = 5
)

// MemoryPressureLevel reads the system's memory-pressure level. The values
// are the DISPATCH_MEMORYPRESSURE_* constants of <dispatch/source.h>: 1 is
// normal, 2 is warn and 4 is critical. An agent sandbox can refuse the read.
func MemoryPressureLevel(ctx context.Context) (uint32, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("read memory pressure: %w", err)
	}
	level, err := unix.SysctlUint32(sysctlPressureLevel)
	if err != nil {
		return 0, fmt.Errorf("sysctl %s: %w", sysctlPressureLevel, err)
	}
	return level, nil
}

// TotalMemoryKiB reads the size of the machine's memory.
func TotalMemoryKiB() (uint64, error) {
	size, err := unix.SysctlUint64(sysctlMemorySize)
	if err != nil {
		return 0, fmt.Errorf("sysctl %s: %w", sysctlMemorySize, err)
	}
	return size / bytesPerKiB, nil
}

// Processes returns a snapshot of the process table with the identities that
// Signal accepts.
func (p ProcessInspector) Processes(ctx context.Context) ([]platform.ProcessEntry, error) {
	boot, err := p.BootID(ctx)
	if err != nil {
		return nil, err
	}
	procs, err := unix.SysctlKinfoProcSlice(sysctlAllProcesses)
	if err != nil {
		return nil, fmt.Errorf("sysctl %s: %w", sysctlAllProcesses, err)
	}
	entries := make([]platform.ProcessEntry, 0, len(procs))
	for i := range procs {
		entries = append(entries, platform.ProcessEntry{
			Identity: platform.ProcessIdentity{
				BootID:    boot,
				PID:       int(procs[i].Proc.P_pid),
				StartTime: startText(procs[i].Proc.P_starttime),
			},
			Parent: int(procs[i].Eproc.Ppid),
			Group:  int(procs[i].Eproc.Pgid),
			Exited: procs[i].Proc.P_stat == statZombie,
		})
	}
	return entries, nil
}
