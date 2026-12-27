package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

// MachineFacts are the facts about a machine that a measured result depends
// on. They never include the machine's name.
type MachineFacts struct {
	// System is the release, such as "macos-27.2" or "ubuntu-26.04".
	System      string `json:"system"`
	Arch        string `json:"arch"`
	Cores       int    `json:"cores"`
	MemoryBytes uint64 `json:"memory_bytes"`
}

// ReadMachineFacts reads the facts of this machine. It changes nothing.
func ReadMachineFacts(ctx context.Context) (MachineFacts, error) {
	facts := MachineFacts{Arch: runtime.GOARCH, Cores: runtime.NumCPU()}
	switch runtime.GOOS {
	case Darwin:
		release, err := macOSRelease(ctx)
		if err != nil {
			return MachineFacts{}, err
		}
		facts.System = macOSIDPrefix + release
		out, err := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "hw.memsize").Output()
		if err != nil {
			return MachineFacts{}, fmt.Errorf("read memory size: %w", err)
		}
		facts.MemoryBytes, err = strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
		if err != nil {
			return MachineFacts{}, fmt.Errorf("read memory size: %w", err)
		}
	case Linux:
		id, err := hostID(ctx)
		if err != nil {
			return MachineFacts{}, err
		}
		facts.System = id
		data, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return MachineFacts{}, fmt.Errorf("read memory size: %w", err)
		}
		facts.MemoryBytes, err = linuxMemoryBytes(string(data))
		if err != nil {
			return MachineFacts{}, err
		}
	default:
		return MachineFacts{}, fmt.Errorf("%w: %s", ErrUnsupported, runtime.GOOS)
	}
	return facts, nil
}

func linuxMemoryBytes(meminfo string) (uint64, error) {
	for line := range strings.Lines(meminfo) {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "MemTotal:" && fields[2] == "kB" {
			kib, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("read memory size: %w", err)
			}
			return kib << 10, nil
		}
	}
	return 0, errors.New("read memory size: no MemTotal line")
}
