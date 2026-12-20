package resourcelimits

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return dir
}

var _ engine.RootUnit = (*Unit)(nil)

type fakeOOMDState struct {
	mu      sync.Mutex
	enabled string
	active  string
}

func newFakeOOMDProvider(enabled, active string) (*fakeOOMDState, *linux.OOMDProvider) {
	st := &fakeOOMDState{enabled: enabled, active: active}
	prov := &linux.OOMDProvider{
		Systemctl: "/usr/bin/systemctl",
		Runner: fakeCommandRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
			st.mu.Lock()
			defer st.mu.Unlock()
			if len(spec.Argv) < 2 {
				return platform.ExecResult{ExitCode: 1}, nil
			}
			switch spec.Argv[1] {
			case "is-enabled":
				code := 0
				if st.enabled != "enabled" {
					code = 1
				}
				return platform.ExecResult{ExitCode: code, Stdout: st.enabled + "\n"}, nil
			case "is-active":
				code := 0
				if st.active != "active" {
					code = 3
				}
				return platform.ExecResult{ExitCode: code, Stdout: st.active + "\n"}, nil
			case "enable":
				st.enabled = "enabled"
				for _, a := range spec.Argv[2:] {
					if a == "--now" {
						st.active = "active"
					}
				}
				return platform.ExecResult{ExitCode: 0}, nil
			case "disable":
				st.enabled = "disabled"
				for _, a := range spec.Argv[2:] {
					if a == "--now" {
						st.active = "inactive"
					}
				}
				return platform.ExecResult{ExitCode: 0}, nil
			case "start":
				st.active = "active"
				return platform.ExecResult{ExitCode: 0}, nil
			case "stop":
				st.active = "inactive"
				return platform.ExecResult{ExitCode: 0}, nil
			}
			return platform.ExecResult{ExitCode: 0}, nil
		}),
	}
	return st, prov
}

func (s *fakeOOMDState) value() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enabled + ":" + s.active
}

type fakeCommandRunnerFunc func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error)

func (f fakeCommandRunnerFunc) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}

type fakeHost struct {
	osName       string
	root         string
	cgroupRoot   string
	metrics      HostMetrics
	researchNote []byte
	researchErr  error
	vendorOOMD   []linux.OOMDVendorDropIn
	sessionScope string
	systemctlBin string
	oomdState    *fakeOOMDState
	oomdProv     contract.StateProvider
}

func (f *fakeHost) OS() string { return f.osName }

func (f *fakeHost) Owner(context.Context) (contract.Owner, error) {
	return contract.Owner{UID: os.Getuid(), GID: os.Getgid()}, nil
}

func (f *fakeHost) ReadFile(_ context.Context, path string) (FileState, error) {
	realPath := filepath.Join(f.root, path)
	return readRegularFile(realPath)
}

func (f *fakeHost) EnsureDir(_ context.Context, dir string, perm fs.FileMode) error {
	return ensureDirUnderRoot(f.root, dir, perm)
}

func (f *fakeHost) RemoveEmptyDir(_ context.Context, dir string) error {
	return removeEmptyDirUnderRoot(f.root, dir)
}

func (f *fakeHost) ReadMetrics(context.Context) (HostMetrics, error) {
	m := f.metrics
	if f.oomdState != nil {
		f.oomdState.mu.Lock()
		m.OOMDEnabled = f.oomdState.enabled == "enabled"
		m.OOMDActive = f.oomdState.active == "active"
		f.oomdState.mu.Unlock()
	}
	return m, nil
}

func (f *fakeHost) ReadResearchNote(context.Context) ([]byte, error) {
	if f.researchErr != nil {
		return nil, f.researchErr
	}
	return f.researchNote, nil
}

func (f *fakeHost) CgroupRoot() string                          { return f.cgroupRoot }
func (f *fakeHost) VendorOOMDDropIns() []linux.OOMDVendorDropIn { return f.vendorOOMD }
func (f *fakeHost) SessionScopeDir() string                     { return f.sessionScope }
func (f *fakeHost) OOMDProvider() contract.StateProvider        { return f.oomdProv }

func (f *fakeHost) SystemctlBin() string {
	if f.systemctlBin != "" {
		return f.systemctlBin
	}
	return linux.DefaultBinaries().Systemctl
}

func (*fakeHost) DecodeOOMDSnapshot(data []byte) (string, error) {
	return linux.DecodeOOMDSnapshot(data)
}

func (*fakeHost) ResolveOOMDStateByDigest(d contract.Digest) (string, bool) {
	return linux.ResolveOOMDStateByDigest(d)
}

func (f *fakeHost) EffectiveOOMDState(ctx context.Context, _ string, agentUID int, _ bool) (linux.EffectiveOOMDState, error) {
	return linux.ResolveEffectiveOOMDStateOffline(ctx, f.root, agentUID)
}

func validResearchNoteFixture() []byte {
	return []byte(`# Softer memory behaviour: systemd-oomd and cgroup v2 freezer research

## ManagedOOMPreference and memory.oom.group
Per https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html,
systemd-oomd honours ManagedOOMPreference for memory pressure when monitored ancestor and child share the same UID.

## Cgroup v2 freezer hang risks
Per https://docs.kernel.org/admin-guide/cgroup-v2.html, cgroup.freeze does not release memory
and can deadlock processes holding shared filesystem, IPC, or D-Bus locks or stalled in kernel reclaim.
`)
}

func populateFakeMemoryLowCgroups(t *testing.T, cgroupRoot string, uid int, lim DerivedLimits) { //nolint:unparam // helper parameterised by UID for reuse across tests
	t.Helper()
	if err := os.MkdirAll(cgroupRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgroupRoot, "cgroup.controllers"), []byte("cpu io memory pids\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	uidStr := strconv.Itoa(uid)
	userSlice := filepath.Join(cgroupRoot, "user.slice")
	userUIDSlice := filepath.Join(userSlice, "user-"+uidStr+".slice")
	userService := filepath.Join(userUIDSlice, "user@"+uidStr+".service")
	for _, dir := range []string{
		filepath.Join(userService, linux.SessionSliceName),
		filepath.Join(userService, linux.AppSliceName),
		filepath.Join(userService, linux.AgentSliceName, linux.AgentWorkSliceName),
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	anc := formatUint(lim.AncestorMemoryLowBytes) + "\n"
	for _, pair := range []struct {
		dir string
		val string
	}{
		{userSlice, anc},
		{userUIDSlice, anc},
		{userService, anc},
		{filepath.Join(userService, linux.SessionSliceName), formatUint(lim.SessionMemoryLowBytes) + "\n"},
		{filepath.Join(userService, linux.AppSliceName), formatUint(lim.AppMemoryLowBytes) + "\n"},
		{filepath.Join(userService, linux.AgentSliceName, linux.AgentWorkSliceName), "0\n"},
	} {
		if err := os.WriteFile(filepath.Join(pair.dir, "memory.low"), []byte(pair.val), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func newTestLinuxHost(t *testing.T) *fakeHost {
	t.Helper()
	root := realTempDir(t)
	cgroupRoot := filepath.Join(root, "sys", "fs", "cgroup")
	sessScope := filepath.Join(cgroupRoot, "user.slice", "user-1001.slice", "user@1001.service", "agent.slice", "agent-work.slice", "agent-session-main.scope")
	if err := os.MkdirAll(sessScope, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessScope, "memory.oom.group"), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	oomdSt, oomdProv := newFakeOOMDProvider("disabled", "inactive")
	return &fakeHost{
		osName:     "linux",
		root:       root,
		cgroupRoot: cgroupRoot,
		metrics: HostMetrics{
			AgentUser:         "agent-01",
			AgentUID:          1001,
			TotalRAMBytes:     uint64(59.5 * float64(giB)),
			TotalSwapBytes:    16 * giB,
			CPUCores:          16,
			Role:              RoleDesktop,
			OOMDAvailable:     true,
			UserManagerActive: true,
		},
		researchNote: validResearchNoteFixture(),
		vendorOOMD: []linux.OOMDVendorDropIn{
			{OverridePath: "/etc/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf", Section: linux.OOMDSectionService},
			{OverridePath: "/etc/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf", Section: linux.OOMDSectionSlice},
		},
		sessionScope: sessScope,
		oomdState:    oomdSt,
		oomdProv:     oomdProv,
	}
}

func TestUnitLinuxPlanApplyVerifyRevertAndPreviewSafety(t *testing.T) {
	t.Parallel()
	host := newTestLinuxHost(t)
	// Seed a pre-existing agent-work.slice to prove byte-identical restore on revert.
	origSlice := []byte("# prior custom slice\n[Slice]\nMemoryMax=40G\n")
	sliceReal := filepath.Join(host.root, PathAgentWorkSlice)
	if err := os.MkdirAll(filepath.Dir(sliceReal), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sliceReal, origSlice, 0o600); err != nil {
		t.Fatal(err)
	}

	u := New(host)
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if desc.Scope != contract.ScopeRoot || desc.Unit != contract.UnitResourceLimits {
		t.Fatalf("unexpected description: %+v", desc)
	}

	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	// Preview-by-default: disk and oomd state must remain completely untouched after Plan.
	// #nosec G304 -- test fixture reads only inside t.TempDir().
	gotAfterPlan, err := os.ReadFile(sliceReal)
	if err != nil || !bytes.Equal(gotAfterPlan, origSlice) {
		t.Fatalf("Plan mutated disk: %q (%v)", gotAfterPlan, err)
	}
	if got := host.oomdState.value(); got != "disabled:inactive" {
		t.Fatalf("Plan mutated oomd state to %q", got)
	}

	explanation, err := u.ExplainPlan(p.ID)
	if err != nil {
		t.Fatalf("ExplainPlan: %v", err)
	}
	for _, want := range []string{
		"MemoryHigh",
		"slowed and reclaimed, not killed",
		"MemoryMax",
		"session.slice",
		"app.slice",
		"agent-work-jobs.slice",
		"Pressure-based freeze",
		"off (default)",
	} {
		if !strings.Contains(explanation, want) {
			t.Errorf("plan explanation missing %q:\n%s", want, explanation)
		}
	}

	if err := u.CheckPreconditions(t.Context(), p); err != nil {
		t.Fatalf("CheckPreconditions failed: %v", err)
	}

	// Apply through FakeTx backed by host.root to verify files, oomd activation, reloads, and receipt-backed revert.
	ftx := contracttest.NewFakeTx(desc, nil)
	ftx.SeedFile(PathAgentWorkSlice, origSlice, 0o600, contract.Owner{UID: os.Getuid(), GID: os.Getgid()})
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: host.root}, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// systemd-oomd.service must now be enabled and active.
	if got := host.oomdState.value(); got != linux.OOMDStateEnabledActive {
		t.Fatalf("oomd state after Apply = %q, want %q", got, linux.OOMDStateEnabledActive)
	}

	// Verify agent-work.slice has MemoryHigh < MemoryMax and oomd=auto,
	// while agent-work-jobs.slice has ManagedOOMMemoryPressure=kill.
	workSliceData, err := os.ReadFile(filepath.Join(host.root, PathAgentWorkSlice))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(workSliceData), "ManagedOOMMemoryPressure=auto") || !strings.Contains(string(workSliceData), "MemoryLow=0") {
		t.Errorf("agent-work.slice missing expected directives:\n%s", workSliceData)
	}
	jobsSliceData, err := os.ReadFile(filepath.Join(host.root, PathAgentJobsSlice))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(jobsSliceData), "ManagedOOMMemoryPressure=kill") {
		t.Errorf("agent-work-jobs.slice must carry ManagedOOMMemoryPressure=kill:\n%s", jobsSliceData)
	}

	// Populate realistic fake cgroup memory.low (ancestors + leaves) matching page-aligned limits and run Verify.
	summary, err := u.PlanSummary(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	populateFakeMemoryLowCgroups(t, host.cgroupRoot, 1001, summary.Limits)

	res, err := u.Verify(t.Context(), p)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify = %+v (%v), want verified", res, err)
	}

	// Receipt-backed Revert restores prior file byte-for-byte, removes newly created files,
	// restores systemd-oomd.service to disabled:inactive, and reloads managers.
	receipt := contract.Receipt{
		RunID:      "run-test-1",
		Unit:       u.ID(),
		PlanDigest: p.Digest,
		Changes:    ftx.Changes(),
		Outcome:    contract.OutcomeVerified,
	}
	revertTx := &diskSyncTx{FakeTx: ftx, root: host.root}
	if err := u.Revert(t.Context(), revertTx, receipt); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	// #nosec G304 -- test fixture reads only inside t.TempDir().
	restored, err := os.ReadFile(sliceReal)
	if err != nil || !bytes.Equal(restored, origSlice) {
		t.Fatalf("Revert did not restore %s byte-for-byte: got %q (%v)", PathAgentWorkSlice, restored, err)
	}
	if info, err := os.Lstat(sliceReal); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("Revert did not preserve 0600 mode on %s: %v", PathAgentWorkSlice, err)
	}
	if _, err := os.Stat(filepath.Join(host.root, PathAgentJobsSlice)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Revert did not remove created %s: %v", PathAgentJobsSlice, err)
	}
	if got := host.oomdState.value(); got != "disabled:inactive" {
		t.Fatalf("oomd state after Revert = %q, want disabled:inactive", got)
	}
	// Retry-safe idempotency: running Revert a second time succeeds with no error.
	if err := u.Revert(t.Context(), revertTx, receipt); err != nil {
		t.Fatalf("second Revert (retry-safe) failed: %v", err)
	}
}

func TestFreezeSettingGateAC7(t *testing.T) {
	t.Parallel()

	// Default is off and shown as off with its reason.
	host := newTestLinuxHost(t)
	u := New(host)
	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("default Plan: %v", err)
	}
	text, err := u.ExplainPlan(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "off (default)") || !strings.Contains(text, "hang") {
		t.Fatalf("default plan must explain why freeze is off:\n%s", text)
	}

	// Enabling freeze without a research note recording hang risks must be refused.
	noNoteHost := newTestLinuxHost(t)
	noNoteHost.researchNote = []byte("# incomplete note\nno risk analysis here\n")
	uNoNote := New(noNoteHost)
	_, err = uNoNote.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config:   map[contract.ConfigKey]string{ConfigPressureFreeze: "true"},
	})
	if !errors.Is(err, ErrFreezeResearchRequired) {
		t.Fatalf("enabling freeze without hang-risk research note returned %v, want ErrFreezeResearchRequired", err)
	}

	// Enabling freeze WITH the research note recording hang risks succeeds as a labelled NonDefault
	// and persists pressure_freeze_largest_job=true to PathResourcePolicyConf.
	pOn, err := u.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config:   map[contract.ConfigKey]string{ConfigPressureFreeze: "true"},
	})
	if err != nil {
		t.Fatalf("enabling freeze with valid research note failed: %v", err)
	}
	if len(pOn.NonDefaults) == 0 {
		t.Fatalf("expected ConfigPressureFreeze recorded in Plan.NonDefaults")
	}
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: host.root}, pOn); err != nil {
		t.Fatalf("Apply freeze opt-in: %v", err)
	}
	confData, err := os.ReadFile(filepath.Join(host.root, PathResourcePolicyConf))
	if err != nil {
		t.Fatalf("read policy conf: %v", err)
	}
	if !strings.Contains(string(confData), "pressure_freeze_largest_job=true") {
		t.Fatalf("policy conf missing pressure_freeze_largest_job=true:\n%s", confData)
	}
}

func TestDarwinPlanStatesNonGoalAC8(t *testing.T) {
	t.Parallel()
	host := &fakeHost{
		osName: "darwin",
		root:   realTempDir(t),
		metrics: HostMetrics{
			TotalRAMBytes: 64 * giB,
			CPUCores:      12,
			Role:          RoleDesktop,
			Baseline:      Baseline{Samples: []uint64{6 * giB, 6 * giB}, Source: BaselineDarwinPSApprox},
		},
	}
	u := New(host)
	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "darwin"}})
	if err != nil {
		t.Fatalf("darwin Plan: %v", err)
	}
	if len(p.Changes) != 0 {
		t.Fatalf("darwin plan must not write Linux systemd files; got changes %+v", p.Changes)
	}
	text, err := u.ExplainPlan(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"no group memory limit", "memory pressure", "approximate"} {
		if !strings.Contains(strings.ToLower(text), want) {
			t.Errorf("darwin plan missing %q:\n%s", want, text)
		}
	}
}

func TestWave1EngineRefusesUnapprovedRootApply(t *testing.T) {
	t.Parallel()
	host := newTestLinuxHost(t)
	u := New(host)
	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatal(err)
	}
	dir := newPrivateEngineDir(t)
	table := platformtest.NewProcessTable("boot")
	eng, err := engine.New(engine.Options{
		JournalDir:  filepath.Join(dir, "journal"),
		HostLock:    filepath.Join(dir, "host.lock"),
		Root:        host.root,
		Scope:       contract.ScopeRoot,
		Inspector:   table.Inspector(table.Spawn()),
		Containment: platformtest.NewContainment(table),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Apply(t.Context(), u, p); !errors.Is(err, engine.ErrRootApprovalRequired) {
		t.Fatalf("engine.Apply on ScopeRoot returned %v, want ErrRootApprovalRequired", err)
	}
}

func TestPreconditionsAndRevertDetectDrift(t *testing.T) {
	t.Parallel()
	host := newTestLinuxHost(t)
	u := New(host)
	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatal(err)
	}

	// Mutate a planned target before CheckPreconditions / Apply: both must refuse.
	sliceReal := filepath.Join(host.root, PathAgentWorkSlice)
	if err := os.MkdirAll(filepath.Dir(sliceReal), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sliceReal, []byte("# external drift\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := u.CheckPreconditions(t.Context(), p); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("CheckPreconditions on drifted file = %v, want ErrPreconditionFailed", err)
	}
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: host.root}, p); !errors.Is(err, contract.ErrApplyPreflight) {
		t.Fatalf("Apply on drifted file = %v, want ErrApplyPreflight", err)
	}

	// Re-plan cleanly, apply, then drift a managed file before Revert -> Revert must refuse.
	p2, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatal(err)
	}
	ftx2 := contracttest.NewFakeTx(desc, nil)
	ftx2.SeedFile(PathAgentWorkSlice, []byte("# external drift\n"), 0o600, contract.Owner{UID: os.Getuid(), GID: os.Getgid()})
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx2, root: host.root}, p2); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host.root, PathAgentJobsSlice), []byte("# hand edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	receipt := contract.Receipt{
		RunID:      "run-drift-1",
		Unit:       u.ID(),
		PlanDigest: p2.Digest,
		Changes:    ftx2.Changes(),
		Outcome:    contract.OutcomeVerified,
	}
	if err := u.Revert(t.Context(), &diskSyncTx{FakeTx: ftx2, root: host.root}, receipt); !errors.Is(err, ErrPlanDrifted) {
		t.Fatalf("Revert on post-apply drift = %v, want ErrPlanDrifted", err)
	}
}

func TestRepositoryResearchNoteValidatesThroughOSHost(t *testing.T) {
	t.Parallel()
	notePath := filepath.Join("..", "..", "..", ResearchNotePath)
	host := NewOSHost("linux",
		WithResearchNotePath(notePath),
		WithMetricsReader(func(context.Context) (HostMetrics, error) {
			return HostMetrics{
				AgentUser:      "agent-01",
				AgentUID:       1001,
				TotalRAMBytes:  uint64(59.5 * float64(giB)),
				TotalSwapBytes: 16 * giB,
				CPUCores:       16,
				Role:           RoleDesktop,
				OOMDAvailable:  true,
			}, nil
		}),
		WithRoot(realTempDir(t)),
	)
	note, err := host.ReadResearchNote(t.Context())
	if err != nil {
		t.Fatalf("ReadResearchNote(%s): %v", notePath, err)
	}
	if err := ValidateFreezeResearchNote(note); err != nil {
		t.Fatalf("ValidateFreezeResearchNote on repository note failed: %v", err)
	}
}

// diskSyncTx mirrors WriteFile/Remove onto a test root alongside FakeTx so unit
// tests verify real file bytes and modes as well as FakeTx receipts and backups.
// Importantly, WriteFile requires the parent directory to already exist (just
// like engine.tx), proving Unit.Apply calls host.EnsureDir itself.
type diskSyncTx struct {
	*contracttest.FakeTx
	root string
}

func (d *diskSyncTx) WriteFile(ctx context.Context, path string, data []byte, perm os.FileMode, owner contract.Owner) error {
	realPath := filepath.Join(d.root, path)
	if _, err := os.Stat(filepath.Dir(realPath)); err != nil {
		return err
	}
	if err := d.FakeTx.WriteFile(ctx, path, data, perm, owner); err != nil {
		return err
	}
	if err := os.WriteFile(realPath, data, perm); err != nil {
		return err
	}
	return os.Chmod(realPath, perm)
}

func (d *diskSyncTx) Remove(ctx context.Context, path string) error {
	if err := d.FakeTx.Remove(ctx, path); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(d.root, path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
