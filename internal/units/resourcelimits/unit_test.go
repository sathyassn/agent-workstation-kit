package resourcelimits_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

type funcRunner func(context.Context, platform.ExecSpec) (platform.ExecResult, error)

func (f funcRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}

type fakeDarwinHost struct {
	mu       sync.Mutex
	maxFiles string
	maxProc  string
	ramBytes string
	cpus     string
	pressure string
}

func newFakeDarwinHost() *fakeDarwinHost {
	return &fakeDarwinHost{
		maxFiles: "256 unlimited",
		maxProc:  "2666 4000",
		ramBytes: "68719476736", // 64 GiB
		cpus:     "12",
		pressure: "1",
	}
}

func (h *fakeDarwinHost) runner() platform.CommandRunner {
	return funcRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		switch spec.Argv[0] {
		case "/bin/launchctl":
			if len(spec.Argv) == 3 && spec.Argv[1] == "limit" {
				if spec.Argv[2] == "maxfiles" {
					return platform.ExecResult{Stdout: "\tmaxfiles    " + strings.ReplaceAll(h.maxFiles, " ", "          ") + "\n"}, nil
				}
				if spec.Argv[2] == "maxproc" {
					return platform.ExecResult{Stdout: "\tmaxproc     " + strings.ReplaceAll(h.maxProc, " ", "           ") + "\n"}, nil
				}
			}
			if len(spec.Argv) == 5 && spec.Argv[1] == "limit" {
				if spec.Argv[2] == "maxfiles" {
					h.maxFiles = spec.Argv[3] + " " + spec.Argv[4]
					return platform.ExecResult{}, nil
				}
				if spec.Argv[2] == "maxproc" {
					h.maxProc = spec.Argv[3] + " " + spec.Argv[4]
					return platform.ExecResult{}, nil
				}
			}
		case "/usr/sbin/sysctl":
			switch spec.Argv[len(spec.Argv)-1] {
			case "hw.memsize":
				return platform.ExecResult{Stdout: h.ramBytes + "\n"}, nil
			case "hw.logicalcpu":
				return platform.ExecResult{Stdout: h.cpus + "\n"}, nil
			case "kern.memorystatus_vm_pressure_level":
				return platform.ExecResult{Stdout: h.pressure + "\n"}, nil
			}
		}
		return platform.ExecResult{ExitCode: 1, Stderr: "unsupported fake command"}, nil
	})
}

type fakeTx struct {
	root             string
	changes          []contract.AppliedChange
	fileBackups      map[contract.BackupRef][]byte
	stateBackups     map[contract.BackupRef]map[contract.StateKey]contract.State
	readFileBackups  map[contract.BackupRef][]byte
	readStateBackups map[contract.BackupRef]map[contract.StateKey]contract.State
	events           []contract.Event
	failAfterOps     int
	opCount          int
}

func newFakeTx(root string) *fakeTx {
	return &fakeTx{
		root:         root,
		fileBackups:  map[contract.BackupRef][]byte{},
		stateBackups: map[contract.BackupRef]map[contract.StateKey]contract.State{},
	}
}

func (f *fakeTx) real(path string) string {
	return filepath.Join(f.root, filepath.FromSlash(strings.TrimPrefix(path, "/")))
}

func (f *fakeTx) WriteFile(_ context.Context, path string, data []byte, perm fs.FileMode, _ contract.Owner) error {
	f.opCount++
	if f.failAfterOps > 0 && f.opCount > f.failAfterOps {
		return errors.New("injected write failure")
	}
	target := f.real(path)
	var beforeDigest contract.Digest
	action := contract.ActionCreate
	var backupRef contract.BackupRef
	if old, err := os.ReadFile(target); err == nil { //nolint:gosec // test root path
		action = contract.ActionReplace
		beforeDigest = sha256Hex(old)
		backupRef = contract.BackupRef("bak-file-" + path)
		f.fileBackups[backupRef] = old
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(target, data, perm); err != nil {
		return err
	}
	f.changes = append(f.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: path,
			Action: action,
			Before: beforeDigest,
			After:  sha256Hex(data),
			Risk:   contract.RiskMedium,
		},
		Backup: backupRef,
	})
	return nil
}

func (f *fakeTx) RenderTemplate(context.Context, string, contract.TemplateID, contract.TemplateVars, fs.FileMode, contract.Owner) error {
	return nil
}

func (f *fakeTx) EnsureBlock(context.Context, string, contract.ManagedBlock) error { return nil }
func (f *fakeTx) RemoveBlock(context.Context, string, contract.BlockID) error      { return nil }

func (f *fakeTx) Remove(_ context.Context, path string) error {
	f.opCount++
	if f.failAfterOps > 0 && f.opCount > f.failAfterOps {
		return errors.New("injected remove failure")
	}
	if err := os.Remove(f.real(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (f *fakeTx) Package(context.Context, contract.PackageState) error     { return nil }
func (f *fakeTx) Service(context.Context, contract.ServiceState) error     { return nil }
func (f *fakeTx) UserGroup(context.Context, contract.UserGroupState) error { return nil }
func (f *fakeTx) Check(context.Context, contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{}, nil
}

func (f *fakeTx) Emit(e contract.Event) { f.events = append(f.events, e) }

func (f *fakeTx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	f.opCount++
	if f.failAfterOps > 0 && f.opCount > f.failAfterOps {
		return errors.New("injected setstate failure")
	}
	before, err := p.Read(ctx, key)
	if err != nil {
		return err
	}
	if err := p.Write(ctx, key, want); err != nil {
		return err
	}
	ref := contract.BackupRef("bak-state-" + string(key))
	if f.stateBackups[ref] == nil {
		f.stateBackups[ref] = map[contract.StateKey]contract.State{}
	}
	f.stateBackups[ref][key] = before
	f.changes = append(f.changes, contract.AppliedChange{
		Change: contract.Change{
			Target: string(key),
			Action: contract.ActionSet,
			Before: sha256Hex([]byte(before.Value)),
			After:  sha256Hex([]byte(want.Value)),
			Risk:   contract.RiskMedium,
		},
		Backup: ref,
	})
	return nil
}

func (f *fakeTx) Run(context.Context, contract.Command) (contract.CommandResult, error) {
	return contract.CommandResult{}, nil
}

func (f *fakeTx) Backup(ref contract.BackupRef) ([]byte, bool) {
	if f.readFileBackups != nil {
		b, ok := f.readFileBackups[ref]
		return b, ok
	}
	b, ok := f.fileBackups[ref]
	return b, ok
}

func (f *fakeTx) StateBackup(ref contract.BackupRef, key contract.StateKey) (contract.State, bool) {
	src := f.stateBackups
	if f.readStateBackups != nil {
		src = f.readStateBackups
	}
	m, ok := src[ref]
	if !ok {
		return contract.State{}, false
	}
	st, ok := m[key]
	return st, ok
}

func sha256Hex(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func TestMacOSPlanShowsAppliedLimitsAndRecordedGap(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	host := newFakeDarwinHost()
	u := resourcelimits.New(resourcelimits.Options{
		Root:   t.TempDir(),
		Runner: host.runner(),
	})
	plan, detail, err := u.PlanDetailed(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "darwin", Arch: "arm64", OSVersion: "15.2"},
		Config:   map[contract.ConfigKey]string{},
	})
	if err != nil {
		t.Fatalf("PlanDetailed(darwin): %v", err)
	}
	if plan.Unit != contract.UnitResourceLimits {
		t.Fatalf("plan.Unit = %q, want resource-limits", plan.Unit)
	}
	if len(plan.Changes) != 5 {
		t.Fatalf("len(plan.Changes) = %d, want 5 (3 files + 2 launchd limits)", len(plan.Changes))
	}

	plain := resourcelimits.FormatPlanPlain(plan, detail)
	for _, want := range []string{
		"maxfiles",
		"65536",
		"524288",
		"maxproc",
		"2048",
		"4096",
		"utility",
		"nice 5",
		"Background",
		"no per-group memory ceiling",
		"agent-work-shell",
		"[approximate]",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("macOS plan output missing %q:\n%s", want, plain)
		}
	}
	if len(detail.CapabilityGaps) == 0 {
		t.Fatal("expected recorded capability gap on macOS")
	}
	if detail.Handover == nil {
		t.Fatal("expected agent-manager shell hand-over in macOS plan detail")
	}
}

func TestMacOSOverridesAndOptOutsReflectedInPlan(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	host := newFakeDarwinHost()
	u := resourcelimits.New(resourcelimits.Options{
		Root:   t.TempDir(),
		Runner: host.runner(),
	})
	plan, detail, err := u.PlanDetailed(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "darwin", Arch: "arm64", OSVersion: "15.2"},
		Config: map[contract.ConfigKey]string{
			"resources.macos_qos":                      "background",
			"resources.macos_nice":                     "0",
			"resources.macos_launchd_process_type":     "Standard",
			"resources.macos_pressure_warn_action":     "none",
			"resources.macos_pressure_critical_action": "none",
		},
	})
	if err != nil {
		t.Fatalf("PlanDetailed with opt-outs: %v", err)
	}
	if len(plan.NonDefaults) != 5 {
		t.Fatalf("NonDefaults = %v, want 5 overrides", plan.NonDefaults)
	}
	plain := resourcelimits.FormatPlanPlain(plan, detail)
	for _, want := range []string{"background", "nice 0 (renicing disabled)", "Standard", "[override]"} {
		if !strings.Contains(plain, want) {
			t.Errorf("overridden plan missing %q:\n%s", want, plain)
		}
	}
}

func TestMacOSApplyVerifyRevertAndInterruptedRevertResume(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	root := t.TempDir()
	host := newFakeDarwinHost()
	u := resourcelimits.New(resourcelimits.Options{
		Root:   root,
		Runner: host.runner(),
	})

	// Seed one pre-existing plist to exercise ActionReplace + backup restoration.
	existingPolicy := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(resourcelimits.MacOSAgentServicePolicyPath, "/")))
	if err := os.MkdirAll(filepath.Dir(existingPolicy), 0o750); err != nil {
		t.Fatal(err)
	}
	const priorPolicy = "<plist>old</plist>\n"
	if err := os.WriteFile(existingPolicy, []byte(priorPolicy), 0o600); err != nil {
		t.Fatal(err)
	}

	plan, err := u.Plan(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "darwin", Arch: "arm64", OSVersion: "15.2"},
		Config:   map[contract.ConfigKey]string{},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	tx := newFakeTx(root)
	if err := u.Apply(ctx, tx, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	ver, err := u.Verify(ctx, plan)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if ver.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify outcome = %s, checks = %+v", ver.Outcome, ver.Checks)
	}

	status, err := u.Status(ctx)
	if err != nil || !status.Applied || len(status.Drift) != 0 {
		t.Fatalf("Status after apply = (%+v, %v)", status, err)
	}

	receipt := contract.Receipt{
		RunID:      "run-apply-1",
		Unit:       u.ID(),
		PlanDigest: plan.Digest,
		Changes:    tx.changes,
		Outcome:    contract.OutcomeVerified,
	}

	// Interrupted revert: fail after 2 undo operations, then resume to completion.
	interruptedTx := newFakeTx(root)
	interruptedTx.readFileBackups = tx.fileBackups
	interruptedTx.readStateBackups = tx.stateBackups
	interruptedTx.failAfterOps = 2
	if err := u.Revert(ctx, interruptedTx, receipt); err == nil {
		t.Fatal("expected injected failure during interrupted revert")
	}

	resumeTx := newFakeTx(root)
	resumeTx.readFileBackups = tx.fileBackups
	resumeTx.readStateBackups = tx.stateBackups
	if err := u.Revert(ctx, resumeTx, receipt); err != nil {
		t.Fatalf("resumed Revert failed: %v", err)
	}

	// Verify everything returned to its exact pre-apply state.
	restoredPolicy, err := os.ReadFile(existingPolicy) //nolint:gosec // test temp root path
	if err != nil || string(restoredPolicy) != priorPolicy {
		t.Fatalf("restored policy = (%q, %v), want %q", string(restoredPolicy), err, priorPolicy)
	}
	wrapperPath := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(resourcelimits.MacOSAgentWorkShellPath, "/")))
	if _, err := os.Stat(wrapperPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrapper still exists after revert: %v", err)
	}
	if host.maxFiles != "256 unlimited" || host.maxProc != "2666 4000" {
		t.Fatalf("launchd limits not restored: maxfiles=%q maxproc=%q", host.maxFiles, host.maxProc)
	}
}

func TestMacOSRevertRefusesPostApplyDriftWithoutMutating(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	root := t.TempDir()
	host := newFakeDarwinHost()
	u := resourcelimits.New(resourcelimits.Options{Root: root, Runner: host.runner()})

	plan, err := u.Plan(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: "darwin", Arch: "arm64", OSVersion: "15.2"},
		Config:   map[contract.ConfigKey]string{},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	tx := newFakeTx(root)
	if err := u.Apply(ctx, tx, plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Simulate an operator editing the wrapper after apply.
	wrapperPath := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(resourcelimits.MacOSAgentWorkShellPath, "/")))
	if err := os.WriteFile(wrapperPath, []byte("#!/bin/sh\n# operator edit\n"), 0o600); err != nil { //nolint:gosec // test temp root path
		t.Fatal(err)
	}

	receipt := contract.Receipt{
		RunID:      "run-drift-1",
		Unit:       u.ID(),
		PlanDigest: plan.Digest,
		Changes:    tx.changes,
		Outcome:    contract.OutcomeVerified,
	}
	revertTx := newFakeTx(root)
	revertTx.readFileBackups = tx.fileBackups
	revertTx.readStateBackups = tx.stateBackups
	if err := u.Revert(ctx, revertTx, receipt); !errors.Is(err, resourcelimits.ErrPlanDrifted) {
		t.Fatalf("Revert on drifted file = %v, want ErrPlanDrifted", err)
	}
	if revertTx.opCount != 0 {
		t.Fatalf("Revert mutated host (%d ops) despite preflight drift", revertTx.opCount)
	}
}

func TestReserveSizingAtStandardHostSizesAndBaseline(t *testing.T) {
	t.Parallel()

	const gib = int64(1024 * 1024 * 1024)
	for _, tc := range []struct {
		name         string
		ramBytes     int64
		cpus         int
		desktop      bool
		wantMinMaxGB float64
		wantQuota    int
	}{
		{name: "16 GiB 8-core desktop", ramBytes: 16 * gib, cpus: 8, desktop: true, wantMinMaxGB: 7.0, wantQuota: 600},
		{name: "59.5 GiB 16-core desktop", ramBytes: int64(59.5 * float64(gib)), cpus: 16, desktop: true, wantMinMaxGB: 50.0, wantQuota: 1400},
		{name: "60 GiB 2-core headless", ramBytes: 60 * gib, cpus: 2, desktop: false, wantMinMaxGB: 56.0, wantQuota: 100},
		{name: "128 GiB 32-core desktop", ramBytes: 128 * gib, cpus: 32, desktop: true, wantMinMaxGB: 117.0, wantQuota: 3000},
		{name: "512 GiB 128-core headless", ramBytes: 512 * gib, cpus: 128, desktop: false, wantMinMaxGB: 499.0, wantQuota: 12400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, err := resourcelimits.ComputeSizing(resourcelimits.SizingInputs{
				TotalRAMBytes: tc.ramBytes,
				LogicalCPUs:   tc.cpus,
				Desktop:       tc.desktop,
				Approximate:   true,
			})
			if err != nil {
				t.Fatalf("ComputeSizing: %v", err)
			}
			if float64(res.MemoryMaxBytes)/float64(gib) < tc.wantMinMaxGB {
				t.Errorf("MemoryMax = %.2f GiB, want >= %.2f GiB", float64(res.MemoryMaxBytes)/float64(gib), tc.wantMinMaxGB)
			}
			if res.MemoryHighBytes >= res.MemoryMaxBytes {
				t.Errorf("MemoryHigh %d must be below MemoryMax %d", res.MemoryHighBytes, res.MemoryMaxBytes)
			}
			if res.CPUQuotaPercent != tc.wantQuota {
				t.Errorf("CPUQuota = %d%%, want %d%%", res.CPUQuotaPercent, tc.wantQuota)
			}
		})
	}
}

func TestDocsRecordSettingsCLIGapAndManualSteps(t *testing.T) {
	t.Parallel()

	repoRoot := filepath.Join("..", "..", "..")
	sourcesDoc, err := os.ReadFile(filepath.Join(repoRoot, "docs", "11-primary-sources.md")) //nolint:gosec // fixed repo docs path
	if err != nil {
		t.Fatalf("read docs/11-primary-sources.md: %v", err)
	}
	for _, want := range []string{
		"https://github.com/stablyai/orca",
		"no settings CLI",
		"07-security-and-resources.md#agent-manager-terminals",
	} {
		if !strings.Contains(string(sourcesDoc), want) {
			t.Errorf("docs/11-primary-sources.md missing %q (AC-4)", want)
		}
	}

	resDoc, err := os.ReadFile(filepath.Join(repoRoot, "docs", "07-security-and-resources.md")) //nolint:gosec // fixed repo docs path
	if err != nil {
		t.Fatalf("read docs/07-security-and-resources.md: %v", err)
	}
	for _, want := range []string{
		"#### Linux manual step",
		"#### macOS manual step",
		"wskit resource-limits verify-terminal --os linux",
		"wskit resource-limits verify-terminal --os darwin",
		"**Undo:**",
		"TSK-049",
		"### Agent work equivalents on macOS",
	} {
		if !strings.Contains(string(resDoc), want) {
			t.Errorf("docs/07-security-and-resources.md missing %q (AC-5)", want)
		}
	}
}

func TestMacOSPlanOffHostDoesNotInvokeLaunchctl(t *testing.T) {
	t.Parallel()

	// M1: planning darwin with no injected Runner on a non-Mac host must succeed
	// without executing /bin/launchctl, and Apply must refuse the off-Mac plan.
	u := resourcelimits.New(resourcelimits.Options{HostOS: "linux"})
	plan, detail, err := u.PlanDetailed(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "darwin", Arch: "arm64"},
		Config:   map[contract.ConfigKey]string{},
	})
	if err != nil {
		t.Fatalf("off-Mac PlanDetailed(darwin) failed: %v", err)
	}
	if len(plan.Changes) != 5 {
		t.Fatalf("len(plan.Changes) = %d, want 5", len(plan.Changes))
	}
	if detail.Handover == nil {
		t.Fatal("expected hand-over in off-Mac darwin preview")
	}
	if err := u.Apply(t.Context(), newFakeTx(t.TempDir()), plan); !errors.Is(err, resourcelimits.ErrUnsupportedOS) {
		t.Fatalf("Apply(off-Mac preview) = %v, want ErrUnsupportedOS", err)
	}
	if _, err := u.Verify(t.Context(), plan); !errors.Is(err, resourcelimits.ErrUnsupportedOS) {
		t.Fatalf("Verify(off-Mac preview) = %v, want ErrUnsupportedOS", err)
	}
}

func TestMacOSPlanBaselineSnapshotIsInformationalNotP95(t *testing.T) {
	t.Parallel()

	// M3: a single RSS snapshot must not be labelled "p95" and must not be fed
	// into max(role default, x 1.5) (especially when summed RSS exceeds RAM).
	const gib = int64(1024 * 1024 * 1024)
	runner := funcRunner(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		switch spec.Argv[0] {
		case "/bin/launchctl":
			if spec.Argv[2] == "maxfiles" {
				return platform.ExecResult{Stdout: "\tmaxfiles    256            unlimited\n"}, nil
			}
			return platform.ExecResult{Stdout: "\tmaxproc     2666           4000\n"}, nil
		case "/usr/sbin/sysctl":
			if spec.Argv[len(spec.Argv)-1] == "hw.memsize" {
				return platform.ExecResult{Stdout: "17179869184\n"}, nil // 16 GiB
			}
			return platform.ExecResult{Stdout: "8\n"}, nil
		case "/bin/ps":
			// Simulate 20 GiB summed RSS (exceeding 16 GiB RAM due to shared pages)
			// plus agent-01 processes.
			if strings.Contains(strings.Join(spec.Argv, " "), "user=") {
				return platform.ExecResult{Stdout: "root 10485760\nalice 10485760\nagent-01 8388608\n"}, nil
			}
			return platform.ExecResult{Stdout: "10485760\n10485760\n8388608\n"}, nil
		}
		return platform.ExecResult{ExitCode: 1}, nil
	})
	_ = gib
	u := resourcelimits.New(resourcelimits.Options{
		Root:   t.TempDir(),
		Runner: runner,
	})
	plan, detail, err := u.PlanDetailed(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "darwin", Arch: "arm64"},
		Config:   map[contract.ConfigKey]string{"accounts.agent": "agent-01"},
	})
	if err != nil {
		t.Fatalf("PlanDetailed: %v", err)
	}
	plain := resourcelimits.FormatPlanPlain(plan, detail)
	if strings.Contains(plain, "Reserve sizing skipped") {
		t.Fatalf("single RSS snapshot must not break sizing:\n%s", plain)
	}
	if strings.Contains(strings.ToLower(plain), "ps rss (approximate) p95") || strings.Contains(strings.ToLower(plain), "snapshot p95") {
		t.Fatalf("single RSS snapshot must not be labelled p95:\n%s", plain)
	}
	if !strings.Contains(strings.ToLower(plain), "informational") {
		t.Fatalf("expected informational label for single snapshot:\n%s", plain)
	}
	if !strings.Contains(plain, "excluding agent-01") {
		t.Fatalf("expected agent-01 exclusion noted in snapshot source:\n%s", plain)
	}
	// Verify that an explicit doctor-recorded p95 baseline DOES participate in max().
	p95Unit := resourcelimits.New(resourcelimits.Options{
		Root:           t.TempDir(),
		Runner:         runner,
		BaselineBytes:  6 * 1024 * 1024 * 1024, // 6 GiB * 1.5 = 9 GiB > 8 GiB desktop default
		BaselineSource: "doctor non-reclaimable",
	})
	p95Plan, p95Detail, err := p95Unit.PlanDetailed(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "darwin", Arch: "arm64"},
		Config:   map[contract.ConfigKey]string{},
	})
	if err != nil {
		t.Fatalf("PlanDetailed with p95 baseline: %v", err)
	}
	p95Plain := resourcelimits.FormatPlanPlain(p95Plan, p95Detail)
	if !strings.Contains(p95Plain, "doctor non-reclaimable p95 x 1.5 = 9.00 GiB") {
		t.Fatalf("expected explicit p95 baseline to scale fixed reserve:\n%s", p95Plain)
	}
}

func TestMacOSWrapperInstalledOutsideStagedKitTree(t *testing.T) {
	t.Parallel()

	// M4: unit-owned macOS wrapper must live outside /opt/agent-workstation-kit.
	if strings.HasPrefix(resourcelimits.MacOSWrapperPath, "/opt/agent-workstation-kit") {
		t.Fatalf("MacOSWrapperPath = %q must be outside /opt/agent-workstation-kit", resourcelimits.MacOSWrapperPath)
	}
	u := resourcelimits.New(resourcelimits.Options{})
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	for _, p := range desc.OwnedPaths {
		if strings.HasPrefix(p, "/opt/agent-workstation-kit") {
			t.Errorf("OwnedPaths entry %q must not live inside staged /opt/agent-workstation-kit tree", p)
		}
	}
}

type fakeProcessInspector struct{ id platform.ProcessIdentity }

func (f fakeProcessInspector) Self(context.Context) (platform.ProcessIdentity, error) {
	return f.id, nil
}

func (f fakeProcessInspector) Alive(context.Context, platform.ProcessIdentity) (bool, error) {
	return true, nil
}

func TestMacOSFreshInstallThroughRealEngineCreatesWrapperDirAndRepeatsCleanly(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	for _, tc := range []struct {
		name              string
		seedPlistDirsOnly bool
	}{
		{name: "completely empty root", seedPlistDirsOnly: false},
		{name: "plist dirs present without wrapper dir", seedPlistDirsOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(tmp, 0o700); err != nil { //nolint:gosec // private test temp directory
				t.Fatal(err)
			}
			root := filepath.Join(tmp, "root")
			journalDir := filepath.Join(tmp, "journal")
			lockPath := filepath.Join(tmp, "host.lock")
			if err := os.MkdirAll(root, 0o750); err != nil {
				t.Fatal(err)
			}
			if tc.seedPlistDirsOnly {
				for _, p := range []string{
					filepath.Dir(resourcelimits.MacOSLaunchdLimitsPlistPath),
					filepath.Dir(resourcelimits.MacOSAgentServicePolicyPath),
				} {
					seeded := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(p, "/")))
					if err := os.MkdirAll(seeded, 0o755); err != nil { //nolint:gosec // test macOS system dirs
						t.Fatal(err)
					}
					if err := os.Chmod(seeded, 0o755); err != nil { //nolint:gosec // test macOS system dir mode independent of umask
						t.Fatal(err)
					}
				}
			}

			host := newFakeDarwinHost()
			runner := host.runner()
			owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
			u := resourcelimits.New(resourcelimits.Options{
				Root:      root,
				HostOS:    "darwin",
				Runner:    runner,
				HostOwner: &owner,
			})

			table := platformtest.NewProcessTable("boot-tsk032-h1")
			cont := platformtest.NewContainment(table)
			cont.SetRun(func(runCtx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
				res, runErr := runner.Run(runCtx, platform.ExecSpec{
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
				return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, runErr
			})

			eng, err := engine.New(engine.Options{
				Root:        root,
				JournalDir:  journalDir,
				HostLock:    lockPath,
				Scope:       contract.ScopeUser,
				Containment: cont,
				Inspector:   fakeProcessInspector{id: platform.ProcessIdentity{PID: os.Getpid(), BootID: "boot-tsk032-h1"}},
				Providers: map[contract.StateProviderName]contract.StateProvider{
					contract.ProviderLaunchd: u.LaunchdProvider(),
				},
			})
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}

			in := contract.Inputs{
				Platform: contract.PlatformFacts{OS: "darwin", Arch: "arm64", OSVersion: "26.0"},
				Config:   map[contract.ConfigKey]string{},
			}
			plan, err := eng.Plan(ctx, u, in)
			if err != nil {
				t.Fatalf("first eng.Plan: %v", err)
			}
			if err := eng.Apply(ctx, u, plan); err != nil {
				t.Fatalf("first eng.Apply on fresh root failed: %v", err)
			}

			// Verify every created ancestor along the wrapper path is owned by the
			// configured host owner (root in production) and traversable by the
			// non-root agent account (other r-x, not group/world writable).
			for _, dir := range []string{
				"/usr",
				"/usr/local",
				"/usr/local/libexec",
				filepath.Dir(resourcelimits.MacOSAgentWorkShellPath),
				filepath.Dir(resourcelimits.MacOSLaunchdLimitsPlistPath),
				filepath.Dir(resourcelimits.MacOSAgentServicePolicyPath),
			} {
				realDir := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(dir, "/")))
				info, statErr := os.Stat(realDir)
				if statErr != nil {
					t.Fatalf("stat %s: %v", dir, statErr)
				}
				perm := info.Mode().Perm()
				if !info.IsDir() {
					t.Fatalf("%s is not a directory", dir)
				}
				if perm&0o005 != 0o005 {
					t.Errorf("%s mode %04o lacks other read+traverse access for agent account", dir, perm)
				}
				if perm&0o022 != 0 {
					t.Errorf("%s mode %04o must not be group/world writable", dir, perm)
				}
			}

			wrapperReal := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(resourcelimits.MacOSAgentWorkShellPath, "/")))
			winfo, err := os.Stat(wrapperReal)
			if err != nil {
				t.Fatalf("stat wrapper: %v", err)
			}
			if winfo.Mode().Perm() != 0o755 {
				t.Errorf("wrapper mode = %04o, want 0755", winfo.Mode().Perm())
			}

			// Repeat install with identical inputs must be a clean no-op.
			plan2, err := eng.Plan(ctx, u, in)
			if err != nil {
				t.Fatalf("second eng.Plan: %v", err)
			}
			for _, ch := range plan2.Changes {
				if ch.Action != contract.ActionNone {
					t.Errorf("repeat install change %s = %s, want ActionNone", ch.Target, ch.Action)
				}
			}
			if err := eng.Apply(ctx, u, plan2); err != nil {
				t.Fatalf("second eng.Apply (repeat install): %v", err)
			}

			// Repeat install with updated QoS must replace the wrapper cleanly.
			inUpdated := contract.Inputs{
				Platform: contract.PlatformFacts{OS: "darwin", Arch: "arm64", OSVersion: "26.0"},
				Config:   map[contract.ConfigKey]string{"resources.macos_qos": "background"},
			}
			plan3, err := eng.Plan(ctx, u, inUpdated)
			if err != nil {
				t.Fatalf("third eng.Plan (override): %v", err)
			}
			if err := eng.Apply(ctx, u, plan3); err != nil {
				t.Fatalf("third eng.Apply (override): %v", err)
			}
			updatedBytes, err := os.ReadFile(wrapperReal) //nolint:gosec // test temp root path
			if err != nil {
				t.Fatalf("read updated wrapper: %v", err)
			}
			if !strings.Contains(string(updatedBytes), "-c background") {
				t.Fatalf("updated wrapper missing -c background:\n%s", string(updatedBytes))
			}
		})
	}
}
