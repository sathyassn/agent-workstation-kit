package resourcelimits

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
)

func newPrivateEngineDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "wskit-rl-test-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // private directory requires execute bit 0700
		_ = os.RemoveAll(dir)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newTestUserEngineOnRoot(t *testing.T, root string, prov *linux.OOMDProvider) (*engine.Engine, *platformtest.ProcessTable, *platformtest.Containment, *[][]string) {
	t.Helper()
	dir := newPrivateEngineDir(t)
	table := platformtest.NewProcessTable("boot-fix1")
	cont := platformtest.NewContainment(table)
	var ran [][]string
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		ran = append(ran, slices.Clone(spec.Argv))
		if prov != nil && prov.Runner != nil && len(spec.Argv) > 0 && spec.Argv[0] == "/usr/bin/systemctl" {
			res, err := prov.Runner.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env})
			if spec.Output != nil && res.Stdout != "" {
				_, _ = spec.Output.Write([]byte(res.Stdout))
			}
			return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
		}
		return contract.CommandResult{}, nil
	})
	var providers map[contract.StateProviderName]contract.StateProvider
	if prov != nil {
		providers = map[contract.StateProviderName]contract.StateProvider{prov.Name(): prov}
	}
	eng, err := engine.New(engine.Options{
		JournalDir:  filepath.Join(dir, "journal"),
		HostLock:    filepath.Join(dir, "host.lock"),
		Root:        root,
		Scope:       contract.ScopeUser,
		Providers:   providers,
		Inspector:   table.Inspector(table.Spawn()),
		Containment: cont,
		LookupEnv:   func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	return eng, table, cont, &ran
}

// B1: fresh Unit instance reconstructs from StagedInputs, detects live drift, and applies/verifies cleanly.
func TestB1FreshInstanceRootApplyAndDrift(t *testing.T) {
	t.Parallel()
	host := newTestLinuxHost(t)
	u1 := New(host)
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}}
	p, err := u1.Plan(t.Context(), in)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	summary, err := u1.PlanSummary(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	staged := in
	p.StagedInputs = &staged

	// Drift in host RAM must be refused by a fresh instance before mutation.
	origRAM := host.metrics.TotalRAMBytes
	host.metrics.TotalRAMBytes = 32 * giB
	uDrift := New(host)
	if err := uDrift.CheckPreconditions(t.Context(), p); !errors.Is(err, ErrPreconditionFailed) || !errors.Is(err, ErrPlanDrifted) {
		t.Fatalf("fresh-instance CheckPreconditions on host RAM drift = %v, want ErrPreconditionFailed/ErrPlanDrifted", err)
	}
	host.metrics.TotalRAMBytes = origRAM

	// Fresh unit instance (empty plan cache) checks preconditions, applies, and verifies cleanly.
	u2 := New(host)
	if err := u2.CheckPreconditions(t.Context(), p); err != nil {
		t.Fatalf("fresh-instance CheckPreconditions failed: %v", err)
	}
	desc, err := u2.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := u2.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: host.root}, p); err != nil {
		t.Fatalf("fresh-instance Apply failed: %v", err)
	}
	populateFakeMemoryLowCgroups(t, host.cgroupRoot, 1001, summary.Limits)

	// Even a third brand-new instance can Verify from StagedInputs without ErrPlanUnknown.
	u3 := New(host)
	res, err := u3.Verify(t.Context(), p)
	if err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("fresh-instance Verify = %+v (%v), want verified", res, err)
	}
}

// B2: clean install into a completely empty root with the real engine creates user-readable drop-ins and reloads managers.
func TestB2CleanEmptyRootInstall(t *testing.T) {
	t.Parallel()
	emptyRoot := realTempDir(t)
	oomdSt, oomdProv := newFakeOOMDProvider("disabled", "inactive")
	host := &fakeHost{
		osName: "linux",
		root:   emptyRoot,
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
		oomdState: oomdSt,
		oomdProv:  oomdProv,
	}
	eng, _, _, ran := newTestUserEngineOnRoot(t, emptyRoot, oomdProv)
	u := New(host)
	p, err := eng.Plan(t.Context(), u, contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if err := eng.Apply(t.Context(), u, p); err != nil {
		t.Fatalf("engine.Apply on empty root failed: %v", err)
	}
	var sawSysReload, sawUserReload bool
	for _, argv := range *ran {
		if slices.Contains(argv, "daemon-reload") {
			if slices.Contains(argv, "--user") {
				sawUserReload = true
			} else {
				sawSysReload = true
			}
		}
	}
	if !sawSysReload || !sawUserReload {
		t.Errorf("engine.Apply reload commands missing system (%v) or user (%v): %+v", sawSysReload, sawUserReload, *ran)
	}
	for _, rel := range []string{
		PathAgentWorkSlice,
		PathAgentJobsSlice,
		PathAgentParentDrop,
		PathSessionLowDropIn,
		PathAppLowDropIn,
		PathUserSliceLowDropIn,
		UserUIDSliceLowDropInPath(1001),
		UserServiceLowDropInPath(1001),
		PathResourcePolicyConf,
	} {
		full := filepath.Join(emptyRoot, rel)
		dirInfo, err := os.Stat(filepath.Dir(full))
		if err != nil {
			t.Fatalf("stat dir for %s: %v", rel, err)
		}
		if dirInfo.Mode().Perm()&0o055 != 0o055 {
			t.Errorf("dir for %s has mode %o, want user-traversable/readable (0755)", rel, dirInfo.Mode().Perm())
		}
		fileInfo, err := os.Stat(full)
		if err != nil {
			t.Fatalf("stat file %s: %v", rel, err)
		}
		if fileInfo.Mode().Perm()&0o044 != 0o044 {
			t.Errorf("file %s has mode %o, want user-readable (0644)", rel, fileInfo.Mode().Perm())
		}
	}
	if got := oomdSt.value(); got != linux.OOMDStateEnabledActive {
		t.Errorf("oomd state after engine.Apply = %q, want %q", got, linux.OOMDStateEnabledActive)
	}
}

// B3: transient session .service carries OOMScoreAdjust=-200 (never --scope with OOMScoreAdjust),
// and job .scope raises oom_score_adj back to 0 via choom -n 0 without unsupported scope properties.
func TestB3ScopesAvoidUnsupportedOOMScoreAdjustProperty(t *testing.T) {
	t.Parallel()
	sessArgv, err := linux.SessionScopeArgv("/usr/bin/systemd-run", linux.SessionScopeSpec{
		UnitName:       "agent-session-1.service",
		OOMScoreAdjust: linux.DefaultAgentOOMScoreAdjust,
		Command:        []string{"/usr/bin/zsh"},
	})
	if err != nil {
		t.Fatalf("SessionScopeArgv: %v", err)
	}
	if slices.Contains(sessArgv, "--scope") {
		t.Errorf("SessionScopeArgv must not pass --scope with OOMScoreAdjust: %v", sessArgv)
	}
	if !slices.Contains(sessArgv, "OOMScoreAdjust=-200") {
		t.Errorf("SessionScopeArgv must set OOMScoreAdjust=-200 on transient service: %v", sessArgv)
	}
	jobArgv, err := linux.JobScopeArgv("/usr/bin/systemd-run", linux.JobScopeSpec{
		UnitName:        "agent-job-1.scope",
		MemoryHighBytes: 4 * giB,
		MemoryMaxBytes:  5 * giB,
		Command:         []string{"go", "test", "./..."},
	})
	if err != nil {
		t.Fatalf("JobScopeArgv: %v", err)
	}
	for _, arg := range jobArgv {
		if strings.HasPrefix(arg, "OOMScoreAdjust=") {
			t.Errorf("JobScopeArgv passes unsupported scope property %q: %v", arg, jobArgv)
		}
	}
	if !slices.Contains(jobArgv, linux.DefaultChoomBin) || !slices.Contains(jobArgv, "0") {
		t.Errorf("JobScopeArgv must invoke choom -n 0: %v", jobArgv)
	}
}

// H1: 4 KiB page alignment and ancestor memory.low verification.
func TestH1MemoryLowAlignmentAndAncestors(t *testing.T) {
	t.Parallel()
	lim, err := ComputeLimits(SizingInputs{
		TotalRAMBytes: uint64(59.5 * float64(giB)),
		CPUCores:      16,
		Role:          RoleDesktop,
	})
	if err != nil {
		t.Fatalf("ComputeLimits: %v", err)
	}
	if lim.SessionMemoryLowBytes%4096 != 0 {
		t.Errorf("SessionMemoryLowBytes=%d is not 4 KiB page-aligned", lim.SessionMemoryLowBytes)
	}
	if lim.AppMemoryLowBytes%4096 != 0 {
		t.Errorf("AppMemoryLowBytes=%d is not 4 KiB page-aligned", lim.AppMemoryLowBytes)
	}
	if lim.SessionMemoryLowBytes != 3435970560 {
		t.Errorf("SessionMemoryLowBytes=%d, want Linux 4 KiB rounded 3435970560", lim.SessionMemoryLowBytes)
	}

	root := realTempDir(t)
	_ = os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu io memory pids\n"), 0o600)
	userSlice := filepath.Join(root, "user.slice")
	userUIDSlice := filepath.Join(userSlice, "user-1001.slice")
	userService := filepath.Join(userUIDSlice, "user@1001.service")
	for _, dir := range []string{
		filepath.Join(userService, "session.slice"),
		filepath.Join(userService, "app.slice"),
		filepath.Join(userService, "agent.slice", "agent-work.slice"),
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	// Realistic kernel behaviour: ancestors start at 0, leaf limits rounded down to 4 KiB.
	_ = os.WriteFile(filepath.Join(userSlice, "memory.low"), []byte("0\n"), 0o600)
	_ = os.WriteFile(filepath.Join(userUIDSlice, "memory.low"), []byte("0\n"), 0o600)
	_ = os.WriteFile(filepath.Join(userService, "memory.low"), []byte("0\n"), 0o600)
	_ = os.WriteFile(filepath.Join(userService, "session.slice", "memory.low"), []byte("3435970560\n"), 0o600)
	_ = os.WriteFile(filepath.Join(userService, "app.slice", "memory.low"), []byte("5153959936\n"), 0o600)
	_ = os.WriteFile(filepath.Join(userService, "agent.slice", "agent-work.slice", "memory.low"), []byte("0\n"), 0o600)

	// Unprotected ancestors (memory.low=0) MUST fail verification.
	if err := linux.VerifyMemoryLowProtection(t.Context(), root, 1001, 3435973836, 5153960755); !errors.Is(err, linux.ErrMemoryProtection) {
		t.Errorf("VerifyMemoryLowProtection with ancestor memory.low=0 returned %v, want ErrMemoryProtection", err)
	}

	// Protecting ancestors with page-rounded total must succeed even with Linux's 4 KiB rounded leaf values.
	total := uint64(3435970560 + 5153959936)
	_ = os.WriteFile(filepath.Join(userSlice, "memory.low"), []byte(formatUint(total)+"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(userUIDSlice, "memory.low"), []byte(formatUint(total)+"\n"), 0o600)
	_ = os.WriteFile(filepath.Join(userService, "memory.low"), []byte(formatUint(total)+"\n"), 0o600)
	if err := linux.VerifyMemoryLowProtection(t.Context(), root, 1001, 3435973836, 5153960755); err != nil {
		t.Errorf("VerifyMemoryLowProtection rejected kernel 4 KiB rounded values with protected ancestors: %v", err)
	}
}

// H2: user@.service.d uses [Service], -.slice.d uses [Slice], Apply activates oomd and reloads both managers,
// Verify fails if oomd stays inactive, and Revert restores oomd state and reloads managers.
func TestH2VendorDropInServiceSectionOOMDActivationAndReload(t *testing.T) {
	t.Parallel()
	host := newTestLinuxHost(t)
	u := New(host)
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := u.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}})
	if err != nil {
		t.Fatal(err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: host.root}, p); err != nil {
		t.Fatal(err)
	}

	svcData, err := os.ReadFile(filepath.Join(host.root, "/etc/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(svcData), "[Service]") || strings.Contains(string(svcData), "[Slice]") {
		t.Errorf("user@.service.d vendor override used wrong section:\n%s", svcData)
	}
	sliceData, err := os.ReadFile(filepath.Join(host.root, "/etc/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sliceData), "[Slice]") {
		t.Errorf("-.slice.d vendor override missing [Slice]:\n%s", sliceData)
	}

	var sawSysReload, sawUserReload bool
	for _, c := range ftx.Commands() {
		if slices.Contains(c.Argv, "daemon-reload") {
			if slices.Contains(c.Argv, "--user") {
				sawUserReload = true
			} else {
				sawSysReload = true
			}
		}
	}
	if !sawSysReload || !sawUserReload {
		t.Errorf("Apply reload commands missing system (%v) or user (%v): %+v", sawSysReload, sawUserReload, ftx.Commands())
	}

	// Verify fails if systemd-oomd.service is stopped/disabled even when files are present.
	summary, _ := u.PlanSummary(p.ID)
	populateFakeMemoryLowCgroups(t, host.cgroupRoot, 1001, summary.Limits)
	host.oomdState.mu.Lock()
	host.oomdState.active = "inactive"
	host.oomdState.mu.Unlock()
	resFail, err := u.Verify(t.Context(), p)
	if err != nil || resFail.Outcome != contract.OutcomeFailed {
		t.Fatalf("Verify with inactive oomd = %+v (%v), want OutcomeFailed", resFail, err)
	}
	host.oomdState.mu.Lock()
	host.oomdState.active = "active"
	host.oomdState.mu.Unlock()
	resOK, err := u.Verify(t.Context(), p)
	if err != nil || resOK.Outcome != contract.OutcomeVerified {
		t.Fatalf("Verify with active oomd = %+v (%v), want OutcomeVerified", resOK, err)
	}

	// Revert restores oomd to disabled:inactive and reloads both managers again.
	receipt := contract.Receipt{
		RunID:      "run-h2-1",
		Unit:       u.ID(),
		PlanDigest: p.Digest,
		Changes:    ftx.Changes(),
		Outcome:    contract.OutcomeVerified,
	}
	ftxRevert := contracttest.NewFakeTx(desc, nil)
	// Reuse backups from apply tx by passing apply ftx into revert.
	cmdsBeforeRevert := len(ftx.Commands())
	if err := u.Revert(t.Context(), &diskSyncTx{FakeTx: ftx, root: host.root}, receipt); err != nil {
		t.Fatalf("Revert: %v", err)
	}
	_ = ftxRevert
	if got := host.oomdState.value(); got != "disabled:inactive" {
		t.Fatalf("oomd state after Revert = %q, want disabled:inactive", got)
	}
	var sawRevertSysReload, sawRevertUserReload bool
	for _, c := range ftx.Commands()[cmdsBeforeRevert:] {
		if slices.Contains(c.Argv, "daemon-reload") {
			if slices.Contains(c.Argv, "--user") {
				sawRevertUserReload = true
			} else {
				sawRevertSysReload = true
			}
		}
	}
	if !sawRevertSysReload || !sawRevertUserReload {
		t.Errorf("Revert reload commands missing system (%v) or user (%v)", sawRevertSysReload, sawRevertUserReload)
	}
}

// H4: malformed receipt refusal, removed 0600 file restore with preserved 0600 mode, and interrupted mid-revert recovery.
func TestH4RevertMalformedReceiptRemoved0600AndInterruptedRevert(t *testing.T) {
	t.Parallel()
	host := newTestLinuxHost(t)
	u := New(host)
	desc, err := u.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Seed a private 0600 session drop-in file.
	privData := []byte("# private custom drop-in\n")
	privReal := filepath.Join(host.root, PathSessionLowDropIn)
	if err := os.MkdirAll(filepath.Dir(privReal), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privReal, privData, 0o600); err != nil {
		t.Fatal(err)
	}

	// Malformed receipts must all be refused with zero mutations.
	badReceipts := []struct {
		name string
		rcpt contract.Receipt
	}{
		{
			name: "empty RunID",
			rcpt: contract.Receipt{Unit: u.ID(), Outcome: contract.OutcomeVerified},
		},
		{
			name: "non-verified Outcome",
			rcpt: contract.Receipt{RunID: "run-bad-2", Unit: u.ID(), Outcome: contract.OutcomeFailed},
		},
		{
			name: "ActionCreate missing After digest",
			rcpt: contract.Receipt{
				RunID: "run-bad-3", Unit: u.ID(), Outcome: contract.OutcomeVerified,
				Changes: []contract.AppliedChange{{Change: contract.Change{Target: PathSessionLowDropIn, Action: contract.ActionCreate}}},
			},
		},
		{
			name: "ActionReplace missing After digest",
			rcpt: contract.Receipt{
				RunID: "run-bad-4", Unit: u.ID(), Outcome: contract.OutcomeVerified,
				Changes: []contract.AppliedChange{{Change: contract.Change{Target: PathSessionLowDropIn, Action: contract.ActionReplace, Before: digestBytes(privData)}}},
			},
		},
		{
			name: "ActionRemove missing Before digest",
			rcpt: contract.Receipt{
				RunID: "run-bad-5", Unit: u.ID(), Outcome: contract.OutcomeVerified,
				Changes: []contract.AppliedChange{{Change: contract.Change{Target: PathSessionLowDropIn, Action: contract.ActionRemove}}},
			},
		},
		{
			name: "unknown target path",
			rcpt: contract.Receipt{
				RunID: "run-bad-6", Unit: u.ID(), Outcome: contract.OutcomeVerified,
				Changes: []contract.AppliedChange{{Change: contract.Change{Target: "/etc/shadow", Action: contract.ActionCreate, After: digestBytes(privData)}}},
			},
		},
	}
	for _, tc := range badReceipts {
		ftxBad := contracttest.NewFakeTx(desc, nil)
		if err := u.Revert(t.Context(), &diskSyncTx{FakeTx: ftxBad, root: host.root}, tc.rcpt); !errors.Is(err, ErrInvalidReceipt) {
			t.Errorf("malformed receipt %q: got %v, want ErrInvalidReceipt", tc.name, err)
		}
		if got, err := os.ReadFile(privReal); err != nil || !bytes.Equal(got, privData) { //nolint:gosec // temp dir test root
			t.Fatalf("malformed receipt %q mutated disk!", tc.name)
		}
	}

	// Opt out of desktop protection so Apply removes the 0600 file.
	p, err := u.Plan(t.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config:   map[contract.ConfigKey]string{ConfigDesktopMemoryLow: "false"},
	})
	if err != nil {
		t.Fatalf("Plan opt-out: %v", err)
	}
	ftx := contracttest.NewFakeTx(desc, nil)
	ftx.SeedFile(PathSessionLowDropIn, privData, 0o600, contract.Owner{UID: os.Getuid(), GID: os.Getgid()})
	if err := u.Apply(t.Context(), &diskSyncTx{FakeTx: ftx, root: host.root}, p); err != nil {
		t.Fatalf("Apply opt-out: %v", err)
	}
	if _, err := os.Lstat(privReal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Apply opt-out did not remove %s: %v", PathSessionLowDropIn, err)
	}

	receipt := contract.Receipt{
		RunID:      "run-priv-1",
		Unit:       u.ID(),
		PlanDigest: p.Digest,
		Changes:    ftx.Changes(),
		Outcome:    contract.OutcomeVerified,
	}

	// Simulate interruption mid-revert: fail on the 3rd file operation, then resume cleanly!
	interruptedErr := errors.New("simulated crash mid-revert")
	faultTx := &failAfterNTx{
		diskSyncTx: &diskSyncTx{FakeTx: ftx, root: host.root},
		failAt:     3,
		err:        interruptedErr,
	}
	if err := u.Revert(t.Context(), faultTx, receipt); !errors.Is(err, interruptedErr) {
		t.Fatalf("interrupted Revert = %v, want %v", err, interruptedErr)
	}

	// Resume Revert after the interruption: must complete cleanly and restore 0600 file byte-for-byte & mode 0600!
	if err := u.Revert(t.Context(), &diskSyncTx{FakeTx: ftx, root: host.root}, receipt); err != nil {
		t.Fatalf("resumed Revert failed: %v", err)
	}
	info, err := os.Lstat(privReal)
	if err != nil {
		t.Fatalf("stat restored private file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("restored removed private file mode = %o, want 0600", info.Mode().Perm())
	}
	restoredData, err := os.ReadFile(privReal) //nolint:gosec // temp dir test root
	if err != nil || !bytes.Equal(restoredData, privData) {
		t.Errorf("restored removed private file bytes = %q (%v), want %q", restoredData, err, privData)
	}
}

// H5: redaction before disk/event sinks and tightening existing 0644 log to 0600.
func TestH5KillLogRedactionAndPrivateMode(t *testing.T) {
	t.Parallel()
	logPath := filepath.Join(realTempDir(t), "kills.jsonl")
	if err := os.WriteFile(logPath, nil, 0o644); err != nil { //nolint:gosec // intentionally overly broad fixture
		t.Fatal(err)
	}
	if err := os.Chmod(logPath, 0o644); err != nil { //nolint:gosec // intentionally overly broad fixture
		t.Fatal(err)
	}

	logger := NewKillLogger(logPath)
	sink := contracttest.NewFakeSink(8)
	exampleTok := "ghp_" + "ExampleSyntheticToken1234567890"
	exampleBearer := "Bearer " + "eyJhbGciOiJIUzI1NiJ9." + "syntheticpayload"
	rec := KillRecord{
		Timestamp:     time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC),
		Platform:      "linux",
		Source:        KillSourceOOMD,
		Scope:         "agent-job-9.scope",
		Command:       "curl -H 'Authorization: " + exampleBearer + "' --token " + exampleTok,
		ResumeCommand: "agentctl attach agent-01 sess-1 --api-key=" + exampleTok,
		Reason:        "killed by systemd-oomd",
	}
	if err := logger.Log(t.Context(), rec); err != nil {
		t.Fatalf("Log: %v", err)
	}
	info, err := os.Lstat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("existing 0644 kill log remained mode %o, want 0600", info.Mode().Perm())
	}
	rawDisk, err := os.ReadFile(logPath) //nolint:gosec // temp dir kill log
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawDisk), exampleTok) || strings.Contains(string(rawDisk), "syntheticpayload") {
		t.Errorf("kill log on disk leaked unredacted secret: %s", rawDisk)
	}
	notice := SurfaceKill(rec, sink, "run-sec-1")
	if strings.Contains(notice, exampleTok) || strings.Contains(notice, "syntheticpayload") {
		t.Errorf("surfaced notice leaked unredacted secret: %s", notice)
	}
	for _, ev := range sink.Events() {
		if strings.Contains(ev.Text, exampleTok) || strings.Contains(ev.Data[contract.DataArgv0], exampleTok) {
			t.Errorf("event leaked unredacted secret: %+v", ev)
		}
		if strings.ContainsAny(ev.Text, "\r\n") {
			t.Errorf("event.Text is not single-line: %q", ev.Text)
		}
	}
}

// M1: schema accepts desktop_memory_low and pressure_freeze_largest_job (and other new resource keys).
func TestM1SchemaAcceptsDesktopOptOutAndFreezeKeys(t *testing.T) {
	t.Parallel()
	resolved, err := schema.Resolve(schema.ResolveOptions{
		Machine: &schema.LayerSource{
			Path: "machines/lab-ws-01.toml",
			Data: map[string]any{
				"resources": map[string]any{
					"desktop_memory_low":          false,
					"pressure_freeze_largest_job": true,
					"job_memory_max_gib":          12.0,
					"agent_oom_score_adjust":      int64(-250),
					"oomd_pressure_percent":       int64(70),
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("schema.Resolve rejected new resource keys: %v", err)
	}
	if rv, ok := resolved.Get(schema.KeyResourcesDesktopMemoryLow); !ok || rv.Value != false {
		t.Errorf("desktop_memory_low = (%+v, %v), want false", rv, ok)
	}
	if rv, ok := resolved.Get(schema.KeyResourcesPressureFreezeLargestJob); !ok || rv.Value != true {
		t.Errorf("pressure_freeze_largest_job = (%+v, %v), want true", rv, ok)
	}
}

// M2: doctor BaselineCollector filters mixed Linux/macOS workloads and feeds Unit.Plan via OSHost.
func TestM2DoctorBaselineFeedsMixedWorkloadIntoPlan(t *testing.T) {
	t.Parallel()
	// 1. macOS mixed workload (desktop + agent CLI + heavy compiler children):
	//    agent subtree must be filtered BEFORE aggregation and feed OSHost -> Unit.Plan.
	macStorePath := filepath.Join(realTempDir(t), "baseline-mac.jsonl")
	collector := NewBaselineCollector(NewBaselineStore(macStorePath))
	clis := platform.RegisteredAgentCLIs()
	if len(clis) == 0 {
		t.Fatal("RegisteredAgentCLIs returned empty list")
	}
	cliA := clis[0]
	mixedPS := strings.Join([]string{
		"100 1 501 2097152 WindowServer /System/Library/PrivateFrameworks/SkyLight.framework/Resources/WindowServer", // 2 GiB
		"200 1 501 4194304 Safari /Applications/Safari.app/Contents/MacOS/Safari",                                    // 4 GiB
		"500 1 501 524288 " + cliA + " /opt/homebrew/bin/" + cliA,                                                    // agent (excluded)
		"501 500 501 10485760 go go test -race ./...",                                                                // 10 GiB child job (excluded)
	}, "\n")
	for range 20 {
		sample, err := collector.RecordDarwinPSSample(t.Context(), mixedPS, darwin.NonAgentPSFilter{})
		if err != nil {
			t.Fatalf("RecordDarwinPSSample: %v", err)
		}
		if sample.Bytes != 6*giB {
			t.Fatalf("filtered macOS sample = %d, want 6 GiB (must exclude 10.5 GiB agent tree)", sample.Bytes)
		}
	}

	macHost := NewOSHost("darwin",
		WithRoot(realTempDir(t)),
		WithBaselinePath(macStorePath),
		WithMetricsReader(func(context.Context) (HostMetrics, error) {
			return HostMetrics{
				TotalRAMBytes: 64 * giB,
				CPUCores:      12,
				Role:          RoleDesktop,
			}, nil
		}),
	)
	uMac := New(macHost)
	pMac, err := uMac.Plan(t.Context(), contract.Inputs{Platform: contract.PlatformFacts{OS: "darwin"}})
	if err != nil {
		t.Fatalf("darwin Plan with doctor baseline: %v", err)
	}
	sumMac, err := uMac.PlanSummary(pMac.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Non-agent p95 = 6 GiB -> 6 * 1.5 = 9 GiB (> 8 GiB desktop default).
	// Without filtering the 10.5 GiB agent work, fixed reserve would have ballooned to 24.75 GiB!
	if sumMac.Limits.FixedReserveBytes != 9*giB || !sumMac.Limits.BaselineApproximate {
		t.Fatalf("macOS plan fixed reserve = %d approx=%v, want 9 GiB approximate", sumMac.Limits.FixedReserveBytes, sumMac.Limits.BaselineApproximate)
	}

	// Verify AssessReserveAgainstBaseline detects explicit override below need without flagging fault on generous default.
	lowOverride := 5 * giB
	limLow, err := ComputeLimits(SizingInputs{
		TotalRAMBytes:        64 * giB,
		CPUCores:             12,
		Role:                 RoleDesktop,
		Baseline:             Baseline{Samples: []uint64{6 * giB, 6 * giB}, Source: BaselineLinuxCgroup},
		ExplicitFixedReserve: &lowOverride,
	})
	if err != nil {
		t.Fatal(err)
	}
	assess := AssessReserveAgainstBaseline(limLow)
	if !assess.BelowNeed {
		t.Errorf("AssessReserveAgainstBaseline did not flag explicit reserve below measured need: %+v", assess)
	}
}

type failAfterNTx struct {
	*diskSyncTx
	ops    int
	failAt int
	err    error
}

func (f *failAfterNTx) WriteFile(ctx context.Context, path string, data []byte, perm os.FileMode, owner contract.Owner) error {
	f.ops++
	if f.ops == f.failAt {
		return f.err
	}
	return f.diskSyncTx.WriteFile(ctx, path, data, perm, owner)
}

func (f *failAfterNTx) Remove(ctx context.Context, path string) error {
	f.ops++
	if f.ops == f.failAt {
		return f.err
	}
	return f.diskSyncTx.Remove(ctx, path)
}
