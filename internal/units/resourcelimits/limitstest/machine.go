// Package limitstest is a made-up Ubuntu machine for tests of the part
// resource-limits. Its systemd reads the files of the part as the real one does:
// only a reload brings them into effect, and the manager of the account needs
// its own.
package limitstest

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

const (
	// Account is the account of the agents.
	Account = "agent-01"
	// Home is its home folder.
	Home = "/srv/agents/agent-01"

	program     = "#!/bin/sh\n"
	inactive    = 3
	userService = "user@1001.service"
	oomdService = "systemd-oomd.service"
	flagNow     = "--now"
	mountsPath  = "/proc/mounts"
	diskMounts  = "/dev/nvme0n1p2 / ext4 rw 0 0\n"
	noLimit     = "infinity"
	oomPressure = "ManagedOOMMemoryPressure"
	weight      = "CPUWeight"
	memoryHigh  = "MemoryHigh"
	memoryMax   = "MemoryMax"
	swapMax     = "MemorySwapMax"
	cpuQuota    = "CPUQuotaPerSecUSec"
	tasks       = "TasksMax"
)

// Machine has 64 GiB of memory, 16 processor cores, 8 GiB of swap on the disk, a
// desktop, and /tmp in the memory. The account of the agents has a session.
type Machine struct {
	Root string

	mu                    sync.Mutex
	noSession, noOOMD     bool
	oomdEnabled, oomdRuns bool
	freePercent           int
	work, parent          map[string]string
}

// New writes the machine below root.
func New(root string) (*Machine, error) {
	m := &Machine{Root: root, freePercent: 50, work: map[string]string{}, parent: map[string]string{}}
	var cores strings.Builder
	for i := range 16 {
		_, _ = fmt.Fprintf(&cores, "processor\t: %d\n", i) //nolint:forbidigo // writes into a string
	}
	for path, text := range map[string]string{
		"/run/systemd/system/.keep":         "",
		"/sys/fs/cgroup/cgroup.controllers": "cpuset cpu io memory pids\n",
		"/etc/passwd":                       "root:x:0:0:root:/root:/bin/bash\n" + Account + ":x:1001:1001::" + Home + ":/bin/zsh\n",
		"/proc/meminfo":                     fmt.Sprintf("MemTotal:       %d kB\n", 64*resourcelimits.KiBPerGiB),
		"/proc/cpuinfo":                     cores.String(),
		"/proc/swaps":                       "Filename Type Size Used Priority\n/swap.img file 8388608 0 -2\n",
		"/proc/sys/vm/swappiness":           "60\n",
		mountsPath:                          diskMounts + "tmpfs /tmp tmpfs rw 0 0\n",
		"/usr/lib/systemd/system/tmp.mount": "[Mount]\nWhat=tmpfs\nWhere=/tmp\n",
		"/usr/lib/systemd/systemd-oomd":     program,
		"/usr/lib/systemd/system-generators/zram-generator":                          program,
		"/usr/lib/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf": "[Service]\nManagedOOMMemoryPressure=kill\n",
		"/usr/lib/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf":         "[Slice]\nManagedOOMSwap=kill\n",
	} {
		if err := m.Write(path, text); err != nil {
			return nil, err
		}
	}
	// The commands of the part are left out when their program is gone.
	return m, m.Write("/usr/bin/systemctl", program)
}

// Write writes a file of the machine.
func (m *Machine) Write(path, text string) error {
	name := filepath.Join(m.Root, path)
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil { //nolint:gosec // a made-up machine
		return fmt.Errorf("made-up machine: %w", err)
	}
	if err := os.WriteFile(name, []byte(text), 0o755); err != nil { //nolint:gosec // some of them are programs
		return fmt.Errorf("made-up machine: %w", err)
	}
	return nil
}

// StartProgram starts a program of the account in the group cgroup.
func (m *Machine) StartProgram(pid int, name, cgroup string) error {
	dir := "/proc/" + strconv.Itoa(pid)
	for file, text := range map[string]string{
		"status":  "Name:\t" + name + "\nUid:\t1001\t1001\t1001\t1001\n",
		"comm":    name + "\n",
		"cmdline": "/usr/local/bin/" + name + "\x00",
		"cgroup":  "0::" + cgroup + "\n",
	} {
		if err := m.Write(filepath.Join(dir, file), text); err != nil {
			return err
		}
	}
	return nil
}

// Restart starts the machine again: a masked tmp.mount leaves /tmp on the disk.
func (m *Machine) Restart() error {
	m.sync(true)
	if target, err := os.Readlink(filepath.Join(m.Root, linux.TmpMountMaskPath)); err == nil && target == "/dev/null" {
		return m.Write(mountsPath, diskMounts)
	}
	return m.Write(mountsPath, diskMounts+"tmpfs /tmp tmpfs rw 0 0\n")
}

// SignOut ends the session of the account.
func (m *Machine) SignOut() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.noSession = true
	m.work, m.parent = map[string]string{}, map[string]string{}
}

// FillDisk leaves percent of every disk free.
func (m *Machine) FillDisk(percent int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.freePercent = percent
}

// WithoutOOMD removes the service that ends work when the memory runs out.
func (m *Machine) WithoutOOMD() error {
	m.mu.Lock()
	m.noOOMD = true
	m.mu.Unlock()
	if err := os.Remove(filepath.Join(m.Root, "/usr/lib/systemd/systemd-oomd")); err != nil {
		return fmt.Errorf("made-up machine: %w", err)
	}
	return nil
}

// Settings are the settings of the machine that are no files, and the limits in
// effect.
func (m *Machine) Settings() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fmt.Sprintf("oomd enabled=%t active=%t work=%v parent=%v", m.oomdEnabled, m.oomdRuns, m.work, m.parent)
}

// Options connect the part to this machine.
func (m *Machine) Options() (resourcelimits.Options, error) {
	fail := func(err error) (resourcelimits.Options, error) {
		return resourcelimits.Options{}, fmt.Errorf("made-up machine: %w", err)
	}
	host, err := linux.NewResourceAdapter(m.Root, m, linux.DefaultResourceBinaries())
	if err != nil {
		return fail(err)
	}
	host.SetStatfsFunc(m.disk)
	sysctl, err := linux.NewSysctlProvider(m.Root)
	if err != nil {
		return fail(err)
	}
	masks, err := linux.NewUnitMaskProvider(m.Root)
	if err != nil {
		return fail(err)
	}
	return resourcelimits.Options{
		Host: host, OOMD: linux.NewOomdServiceProvider(m, ""), Sysctl: sysctl, UnitMasks: masks,
		System: platform.HostReader{Root: m.Root, Runner: m, CheckTool: func(string) error { return nil }},
	}, nil
}

func (m *Machine) disk(path string) (linux.DiskUsage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	const total = 500 * resourcelimits.BytesPerGiB
	return linux.DiskUsage{
		Path: path, TotalBytes: total, AvailBytes: total / 100 * uint64(m.freePercent), //nolint:gosec // a percentage
		FreePercent: float64(m.freePercent), FSID: "disk",
	}, nil
}

// Answer runs a command of the engine.
func (m *Machine) Answer(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
	res, err := m.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.Dir})
	if spec.Output != nil {
		_, _ = io.WriteString(spec.Output, res.Stdout)
	}
	return contract.CommandResult{ExitCode: res.ExitCode}, err
}

// Run is systemctl.
func (m *Machine) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	args := spec.Argv[1:]
	say := func(text string) (platform.ExecResult, error) { return platform.ExecResult{Stdout: text + "\n"}, nil }
	yes := func(ok bool) (platform.ExecResult, error) {
		if !ok {
			return platform.ExecResult{ExitCode: inactive}, nil
		}
		return platform.ExecResult{}, nil
	}
	last := args[len(args)-1]
	switch {
	case args[0] == "--version":
		return say("systemd 259 (259-1ubuntu1)")
	case args[0] == "daemon-reload":
		return yes(true)
	case slices.Equal(args, []string{"reload", "user@*.service"}):
		m.sync(false)
		return yes(true)
	case args[0] == "--user" && slices.Contains(args, "show"):
		return m.show(slices.Contains(args, linux.AgentParentSliceName))
	case args[0] == "show":
		return say("cpu cpuset io memory pids")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := slices.Contains(args, flagNow)
	switch args[0] {
	case "is-active":
		return yes(map[string]bool{
			userService: !m.noSession, oomdService: m.oomdRuns, "graphical.target": true, "display-manager.service": true,
		}[last])
	case "is-enabled":
		if m.oomdEnabled {
			return say("enabled")
		}
		return platform.ExecResult{ExitCode: 1, Stdout: "disabled\n"}, nil
	}
	if last != oomdService || m.noOOMD {
		return platform.ExecResult{ExitCode: 1, Stderr: "no such unit"}, nil
	}
	switch args[0] {
	case "enable":
		m.oomdEnabled, m.oomdRuns = true, m.oomdRuns || now
	case "disable":
		m.oomdEnabled, m.oomdRuns = false, m.oomdRuns && !now
	case "start":
		m.oomdRuns = true
	case "stop":
		m.oomdRuns = false
	}
	return platform.ExecResult{}, nil
}

func (m *Machine) show(parent bool) (platform.ExecResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.noSession {
		return platform.ExecResult{ExitCode: 1, Stderr: "no session"}, nil
	}
	props := map[string]string{
		memoryHigh: noLimit, memoryMax: noLimit, swapMax: noLimit,
		tasks: noLimit, cpuQuota: noLimit, oomPressure: "auto",
	}
	source := m.work
	if parent {
		props, source = map[string]string{weight: "100"}, m.parent
	}
	for key, value := range source {
		props[key] = value
	}
	var out strings.Builder
	for key, value := range props {
		out.WriteString(key + "=" + value + "\n")
	}
	return platform.ExecResult{Stdout: out.String()}, nil
}

// sync brings the files into effect in the session of the account.
func (m *Machine) sync(signIn bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if signIn {
		m.noSession = false
	}
	if m.noSession {
		return
	}
	m.work, m.parent = m.limits(linux.AgentWorkSlicePath), m.limits(linux.AgentParentSliceDropInPath)
}

func (m *Machine) limits(path string) map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile(filepath.Join(m.Root, path)) //nolint:gosec // below the made-up machine
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case memoryHigh, memoryMax, swapMax:
			kib, _ := strconv.ParseUint(strings.TrimSuffix(value, "K"), 10, 64)
			out[key] = strconv.FormatUint(kib*1024, 10)
		case "CPUQuota":
			percent, _ := strconv.Atoi(strings.TrimSuffix(value, "%"))
			out[cpuQuota] = strconv.Itoa(percent/100) + "s"
		case tasks, weight, oomPressure, oomPressure + "Limit":
			out[key] = value
		}
	}
	return out
}
