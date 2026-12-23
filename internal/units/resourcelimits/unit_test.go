package resourcelimits_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

// fakeSystemd simulates systemctl for Linux resource-limits tests.
// When autoSyncRoot is set, daemon-reload reads the installed slice files from
// autoSyncRoot and updates the simulated live systemd effective properties,
// mirroring real systemd behaviour.
type fakeSystemd struct {
	mu            sync.Mutex
	autoSyncRoot  string
	desktopUnit   string
	oomdEnabled   bool
	oomdActive    bool
	userMgrActive bool
	sliceProps    map[string]string
	parentProps   map[string]string
	reloads       int
	reloadCmds    [][]string
}

func (f *fakeSystemd) reloadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reloads
}

func (f *fakeSystemd) lastReloadCmds(n int) [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n > len(f.reloadCmds) {
		n = len(f.reloadCmds)
	}
	out := make([][]string, n)
	for i := range n {
		out[i] = append([]string(nil), f.reloadCmds[len(f.reloadCmds)-n+i]...)
	}
	return out
}

func newFakeSystemd(root string, desktop, oomdEnabled, oomdActive bool) *fakeSystemd {
	du := ""
	if desktop {
		du = "graphical.target"
	}
	return &fakeSystemd{
		autoSyncRoot:  root,
		desktopUnit:   du,
		oomdEnabled:   oomdEnabled,
		oomdActive:    oomdActive,
		userMgrActive: true,
		sliceProps:    map[string]string{},
		parentProps:   map[string]string{},
	}
}

func (f *fakeSystemd) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	args := spec.Argv[1:]
	if len(args) == 0 {
		return platform.ExecResult{ExitCode: 2}, nil
	}
	if args[0] == "--version" {
		return platform.ExecResult{Stdout: "systemd 255 (255.4-1ubuntu8)\n"}, nil
	}
	if args[0] == "daemon-reload" {
		f.reloads++
		f.reloadCmds = append(f.reloadCmds, append([]string(nil), args...))
		f.syncEffectiveFromRootLocked()
		return platform.ExecResult{}, nil
	}
	if args[0] == "--user" {
		for _, a := range args {
			if a == "daemon-reload" {
				f.reloads++
				f.reloadCmds = append(f.reloadCmds, append([]string(nil), args...))
				f.syncEffectiveFromRootLocked()
				return platform.ExecResult{}, nil
			}
		}
		if len(args) >= 4 && args[2] == "show" {
			props := f.sliceProps
			if args[3] == linux.AgentParentSliceName {
				props = f.parentProps
			}
			var b strings.Builder
			for k, v := range props {
				b.WriteString(k + "=" + v + "\n")
			}
			return platform.ExecResult{Stdout: b.String()}, nil
		}
		return platform.ExecResult{ExitCode: 1}, nil
	}
	switch args[0] {
	case "show":
		return platform.ExecResult{Stdout: "cpu cpuset io memory pids\n"}, nil
	case "is-active":
		unit := args[len(args)-1]
		switch {
		case unit == "systemd-oomd.service":
			if f.oomdActive {
				return platform.ExecResult{Stdout: "active\n"}, nil
			}
			return platform.ExecResult{ExitCode: 3, Stdout: "inactive\n"}, nil
		case strings.HasPrefix(unit, "user@"):
			if f.userMgrActive {
				return platform.ExecResult{Stdout: "active\n"}, nil
			}
			return platform.ExecResult{ExitCode: 3, Stdout: "inactive\n"}, nil
		case f.desktopUnit != "" && unit == f.desktopUnit:
			return platform.ExecResult{Stdout: "active\n"}, nil
		default:
			return platform.ExecResult{ExitCode: 3, Stdout: "inactive\n"}, nil
		}
	case "is-enabled":
		if f.oomdEnabled {
			return platform.ExecResult{Stdout: "enabled\n"}, nil
		}
		return platform.ExecResult{ExitCode: 1, Stdout: "disabled\n"}, nil
	case "enable":
		f.oomdEnabled = true
		for _, a := range args[1:] {
			if a == "--now" {
				f.oomdActive = true
			}
		}
		return platform.ExecResult{}, nil
	case "disable":
		f.oomdEnabled = false
		for _, a := range args[1:] {
			if a == "--now" {
				f.oomdActive = false
			}
		}
		return platform.ExecResult{}, nil
	case "start":
		f.oomdActive = true
		return platform.ExecResult{}, nil
	case "stop":
		f.oomdActive = false
		return platform.ExecResult{}, nil
	}
	return platform.ExecResult{ExitCode: 1}, nil
}

func (f *fakeSystemd) syncEffectiveFromRootLocked() {
	if f.autoSyncRoot == "" {
		return
	}
	f.sliceProps = map[string]string{}
	f.parentProps = map[string]string{}

	if raw, err := os.ReadFile(filepath.Join(f.autoSyncRoot, linux.AgentWorkSlicePath)); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok {
				continue
			}
			switch k {
			case "MemoryHigh", "MemoryMax", "MemorySwapMax":
				if kibStr, hasK := strings.CutSuffix(v, "K"); hasK {
					if kib, err := strconv.ParseUint(kibStr, 10, 64); err == nil {
						f.sliceProps[k] = strconv.FormatUint(kib*1024, 10)
					}
				}
			case "TasksMax", "ManagedOOMMemoryPressure", "ManagedOOMMemoryPressureLimit":
				f.sliceProps[k] = v
			case "CPUQuota":
				if pctStr, hasPct := strings.CutSuffix(v, "%"); hasPct {
					if pct, err := strconv.ParseUint(pctStr, 10, 64); err == nil {
						f.sliceProps["CPUQuotaPerSecUSec"] = formatFakeTimespan(pct * 10_000)
					}
				}
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(f.autoSyncRoot, linux.AgentParentSliceDropInPath)); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if ok && k == "CPUWeight" {
				f.parentProps[k] = v
			}
		}
	}
}

func formatFakeTimespan(usec uint64) string {
	secs := usec / 1_000_000
	mins := secs / 60
	remSecs := secs % 60
	switch {
	case mins > 0 && remSecs > 0:
		return fmt.Sprintf("%dmin %ds", mins, remSecs)
	case mins > 0:
		return fmt.Sprintf("%dmin", mins)
	default:
		return fmt.Sprintf("%ds", secs)
	}
}

func setupLinuxFixture(t *testing.T, ramGiB uint64, cores int, desktop, withOOMD, oomdInitiallyEnabled bool) (
	root string,
	adapter *linux.ResourceAdapter,
	oomdProv *linux.OomdServiceProvider,
	sysd *fakeSystemd,
) {
	t.Helper()
	root = t.TempDir()
	mustMkdir(t, filepath.Join(root, "run", "systemd", "system"))
	mustMkdir(t, filepath.Join(root, "sys", "fs", "cgroup"))
	mustMkdir(t, filepath.Join(root, "proc"))
	mustMkdir(t, filepath.Join(root, "etc", "systemd", "user"))
	mustMkdir(t, filepath.Join(root, "etc", "systemd", "system"))
	mustMkdir(t, filepath.Join(root, "srv", "agents", "agent-01"))

	mustWrite(t, filepath.Join(root, "etc", "passwd"),
		"root:x:0:0:root:/root:/bin/bash\nagent-01:x:1001:1001:Agent:/srv/agents/agent-01:/bin/zsh\n", 0o644)
	mustWrite(t, filepath.Join(root, "sys", "fs", "cgroup", "cgroup.controllers"),
		"cpuset cpu io memory pids\n", 0o644)
	mustWrite(t, filepath.Join(root, "proc", "meminfo"),
		fmt.Sprintf("MemTotal:       %d kB\n", ramGiB*resourcelimits.KiBPerGiB), 0o644)

	cpuLines := make([]string, 0, cores)
	for i := range cores {
		cpuLines = append(cpuLines, fmt.Sprintf("processor\t: %d\n", i))
	}
	mustWrite(t, filepath.Join(root, "proc", "cpuinfo"), strings.Join(cpuLines, "\n")+"\n", 0o644)

	if withOOMD {
		mustWrite(t, filepath.Join(root, "usr", "lib", "systemd", "systemd-oomd"), "#!/bin/sh\n", 0o755)
		mustWrite(t, filepath.Join(root, "usr", "lib", "systemd", "system", "user@.service.d", "10-oomd-user-service-defaults.conf"),
			"[Service]\nManagedOOMMemoryPressure=kill\n", 0o644)
		mustWrite(t, filepath.Join(root, "usr", "lib", "systemd", "system", "-.slice.d", "10-oomd-root-slice-defaults.conf"),
			"[Slice]\nManagedOOMSwap=kill\n", 0o644)
	}

	sysd = newFakeSystemd(root, desktop, oomdInitiallyEnabled, oomdInitiallyEnabled)
	var err error
	adapter, err = linux.NewResourceAdapter(root, sysd, linux.DefaultResourceBinaries())
	if err != nil {
		t.Fatalf("NewResourceAdapter: %v", err)
	}
	adapter.SetStatfsFunc(healthyDiskUsage)
	oomdProv = linux.NewOomdServiceProvider(sysd, "")
	return root, adapter, oomdProv, sysd
}

func healthyDiskUsage(logicalPath string) (linux.DiskUsage, error) {
	const total uint64 = 500 * resourcelimits.BytesPerGiB
	const avail uint64 = 250 * resourcelimits.BytesPerGiB
	return linux.DiskUsage{
		Path:        logicalPath,
		TotalBytes:  total,
		AvailBytes:  avail,
		FreePercent: 50.0,
		FSID:        "fs-root",
	}, nil
}

type recordingSink struct {
	mu     sync.Mutex
	events []contract.Event
}

func (s *recordingSink) Deliver(e contract.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *recordingSink) snapshot() []contract.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]contract.Event(nil), s.events...)
}

func newTestEngine(t *testing.T, root string, oomdProv contract.StateProvider, sysd *fakeSystemd) (*engine.Engine, string) {
	t.Helper()
	var provs []contract.StateProvider
	if oomdProv != nil {
		provs = append(provs, oomdProv)
	}
	eng, journalDir, _ := newTestEngineWithOptions(t, root, contract.ScopeUser, sysd, provs...)
	return eng, journalDir
}

func newTestEngineWithOptions(
	t *testing.T,
	root string,
	scope contract.Scope,
	sysd *fakeSystemd,
	provs ...contract.StateProvider,
) (*engine.Engine, string, *recordingSink) {
	t.Helper()
	base := t.TempDir()
	journalDir := filepath.Join(base, "journal")
	lockFile := filepath.Join(base, "host.lock")
	if err := os.MkdirAll(journalDir, 0o700); err != nil {
		t.Fatalf("mkdir journal: %v", err)
	}
	table := platformtest.NewProcessTable("test-boot")
	cont := platformtest.NewContainment(table)
	if sysd != nil {
		cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
			res, err := sysd.Run(ctx, platform.ExecSpec{
				Argv: spec.Argv,
				Env:  spec.Env,
				Dir:  spec.Dir,
			})
			if spec.Output != nil && res.Stdout != "" {
				_, _ = spec.Output.Write([]byte(res.Stdout))
			}
			if spec.Stderr != nil && res.Stderr != "" {
				_, _ = spec.Stderr.Write([]byte(res.Stderr))
			}
			return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
		})
	}
	providers := map[contract.StateProviderName]contract.StateProvider{}
	for _, p := range provs {
		if p != nil {
			providers[p.Name()] = p
		}
	}
	sink := &recordingSink{}
	eng, err := engine.New(engine.Options{
		JournalDir:      journalDir,
		HostLock:        lockFile,
		Root:            root,
		Scope:           scope,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, base),
		Containment:     cont,
		Inspector:       table.Inspector(table.Spawn()),
		Providers:       providers,
		Sink:            sink,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	return eng, journalDir, sink
}

func readLastReceipt(t *testing.T, journalDir string) contract.Receipt {
	t.Helper()
	// #nosec G304 -- journalDir belongs to the test's t.TempDir().
	rawRec, err := os.ReadFile(filepath.Join(journalDir, "record.json"))
	if err != nil {
		t.Fatalf("read record.json: %v", err)
	}
	var rec engine.Record
	if err := json.Unmarshal(rawRec, &rec); err != nil {
		t.Fatalf("unmarshal record.json: %v", err)
	}
	// #nosec G304 -- receipt path is inside the test journal.
	rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", string(rec.RunID)+".json"))
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var r contract.Receipt
	if err := json.Unmarshal(rawReceipt, &r); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	return r
}

type revertStep struct {
	*resourcelimits.Unit
	receipt contract.Receipt
}

func (s revertStep) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return s.Revert(ctx, tx, s.receipt)
}

func (s revertStep) Verify(ctx context.Context, _ contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeVerified}, ctx.Err()
}

func runRevertInEngine(t *testing.T, eng *engine.Engine, u *resourcelimits.Unit, r contract.Receipt) {
	t.Helper()
	// The revert runs as an apply over state the test may have changed on
	// purpose, so it re-applies through any drift the engine reports.
	if err := eng.ApplyWithDrift(t.Context(), revertStep{Unit: u, receipt: r}, contract.Plan{Unit: u.ID()}, engine.DriftReapply); err != nil {
		t.Fatalf("engine revert apply: %v", err)
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
}

func mustWrite(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// AC-1: Reserve formula at 16, 60, 128 and 512 GiB (desktop and headless) plus CPU reserve/quota.
func TestReserveFormulaAt16_60_128_512GiB(t *testing.T) {
	const gib = resourcelimits.KiBPerGiB
	cases := []struct {
		name            string
		ramGiB          uint64
		cores           int
		role            linux.HostRole
		wantReserveKiB  uint64
		wantMaxKiB      uint64
		wantHighKiB     uint64
		wantReservedCPU int
		wantQuotaPct    int
		wantTasksMax    int
	}{
		{
			name:            "16 GiB desktop 4 cores",
			ramGiB:          16,
			cores:           4,
			role:            linux.RoleDesktop,
			wantReserveKiB:  8*gib + (16*gib)*2/100,
			wantMaxKiB:      16*gib - (8*gib + (16*gib)*2/100),
			wantHighKiB:     (16*gib - (8*gib + (16*gib)*2/100)) - ((16*gib - (8*gib + (16*gib)*2/100)) * 10 / 100),
			wantReservedCPU: 2,
			wantQuotaPct:    200,
			wantTasksMax:    4096,
		},
		{
			name:            "16 GiB headless 2 cores (lowered reserve keeps 1 core)",
			ramGiB:          16,
			cores:           2,
			role:            linux.RoleHeadless,
			wantReserveKiB:  2*gib + (16*gib)*2/100,
			wantMaxKiB:      16*gib - (2*gib + (16*gib)*2/100),
			wantHighKiB:     (16*gib - (2*gib + (16*gib)*2/100)) - ((16*gib - (2*gib + (16*gib)*2/100)) * 10 / 100),
			wantReservedCPU: 1,
			wantQuotaPct:    100,
			wantTasksMax:    4096,
		},
		{
			name:            "60 GiB desktop 16 cores",
			ramGiB:          60,
			cores:           16,
			role:            linux.RoleDesktop,
			wantReserveKiB:  8*gib + (60*gib)*2/100,
			wantMaxKiB:      60*gib - (8*gib + (60*gib)*2/100),
			wantHighKiB:     (60*gib - (8*gib + (60*gib)*2/100)) - ((60*gib - (8*gib + (60*gib)*2/100)) * 10 / 100),
			wantReservedCPU: 2,
			wantQuotaPct:    1400,
			wantTasksMax:    7680,
		},
		{
			name:            "60 GiB headless 1 core (never below 100%)",
			ramGiB:          60,
			cores:           1,
			role:            linux.RoleHeadless,
			wantReserveKiB:  2*gib + (60*gib)*2/100,
			wantMaxKiB:      60*gib - (2*gib + (60*gib)*2/100),
			wantHighKiB:     (60*gib - (2*gib + (60*gib)*2/100)) - ((60*gib - (2*gib + (60*gib)*2/100)) * 10 / 100),
			wantReservedCPU: 0,
			wantQuotaPct:    100,
			wantTasksMax:    7680,
		},
		{
			name:            "128 GiB desktop 48 cores (8 GiB high margin cap, 3 reserved cores)",
			ramGiB:          128,
			cores:           48,
			role:            linux.RoleDesktop,
			wantReserveKiB:  8*gib + (128*gib)*2/100,
			wantMaxKiB:      128*gib - (8*gib + (128*gib)*2/100),
			wantHighKiB:     128*gib - (8*gib + (128*gib)*2/100) - 8*gib,
			wantReservedCPU: 3,
			wantQuotaPct:    4500,
			wantTasksMax:    16384,
		},
		{
			name:            "128 GiB headless 64 cores (8 GiB high margin cap, 4 reserved cores)",
			ramGiB:          128,
			cores:           64,
			role:            linux.RoleHeadless,
			wantReserveKiB:  2*gib + (128*gib)*2/100,
			wantMaxKiB:      128*gib - (2*gib + (128*gib)*2/100),
			wantHighKiB:     128*gib - (2*gib + (128*gib)*2/100) - 8*gib,
			wantReservedCPU: 4,
			wantQuotaPct:    6000,
			wantTasksMax:    16384,
		},
		{
			name:            "512 GiB desktop 128 cores (8 GiB high margin cap, 4 core max reserve)",
			ramGiB:          512,
			cores:           128,
			role:            linux.RoleDesktop,
			wantReserveKiB:  8*gib + (512*gib)*2/100,
			wantMaxKiB:      512*gib - (8*gib + (512*gib)*2/100),
			wantHighKiB:     512*gib - (8*gib + (512*gib)*2/100) - 8*gib,
			wantReservedCPU: 4,
			wantQuotaPct:    12400,
			wantTasksMax:    16384,
		},
		{
			name:            "512 GiB headless 128 cores",
			ramGiB:          512,
			cores:           128,
			role:            linux.RoleHeadless,
			wantReserveKiB:  2*gib + (512*gib)*2/100,
			wantMaxKiB:      512*gib - (2*gib + (512*gib)*2/100),
			wantHighKiB:     512*gib - (2*gib + (512*gib)*2/100) - 8*gib,
			wantReservedCPU: 4,
			wantQuotaPct:    12400,
			wantTasksMax:    16384,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := resourcelimits.ParseConfig(nil, "agent-01")
			if err != nil {
				t.Fatalf("ParseConfig: %v", err)
			}
			got, err := resourcelimits.ComputeCeiling(resourcelimits.HostSpec{
				MemTotalKiB:   tc.ramGiB * gib,
				CPUCores:      tc.cores,
				Role:          tc.role,
				RoleReason:    "test",
				OOMDAvailable: true,
			}, cfg)
			if err != nil {
				t.Fatalf("ComputeCeiling: %v", err)
			}
			if got.ReserveKiB != tc.wantReserveKiB {
				t.Errorf("ReserveKiB = %d, want %d", got.ReserveKiB, tc.wantReserveKiB)
			}
			if got.MemoryMaxKiB != tc.wantMaxKiB {
				t.Errorf("MemoryMaxKiB = %d, want %d", got.MemoryMaxKiB, tc.wantMaxKiB)
			}
			if got.MemoryHighKiB != tc.wantHighKiB {
				t.Errorf("MemoryHighKiB = %d, want %d", got.MemoryHighKiB, tc.wantHighKiB)
			}
			if got.ReservedCores != tc.wantReservedCPU {
				t.Errorf("ReservedCores = %d, want %d", got.ReservedCores, tc.wantReservedCPU)
			}
			if got.CPUQuotaPercent != tc.wantQuotaPct {
				t.Errorf("CPUQuotaPercent = %d, want %d", got.CPUQuotaPercent, tc.wantQuotaPct)
			}
			if got.CPUWeight != resourcelimits.DefaultCPUWeight {
				t.Errorf("CPUWeight = %d, want %d", got.CPUWeight, resourcelimits.DefaultCPUWeight)
			}
			if got.TasksMax != tc.wantTasksMax {
				t.Errorf("TasksMax = %d, want %d", got.TasksMax, tc.wantTasksMax)
			}
			if len(got.NonDefaults) != 0 {
				t.Errorf("NonDefaults = %v, want empty", got.NonDefaults)
			}
			if got.ReserveSource != resourcelimits.SourceFormula || got.MemoryMaxSource != resourcelimits.SourceFormula ||
				got.MemoryHighSource != resourcelimits.SourceFormula || got.CPUQuotaSource != resourcelimits.SourceFormula {
				t.Errorf("expected formula sources, got reserve=%s max=%s high=%s quota=%s",
					got.ReserveSource, got.MemoryMaxSource, got.MemoryHighSource, got.CPUQuotaSource)
			}
		})
	}
}

// AC-1: Explicit overrides beat the formula and plan labels them.
func TestExplicitOverridesLabelledInPlan(t *testing.T) {
	_, adapter, oomdProv, _ := setupLinuxFixture(t, 60, 16, true, true, false)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	plan, err := unit.Plan(t.Context(), contract.Inputs{
		Config: map[contract.ConfigKey]string{
			resourcelimits.KeyMemoryMaxGiB:        "42",
			resourcelimits.KeyMemoryHighGiB:       "36.5",
			resourcelimits.KeyReserveCores:        "4",
			resourcelimits.KeyCPUWeight:           "25",
			resourcelimits.KeyOOMDPressurePercent: "70",
		},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan with overrides: %v", err)
	}

	details, ok := unit.PlanDetails(plan.ID)
	if !ok {
		t.Fatalf("PlanDetails(%s) missing", plan.ID)
	}
	c := details.Ceiling
	if c.MemoryMaxKiB != 42*resourcelimits.KiBPerGiB || c.MemoryMaxSource != resourcelimits.SourceOverride {
		t.Fatalf("unexpected MemoryMax override: %d (%s)", c.MemoryMaxKiB, c.MemoryMaxSource)
	}
	if c.MemoryHighKiB != 36*resourcelimits.KiBPerGiB+resourcelimits.KiBPerGiB/2 || c.MemoryHighSource != resourcelimits.SourceOverride {
		t.Fatalf("unexpected MemoryHigh override: %d (%s)", c.MemoryHighKiB, c.MemoryHighSource)
	}
	if c.CPUQuotaPercent != 1200 || c.CPUQuotaSource != resourcelimits.SourceOverride {
		t.Fatalf("unexpected CPUQuota override: %d (%s)", c.CPUQuotaPercent, c.CPUQuotaSource)
	}
	if c.CPUWeight != 25 || c.CPUWeightSource != resourcelimits.SourceOverride {
		t.Fatalf("unexpected CPUWeight override: %d (%s)", c.CPUWeight, c.CPUWeightSource)
	}
	if c.OOMDPressurePercent != 70 || c.OOMDPressureSource != resourcelimits.SourceOverride {
		t.Fatalf("unexpected OOMDPressurePercent override: %d (%s)", c.OOMDPressurePercent, c.OOMDPressureSource)
	}

	// Plan.NonDefaults must record every explicit override key.
	wantKeys := []contract.ConfigKey{
		resourcelimits.KeyCPUWeight,
		resourcelimits.KeyMemoryHighGiB,
		resourcelimits.KeyMemoryMaxGiB,
		resourcelimits.KeyOOMDPressurePercent,
		resourcelimits.KeyReserveCores,
	}
	if len(plan.NonDefaults) != len(wantKeys) {
		t.Fatalf("Plan.NonDefaults = %v, want %v", plan.NonDefaults, wantKeys)
	}
	for i, k := range wantKeys {
		if plan.NonDefaults[i] != k {
			t.Errorf("NonDefaults[%d] = %q, want %q", i, plan.NonDefaults[i], k)
		}
	}

	// Formatted plan summary must explicitly label overrides.
	for _, needle := range []string{
		"[override]",
		string(resourcelimits.KeyMemoryMaxGiB),
		string(resourcelimits.KeyMemoryHighGiB),
		string(resourcelimits.KeyReserveCores),
		string(resourcelimits.KeyCPUWeight),
		string(resourcelimits.KeyOOMDPressurePercent),
	} {
		if !strings.Contains(details.Summary, needle) {
			t.Errorf("plan summary missing %q:\n%s", needle, details.Summary)
		}
	}
}

func TestConfigValidationAndReserveGuardrails(t *testing.T) {
	spec := resourcelimits.HostSpec{
		MemTotalKiB:   60 * resourcelimits.KiBPerGiB,
		CPUCores:      8,
		Role:          linux.RoleDesktop,
		OOMDAvailable: true,
	}

	// Explicit memory_max leaving less than reserve is refused without allow_small_reserve.
	cfgSmall, err := resourcelimits.ParseConfig(map[contract.ConfigKey]string{
		resourcelimits.KeyMemoryMaxPercent: "92",
	}, "agent-01")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if _, err := resourcelimits.ComputeCeiling(spec, cfgSmall); !errors.Is(err, resourcelimits.ErrSmallReserve) {
		t.Fatalf("expected ErrSmallReserve, got %v", err)
	}

	// Accepted and labelled when allow_small_reserve=true.
	cfgAllowed, err := resourcelimits.ParseConfig(map[contract.ConfigKey]string{
		resourcelimits.KeyMemoryMaxPercent:  "92",
		resourcelimits.KeyAllowSmallReserve: "true",
	}, "agent-01")
	if err != nil {
		t.Fatalf("ParseConfig allow small: %v", err)
	}
	ceiling, err := resourcelimits.ComputeCeiling(spec, cfgAllowed)
	if err != nil {
		t.Fatalf("ComputeCeiling allow small: %v", err)
	}
	if !strings.Contains(ceiling.ReserveNote, "allow_small_reserve") {
		t.Errorf("ReserveNote missing allow_small_reserve label: %q", ceiling.ReserveNote)
	}

	// Host too small (< 2 GiB left after reserve).
	cfgDefault, _ := resourcelimits.ParseConfig(nil, "agent-01")
	tinySpec := resourcelimits.HostSpec{MemTotalKiB: 9 * resourcelimits.KiBPerGiB, CPUCores: 4, Role: linux.RoleDesktop}
	if _, err := resourcelimits.ComputeCeiling(tinySpec, cfgDefault); !errors.Is(err, resourcelimits.ErrHostTooSmall) {
		t.Fatalf("tiny desktop err = %v, want ErrHostTooSmall", err)
	}

	// Invalid inputs refused strictly.
	badConfigs := []map[contract.ConfigKey]string{
		{resourcelimits.KeyReserveFixedGiB: "08"},
		{resourcelimits.KeyReserveFixedGiB: "-2"},
		{resourcelimits.KeyReserveFixedGiB: "0"},
		{resourcelimits.KeyCPUWeight: "050"},
		{resourcelimits.KeyCPUWeight: "10001"},
		{resourcelimits.KeyReserveFixedGiB: "4", resourcelimits.KeyMemoryReservePercent: "15"},
		{resourcelimits.KeyMemoryMaxGiB: "40", resourcelimits.KeyMemoryMaxPercent: "70"},
		{resourcelimits.KeyMemoryHighPercent: "80", resourcelimits.KeyMemoryMaxPercent: "70"},
		{resourcelimits.KeyOOMDMode: "bogus"},
	}
	for _, raw := range badConfigs {
		if _, err := resourcelimits.ParseConfig(raw, "agent-01"); !errors.Is(err, resourcelimits.ErrInvalidConfig) {
			t.Errorf("ParseConfig(%v) = %v, want ErrInvalidConfig", raw, err)
		}
	}
}

func TestOOMDFallbackDocumentedWhenUnavailable(t *testing.T) {
	root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 16, true, false, false)
	eng, _ := newTestEngine(t, root, oomdProv, sysd)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	details, _ := unit.PlanDetails(plan.ID)
	if details.Ceiling.OOMDEnabled {
		t.Fatal("expected OOMDEnabled=false when systemd-oomd binary is absent")
	}
	if !strings.Contains(details.Summary, "fallback:") {
		t.Fatalf("expected documented fallback in plan summary:\n%s", details.Summary)
	}

	if err := eng.Apply(t.Context(), unit, plan); err != nil {
		t.Fatalf("Apply without oomd: %v", err)
	}
	// #nosec G304 -- root is the test's t.TempDir().
	sliceBytes, err := os.ReadFile(filepath.Join(root, linux.AgentWorkSlicePath))
	if err != nil {
		t.Fatalf("read slice: %v", err)
	}
	if strings.Contains(string(sliceBytes), "ManagedOOM") {
		t.Fatalf("slice should omit ManagedOOM keys when oomd is unavailable:\n%s", sliceBytes)
	}
	res, err := unit.Verify(t.Context(), plan)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify outcome = %q, want verified: %+v", res.Outcome, res.Checks)
	}
}

func TestNonLinuxPlanSkipped(t *testing.T) {
	_, adapter, oomdProv, _ := setupLinuxFixture(t, 60, 16, true, true, false)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plan, err := unit.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "macos", Arch: "arm64", OSVersion: "15.0"},
	})
	if err != nil {
		t.Fatalf("Plan on macos: %v", err)
	}
	if plan.Outcome == nil || *plan.Outcome != contract.OutcomeSkipped {
		t.Fatalf("expected OutcomeSkipped on macos, got %+v", plan.Outcome)
	}
	if len(plan.BlockedBy) == 0 {
		t.Fatal("expected skip reason in BlockedBy")
	}
}

// AC-2: Apply then revert in a fresh test root leaves slice files and oomd settings identical to before.
func TestApplyThenRevertFreshRootByteIdentical(t *testing.T) {
	root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 16, true, true, false)
	eng, journalDir := newTestEngine(t, root, oomdProv, sysd)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := eng.Apply(t.Context(), unit, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Verify slice files, vendor oomd overrides and oomd service are active.
	res, err := unit.Verify(t.Context(), plan)
	if err != nil {
		t.Fatalf("Verify after apply: %v", err)
	}
	if res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify after apply = %q, want verified: %+v", res.Outcome, res.Checks)
	}
	oomdAfterApply, err := oomdProv.Read(t.Context(), linux.OomdServiceStateKey)
	if err != nil || oomdAfterApply.Value != linux.OomdStateEnabledActive {
		t.Fatalf("oomd after apply = %+v (err=%v), want %q", oomdAfterApply, err, linux.OomdStateEnabledActive)
	}

	// Revert through the real engine transaction using the verified receipt.
	receipt := readLastReceipt(t, journalDir)
	runRevertInEngine(t, eng, unit, receipt)

	// Every created slice file and oomd vendor override must be gone.
	for _, logical := range []string{
		linux.AgentWorkSlicePath,
		linux.AgentParentSliceDropInPath,
		"/etc/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf",
		"/etc/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf",
	} {
		if _, err := os.Lstat(filepath.Join(root, logical)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s removed after revert, got err=%v", logical, err)
		}
	}

	// systemd-oomd service must be restored to disabled,inactive.
	oomdAfterRevert, err := oomdProv.Read(t.Context(), linux.OomdServiceStateKey)
	if err != nil {
		t.Fatalf("Read oomd after revert: %v", err)
	}
	if oomdAfterRevert.Value != linux.OomdStateDisabledInactive {
		t.Fatalf("oomd after revert = %q, want %q", oomdAfterRevert.Value, linux.OomdStateDisabledInactive)
	}
}

// AC-2: Apply then revert over pre-existing files restores exact pre-apply bytes and oomd state.
func TestApplyThenRevertPreExistingFilesByteIdentical(t *testing.T) {
	root, adapter, oomdProv, sysd := setupLinuxFixture(t, 128, 32, true, true, true)

	origWork := []byte("# custom pre-existing agent-work.slice\n[Slice]\nMemoryMax=50G\n")
	origParent := []byte("# custom pre-existing agent.slice drop-in\n[Slice]\nCPUWeight=80\n")
	origVendorOverride := []byte("# custom pre-existing oomd override\n[Service]\nManagedOOMMemoryPressure=auto\n")
	vendorPath := "/etc/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf"

	mustWrite(t, filepath.Join(root, linux.AgentWorkSlicePath), string(origWork), 0o644)
	mustWrite(t, filepath.Join(root, linux.AgentParentSliceDropInPath), string(origParent), 0o644)
	mustWrite(t, filepath.Join(root, vendorPath), string(origVendorOverride), 0o644)

	eng, journalDir := newTestEngine(t, root, oomdProv, sysd)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := eng.Apply(t.Context(), unit, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	receipt := readLastReceipt(t, journalDir)
	runRevertInEngine(t, eng, unit, receipt)

	// Every pre-existing file must be byte-for-byte identical to before apply.
	for _, item := range []struct {
		path string
		want []byte
	}{
		{linux.AgentWorkSlicePath, origWork},
		{linux.AgentParentSliceDropInPath, origParent},
		{vendorPath, origVendorOverride},
	} {
		// #nosec G304 -- root is the test's t.TempDir().
		got, err := os.ReadFile(filepath.Join(root, item.path))
		if err != nil {
			t.Fatalf("read restored %s: %v", item.path, err)
		}
		if !bytes.Equal(got, item.want) {
			t.Errorf("%s mismatch after revert:\ngot:  %q\nwant: %q", item.path, got, item.want)
		}
	}
	// Newly created second vendor override must be removed.
	secondVendor := "/etc/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf"
	if _, err := os.Lstat(filepath.Join(root, secondVendor)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected %s removed after revert, got err=%v", secondVendor, err)
	}
	// oomd was already enabled,active before apply and must stay enabled,active.
	oomdState, err := oomdProv.Read(t.Context(), linux.OomdServiceStateKey)
	if err != nil || oomdState.Value != linux.OomdStateEnabledActive {
		t.Fatalf("oomd state after revert = %+v (err=%v), want %q", oomdState, err, linux.OomdStateEnabledActive)
	}
}

func TestRevertRefusesPostApplyDriftWithoutMutating(t *testing.T) {
	root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 16, true, true, false)
	eng, journalDir := newTestEngine(t, root, oomdProv, sysd)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := eng.Apply(t.Context(), unit, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	receipt := readLastReceipt(t, journalDir)

	// Mutate agent-work.slice externally after apply.
	tampered := "# hand-edited\n"
	mustWrite(t, filepath.Join(root, linux.AgentWorkSlicePath), tampered, 0o644)

	err = eng.Apply(t.Context(), revertStep{Unit: unit, receipt: receipt}, contract.Plan{Unit: unit.ID()})
	if !errors.Is(err, resourcelimits.ErrPlanDrifted) {
		t.Fatalf("expected ErrPlanDrifted on tampered revert, got %v", err)
	}
	// Parent drop-in must remain untouched because drift check ran before any mutation.
	if _, statErr := os.Stat(filepath.Join(root, linux.AgentParentSliceDropInPath)); statErr != nil {
		t.Fatalf("parent drop-in was mutated despite drift refusal: %v", statErr)
	}
}

// AC-3: Verify reports work started outside agent-work.slice and user-level overrides.
func TestVerifyReportsOutsideProcessesAndUserOverrides(t *testing.T) {
	root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 16, true, true, false)
	eng, _ := newTestEngine(t, root, oomdProv, sysd)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := eng.Apply(t.Context(), unit, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Clean state passes all checks.
	cleanRes, err := unit.Verify(t.Context(), plan)
	if err != nil {
		t.Fatalf("Verify clean: %v", err)
	}
	if cleanRes.Outcome != contract.OutcomeVerified {
		t.Fatalf("clean verify outcome = %q, want verified: %+v", cleanRes.Outcome, cleanRes.Checks)
	}

	// Inject agent process started outside agent-work.slice.
	procDir := filepath.Join(root, "proc", "4242")
	mustWrite(t, filepath.Join(procDir, "status"), "Name:\tclaude\nUid:\t1001\t1001\t1001\t1001\n", 0o644)
	mustWrite(t, filepath.Join(procDir, "comm"), "claude\n", 0o644)
	mustWrite(t, filepath.Join(procDir, "cmdline"), "/usr/local/bin/claude\x00", 0o644)
	mustWrite(t, filepath.Join(procDir, "cgroup"), "0::/user.slice/user-1001.slice/user@1001.service/app.slice/term.scope\n", 0o644)

	outsideRes, err := unit.Verify(t.Context(), plan)
	if err != nil {
		t.Fatalf("Verify outside process: %v", err)
	}
	if outsideRes.Outcome != contract.OutcomeFailed {
		t.Fatalf("expected OutcomeFailed when claude runs outside slice, got %q", outsideRes.Outcome)
	}
	outsideCheck := findCheck(t, outsideRes.Checks, resourcelimits.CheckOutsideProcesses)
	if outsideCheck.OK || !strings.Contains(outsideCheck.Detail, "4242") || !strings.Contains(outsideCheck.Detail, "claude") {
		t.Fatalf("expected CheckOutsideProcesses to report pid 4242 claude, got %+v", outsideCheck)
	}

	// Move process into agent-work.slice -> outside check passes again.
	mustWrite(t, filepath.Join(procDir, "cgroup"), "0::/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/session-1.scope\n", 0o644)

	// Inject user-level override that outranks /etc/systemd/user/agent-work.slice.
	overridePath := filepath.Join(root, "srv", "agents", "agent-01", ".config", "systemd", "user.control", "agent-work.slice.d", "50-MemoryMax.conf")
	mustWrite(t, overridePath, "[Slice]\nMemoryMax=infinity\n", 0o644)

	overrideRes, err := unit.Verify(t.Context(), plan)
	if err != nil {
		t.Fatalf("Verify user override: %v", err)
	}
	if overrideRes.Outcome != contract.OutcomeFailed {
		t.Fatalf("expected OutcomeFailed when user override exists, got %q", overrideRes.Outcome)
	}
	if !findCheck(t, overrideRes.Checks, resourcelimits.CheckOutsideProcesses).OK {
		t.Fatalf("expected outside process check OK after moving into slice")
	}
	ovCheck := findCheck(t, overrideRes.Checks, resourcelimits.CheckUserOverrides)
	if ovCheck.OK || !strings.Contains(ovCheck.Detail, "user.control/agent-work.slice.d") {
		t.Fatalf("expected CheckUserOverrides to report user.control override, got %+v", ovCheck)
	}
}

func findCheck(t *testing.T, checks []contract.CheckResult, name contract.CheckName) contract.CheckResult {
	t.Helper()
	for _, ch := range checks {
		if ch.Name == name {
			return ch
		}
	}
	t.Fatalf("check %q not found in %+v", name, checks)
	return contract.CheckResult{}
}

// Contract test via contracttest.TestUnit using a synced in-memory fake host.
func TestUnitPassesContractTest(t *testing.T) {
	_, adapter, oomdProv, _ := setupLinuxFixture(t, 60, 16, true, true, false)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	contracttest.TestUnit(t, unit)
}

// End-to-end journey test covering preview (with labelled override), engine
// apply, clean verify, engine revert and status check in a test root
// canonicalised by NewResourceAdapter.
func TestJourneyLinuxAgentWorkCeilingAndRevert(t *testing.T) {
	root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 16, true, true, false)
	eng, journalDir := newTestEngine(t, root, oomdProv, sysd)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1. Preview with reserve formula plus explicit CPU weight override.
	plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
		Config: map[contract.ConfigKey]string{
			resourcelimits.KeyCPUWeight: "40",
		},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	details, ok := unit.PlanDetails(plan.ID)
	if !ok || !strings.Contains(details.Summary, "override") {
		t.Fatalf("expected labelled override in plan summary: ok=%v\n%s", ok, details.Summary)
	}

	// 2. Apply ceiling and systemd-oomd.
	if err := eng.Apply(t.Context(), unit, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// 3. Verify passes on clean host.
	res, err := unit.Verify(t.Context(), plan)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify clean: outcome=%q err=%v checks=%+v", res.Outcome, err, res.Checks)
	}

	// 4. Revert via engine and confirm Status reports Applied=false.
	receipt := readLastReceipt(t, journalDir)
	runRevertInEngine(t, eng, unit, receipt)

	status, err := unit.Status(t.Context())
	if err != nil {
		t.Fatalf("Status after revert: %v", err)
	}
	if status.Applied {
		t.Fatalf("expected Applied=false after revert, got %+v", status)
	}
}

func TestHeadlessOptOutOOMDAndEffectivePropertyDrift(t *testing.T) {
	root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 8, false, true, false)
	eng, journalDir := newTestEngine(t, root, oomdProv, sysd)
	unit, err := resourcelimits.New(resourcelimits.Options{
		AgentAccount: "agent-01",
		Host:         adapter,
		OOMDProvider: oomdProv,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	plan, err := eng.Plan(t.Context(), unit, contract.Inputs{
		Config: map[contract.ConfigKey]string{
			resourcelimits.KeyOOMDMode: string(resourcelimits.OOMDModeOff),
		},
		Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
	})
	if err != nil {
		t.Fatalf("Plan headless oomd=off: %v", err)
	}
	details, ok := unit.PlanDetails(plan.ID)
	if !ok || details.Ceiling.Role != linux.RoleHeadless || details.Ceiling.OOMDEnabled {
		t.Fatalf("unexpected headless oomd=off ceiling: ok=%v %+v", ok, details.Ceiling)
	}
	if err := eng.Apply(t.Context(), unit, plan); err != nil {
		t.Fatalf("Apply headless oomd=off: %v", err)
	}

	// oomd must remain disabled because resources.oomd=off was chosen.
	st, err := oomdProv.Read(t.Context(), linux.OomdServiceStateKey)
	if err != nil || st.Value != linux.OomdStateDisabledInactive {
		t.Fatalf("oomd state = %+v (err=%v), want %q", st, err, linux.OomdStateDisabledInactive)
	}

	// Simulate effective systemd property drift (e.g. runtime set-property).
	sysd.mu.Lock()
	sysd.sliceProps["MemoryMax"] = "999999999"
	sysd.mu.Unlock()

	driftRes, err := unit.Verify(t.Context(), plan)
	if err != nil {
		t.Fatalf("Verify drifted properties: %v", err)
	}
	if driftRes.Outcome != contract.OutcomeFailed {
		t.Fatalf("expected OutcomeFailed on effective property drift, got %q", driftRes.Outcome)
	}
	propCheck := findCheck(t, driftRes.Checks, resourcelimits.CheckEffectiveProperties)
	if propCheck.OK || !strings.Contains(propCheck.Detail, "MemoryMax") {
		t.Fatalf("expected CheckEffectiveProperties to report MemoryMax mismatch, got %+v", propCheck)
	}

	// Revert and verify idempotent repeat revert.
	receipt := readLastReceipt(t, journalDir)
	runRevertInEngine(t, eng, unit, receipt)
	runRevertInEngine(t, eng, unit, receipt)
}

// Fresh-process Verify and Revert: a brand-new Unit instance with an empty
// in-memory plan cache must verify from plan + host state and reload systemd
// managers during Revert.
func TestFreshUnitVerifyAndRevertReloadsManagers(t *testing.T) {
	t.Run("fresh unit with empty cache and empty default agent", func(t *testing.T) {
		root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 16, true, true, false)
		eng, journalDir := newTestEngine(t, root, oomdProv, sysd)
		applyUnit, err := resourcelimits.New(resourcelimits.Options{
			AgentAccount: "agent-01",
			Host:         adapter,
			OOMDProvider: oomdProv,
		})
		if err != nil {
			t.Fatalf("New applyUnit: %v", err)
		}

		plan, err := eng.Plan(t.Context(), applyUnit, contract.Inputs{
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := eng.Apply(t.Context(), applyUnit, plan); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if got := sysd.reloadCount(); got != 2 {
			t.Fatalf("reloads after apply = %d, want 2 (system + user manager)", got)
		}

		// Simulate a fresh wskit verify process: brand-new Unit, empty cache, no default agent.
		verifyUnit, err := resourcelimits.New(resourcelimits.Options{
			Host:         adapter,
			OOMDProvider: oomdProv,
		})
		if err != nil {
			t.Fatalf("New verifyUnit: %v", err)
		}
		res, err := verifyUnit.Verify(t.Context(), plan)
		if err != nil {
			t.Fatalf("fresh unit Verify: %v", err)
		}
		if res.Outcome != contract.OutcomeVerified {
			t.Fatalf("fresh unit Verify outcome = %q, want verified: %+v", res.Outcome, res.Checks)
		}
		if got := sysd.reloadCount(); got != 2 {
			t.Fatalf("reloads after read-only Verify = %d, want 2", got)
		}

		// Verify on fresh Unit still catches effective property drift.
		sysd.mu.Lock()
		origMemMax := sysd.sliceProps["MemoryMax"]
		sysd.sliceProps["MemoryMax"] = "123456789"
		sysd.mu.Unlock()
		driftRes, err := verifyUnit.Verify(t.Context(), plan)
		if err != nil {
			t.Fatalf("fresh unit Verify drift: %v", err)
		}
		if driftRes.Outcome != contract.OutcomeFailed {
			t.Fatalf("fresh unit Verify drift outcome = %q, want failed", driftRes.Outcome)
		}
		if findCheck(t, driftRes.Checks, resourcelimits.CheckEffectiveProperties).OK {
			t.Fatalf("expected CheckEffectiveProperties to fail on drifted MemoryMax")
		}
		sysd.mu.Lock()
		sysd.sliceProps["MemoryMax"] = origMemMax
		sysd.mu.Unlock()

		// Simulate a fresh wskit revert process: brand-new Unit, empty cache, no default agent.
		receipt := readLastReceipt(t, journalDir)
		revertUnit, err := resourcelimits.New(resourcelimits.Options{
			Host:         adapter,
			OOMDProvider: oomdProv,
		})
		if err != nil {
			t.Fatalf("New revertUnit: %v", err)
		}
		reloadsBefore := sysd.reloadCount()
		runRevertInEngine(t, eng, revertUnit, receipt)

		if got := sysd.reloadCount(); got != reloadsBefore+2 {
			t.Fatalf("reloads after fresh-unit Revert = %d, want %d (ReloadManagers must run)", got, reloadsBefore+2)
		}
		lastTwo := sysd.lastReloadCmds(2)
		if len(lastTwo) != 2 || lastTwo[0][0] != "daemon-reload" ||
			len(lastTwo[1]) < 3 || lastTwo[1][0] != "--user" || lastTwo[1][1] != "--machine=agent-01@" || lastTwo[1][2] != "daemon-reload" {
			t.Fatalf("unexpected reload commands on fresh-unit revert: %v", lastTwo)
		}
		sysd.mu.Lock()
		propsRemaining := len(sysd.sliceProps) + len(sysd.parentProps)
		sysd.mu.Unlock()
		if propsRemaining != 0 {
			t.Fatalf("expected live slice properties cleared by ReloadManagers after revert, got %d remaining", propsRemaining)
		}
		oomdAfter, err := oomdProv.Read(t.Context(), linux.OomdServiceStateKey)
		if err != nil || oomdAfter.Value != linux.OomdStateDisabledInactive {
			t.Fatalf("oomd after fresh-unit revert = %+v (err=%v), want %q", oomdAfter, err, linux.OomdStateDisabledInactive)
		}
	})

	t.Run("fresh unit partial revert retry falls back to configured agent", func(t *testing.T) {
		root, adapter, oomdProv, sysd := setupLinuxFixture(t, 60, 16, true, true, false)
		eng, journalDir := newTestEngine(t, root, oomdProv, sysd)
		applyUnit, err := resourcelimits.New(resourcelimits.Options{
			AgentAccount: "agent-01",
			Host:         adapter,
			OOMDProvider: oomdProv,
		})
		if err != nil {
			t.Fatalf("New applyUnit: %v", err)
		}

		plan, err := eng.Plan(t.Context(), applyUnit, contract.Inputs{
			Platform: contract.PlatformFacts{OS: "linux", Arch: "amd64", OSVersion: "24.04"},
		})
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := eng.Apply(t.Context(), applyUnit, plan); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		receipt := readLastReceipt(t, journalDir)

		// Simulate interruption after agent-work.slice was already removed.
		if err := os.Remove(filepath.Join(root, linux.AgentWorkSlicePath)); err != nil {
			t.Fatalf("remove agent-work.slice: %v", err)
		}

		revertUnit, err := resourcelimits.New(resourcelimits.Options{
			AgentAccount: "agent-01",
			Host:         adapter,
			OOMDProvider: oomdProv,
		})
		if err != nil {
			t.Fatalf("New revertUnit: %v", err)
		}
		reloadsBefore := sysd.reloadCount()
		runRevertInEngine(t, eng, revertUnit, receipt)

		if got := sysd.reloadCount(); got != reloadsBefore+2 {
			t.Fatalf("reloads after partial-retry Revert = %d, want %d", got, reloadsBefore+2)
		}
	})
}
