package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

type rlOOMDState struct {
	mu      sync.Mutex
	enabled string
	active  string
}

func (s *rlOOMDState) runner() platform.CommandRunner {
	return rlRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(spec.Argv) < 2 {
			return platform.ExecResult{ExitCode: 1}, nil
		}
		switch spec.Argv[1] {
		case "is-enabled":
			code := 0
			if s.enabled != "enabled" {
				code = 1
			}
			return platform.ExecResult{ExitCode: code, Stdout: s.enabled + "\n"}, nil
		case "is-active":
			code := 0
			if s.active != "active" {
				code = 3
			}
			return platform.ExecResult{ExitCode: code, Stdout: s.active + "\n"}, nil
		case "enable":
			s.enabled = "enabled"
			if slices.Contains(spec.Argv[2:], "--now") {
				s.active = "active"
			}
		case "disable":
			s.enabled = "disabled"
			if slices.Contains(spec.Argv[2:], "--now") {
				s.active = "inactive"
			}
		case "start":
			s.active = "active"
		case "stop":
			s.active = "inactive"
		}
		return platform.ExecResult{ExitCode: 0}, nil
	})
}

type rlRunnerFunc func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error)

func (f rlRunnerFunc) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}

func newRLRootHarness(t *testing.T) (*engine.Engine, string, string, *resourcelimits.OSHost, *rlOOMDState, *uint64) {
	t.Helper()
	rawDir, err := os.MkdirTemp("/tmp", "wskit-rl-root-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rawDir) })
	if err := os.Chmod(rawDir, 0o700); err != nil { //nolint:gosec // private directory requires execute bit 0700
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(rawDir)
	if err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(filepath.Join(root, "sys", "fs", "cgroup"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sys", "fs", "cgroup", "cgroup.controllers"), []byte("cpu io memory pids\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	journalDir := filepath.Join(dir, "journal")

	oomdSt := &rlOOMDState{enabled: "disabled", active: "inactive"}
	oomdProv := &linux.OOMDProvider{Runner: oomdSt.runner(), Systemctl: "/usr/bin/systemctl"}

	ramBytes := uint64(59.5 * 1024 * 1024 * 1024)
	host := resourcelimits.NewOSHost("linux",
		resourcelimits.WithRoot(root),
		resourcelimits.WithCgroupRoot(""),
		resourcelimits.WithOfflineChecks(true),
		resourcelimits.WithOOMDProvider(oomdProv),
		resourcelimits.WithVendorOOMDDropIns([]linux.OOMDVendorDropIn{
			{OverridePath: "/etc/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf", Section: linux.OOMDSectionService},
			{OverridePath: "/etc/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf", Section: linux.OOMDSectionSlice},
		}),
		resourcelimits.WithMetricsReader(func(context.Context) (resourcelimits.HostMetrics, error) {
			oomdSt.mu.Lock()
			en := oomdSt.enabled == "enabled"
			ac := oomdSt.active == "active"
			oomdSt.mu.Unlock()
			return resourcelimits.HostMetrics{
				AgentUser:         "agent-01",
				AgentUID:          1001,
				TotalRAMBytes:     ramBytes,
				TotalSwapBytes:    16 * 1024 * 1024 * 1024,
				CPUCores:          16,
				Role:              resourcelimits.RoleDesktop,
				OOMDAvailable:     true,
				OOMDEnabled:       en,
				OOMDActive:        ac,
				UserManagerActive: true,
			}, nil
		}),
	)

	table := platformtest.NewProcessTable("boot-rl-root")
	cont := platformtest.NewContainment(table)
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if len(spec.Argv) > 0 && spec.Argv[0] == "/usr/bin/systemctl" {
			res, err := oomdProv.Runner.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env})
			if spec.Output != nil && res.Stdout != "" {
				_, _ = spec.Output.Write([]byte(res.Stdout))
			}
			return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
		}
		return contract.CommandResult{}, nil
	})
	opts := engine.Options{
		JournalDir:  journalDir,
		HostLock:    filepath.Join(dir, "host.lock"),
		Root:        root,
		Scope:       contract.ScopeRoot,
		Providers:   map[contract.StateProviderName]contract.StateProvider{oomdProv.Name(): oomdProv},
		Inspector:   table.Inspector(table.Spawn()),
		Containment: cont,
		LookupEnv:   func(string) (string, bool) { return "", false },
	}
	engine.EnableRootForTest(&opts)
	eng, err := engine.New(opts)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	return eng, root, journalDir, host, oomdSt, &ramBytes
}

// TestResourceLimitsWave1RootFreshProcessApplyRecoveryAndDrift proves B1 + B2 + H2
// end-to-end through the real Wave 1 Engine ScopeRoot admission and Resume paths.
func TestResourceLimitsWave1RootFreshProcessApplyRecoveryAndDrift(t *testing.T) {
	t.Parallel()
	eng, root, _, host, oomdSt, ramBytes := newRLRootHarness(t)

	// 1. StageRootPlan with process A's Unit on a completely empty root.
	uStage := resourcelimits.New(host)
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}}
	p, err := eng.StageRootPlan(t.Context(), uStage, in, "deadbeef")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}

	// 2. Live host fact drift must be rejected by fresh-instance ApplyRoot before any mutation.
	origRAM := *ramBytes
	*ramBytes = 32 * 1024 * 1024 * 1024
	if err := eng.ApplyRoot(t.Context(), resourcelimits.New(host), p, engine.ApprovalPhrase(p.Digest)); !errors.Is(err, engine.ErrRootInputsChanged) {
		t.Fatalf("ApplyRoot with drifted RAM = %v, want ErrRootInputsChanged", err)
	}
	*ramBytes = origRAM

	// 3. ApplyRoot with a BRAND-NEW Unit instance on the empty root succeeds cleanly.
	if err := eng.ApplyRoot(t.Context(), resourcelimits.New(host), p, engine.ApprovalPhrase(p.Digest)); err != nil {
		t.Fatalf("fresh-instance ApplyRoot on empty root failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, resourcelimits.PathAgentWorkSlice)); err != nil {
		t.Fatalf("missing agent-work.slice after ApplyRoot: %v", err)
	}
	oomdSt.mu.Lock()
	gotOOMD := oomdSt.enabled + ":" + oomdSt.active
	oomdSt.mu.Unlock()
	if gotOOMD != linux.OOMDStateEnabledActive {
		t.Fatalf("oomd state after ApplyRoot = %q, want %q", gotOOMD, linux.OOMDStateEnabledActive)
	}

	// 4. Crash/recovery test: stage a second change, interrupt at PointApplied, then Resume
	//    with ResolveRootUnit returning a brand-new resourcelimits.New(host).
	engCrash, crashRoot, _, crashHost, _, crashRAM := newRLRootHarness(t)
	_ = crashRAM
	in2 := contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}}
	p2, err := engCrash.StageRootPlan(t.Context(), resourcelimits.New(crashHost), in2, "cafebabe")
	if err != nil {
		t.Fatalf("StageRootPlan (crash): %v", err)
	}
	// Inject crash at PointApplied using a separate engine with Fault on the same journal/root.
	table := platformtest.NewProcessTable("boot-crash")
	cont := platformtest.NewContainment(table)
	prov := crashHost.OOMDProvider().(*linux.OOMDProvider)
	cont.SetRun(func(ctx context.Context, spec platform.LaunchSpec) (contract.CommandResult, error) {
		if len(spec.Argv) > 0 && spec.Argv[0] == "/usr/bin/systemctl" {
			res, err := prov.Runner.Run(ctx, platform.ExecSpec{Argv: spec.Argv, Env: spec.Env})
			if spec.Output != nil && res.Stdout != "" {
				_, _ = spec.Output.Write([]byte(res.Stdout))
			}
			return contract.CommandResult{ExitCode: res.ExitCode, Duration: res.Duration}, err
		}
		return contract.CommandResult{}, nil
	})
	journalDir := filepath.Join(filepath.Dir(crashRoot), "journal")
	hostLock := filepath.Join(filepath.Dir(crashRoot), "host.lock")
	interruptErr := errors.New("simulated crash at PointApplied")
	faultOpts := engine.Options{
		JournalDir:  journalDir,
		HostLock:    hostLock,
		Root:        crashRoot,
		Scope:       contract.ScopeRoot,
		Providers:   map[contract.StateProviderName]contract.StateProvider{prov.Name(): prov},
		Inspector:   table.Inspector(table.Spawn()),
		Containment: cont,
		LookupEnv:   func(string) (string, bool) { return "", false },
		Fault: func(pt engine.Point) {
			if pt == engine.PointApplied {
				panic(interruptErr)
			}
		},
	}
	engine.EnableRootForTest(&faultOpts)
	engFault, err := engine.New(faultOpts)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			got, ok := recover().(error)
			if !ok || !errors.Is(got, interruptErr) {
				t.Fatalf("ApplyRoot did not hit PointApplied panic: %v", got)
			}
		}()
		_ = engFault.ApplyRoot(t.Context(), resourcelimits.New(crashHost), p2, engine.ApprovalPhrase(p2.Digest))
	}()

	// Fresh process resumes via ResolveRootUnit returning a brand-new Unit instance.
	res, err := engCrash.Resume(t.Context(), nil, engine.ResumeOptions{
		ResolveRootUnit: func(_ context.Context, id contract.UnitID) (engine.RootUnit, error) {
			if id != contract.UnitResourceLimits {
				t.Fatalf("unexpected resolved unit %s", id)
			}
			return resourcelimits.New(crashHost), nil
		},
	})
	if err != nil || res.Action != engine.ResumeReapplied {
		t.Fatalf("fresh-instance Resume = %+v (%v), want ResumeReapplied", res, err)
	}
	if data, err := os.ReadFile(filepath.Join(crashRoot, "/etc/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf")); err != nil || !strings.Contains(string(data), "[Service]") { //nolint:gosec // temp dir test root
		t.Fatalf("resumed root install missing [Service] vendor drop-in: %q (%v)", data, err)
	}
}

// TestResourceLimitsEngineRevertRestoresRemoved0600File proves H4 through the
// real engine backup manifest (ReadBackup + ReadBackupMeta).
func TestResourceLimitsEngineRevertRestoresRemoved0600File(t *testing.T) {
	t.Parallel()
	eng, root, journalDir, host, _, _ := newRLRootHarness(t)

	// Seed a private 0600 session drop-in file on disk before Apply.
	privBytes := []byte("# private custom session drop-in\n")
	privPath := filepath.Join(root, resourcelimits.PathSessionLowDropIn)
	if err := os.MkdirAll(filepath.Dir(privPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privPath, privBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Opt out of desktop MemoryLow so Apply removes the 0600 file.
	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config:   map[contract.ConfigKey]string{resourcelimits.ConfigDesktopMemoryLow: "false"},
	}
	p, err := eng.StageRootPlan(t.Context(), resourcelimits.New(host), in, "beef0123")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), resourcelimits.New(host), p, engine.ApprovalPhrase(p.Digest)); err != nil {
		t.Fatalf("ApplyRoot: %v", err)
	}
	if _, err := os.Lstat(privPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be removed by opt-out Apply: %v", privPath, err)
	}

	// Read the verified receipt written by the engine.
	entries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("read receipts dir: %v (%d entries)", err, len(entries))
	}
	rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", entries[0].Name())) //nolint:gosec // temp dir journal receipt
	if err != nil {
		t.Fatal(err)
	}
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatal(err)
	}

	// Revert through a real engine transaction backed by the on-disk backup manifest.
	if err := engine.RunUnitRevertForTest(t.Context(), eng, resourcelimits.New(host), receipt); err != nil {
		t.Fatalf("RunUnitRevertForTest: %v", err)
	}

	info, err := os.Lstat(privPath)
	if err != nil {
		t.Fatalf("stat restored 0600 file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("restored removed private file mode = %o, want 0600", info.Mode().Perm())
	}
	got, err := os.ReadFile(privPath) //nolint:gosec // temp dir test root
	if err != nil || !bytes.Equal(got, privBytes) {
		t.Fatalf("restored bytes = %q (%v), want %q", got, err, privBytes)
	}
}

// TestResourceLimitsEngineRevertRestoresUserXattr proves H4 end-to-end through
// the real Wave 1 engine backup manifest and RestoreBackupFile: a pre-existing
// file carrying a user.* extended attribute is removed on opt-out apply and
// restored on revert with its exact bytes, 0600 mode, AND user extended attribute.
func TestResourceLimitsEngineRevertRestoresUserXattr(t *testing.T) {
	t.Parallel()
	eng, root, journalDir, host, _, _ := newRLRootHarness(t)

	privBytes := []byte("# custom session drop-in with xattr\n")
	privPath := filepath.Join(root, resourcelimits.PathSessionLowDropIn)
	if err := os.MkdirAll(filepath.Dir(privPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privPath, privBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	const attrName = "user.wskit_test_meta"
	wantAttrVal := []byte("preserve-me-h4")
	if err := unix.Setxattr(privPath, attrName, wantAttrVal, 0); err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) {
			t.Skipf("filesystem at %s does not support user xattrs: %v", privPath, err)
		}
		t.Fatalf("Setxattr: %v", err)
	}

	in := contract.Inputs{
		Platform: contract.PlatformFacts{OS: "linux"},
		Config:   map[contract.ConfigKey]string{resourcelimits.ConfigDesktopMemoryLow: "false"},
	}
	p, err := eng.StageRootPlan(t.Context(), resourcelimits.New(host), in, "cafe1234")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), resourcelimits.New(host), p, engine.ApprovalPhrase(p.Digest)); err != nil {
		t.Fatalf("ApplyRoot: %v", err)
	}
	if _, err := os.Lstat(privPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be removed: %v", privPath, err)
	}

	entries, err := os.ReadDir(filepath.Join(journalDir, "receipts"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("read receipts dir: %v (%d entries)", err, len(entries))
	}
	rawReceipt, err := os.ReadFile(filepath.Join(journalDir, "receipts", entries[0].Name())) //nolint:gosec // temp dir journal receipt
	if err != nil {
		t.Fatal(err)
	}
	var receipt contract.Receipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatal(err)
	}

	if err := engine.RunUnitRevertForTest(t.Context(), eng, resourcelimits.New(host), receipt); err != nil {
		t.Fatalf("RunUnitRevertForTest: %v", err)
	}

	info, err := os.Lstat(privPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("restored file mode = %v (%v), want 0600", info, err)
	}
	gotBytes, err := os.ReadFile(privPath) //nolint:gosec // temp dir test root
	if err != nil || !bytes.Equal(gotBytes, privBytes) {
		t.Fatalf("restored bytes = %q (%v), want %q", gotBytes, err, privBytes)
	}
	buf := make([]byte, 64)
	n, err := unix.Getxattr(privPath, attrName, buf)
	if err != nil {
		t.Fatalf("restored file lost extended attribute %s: %v", attrName, err)
	}
	if !bytes.Equal(buf[:n], wantAttrVal) {
		t.Fatalf("restored xattr %s = %q, want %q", attrName, buf[:n], wantAttrVal)
	}
}

// TestResourceLimitsEngineCleanInstallWithCgroupVerifyNoWorkload proves B2
// through the real Wave 1 Engine ApplyRoot with cgroup verification ENABLED
// and NO active agent-work.slice workload directory yet.
func TestResourceLimitsEngineCleanInstallWithCgroupVerifyNoWorkload(t *testing.T) {
	t.Parallel()
	eng, root, _, host, _, _ := newRLRootHarness(t)
	cgroupRoot := filepath.Join(root, "sys", "fs", "cgroup")
	// Re-build host with CgroupRoot ENABLED (not disabled!).
	hostWithCG := resourcelimits.NewOSHost("linux",
		resourcelimits.WithRoot(root),
		resourcelimits.WithCgroupRoot(cgroupRoot),
		resourcelimits.WithOfflineChecks(true),
		resourcelimits.WithOOMDProvider(host.OOMDProvider()),
		resourcelimits.WithVendorOOMDDropIns(host.VendorOOMDDropIns()),
		resourcelimits.WithMetricsReader(host.ReadMetrics),
	)
	u := resourcelimits.New(hostWithCG)
	in := contract.Inputs{Platform: contract.PlatformFacts{OS: "linux"}}
	p, err := eng.StageRootPlan(t.Context(), u, in, "face0001")
	if err != nil {
		t.Fatalf("StageRootPlan: %v", err)
	}
	if err := eng.ApplyRoot(t.Context(), resourcelimits.New(hostWithCG), p, engine.ApprovalPhrase(p.Digest)); err != nil {
		t.Fatalf("ApplyRoot with cgroup verification enabled and no active workload failed: %v", err)
	}
}
