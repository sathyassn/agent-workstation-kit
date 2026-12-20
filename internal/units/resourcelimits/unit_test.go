package resourcelimits_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

// fakeSystemd simulates systemd --user show/daemon-reload/restart over drop-ins on disk.
type fakeSystemd struct {
	mu           sync.Mutex
	unitDir      string
	fsRoot       string
	usages       map[string]string
	loadStates   map[string]string
	sliceLoaded  bool
	reloads      int
	restarts     []string
	allCalls     [][]string
	overrideShow map[string]string
}

func newFakeSystemd(unitDir, fsRoot string) *fakeSystemd {
	return &fakeSystemd{
		unitDir:      unitDir,
		fsRoot:       fsRoot,
		usages:       map[string]string{},
		loadStates:   map[string]string{},
		sliceLoaded:  true,
		overrideShow: map[string]string{},
	}
}

func (f *fakeSystemd) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allCalls = append(f.allCalls, append([]string(nil), spec.Argv...))
	if len(spec.Argv) < 2 {
		return platform.ExecResult{ExitCode: 1}, nil
	}
	args := slices.DeleteFunc(slices.Clone(spec.Argv[1:]), func(a string) bool { return a == "--user" })
	if len(args) == 0 {
		return platform.ExecResult{ExitCode: 1}, nil
	}
	switch args[0] {
	case "daemon-reload":
		f.reloads++
		return platform.ExecResult{}, nil
	case "restart":
		if len(args) >= 2 {
			f.restarts = append(f.restarts, args[1])
		}
		return platform.ExecResult{}, nil
	case "show":
		unit := args[len(args)-1]
		if custom, ok := f.overrideShow[unit]; ok {
			return platform.ExecResult{Stdout: custom}, nil
		}
		if unit == linux.AgentWorkSlice {
			if f.sliceLoaded {
				return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\n"}, nil
			}
			return platform.ExecResult{Stdout: "LoadState=not-found\nActiveState=inactive\n"}, nil
		}
		if usage, ok := f.usages[unit]; ok && slices.ContainsFunc(args, func(a string) bool {
			return strings.Contains(a, "MemoryCurrent")
		}) {
			return platform.ExecResult{Stdout: usage}, nil
		}
		return platform.ExecResult{Stdout: f.renderShowLimitsLocked(unit)}, nil
	}
	return platform.ExecResult{ExitCode: 1}, nil
}

func (f *fakeSystemd) renderShowLimitsLocked(unit string) string {
	loadState := f.loadStates[unit]
	if loadState == "" {
		loadState = "loaded"
	}
	dropIn := filepath.Join(f.fsRoot, f.unitDir, unit+".d", linux.DropInFileName)
	data, err := os.ReadFile(dropIn) //nolint:gosec // test temp dir
	memHigh := "infinity"
	memMax := "infinity"
	cpuQuota := "infinity"
	restart := "no"
	slice := "app.slice"
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok {
				continue
			}
			switch k {
			case "MemoryHigh":
				if b, perr := linux.ParseSystemdSize(v); perr == nil {
					memHigh = strconv.FormatUint(b, 10)
				}
			case "MemoryMax":
				if b, perr := linux.ParseSystemdSize(v); perr == nil {
					memMax = strconv.FormatUint(b, 10)
				}
			case "CPUQuota":
				if pct, perr := linux.ParseCPUQuotaPercent(v); perr == nil {
					cpuQuota = fmt.Sprintf("%dms", pct*10)
				}
			case "Restart":
				restart = v
			case "Slice":
				slice = v
			}
		}
	}
	return fmt.Sprintf(
		"LoadState=%s\nActiveState=active\nMemoryHigh=%s\nMemoryMax=%s\nCPUQuotaPerSecUSec=%s\nRestart=%s\nSlice=%s\n",
		loadState, memHigh, memMax, cpuQuota, restart, slice,
	)
}

// memTx is a lightweight fake contract.Tx + contract.FileTx + BackupReader for unit tests.
type memTx struct {
	mu          sync.Mutex
	backups     map[contract.BackupRef][]byte
	pathBackups map[string][]byte
	changes     []contract.AppliedChange
	events      []contract.Event
	nextRef     int
	runFunc     func(context.Context, contract.Command) (contract.CommandResult, error)
	ranCommands []contract.Command
}

func newMemTx() *memTx {
	return &memTx{
		backups:     map[contract.BackupRef][]byte{},
		pathBackups: map[string][]byte{},
	}
}

func (m *memTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.backups[ref]
	return append([]byte(nil), b...), ok
}

func (m *memTx) ReplaceFile(_ context.Context, path string, before contract.Digest, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cur []byte
	var curDigest contract.Digest
	perm := fs.FileMode(0o644)
	if info, err := os.Lstat(path); err == nil {
		perm = info.Mode().Perm()
		raw, rerr := os.ReadFile(path) //nolint:gosec // test temp dir
		if rerr != nil {
			return rerr
		}
		cur = raw
		curDigest = sha256Hex(raw)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if curDigest != before {
		return engine.ErrTargetChanged
	}
	if data == nil {
		if cur == nil {
			return nil
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		m.changes = append(m.changes, contract.AppliedChange{
			Change: contract.Change{
				Target: path,
				Action: contract.ActionRemove,
				Before: curDigest,
				Risk:   contract.RiskLow,
			},
		})
		return nil
	}
	var action contract.ChangeAction
	var ref contract.BackupRef
	if cur != nil {
		action = contract.ActionReplace
		m.nextRef++
		ref = contract.BackupRef(fmt.Sprintf("bak-%d", m.nextRef))
		m.backups[ref] = append([]byte(nil), cur...)
		if _, exists := m.pathBackups[path]; !exists {
			m.pathBackups[path] = append([]byte(nil), cur...)
		}
	} else {
		action = contract.ActionCreate
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		return err
	}
	m.changes = append(m.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: path,
			Action: action,
			Before: curDigest,
			After:  sha256Hex(data),
			Risk:   contract.RiskLow,
		},
		Backup: ref,
	})
	return nil
}

func (m *memTx) ReadBackup(_ context.Context, _ contract.RunID, path string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b, ok := m.pathBackups[path]; ok {
		return append([]byte(nil), b...), nil
	}
	for _, b := range m.backups {
		return append([]byte(nil), b...), nil
	}
	return nil, nil
}

func (m *memTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var before []byte
	var action contract.ChangeAction
	var ref contract.BackupRef
	if cur, err := os.ReadFile(path); err == nil { //nolint:gosec // test temp dir
		before = cur
		action = contract.ActionReplace
		m.nextRef++
		ref = contract.BackupRef(fmt.Sprintf("bak-%d", m.nextRef))
		m.backups[ref] = append([]byte(nil), cur...)
	} else {
		action = contract.ActionCreate
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		return err
	}
	var beforeDigest contract.Digest
	if before != nil {
		beforeDigest = sha256Hex(before)
	}
	m.changes = append(m.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: path,
			Action: action,
			Before: beforeDigest,
			After:  sha256Hex(data),
			Risk:   contract.RiskLow,
		},
		Backup: ref,
	})
	return nil
}

func (m *memTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return nil
}

func (m *memTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error { return nil }
func (m *memTx) RemoveBlock(context.Context, string, contract.BlockID) error      { return nil }

func (m *memTx) Remove(_ context.Context, path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (m *memTx) Package(context.Context, contract.PackageState) error     { return nil }
func (m *memTx) Service(context.Context, contract.ServiceState) error     { return nil }
func (m *memTx) UserGroup(context.Context, contract.UserGroupState) error { return nil }
func (m *memTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{OK: true}, nil
}

func (m *memTx) Emit(e contract.Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, e)
}

func (m *memTx) SetState(context.Context, contract.StateProvider, contract.StateKey, contract.State) error {
	return nil
}

func (m *memTx) Run(ctx context.Context, cmd contract.Command) (contract.CommandResult, error) {
	m.mu.Lock()
	m.ranCommands = append(m.ranCommands, cmd)
	fn := m.runFunc
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, cmd)
	}
	return contract.CommandResult{}, nil
}

func sha256Hex(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil { //nolint:gosec // test temp fixture path
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil { //nolint:gosec // test temp fixture path
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeFakeProc(t *testing.T, procRoot, pid, uid, comm, cmdline, cgPath string) { //nolint:unparam // uid parameter documents process owner in tests
	t.Helper()
	dir := filepath.Join(procRoot, pid)
	writeTestFile(t, filepath.Join(dir, "status"), "Name:\t"+comm+"\nUid:\t"+uid+"\t"+uid+"\t"+uid+"\t"+uid+"\n")
	writeTestFile(t, filepath.Join(dir, "comm"), comm+"\n")
	writeTestFile(t, filepath.Join(dir, "cmdline"), cmdline)
	writeTestFile(t, filepath.Join(dir, "cgroup"), "0::"+cgPath+"\n")
}

func TestLoadDefaultsAndSources(t *testing.T) {
	t.Parallel()

	defs, err := resourcelimits.LoadDefaults()
	if err != nil {
		t.Fatalf("LoadDefaults: %v", err)
	}
	if !defs.DesktopServiceCeilings {
		t.Error("expected desktop_service_ceilings default to be true")
	}
	if !defs.AgentJobsInCeiling {
		t.Error("expected agent_jobs_in_ceiling default to be true")
	}
	wantUnits := []string{
		"pipewire.service",
		"pipewire-pulse.service",
		"wireplumber.service",
		"ibus-daemon.service",
		"xdg-desktop-portal.service",
	}
	gotUnits := make([]string, 0, len(defs.DesktopServices))
	for _, svc := range defs.DesktopServices {
		gotUnits = append(gotUnits, svc.Unit)
		if svc.Restart != linux.RestartOnFailure {
			t.Errorf("%s restart = %q, want %q", svc.Unit, svc.Restart, linux.RestartOnFailure)
		}
		if _, ok := defs.Sources[svc.SourceID]; !ok {
			t.Errorf("%s source_id %q missing from registry/sources.toml", svc.Unit, svc.SourceID)
		}
	}
	for _, want := range wantUnits {
		if !slices.Contains(gotUnits, want) {
			t.Errorf("desktop services %v missing %q", gotUnits, want)
		}
	}
	wantContainers := []string{"docker.service", "podman.service"}
	gotContainers := make([]string, 0, len(defs.ContainerServices))
	for _, c := range defs.ContainerServices {
		gotContainers = append(gotContainers, c.Unit)
		if c.Slice != linux.AgentWorkSlice {
			t.Errorf("%s slice = %q, want %q", c.Unit, c.Slice, linux.AgentWorkSlice)
		}
		if _, ok := defs.Sources[c.SourceID]; !ok {
			t.Errorf("%s source_id %q missing from registry/sources.toml", c.Unit, c.SourceID)
		}
	}
	for _, want := range wantContainers {
		if !slices.Contains(gotContainers, want) {
			t.Errorf("container services %v missing %q", gotContainers, want)
		}
	}
}

func TestAC1LinuxDesktopServiceCeilingsPlanApplyVerifyRevert(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	unitDir := filepath.Join(tmp, "systemd-user")
	procRoot := filepath.Join(tmp, "proc")
	cgRoot := filepath.Join(tmp, "cgroup")
	if err := os.MkdirAll(procRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cgRoot, "user.slice", "user-1001.slice"), 0o750); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpu memory pids\n")

	// Sibling vendor drop-in must remain untouched across apply and revert.
	siblingPath := filepath.Join(unitDir, "wireplumber.service.d", "10-vendor.conf")
	writeTestFile(t, siblingPath, "[Service]\nEnvironment=KEEP=1\n")

	// Pre-existing kit drop-in on pipewire.service to prove replacement + byte-identical revert.
	existingDropIn := filepath.Join(unitDir, "pipewire.service.d", linux.DropInFileName)
	origDropInBytes := "[Service]\nMemoryHigh=128M\n"
	writeTestFile(t, existingDropIn, origDropInBytes)

	sysd := newFakeSystemd(unitDir, "")
	sysd.usages["wireplumber.service"] = "LoadState=loaded\nActiveState=active\nMemoryCurrent=33554432\nCPUUsageNSec=1200000000\n"
	sysd.usages["pipewire.service"] = "LoadState=loaded\nActiveState=active\nMemoryCurrent=16777216\nCPUUsageNSec=500000000\n"

	owner := &contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	u := resourcelimits.New(resourcelimits.Options{
		OS:               platform.Linux,
		UID:              1001,
		UserUnitDir:      unitDir,
		DockerConfigPath: filepath.Join(tmp, "docker", "daemon.json"),
		PodmanConfDir:    filepath.Join(tmp, "containers.conf.d"),
		Runner:           sysd,
		ProcRoot:         procRoot,
		CgroupRoot:       cgRoot,
		Owner:            owner,
	})

	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		Config: map[contract.ConfigKey]string{
			"resources.desktop_services.wireplumber.memory_max": "768M",
		},
	}

	plan, report, err := u.PlanDetail(context.Background(), in)
	if err != nil {
		t.Fatalf("PlanDetail: %v", err)
	}
	if !report.DesktopCeilingsEnabled {
		t.Fatal("expected DesktopCeilingsEnabled=true by default")
	}
	if !slices.Contains(plan.NonDefaults, contract.ConfigKey("resources.desktop_services.wireplumber.memory_max")) {
		t.Fatalf("NonDefaults = %v, want wireplumber memory_max override", plan.NonDefaults)
	}

	var foundWP bool
	for _, svc := range report.DesktopServices {
		if svc.Unit == "wireplumber.service" {
			foundWP = true
			if svc.MemoryMax != "768M" {
				t.Errorf("wireplumber MemoryMax = %q, want 768M", svc.MemoryMax)
			}
			if !strings.Contains(svc.NormalUse, "32 MiB") {
				t.Errorf("wireplumber NormalUse = %q, want measured 32 MiB beside ceiling", svc.NormalUse)
			}
			if !svc.Overridden {
				t.Errorf("expected wireplumber Overridden=true")
			}
		}
	}
	if !foundWP {
		t.Fatalf("wireplumber.service not found in plan report: %+v", report.DesktopServices)
	}

	tx := newMemTx()
	tx.runFunc = func(ctx context.Context, cmd contract.Command) (contract.CommandResult, error) {
		res, err := sysd.Run(ctx, platform.ExecSpec{Argv: cmd.Argv})
		return contract.CommandResult{ExitCode: res.ExitCode}, err
	}
	if err := u.Apply(context.Background(), tx, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if sysd.reloads < 1 {
		t.Fatalf("expected daemon-reload on Apply, got %d", sysd.reloads)
	}
	if len(sysd.restarts) != 0 {
		t.Fatalf("Apply must never restart services automatically, got %v", sysd.restarts)
	}

	res, err := u.Verify(context.Background(), plan)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify outcome = %s, checks = %+v", res.Outcome, res.Checks)
	}

	// Verify fails if systemd reports LoadState=error for a managed unit.
	sysd.mu.Lock()
	sysd.loadStates["wireplumber.service"] = "error"
	sysd.mu.Unlock()
	badRes, err := u.Verify(context.Background(), plan)
	if err != nil {
		t.Fatalf("Verify(error load state): %v", err)
	}
	if badRes.Outcome == contract.OutcomeVerified {
		t.Fatalf("expected Verify to fail when systemd LoadState=error, got %+v", badRes)
	}
	sysd.mu.Lock()
	sysd.loadStates["wireplumber.service"] = "loaded"
	sysd.mu.Unlock()

	// Revert removes only kit-created drop-ins, restores replaced pipewire drop-in, and preserves sibling.
	receipt := contract.Receipt{
		RunID:      "run-ac1-test",
		Unit:       contract.UnitResourceLimits,
		PlanDigest: plan.Digest,
		Changes:    tx.changes,
		Time:       time.Now().UTC(),
		Outcome:    contract.OutcomeVerified,
	}
	if err := u.Revert(context.Background(), tx, receipt); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unitDir, "wireplumber.service.d", linux.DropInFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected wireplumber drop-in removed after revert, err=%v", err)
	}
	gotSibling, err := os.ReadFile(siblingPath) //nolint:gosec // test temp dir
	if err != nil || string(gotSibling) != "[Service]\nEnvironment=KEEP=1\n" {
		t.Fatalf("sibling drop-in must remain intact, got %q err=%v", string(gotSibling), err)
	}
	gotPipewire, err := os.ReadFile(existingDropIn) //nolint:gosec // test temp dir
	if err != nil || string(gotPipewire) != origDropInBytes {
		t.Fatalf("pipewire drop-in = %q err=%v, want restored %q", string(gotPipewire), err, origDropInBytes)
	}
}

func TestAC1AC2AC4MacOSPlanGapsAndGoldenHandover(t *testing.T) {
	t.Parallel()

	u := resourcelimits.New(resourcelimits.Options{
		OS:      platform.Darwin,
		UID:     501,
		Machine: "lab-mac",
		Account: "lab-agent",
	})
	plan, report, err := u.PlanDetail(context.Background(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: platform.Darwin, Arch: "arm64"},
	})
	if err != nil {
		t.Fatalf("PlanDetail(darwin): %v", err)
	}
	if len(plan.Changes) != 0 {
		t.Fatalf("macOS plan should write no Linux drop-ins, got %+v", plan.Changes)
	}
	notes := strings.Join(report.MacOSNotes, "\n")
	if !strings.Contains(notes, "launchd agents cannot be memory-capped") {
		t.Errorf("macOS notes must state launchd agents cannot be memory-capped, got:\n%s", notes)
	}
	if !strings.Contains(notes, "do not form one shared agent-work ceiling") {
		t.Errorf("macOS notes must state VM caps do not form one shared agent-work ceiling, got:\n%s", notes)
	}
	if len(report.Handovers) != 2 || len(report.ManualSteps) != 2 {
		t.Fatalf("expected 2 macOS container VM hand-overs (Docker Desktop and OrbStack), got %d / %d", len(report.Handovers), len(report.ManualSteps))
	}

	gotText := resourcelimits.FormatMacOSContainerHandovers("lab-mac", "lab-agent", report.MacOSVMMemoryGiB)
	wantBytes, err := os.ReadFile(filepath.Join("testdata", "macos-container-handovers.golden"))
	if err != nil {
		t.Fatalf("read golden file: %v", err)
	}
	if gotText != string(wantBytes) {
		t.Fatalf("hand-over text mismatch:\n--- GOT ---\n%s\n--- WANT ---\n%s", gotText, string(wantBytes))
	}
}

func TestAC2AgentJobsOptOutSkipsContainerDropIns(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	unitDir := filepath.Join(tmp, "systemd-user")
	sysd := newFakeSystemd(unitDir, "")
	u := resourcelimits.New(resourcelimits.Options{
		OS:               platform.Linux,
		UID:              1001,
		UserUnitDir:      unitDir,
		DockerConfigPath: filepath.Join(tmp, "docker", "daemon.json"),
		PodmanConfDir:    filepath.Join(tmp, "containers.conf.d"),
		Runner:           sysd,
		ProcRoot:         filepath.Join(tmp, "proc"),
		CgroupRoot:       filepath.Join(tmp, "cgroup"),
	})
	plan, report, err := u.PlanDetail(context.Background(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
		Config: map[contract.ConfigKey]string{
			resourcelimits.KeyAgentJobsInCeiling: "false",
		},
	})
	if err != nil {
		t.Fatalf("PlanDetail: %v", err)
	}
	if report.AgentJobsInCeiling {
		t.Fatal("expected AgentJobsInCeiling=false when opted out")
	}
	for _, ch := range plan.Changes {
		if strings.Contains(ch.Target, "docker.service.d") || strings.Contains(ch.Target, "podman.service.d") {
			t.Fatalf("opted-out agent_jobs_in_ceiling must not plan container drop-in %s", ch.Target)
		}
	}
}

func TestAC3RestartServiceActionLinuxAndMacOS(t *testing.T) {
	t.Parallel()

	t.Run("linux allowlisted triggered succeeds and unlisted/untriggered refused", func(t *testing.T) {
		t.Parallel()
		sysd := newFakeSystemd(t.TempDir(), "")
		tx := newMemTx()
		u := resourcelimits.New(resourcelimits.Options{
			OS:     platform.Linux,
			UID:    1001,
			Runner: sysd,
		})
		if err := u.RestartService(context.Background(), tx, resourcelimits.RestartRequest{
			Service:           "wireplumber.service",
			TriggeredByPerson: false,
		}); !errors.Is(err, linux.ErrRestartNotTriggered) {
			t.Fatalf("untriggered err = %v, want ErrRestartNotTriggered", err)
		}
		if err := u.RestartService(context.Background(), tx, resourcelimits.RestartRequest{
			Service:           "sshd.service",
			TriggeredByPerson: true,
		}); !errors.Is(err, linux.ErrSystemDaemonRefused) {
			t.Fatalf("system daemon err = %v, want ErrSystemDaemonRefused", err)
		}
		if err := u.RestartService(context.Background(), tx, resourcelimits.RestartRequest{
			Service:           "unknown-helper.service",
			TriggeredByPerson: true,
		}); !errors.Is(err, linux.ErrServiceNotAllowlisted) {
			t.Fatalf("unlisted err = %v, want ErrServiceNotAllowlisted", err)
		}
		if err := u.RestartService(context.Background(), tx, resourcelimits.RestartRequest{
			Service:           "wireplumber.service",
			TriggeredByPerson: true,
		}); err != nil {
			t.Fatalf("triggered allowlisted restart failed: %v", err)
		}
		if !slices.Equal(sysd.restarts, []string{"wireplumber.service"}) {
			t.Fatalf("restarts = %v, want [wireplumber.service]", sysd.restarts)
		}
	})

	t.Run("macos allowlisted triggered succeeds and unlisted/untriggered refused", func(t *testing.T) {
		t.Parallel()
		runner := platformtest.NewRunner(func([]string) (platform.ExecResult, error) {
			return platform.ExecResult{}, nil
		})
		tx := newMemTx()
		u := resourcelimits.New(resourcelimits.Options{
			OS:     platform.Darwin,
			UID:    501,
			Runner: runner,
		})
		if err := u.RestartService(context.Background(), tx, resourcelimits.RestartRequest{
			Service:           "com.apple.Dock.agent",
			TriggeredByPerson: false,
		}); !errors.Is(err, darwin.ErrRestartNotTriggered) {
			t.Fatalf("untriggered err = %v, want ErrRestartNotTriggered", err)
		}
		if err := u.RestartService(context.Background(), tx, resourcelimits.RestartRequest{
			Service:           "com.apple.mDNSResponder",
			TriggeredByPerson: true,
		}); !errors.Is(err, darwin.ErrSystemDaemonRefused) {
			t.Fatalf("system daemon err = %v, want ErrSystemDaemonRefused", err)
		}
		if err := u.RestartService(context.Background(), tx, resourcelimits.RestartRequest{
			Service:           "com.apple.Dock.agent",
			TriggeredByPerson: true,
		}); err != nil {
			t.Fatalf("triggered allowlisted macOS restart failed: %v", err)
		}
		calls := runner.Calls()
		if len(calls) != 1 || !slices.Equal(calls[0], []string{"/bin/launchctl", "kickstart", "-k", "gui/501/com.apple.Dock.agent"}) {
			t.Fatalf("calls = %v", calls)
		}
	})
}

func TestAC6LinuxVerifyDetectsEscapedContainerScope(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	unitDir := filepath.Join(tmp, "systemd-user")
	procRoot := filepath.Join(tmp, "proc")
	cgRoot := filepath.Join(tmp, "cgroup")

	sliceRel := "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"
	escapedScope := "/user.slice/user-1001.slice/user@1001.service/app.slice/libpod-outside77.scope"
	writeTestFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpu memory pids\n")
	writeTestFile(t, filepath.Join(cgRoot, sliceRel, "cgroup.controllers"), "cpu memory pids\n")
	writeTestFile(t, filepath.Join(cgRoot, sliceRel, "memory.max"), "42949672960\n")
	writeTestFile(t, filepath.Join(cgRoot, escapedScope, "cgroup.procs"), "5101\n")
	writeFakeProc(t, procRoot, "5101", "1001", "conmon", "conmon\x00--cid\x00outside77\x00", escapedScope)

	sysd := newFakeSystemd(unitDir, "")
	u := resourcelimits.New(resourcelimits.Options{
		OS:               platform.Linux,
		UID:              1001,
		UserUnitDir:      unitDir,
		DockerConfigPath: filepath.Join(tmp, "docker", "daemon.json"),
		PodmanConfDir:    filepath.Join(tmp, "containers.conf.d"),
		Runner:           sysd,
		ProcRoot:         procRoot,
		CgroupRoot:       cgRoot,
		Owner:            &contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
	})

	plan, err := u.Plan(context.Background(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	tx := newMemTx()
	tx.runFunc = func(ctx context.Context, cmd contract.Command) (contract.CommandResult, error) {
		res, err := sysd.Run(ctx, platform.ExecSpec{Argv: cmd.Argv})
		return contract.CommandResult{ExitCode: res.ExitCode}, err
	}
	if err := u.Apply(context.Background(), tx, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	res, err := u.Verify(context.Background(), plan)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Outcome != contract.OutcomeDeferred {
		t.Fatalf("expected Verify outcome deferred for pre-existing escaped container scope awaiting transition, got %s (%+v)", res.Outcome, res.Checks)
	}
	var foundCheck bool
	for _, ch := range res.Checks {
		if ch.Name == resourcelimits.CheckContainerCgroupVerify && !ch.OK && strings.Contains(ch.Detail, "libpod-outside77.scope") && strings.Contains(ch.Detail, "podman stop") {
			foundCheck = true
		}
	}
	if !foundCheck {
		t.Fatalf("expected CheckContainerCgroupVerify failure naming libpod-outside77.scope and transition sequence, got %+v", res.Checks)
	}
}

func TestAC5JourneyLinuxDesktopRootlessDockerPreviewApplyRevert(t *testing.T) {
	t.Parallel()

	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // directory requires execute bit for engine private dir check
		t.Fatal(err)
	}
	fsRoot := filepath.Join(tmp, "rootfs")
	stateDir := filepath.Join(tmp, "state")
	procRoot := filepath.Join(tmp, "proc")
	cgRoot := filepath.Join(tmp, "cgroup")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Pre-create /etc/systemd/user and sibling vendor drop-in inside fsRoot.
	unitDir := linux.DefaultUserUnitDir
	siblingPath := filepath.Join(fsRoot, unitDir, "wireplumber.service.d", "10-distro.conf")
	writeTestFile(t, siblingPath, "[Service]\nEnvironment=DISTRO=1\n")

	// Pre-existing pipewire drop-in and rootless Docker daemon.json under target user ~/.config to verify FileTx.ReadBackup restores both byte-for-byte.
	userHome := "/srv/lab-user"
	rootlessDockerCfg := linux.RootlessDockerDaemonConfigPath(userHome, "")
	rootlessPodmanDir := linux.RootlessPodmanConfDir(userHome, "")
	existingPipewire := filepath.Join(fsRoot, unitDir, "pipewire.service.d", linux.DropInFileName)
	origPipewire := []byte("[Service]\nMemoryHigh=192M\n")
	writeTestFile(t, existingPipewire, string(origPipewire))
	existingDockerCfg := filepath.Join(fsRoot, rootlessDockerCfg)
	origDockerCfg := []byte("{\n  \"log-driver\": \"json-file\"\n}\n")
	writeTestFile(t, existingDockerCfg, string(origDockerCfg))

	// H2: Start with BOTH rootless Docker and Podman running OUTSIDE agent-work.slice (in app.slice).
	sliceRel := "/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice"
	appSliceDockerCG := "/user.slice/user-1001.slice/user@1001.service/app.slice/docker.service/docker-before01.scope"
	appSlicePodmanCG := "/user.slice/user-1001.slice/user@1001.service/app.slice/libpod-before02.scope"
	writeTestFile(t, filepath.Join(cgRoot, "cgroup.controllers"), "cpu memory pids\n")
	writeTestFile(t, filepath.Join(cgRoot, sliceRel, "cgroup.controllers"), "cpu memory pids\n")
	writeTestFile(t, filepath.Join(cgRoot, sliceRel, "memory.max"), "42949672960\n")
	writeTestFile(t, filepath.Join(cgRoot, sliceRel, "memory.current"), "1073741824\n")
	writeTestFile(t, filepath.Join(cgRoot, appSliceDockerCG, "cgroup.procs"), "6101\n")
	writeTestFile(t, filepath.Join(cgRoot, appSlicePodmanCG, "cgroup.procs"), "6102\n")
	writeFakeProc(t, procRoot, "6101", "1001", "containerd-shim", "containerd-shim-runc-v2\x00", appSliceDockerCG)
	writeFakeProc(t, procRoot, "6102", "1001", "conmon", "conmon\x00--cid\x00before02\x00", appSlicePodmanCG)

	sysd := newFakeSystemd(unitDir, fsRoot)
	sysd.usages["pipewire.service"] = "LoadState=loaded\nActiveState=active\nMemoryCurrent=18874368\nCPUUsageNSec=200000000\n"
	sysd.usages["pipewire-pulse.service"] = "LoadState=loaded\nActiveState=active\nMemoryCurrent=12582912\nCPUUsageNSec=150000000\n"
	sysd.usages["wireplumber.service"] = "LoadState=loaded\nActiveState=active\nMemoryCurrent=25165824\nCPUUsageNSec=400000000\n"
	sysd.usages["ibus-daemon.service"] = "LoadState=loaded\nActiveState=active\nMemoryCurrent=10485760\nCPUUsageNSec=100000000\n"
	sysd.usages["xdg-desktop-portal.service"] = "LoadState=loaded\nActiveState=active\nMemoryCurrent=20971520\nCPUUsageNSec=300000000\n"

	u := resourcelimits.New(resourcelimits.Options{
		OS:          platform.Linux,
		Scope:       contract.ScopeUser,
		UID:         1001,
		UserHome:    userHome,
		UserUnitDir: unitDir,
		FSRoot:      fsRoot,
		Runner:      sysd,
		ProcRoot:    procRoot,
		CgroupRoot:  cgRoot,
		Owner:       &contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
	})

	// Step 1: Preview.
	plan, report, err := u.PlanDetail(context.Background(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
	})
	if err != nil {
		t.Fatalf("journey PlanDetail: %v", err)
	}
	t.Logf("JOURNEY PREVIEW: %d desktop helper ceilings, %d container services", len(report.DesktopServices), len(report.ContainerServices))
	for _, s := range report.DesktopServices {
		t.Logf("  helper %-28s normal=%-12s ceiling=(MemoryHigh=%s MemoryMax=%s CPUQuota=%s Restart=%s)",
			s.Unit, s.NormalUse, s.MemoryHigh, s.MemoryMax, s.CPUQuota, s.Restart)
	}
	var sawDockerTransition, sawPodmanTransition bool
	for _, c := range report.ContainerServices {
		t.Logf("  container %-25s -> Slice=%s config=%s transition=%t", c.Unit, c.Slice, c.ConfigPath, c.NeedsRestartTransition)
		if c.Unit == "docker.service" && c.NeedsRestartTransition && strings.Contains(c.TransitionNote, "docker stop") && strings.Contains(c.TransitionNote, "systemctl --user restart docker.service") && c.ConfigPath == rootlessDockerCfg {
			sawDockerTransition = true
		}
		if c.Unit == "podman.service" && c.NeedsRestartTransition && strings.Contains(c.TransitionNote, "podman stop") && strings.Contains(c.TransitionNote, "systemctl --user restart podman.service") && c.ConfigPath == filepath.Join(rootlessPodmanDir, linux.DropInFileName) {
			sawPodmanTransition = true
		}
	}
	if !sawDockerTransition || !sawPodmanTransition {
		t.Fatalf("expected preview to report rootless paths and stop/recreate transition for both Docker and Podman: %+v", report.ContainerServices)
	}

	// Step 2: Apply while old Docker and Podman workloads still run in app.slice.
	// Engine must keep applied drop-ins & rootless configs (OutcomeDeferred -> exit 3, NO rollback!).
	table := platformtest.NewProcessTable("boot-journey")
	cont := platformtest.NewContainment(table)
	eng, err := engine.New(engine.Options{
		Root:        fsRoot,
		JournalDir:  stateDir,
		HostLock:    filepath.Join(tmp, "host.lock"),
		Scope:       contract.ScopeUser,
		Containment: cont,
		Inspector:   table.Inspector(table.Spawn()),
		LookupEnv:   func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	if err := eng.Apply(context.Background(), u, plan); !errors.Is(err, engine.ErrVerifyDeferred) {
		t.Fatalf("expected Apply while old containers remain in app.slice to return ErrVerifyDeferred (preserving drop-ins), got %v", err)
	}
	receipt := readLatestReceipt(t, stateDir)
	t.Logf("JOURNEY APPLY: run_id=%s outcome=%s changes=%d", receipt.RunID, receipt.Outcome, len(receipt.Changes))
	if receipt.Outcome != contract.OutcomeDeferred {
		t.Fatalf("receipt.Outcome = %s, want deferred", receipt.Outcome)
	}

	// Confirm Docker & Podman drop-ins and per-account rootless configs survived verification on disk.
	dockerDropIn := filepath.Join(fsRoot, unitDir, "docker.service.d", linux.DropInFileName)
	dockerBytes, err := os.ReadFile(dockerDropIn) //nolint:gosec // test temp dir
	if err != nil || !strings.Contains(string(dockerBytes), "Slice=agent-work.slice") {
		t.Fatalf("docker drop-in = %q err=%v", string(dockerBytes), err)
	}
	appliedDaemonJSON, err := os.ReadFile(existingDockerCfg) //nolint:gosec // test temp dir
	if err != nil || !strings.Contains(string(appliedDaemonJSON), `"cgroup-parent": "agent-work.slice"`) || !strings.Contains(string(appliedDaemonJSON), `"log-driver": "json-file"`) {
		t.Fatalf("applied rootless daemon.json = %q err=%v", string(appliedDaemonJSON), err)
	}
	podmanConfPath := filepath.Join(fsRoot, rootlessPodmanDir, linux.DropInFileName)
	appliedPodmanConf, err := os.ReadFile(podmanConfPath) //nolint:gosec // test temp dir
	if err != nil || !strings.Contains(string(appliedPodmanConf), `cgroup_manager = "systemd"`) || !strings.Contains(string(appliedPodmanConf), `cgroups = "enabled"`) {
		t.Fatalf("applied rootless containers.conf drop-in = %q err=%v", string(appliedPodmanConf), err)
	}
	if strings.Contains(string(appliedPodmanConf), "cgroup_parent") {
		t.Fatalf("applied rootless containers.conf drop-in must not contain unsupported cgroup_parent:\n%s", string(appliedPodmanConf))
	}

	// Step 3: Person executes stop/restart/recreate for BOTH Docker and Podman.
	for _, old := range []string{
		filepath.Join(cgRoot, appSliceDockerCG),
		filepath.Join(cgRoot, appSlicePodmanCG),
		filepath.Join(procRoot, "6101"),
		filepath.Join(procRoot, "6102"),
	} {
		if err := os.RemoveAll(old); err != nil {
			t.Fatal(err)
		}
	}
	// Derive new Docker placement from applied daemon.json and Podman placement
	// from the supported runtime --cgroup-parent option injected before the image.
	var daemonCfg map[string]any
	if err := json.Unmarshal(appliedDaemonJSON, &daemonCfg); err != nil {
		t.Fatalf("parse rootless daemon.json: %v", err)
	}
	dockerParent, _ := daemonCfg["cgroup-parent"].(string)
	newDockerCG := linux.AuthoritativeUserSlicePath(1001, dockerParent) + "/docker.service/docker-new02.scope"
	writeTestFile(t, filepath.Join(cgRoot, newDockerCG, "cgroup.procs"), "6202\n")
	writeFakeProc(t, procRoot, "6202", "1001", "containerd-shim", "containerd-shim-runc-v2\x00", newDockerCG)

	// Launch the Podman container through the real RunAgentJob execution path (with
	// global --config option and a payload containing --cgroup-parent) and derive
	// the simulated cgroup scope strictly from the executed runtime argv, not preview.
	var executedPodmanArgv []string
	var executedPodmanParent string
	jobRunner := platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if len(argv) >= 4 && argv[1] == "--user" && argv[2] == "show" && argv[len(argv)-1] == linux.AgentWorkSlice {
			return platform.ExecResult{Stdout: "LoadState=loaded\nActiveState=active\n"}, nil
		}
		executedPodmanArgv = slices.Clone(argv)
		runIdx := slices.Index(argv, "run")
		imgIdx := slices.Index(argv, "example")
		if runIdx < 0 || imgIdx <= runIdx {
			return platform.ExecResult{ExitCode: 1, Stderr: "missing run/image in executed argv"}, nil
		}
		var runtimeParent string
		for _, arg := range argv[runIdx+1 : imgIdx] {
			if val, ok := strings.CutPrefix(arg, "--cgroup-parent="); ok {
				runtimeParent = val
			}
		}
		if runtimeParent == "" {
			return platform.ExecResult{ExitCode: 1, Stderr: "missing runtime --cgroup-parent before image in executed podman argv"}, nil
		}
		executedPodmanParent = runtimeParent
		newPodmanCG := linux.AuthoritativeUserSlicePath(1001, runtimeParent) + "/libpod-new03.scope"
		writeTestFile(t, filepath.Join(cgRoot, newPodmanCG, "cgroup.procs"), "6203\n")
		writeFakeProc(t, procRoot, "6203", "1001", "conmon", "conmon\x00--cid\x00new03\x00", newPodmanCG)
		return platform.ExecResult{ExitCode: 0}, nil
	})
	jobUnit := resourcelimits.New(resourcelimits.Options{
		OS:               platform.Linux,
		Scope:            contract.ScopeRoot,
		UID:              1001,
		UserUnitDir:      unitDir,
		DockerConfigPath: rootlessDockerCfg,
		PodmanConfDir:    rootlessPodmanDir,
		FSRoot:           fsRoot,
		Runner:           jobRunner,
		ProcRoot:         procRoot,
		CgroupRoot:       cgRoot,
	})
	jobRes, err := jobUnit.RunAgentJob(context.Background(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
	}, resourcelimits.JobRequest{
		Command: []string{"podman", "--config", "/tmp/podman-auth", "run", "--rm", "example", "echo", "--cgroup-parent=other.slice"},
	})
	if err != nil || !jobRes.InSlice || jobRes.Exec.ExitCode != 0 {
		t.Fatalf("RunAgentJob(podman): res=%+v err=%v argv=%v", jobRes, err, executedPodmanArgv)
	}
	if !slices.Contains(executedPodmanArgv, "--slice=agent-work.slice") {
		t.Fatalf("executed podman argv missing --slice=agent-work.slice: %v", executedPodmanArgv)
	}
	if executedPodmanParent != linux.AgentWorkSlice {
		t.Fatalf("executed podman runtime --cgroup-parent = %q, want %q (argv=%v)", executedPodmanParent, linux.AgentWorkSlice, executedPodmanArgv)
	}

	postLaunchRes, err := u.Verify(context.Background(), plan)
	if err != nil || postLaunchRes.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify after launching new Docker and Podman payloads = (%+v, %v), want verified", postLaunchRes, err)
	}

	// Step 4: Revert inside a real engine transaction (uses real contract.FileTx.ReadBackup & ReplaceFile)
	// and verify revert postconditions directly.
	if err := eng.Apply(context.Background(), revertStep{Unit: u, receipt: receipt, fsRoot: fsRoot, unitDir: unitDir, origPipewire: origPipewire, origDockerCfg: origDockerCfg, dockerCfgPath: rootlessDockerCfg}, contract.Plan{Unit: u.ID()}); err != nil {
		t.Fatalf("engine.Revert: %v", err)
	}
	revReceipt := readLatestReceipt(t, stateDir)
	t.Logf("JOURNEY REVERT: run_id=%s outcome=%s", revReceipt.RunID, revReceipt.Outcome)

	// Confirm earlier state: created drop-ins gone, replaced pipewire drop-in and daemon.json restored byte-for-byte, sibling untouched.
	if _, err := os.Stat(dockerDropIn); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("docker drop-in still exists after revert: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fsRoot, unitDir, "wireplumber.service.d", linux.DropInFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wireplumber drop-in still exists after revert: %v", err)
	}
	restoredPipewire, err := os.ReadFile(existingPipewire) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(restoredPipewire, origPipewire) {
		t.Fatalf("pipewire drop-in after revert = %q err=%v, want %q", string(restoredPipewire), err, string(origPipewire))
	}
	restoredDaemonJSON, err := os.ReadFile(existingDockerCfg) //nolint:gosec // test temp dir
	if err != nil || !bytes.Equal(restoredDaemonJSON, origDockerCfg) {
		t.Fatalf("daemon.json after revert = %q err=%v, want %q", string(restoredDaemonJSON), err, string(origDockerCfg))
	}
	if strings.Contains(string(restoredDaemonJSON), "cgroup-parent") {
		t.Fatalf("restored daemon.json still contains cgroup-parent: %s", restoredDaemonJSON)
	}
	siblingAfter, err := os.ReadFile(siblingPath) //nolint:gosec // test temp dir
	if err != nil || string(siblingAfter) != "[Service]\nEnvironment=DISTRO=1\n" {
		t.Fatalf("sibling drop-in after revert = %q err=%v", string(siblingAfter), err)
	}
	st, err := u.Status(context.Background())
	if err != nil {
		t.Fatalf("Status after revert: %v", err)
	}
	if st.Applied {
		t.Fatalf("expected Applied=false after revert, got %+v", st)
	}
}

type revertStep struct {
	*resourcelimits.Unit
	receipt       contract.Receipt
	fsRoot        string
	unitDir       string
	origPipewire  []byte
	origDockerCfg []byte
	dockerCfgPath string
}

func (s revertStep) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return s.Revert(ctx, tx, s.receipt)
}

func (s revertStep) Verify(ctx context.Context, _ contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, err
	}
	// Verify real post-revert filesystem postconditions directly.
	if _, err := os.Stat(filepath.Join(s.fsRoot, s.unitDir, "docker.service.d", linux.DropInFileName)); !errors.Is(err, os.ErrNotExist) {
		return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeFailed}, nil
	}
	gotPW, err := os.ReadFile(filepath.Join(s.fsRoot, s.unitDir, "pipewire.service.d", linux.DropInFileName)) //nolint:gosec // test fixture
	if err != nil || !bytes.Equal(gotPW, s.origPipewire) {
		return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeFailed}, nil
	}
	gotDC, err := os.ReadFile(filepath.Join(s.fsRoot, s.dockerCfgPath)) //nolint:gosec // test fixture
	if err != nil || !bytes.Equal(gotDC, s.origDockerCfg) {
		return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeFailed}, nil
	}
	return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeVerified}, nil
}

func readLatestReceipt(t *testing.T, journalDir string) contract.Receipt {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(journalDir, "record.json")) //nolint:gosec // test journal dir
	if err != nil {
		t.Fatalf("read record.json: %v", err)
	}
	var rec struct {
		RunID contract.RunID `json:"run_id"`
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("decode record.json: %v", err)
	}
	rData, err := os.ReadFile(filepath.Join(journalDir, "receipts", string(rec.RunID)+".json")) //nolint:gosec // test journal dir
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var r contract.Receipt
	if err := json.Unmarshal(rData, &r); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	return r
}

func TestRevertSecurityAndIdempotencyEdgeCases(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	unitDir := filepath.Join(tmp, "systemd-user")
	sysd := newFakeSystemd(unitDir, "")
	u := resourcelimits.New(resourcelimits.Options{
		OS:          platform.Linux,
		UID:         1001,
		UserUnitDir: unitDir,
		Runner:      sysd,
		ProcRoot:    filepath.Join(tmp, "proc"),
		CgroupRoot:  filepath.Join(tmp, "cgroup"),
		Owner:       &contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
	})

	t.Run("empty RunID is refused", func(t *testing.T) {
		t.Parallel()
		err := u.Revert(context.Background(), newMemTx(), contract.Receipt{
			Unit:    contract.UnitResourceLimits,
			Outcome: contract.OutcomeVerified,
		})
		if !errors.Is(err, resourcelimits.ErrInvalidConfig) {
			t.Fatalf("error = %v, want ErrInvalidConfig", err)
		}
	})

	t.Run("undeclared target in receipt is refused", func(t *testing.T) {
		t.Parallel()
		err := u.Revert(context.Background(), newMemTx(), contract.Receipt{
			RunID:   "run-undeclared",
			Unit:    contract.UnitResourceLimits,
			Outcome: contract.OutcomeVerified,
			Changes: []contract.AppliedChange{
				{Change: contract.Change{Target: "/etc/passwd", Action: contract.ActionCreate}},
			},
		})
		if !errors.Is(err, contract.ErrUndeclaredTarget) {
			t.Fatalf("error = %v, want ErrUndeclaredTarget", err)
		}
	})

	t.Run("backup digest mismatch is refused", func(t *testing.T) {
		t.Parallel()
		dropIn := filepath.Join(unitDir, "pipewire.service.d", linux.DropInFileName)
		writeTestFile(t, dropIn, "after-bytes\n")
		tx := newMemTx()
		tx.backups["bak-tampered"] = []byte("tampered-bytes\n")
		err := u.Revert(context.Background(), tx, contract.Receipt{
			RunID:   "run-tampered",
			Unit:    contract.UnitResourceLimits,
			Outcome: contract.OutcomeVerified,
			Changes: []contract.AppliedChange{
				{
					Change: contract.Change{
						Target: dropIn,
						Action: contract.ActionReplace,
						Before: sha256Hex([]byte("original-bytes\n")),
						After:  sha256Hex([]byte("after-bytes\n")),
					},
					Backup: "bak-tampered",
				},
			},
		})
		if !errors.Is(err, resourcelimits.ErrChecksumMismatch) {
			t.Fatalf("error = %v, want ErrChecksumMismatch", err)
		}
	})

	t.Run("repeat apply with ActionNone still reloads systemd", func(t *testing.T) {
		t.Parallel()
		localTmp := t.TempDir()
		localUnitDir := filepath.Join(localTmp, "systemd-user")
		localSysd := newFakeSystemd(localUnitDir, "")
		localUnit := resourcelimits.New(resourcelimits.Options{
			OS:               platform.Linux,
			UID:              1001,
			UserUnitDir:      localUnitDir,
			DockerConfigPath: filepath.Join(localTmp, "docker", "daemon.json"),
			PodmanConfDir:    filepath.Join(localTmp, "containers.conf.d"),
			Runner:           localSysd,
			ProcRoot:         filepath.Join(localTmp, "proc"),
			CgroupRoot:       filepath.Join(localTmp, "cgroup"),
			Owner:            &contract.Owner{UID: os.Getuid(), GID: os.Getgid()},
		})
		in := contract.Inputs{Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"}}
		p1, err := localUnit.Plan(context.Background(), in)
		if err != nil {
			t.Fatalf("Plan 1: %v", err)
		}
		tx1 := newMemTx()
		tx1.runFunc = func(ctx context.Context, cmd contract.Command) (contract.CommandResult, error) {
			res, err := localSysd.Run(ctx, platform.ExecSpec{Argv: cmd.Argv})
			return contract.CommandResult{ExitCode: res.ExitCode}, err
		}
		if err := localUnit.Apply(context.Background(), tx1, p1); err != nil {
			t.Fatalf("Apply 1: %v", err)
		}
		p2, err := localUnit.Plan(context.Background(), in)
		if err != nil {
			t.Fatalf("Plan 2: %v", err)
		}
		for _, ch := range p2.Changes {
			if ch.Action != contract.ActionNone {
				t.Fatalf("repeat plan expected ActionNone for %s, got %s", ch.Target, ch.Action)
			}
		}
		reloadsBefore := localSysd.reloads
		tx2 := newMemTx()
		tx2.runFunc = func(ctx context.Context, cmd contract.Command) (contract.CommandResult, error) {
			res, err := localSysd.Run(ctx, platform.ExecSpec{Argv: cmd.Argv})
			return contract.CommandResult{ExitCode: res.ExitCode}, err
		}
		if err := localUnit.Apply(context.Background(), tx2, p2); err != nil {
			t.Fatalf("Apply 2: %v", err)
		}
		if localSysd.reloads != reloadsBefore+1 {
			t.Fatalf("expected daemon-reload on ActionNone repeat apply, reloads=%d before=%d", localSysd.reloads, reloadsBefore)
		}
	})

	t.Run("desktop_service_ceilings opt-out skips desktop helpers", func(t *testing.T) {
		t.Parallel()
		localTmp := t.TempDir()
		localUnitDir := filepath.Join(localTmp, "systemd-user")
		localUnit := resourcelimits.New(resourcelimits.Options{
			OS:               platform.Linux,
			UID:              1001,
			UserUnitDir:      localUnitDir,
			DockerConfigPath: filepath.Join(localTmp, "docker", "daemon.json"),
			PodmanConfDir:    filepath.Join(localTmp, "containers.conf.d"),
			Runner:           newFakeSystemd(localUnitDir, ""),
			ProcRoot:         filepath.Join(localTmp, "proc"),
			CgroupRoot:       filepath.Join(localTmp, "cgroup"),
		})
		plan, rep, err := localUnit.PlanDetail(context.Background(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: platform.Linux, Arch: "amd64"},
			Config: map[contract.ConfigKey]string{
				resourcelimits.KeyDesktopServiceCeilings: "false",
			},
		})
		if err != nil {
			t.Fatalf("PlanDetail: %v", err)
		}
		if rep.DesktopCeilingsEnabled || len(rep.DesktopServices) != 0 {
			t.Fatalf("expected no desktop ceilings when opted out, got %+v", rep)
		}
		if len(rep.ContainerServices) != 2 || len(plan.Changes) != 4 {
			t.Fatalf("expected 2 container services and 4 container changes (2 drop-ins + 2 runtime configs) when desktop ceilings opted out, got %d / %d", len(rep.ContainerServices), len(plan.Changes))
		}
	})
}
