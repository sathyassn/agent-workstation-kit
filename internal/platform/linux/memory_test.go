package linux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return dir
}

func TestParseMemoryStatNonReclaimableExcludesFileCache(t *testing.T) {
	t.Parallel()
	const sample = `anon 4831838208
file 13958643712
kernel 536870912
kernel_stack 16777216
pagetables 33554432
slab_reclaimable 419430400
slab_unreclaimable 117440512
`
	st, err := ParseMemoryStat([]byte(sample))
	if err != nil {
		t.Fatalf("ParseMemoryStat: %v", err)
	}
	want := uint64(4831838208 + 536870912)
	if got := st.NonReclaimableBytes(); got != want {
		t.Fatalf("NonReclaimableBytes = %d, want %d (must exclude file cache %d)", got, want, st.File)
	}
}

func TestParseMemoryStatFallbackWithoutKernelKey(t *testing.T) {
	t.Parallel()
	const sample = `anon 2000
file 999999
slab_reclaimable 50000
slab_unreclaimable 300
kernel_stack 100
pagetables 50
percpu 25
sock 10
`
	st, err := ParseMemoryStat([]byte(sample))
	if err != nil {
		t.Fatalf("ParseMemoryStat: %v", err)
	}
	want := uint64(2000 + 300 + 100 + 50 + 25 + 10)
	if got := st.NonReclaimableBytes(); got != want {
		t.Fatalf("NonReclaimableBytes fallback = %d, want %d", got, want)
	}
}

func TestMeasureNonAgentNonReclaimableFakeCgroups(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	writeCgroupStat := func(rel, body string) {
		t.Helper()
		dir := filepath.Join(root, rel)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "memory.stat"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCgroupStat("init.scope", "anon 1000\nfile 90000\nkernel 200\n")
	writeCgroupStat("system.slice", "anon 2000\nfile 500000\nkernel 500\n")
	writeCgroupStat("user.slice", "anon 10000\nfile 900000\nkernel 1000\n")
	writeCgroupStat("user.slice/user-1001.slice/user@1001.service/agent.slice", "anon 7000\nfile 400000\nkernel 400\n")

	got, err := MeasureNonAgentNonReclaimable(t.Context(), root, 1001)
	if err != nil {
		t.Fatalf("MeasureNonAgentNonReclaimable: %v", err)
	}
	// Total top-level non-reclaimable = (1000+200) + (2000+500) + (10000+1000) = 14700
	// Minus agent.slice non-reclaimable = (7000+400) = 7400
	// Expected = 7300 (file cache completely ignored)
	const want uint64 = 7300
	if got != want {
		t.Fatalf("MeasureNonAgentNonReclaimable = %d, want %d", got, want)
	}
}

func TestVerifyMemoryLowProtectionFakeCgroups(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	userSlice := filepath.Join(root, "user.slice")
	userUIDSlice := filepath.Join(userSlice, "user-1001.slice")
	userBase := filepath.Join(userUIDSlice, "user@1001.service")
	writeFile := func(dir, name, content string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const wantSession uint64 = 3435973836
	const wantApp uint64 = 5153960755
	// Linux page_counter rounds down to 4 KiB pages:
	// 3435973836 -> 3435970560, 5153960755 -> 5153959936, sum = 8589930496.
	writeFile(root, "cgroup.controllers", "cpu io memory pids\n")
	writeFile(userSlice, "memory.low", "8589930496\n")
	writeFile(userUIDSlice, "memory.low", "8589930496\n")
	writeFile(userBase, "memory.low", "8589930496\n")
	writeFile(filepath.Join(userBase, "session.slice"), "memory.low", "3435970560\n")
	writeFile(filepath.Join(userBase, "app.slice"), "memory.low", "5153959936\n")
	writeFile(filepath.Join(userBase, "agent.slice", "agent-work.slice"), "memory.low", "0\n")

	if err := VerifyMemoryLowProtection(t.Context(), root, 1001, wantSession, wantApp); err != nil {
		t.Fatalf("VerifyMemoryLowProtection failed on page-rounded valid fake cgroups: %v", err)
	}

	// If any ancestor loses protection (memory.low = 0), child protection is ineffective and must fail.
	writeFile(userUIDSlice, "memory.low", "0\n")
	if err := VerifyMemoryLowProtection(t.Context(), root, 1001, wantSession, wantApp); !errors.Is(err, ErrMemoryProtection) {
		t.Fatalf("expected ErrMemoryProtection when user-1001.slice ancestor has memory.low=0, got %v", err)
	}
	writeFile(userUIDSlice, "memory.low", "8589930496\n")

	// If agent-work.slice mistakenly carries MemoryLow > 0, verification must fail.
	writeFile(filepath.Join(userBase, "agent.slice", "agent-work.slice"), "memory.low", "1048576\n")
	if err := VerifyMemoryLowProtection(t.Context(), root, 1001, wantSession, wantApp); !errors.Is(err, ErrMemoryProtection) {
		t.Fatalf("expected ErrMemoryProtection when agent-work.slice has memory.low > 0, got %v", err)
	}
}

func TestVerifySessionOOMGroupOff(t *testing.T) {
	t.Parallel()
	dir := realTempDir(t)
	if err := os.WriteFile(filepath.Join(dir, "memory.oom.group"), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := VerifySessionOOMGroupOff(t.Context(), dir); err != nil {
		t.Fatalf("VerifySessionOOMGroupOff failed when 0: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.oom.group"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := VerifySessionOOMGroupOff(t.Context(), dir); !errors.Is(err, ErrSessionOOMGroupEnabled) {
		t.Fatalf("expected ErrSessionOOMGroupEnabled when 1, got %v", err)
	}
}

func TestSessionAndJobScopeArgvProperties(t *testing.T) {
	t.Parallel()
	sessArgv, err := SessionScopeArgv("/usr/bin/systemd-run", SessionScopeSpec{
		UnitName:       "agent-session-main.service",
		OOMScoreAdjust: DefaultAgentOOMScoreAdjust,
		Command:        []string{"/usr/bin/zsh", "-l"},
	})
	if err != nil {
		t.Fatalf("SessionScopeArgv: %v", err)
	}
	for _, want := range []string{
		"--user",
		"--collect",
		"--wait",
		"--slice=agent-work.slice",
		"--unit=agent-session-main.service",
		"OOMPolicy=continue",
		"ManagedOOMPreference=avoid",
		"OOMScoreAdjust=-200",
	} {
		if !slices.Contains(sessArgv, want) {
			t.Errorf("SessionScopeArgv %v missing %q", sessArgv, want)
		}
	}
	if slices.Contains(sessArgv, "--scope") {
		t.Errorf("SessionScopeArgv must use a transient .service unit, not --scope: %v", sessArgv)
	}

	// Must refuse OOMScoreAdjust=-1000 (immune) and >= 0 for agent CLI sessions.
	for _, bad := range []int{-1000, -1001, 0, 100} {
		if _, err := SessionScopeArgv("/usr/bin/systemd-run", SessionScopeSpec{
			UnitName:       "agent-session-bad.service",
			OOMScoreAdjust: bad,
			Command:        []string{"/usr/bin/zsh"},
		}); !errors.Is(err, ErrInvalidScopeSpec) {
			t.Errorf("OOMScoreAdjust=%d: got err %v, want ErrInvalidScopeSpec", bad, err)
		}
	}

	jobArgv, err := JobScopeArgv("/usr/bin/systemd-run", JobScopeSpec{
		UnitName:        "agent-job-test-1.scope",
		MemoryHighBytes: 4 * 1024 * 1024 * 1024,
		MemoryMaxBytes:  5 * 1024 * 1024 * 1024,
		Command:         []string{"go", "test", "./..."},
	})
	if err != nil {
		t.Fatalf("JobScopeArgv: %v", err)
	}
	for _, want := range []string{
		"--user",
		"--scope",
		"--slice=agent-work-jobs.slice",
		"--unit=agent-job-test-1.scope",
		"ManagedOOMPreference=none",
		"OOMPolicy=kill",
		"MemoryHigh=4294967296",
		"MemoryMax=5368709120",
		DefaultChoomBin,
		"-n",
		"0",
	} {
		if !slices.Contains(jobArgv, want) {
			t.Errorf("JobScopeArgv %v missing %q", jobArgv, want)
		}
	}
	for _, arg := range jobArgv {
		if strings.HasPrefix(arg, "OOMScoreAdjust=") {
			t.Errorf("JobScopeArgv must not pass unsupported scope property %q", arg)
		}
	}

	// Verify actual process-level oom_score_adj reading and verification.
	procRoot := realTempDir(t)
	for pid, score := range map[string]string{"4001": "-200\n", "4002": "0\n"} {
		dir := filepath.Join(procRoot, pid)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "oom_score_adj"), []byte(score), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := VerifyProcessOOMScoreAdjust(procRoot, 4001, -200); err != nil {
		t.Fatalf("VerifyProcessOOMScoreAdjust session: %v", err)
	}
	if err := VerifyProcessOOMScoreAdjust(procRoot, 4002, 0); err != nil {
		t.Fatalf("VerifyProcessOOMScoreAdjust job: %v", err)
	}
	if err := VerifyProcessOOMScoreAdjust(procRoot, 4002, -200); !errors.Is(err, ErrOOMScoreMismatch) {
		t.Fatalf("VerifyProcessOOMScoreAdjust mismatch = %v, want ErrOOMScoreMismatch", err)
	}
}

func TestParseKillEventsLinux(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	oomdLine := "systemd-oomd[412]: Killed /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/agent-job-build-7.scope due to memory pressure for /user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice being 68.40% > 60.00% for > 20s"
	ev, ok := ParseOOMDKillLine(oomdLine, now)
	if !ok {
		t.Fatalf("ParseOOMDKillLine did not match")
	}
	if ev.Source != KillSourceOOMD || ev.Scope != "agent-job-build-7.scope" {
		t.Fatalf("unexpected oomd event: %+v", ev)
	}

	kernelLine := "kernel: oom-kill:constraint=CONSTRAINT_MEMCG,nodemask=(null),cpuset=/,mems_allowed=0,oom_memcg=/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/agent-job-test-2.scope,task_memcg=/user.slice/user-1001.slice/user@1001.service/agent.slice/agent-work.slice/agent-work-jobs.slice/agent-job-test-2.scope,task=go-test-heavy,pid=4242,uid=1001"
	kev, ok := ParseKernelOOMLine(kernelLine, now)
	if !ok {
		t.Fatalf("ParseKernelOOMLine did not match")
	}
	if kev.Source != KillSourceKernelOOM || kev.Scope != "agent-job-test-2.scope" || kev.Command != "go-test-heavy" || kev.PID != 4242 {
		t.Fatalf("unexpected kernel event: %+v", kev)
	}

	before := CgroupMemoryEvents{High: 12, OOMKill: 0}
	after := CgroupMemoryEvents{High: 44, OOMKill: 1}
	cev, ok := DetectCgroupOOMKill(before, after, "agent-job-test-9.scope", "go test ./...", "sess-42", "agentctl attach agent-01 sess-42", now)
	if !ok {
		t.Fatalf("DetectCgroupOOMKill did not detect oom_kill increment")
	}
	if cev.Source != KillSourceKernelOOM || cev.Scope != "agent-job-test-9.scope" || !strings.Contains(cev.ResumeCommand, "agentctl attach agent-01 sess-42") {
		t.Fatalf("unexpected cgroup kill event: %+v", cev)
	}

	// CorrelateKillEvent enriches parsed oomd and kernel events with tracked job metadata.
	tracked := []JobMetadata{{
		Scope:         "agent-job-build-7.scope",
		Command:       "cargo test --workspace",
		PID:           7001,
		SessionID:     "sess-42",
		ResumeCommand: "agentctl attach agent-01 sess-42",
	}}
	enriched := CorrelateKillEvent(ev, tracked)
	if enriched.Command != "cargo test --workspace" || enriched.ResumeCommand != "agentctl attach agent-01 sess-42" || enriched.SessionID != "sess-42" {
		t.Fatalf("CorrelateKillEvent failed: %+v", enriched)
	}
}

func TestOOMDVendorSectionsAndProviderRoundTrip(t *testing.T) {
	t.Parallel()
	svcData, err := RenderOOMDVendorOverride(OOMDSectionService)
	if err != nil || !strings.Contains(string(svcData), "[Service]") {
		t.Fatalf("RenderOOMDVendorOverride(Service) = %q (%v)", svcData, err)
	}
	sliceData, err := RenderOOMDVendorOverride(OOMDSectionSlice)
	if err != nil || !strings.Contains(string(sliceData), "[Slice]") {
		t.Fatalf("RenderOOMDVendorOverride(Slice) = %q (%v)", sliceData, err)
	}
	if _, err := RenderOOMDVendorOverride("Unit"); !errors.Is(err, ErrInvalidScopeSpec) {
		t.Fatalf("RenderOOMDVendorOverride(Unit) = %v, want ErrInvalidScopeSpec", err)
	}

	// Test OOMDProvider enable/start and snapshot restore.
	enabled, active := "disabled", "inactive"
	runner := fakeRunnerFunc(func(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
		if len(spec.Argv) < 2 {
			return platform.ExecResult{ExitCode: 1}, nil
		}
		switch spec.Argv[1] {
		case "is-enabled":
			code := 0
			if enabled != "enabled" {
				code = 1
			}
			return platform.ExecResult{ExitCode: code, Stdout: enabled + "\n"}, nil
		case "is-active":
			code := 0
			if active != "active" {
				code = 3
			}
			return platform.ExecResult{ExitCode: code, Stdout: active + "\n"}, nil
		case "enable":
			enabled, active = "enabled", "active"
			return platform.ExecResult{ExitCode: 0}, nil
		case "disable":
			enabled, active = "disabled", "inactive"
			return platform.ExecResult{ExitCode: 0}, nil
		}
		return platform.ExecResult{ExitCode: 0}, nil
	})
	prov := &OOMDProvider{Runner: runner, Systemctl: "/usr/bin/systemctl"}
	snap, err := prov.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := prov.Write(t.Context(), StateKeyOOMDService, contract.State{Value: OOMDStateEnabledActive}); err != nil {
		t.Fatalf("Write enabled:active: %v", err)
	}
	st, err := prov.Read(t.Context(), StateKeyOOMDService)
	if err != nil || st.Value != OOMDStateEnabledActive {
		t.Fatalf("Read after enable = %+v (%v)", st, err)
	}
	if err := prov.Restore(t.Context(), snap); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	st, err = prov.Read(t.Context(), StateKeyOOMDService)
	if err != nil || st.Value != "disabled:inactive" {
		t.Fatalf("Read after restore = %+v (%v)", st, err)
	}
}

func TestJobFreezerFreezesLargestScopeAndThaws(t *testing.T) {
	t.Parallel()
	jobsDir := realTempDir(t)
	setupScope := func(name, memBytes string) string {
		t.Helper()
		dir := filepath.Join(jobsDir, name)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "memory.current"), []byte(memBytes+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.freeze"), []byte("0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	smallDir := setupScope("agent-job-small.scope", "1073741824")
	largeDir := setupScope("agent-job-large.scope", "8589934592")

	// Disabled (default): never touches cgroup.freeze.
	off := JobFreezer{Enabled: false, JobsSliceDir: jobsDir}
	if scope, froze, err := off.FreezeLargestJobScope(t.Context(), true); err != nil || froze || scope != "" {
		t.Fatalf("disabled freezer returned (%q, %v, %v)", scope, froze, err)
	}
	raw, _ := os.ReadFile(filepath.Join(largeDir, "cgroup.freeze")) //nolint:gosec // temp dir test fixture
	if strings.TrimSpace(string(raw)) != "0" {
		t.Fatalf("disabled freezer mutated cgroup.freeze to %q", raw)
	}

	// Opt-in enabled: freezes only the largest job scope, leaves smaller scope unfrozen.
	on := JobFreezer{Enabled: true, JobsSliceDir: jobsDir}
	scope, froze, err := on.FreezeLargestJobScope(t.Context(), true)
	if err != nil || !froze || scope != "agent-job-large.scope" {
		t.Fatalf("enabled freezer returned (%q, %v, %v), want agent-job-large.scope", scope, froze, err)
	}
	rawLarge, _ := os.ReadFile(filepath.Join(largeDir, "cgroup.freeze")) //nolint:gosec // temp dir test fixture
	rawSmall, _ := os.ReadFile(filepath.Join(smallDir, "cgroup.freeze")) //nolint:gosec // temp dir test fixture
	if strings.TrimSpace(string(rawLarge)) != "1" || strings.TrimSpace(string(rawSmall)) != "0" {
		t.Fatalf("freeze states large=%q small=%q, want 1 and 0", rawLarge, rawSmall)
	}
	if err := on.ThawJobScope(t.Context(), scope); err != nil {
		t.Fatalf("ThawJobScope: %v", err)
	}
	rawLarge, _ = os.ReadFile(filepath.Join(largeDir, "cgroup.freeze")) //nolint:gosec // temp dir test fixture
	if strings.TrimSpace(string(rawLarge)) != "0" {
		t.Fatalf("large scope not thawed: %q", rawLarge)
	}
}

type fakeRunnerFunc func(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error)

func (f fakeRunnerFunc) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	return f(ctx, spec)
}
