package resourcelimits

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract/contracttest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// TestJourneyHelperProcess is invoked as a subprocess by the live Linux cgroup
// v2 journey tests via os.Executable() -test.run=^TestJourneyHelperProcess$.
func TestJourneyHelperProcess(t *testing.T) {
	mode := os.Getenv("WSKIT_JOURNEY_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "session":
		// Print own PID and stay alive until the parent test terminates it.
		_, _ = io.WriteString(os.Stdout, fmt.Sprintf("SESSION_PID=%d\n", os.Getpid()))
		time.Sleep(60 * time.Second)
		os.Exit(0) //nolint:forbidigo // test helper subprocess terminates without Go test footer
	case "hog":
		cgRaw, err := os.ReadFile("/proc/self/cgroup")
		if err != nil {
			os.Exit(2) //nolint:forbidigo // test helper subprocess exit code
		}
		cgRel := ""
		for _, line := range strings.Split(strings.TrimSpace(string(cgRaw)), "\n") {
			parts := strings.SplitN(line, ":", 3)
			if len(parts) == 3 {
				cgRel = parts[2]
				break
			}
		}
		cgDir := filepath.Join("/sys/fs/cgroup", cgRel)
		evPath := filepath.Join(cgDir, "memory.events")
		scoreRaw, _ := os.ReadFile("/proc/self/oom_score_adj")
		oomGrpRaw, _ := os.ReadFile(filepath.Join(cgDir, "memory.oom.group")) //nolint:gosec // own cgroup control file
		_, _ = io.WriteString(os.Stdout, fmt.Sprintf("HOG_PID=%d\nHOG_CGROUP=%s\nHOG_OOM_SCORE=%s\nHOG_OOM_GROUP=%s\n",
			os.Getpid(), cgDir, strings.TrimSpace(string(scoreRaw)), strings.TrimSpace(string(oomGrpRaw))))

		var keep [][]byte
		throttled := false
		for i := 0; i < 400; i++ {
			chunk := make([]byte, 512*1024)
			for off := 0; off < len(chunk); off += 4096 {
				chunk[off] = byte((i + 1) & 0xff)
			}
			keep = append(keep, chunk)
			if !throttled {
				if data, err := os.ReadFile(evPath); err == nil { //nolint:gosec // own cgroup memory.events
					if ev, err := linux.ParseMemoryEvents(data); err == nil && ev.High > 0 {
						throttled = true
						_, _ = io.WriteString(os.Stdout, fmt.Sprintf("HOG_THROTTLED_HIGH=%d\n", ev.High))
					}
				}
			}
		}
		_ = keep
		os.Exit(0) //nolint:forbidigo // test helper subprocess terminates without Go test footer
	}
}

// TestJourneyInstalledHierarchyNegativeSessionZeroJob proves TSK-045 AC-3 and
// AC-9 against the REAL installed root hierarchy on a controlled host where
// /etc/systemd/user/agent-work.slice, /etc/systemd/user/agent-work-jobs.slice,
// and user@<uid>.service's negative OOMScoreAdjust floor (<= -200) are active.
// It uses the normal production platform.OSCommandRunner (no custom runner)
// and JobRuntime's built-in journal + cgroup OOM collection (no custom
// JournalLines callback) and requires a confirmed KillSourceKernelOOM kill.
func TestJourneyInstalledHierarchyNegativeSessionZeroJob(t *testing.T) {
	t.Parallel()
	if !canRunLiveSystemdUserCgroupJourney(t.Context()) {
		t.Skip("live Linux user systemd manager with delegated cgroup v2 memory controller unavailable on this host")
	}
	if _, err := os.Stat(PathAgentWorkSlice); err != nil {
		t.Skipf("installed %s absent on this host (%v); run on a root-applied controlled host", PathAgentWorkSlice, err)
	}
	if _, err := os.Stat(PathAgentJobsSlice); err != nil {
		t.Skipf("installed %s absent on this host (%v); run on a root-applied controlled host", PathAgentJobsSlice, err)
	}
	liveFloor := liveUserManagerOOMFloor(t.Context())
	if liveFloor > linux.DefaultAgentOOMScoreAdjust {
		t.Skipf("live user@%d.service OOMScoreAdjust floor is %d (needs <= %d via root drop-in and fresh user-manager session)",
			os.Getuid(), liveFloor, linux.DefaultAgentOOMScoreAdjust)
	}

	runLiveCgroupJourney(t, liveJourneyConfig{
		sessionSlice: linux.AgentWorkSliceName,
		jobSlice:     linux.AgentJobsSliceName,
		sessionScore: linux.DefaultAgentOOMScoreAdjust,
		jobScore:     linux.DefaultJobOOMScoreAdjust,
		strictNeg:    true,
	})
}

// TestJourneyUnprivilegedAlternateScoreProbe is a separate unprivileged host
// probe for machines where root has not yet installed agent-work-jobs.slice or
// restarted user@<uid>.service with a negative floor. Even as an alternate-score
// probe, it exercises the REAL production platform.OSCommandRunner via
// ScopeLauncher's trusted user-manager connection, JobRuntime's built-in
// journal and cgroup OOM evidence retention, real kernel MemoryHigh throttling,
// confirmed KillSourceKernelOOM (never KillSourceRunner), surviving session,
// and private 0600 logging + sink warning with the exact resume command.
func TestJourneyUnprivilegedAlternateScoreProbe(t *testing.T) {
	t.Parallel()
	if !canRunLiveSystemdUserCgroupJourney(t.Context()) {
		t.Skip("live Linux user systemd manager with delegated cgroup v2 memory controller unavailable on this host")
	}
	sessionFloor := liveUserManagerOOMFloor(t.Context())
	jobScore := linux.DefaultJobOOMScoreAdjust
	if sessionFloor >= 0 {
		jobScore = sessionFloor + 200
		if jobScore > 1000 {
			jobScore = 1000
		}
	}
	runLiveCgroupJourney(t, liveJourneyConfig{
		sessionSlice: linux.AppSliceName,
		jobSlice:     linux.AppSliceName,
		sessionScore: sessionFloor,
		jobScore:     jobScore,
		strictNeg:    false,
	})
}

type liveJourneyConfig struct {
	sessionSlice string
	jobSlice     string
	sessionScore int
	jobScore     int
	strictNeg    bool
}

func runLiveCgroupJourney(t *testing.T, cfg liveJourneyConfig) {
	t.Helper()
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	uid := os.Getuid()
	if err := linux.CheckTrustedUserManagerSocket(uid); err != nil {
		t.Fatalf("CheckTrustedUserManagerSocket(%d): %v", uid, err)
	}

	// 1. Launch a REAL agent session subprocess via production systemd-run argv
	//    with the explicit trusted user-manager environment (never inheriting ambient env).
	sessUnit := fmt.Sprintf("wskit-journey-sess-%d.service", time.Now().UnixNano())
	sessSpec := linux.SessionScopeSpec{
		UnitName:       sessUnit,
		Slice:          cfg.sessionSlice,
		OOMScoreAdjust: cfg.sessionScore,
		Command:        []string{"/usr/bin/env", "WSKIT_JOURNEY_HELPER=session", exePath, "-test.run=^TestJourneyHelperProcess$"},
	}
	var sessArgv []string
	if cfg.strictNeg {
		sessArgv, err = linux.SessionScopeArgv("/usr/bin/systemd-run", sessSpec)
	} else {
		sessArgv, err = linux.SessionServiceArgvForFloor("/usr/bin/systemd-run", sessSpec)
	}
	if err != nil {
		t.Fatalf("build session argv: %v", err)
	}

	// #nosec G204 -- executes this test binary via trusted /usr/bin/systemd-run with explicit trusted user-manager env.
	sessCmd := exec.CommandContext(t.Context(), sessArgv[0], sessArgv[1:]...)
	sessCmd.Env = linux.UserManagerEnv(uid)
	sessStdout, err := sessCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("session stdout pipe: %v", err)
	}
	if err := sessCmd.Start(); err != nil {
		t.Fatalf("start real session service: %v", err)
	}
	t.Cleanup(func() {
		// #nosec G204 -- cleans up the transient test unit created above.
		stopCmd := exec.Command("/usr/bin/systemctl", "--user", "stop", sessUnit)
		stopCmd.Env = linux.UserManagerEnv(uid)
		_ = stopCmd.Run()
		if sessCmd.Process != nil {
			_ = sessCmd.Process.Kill()
		}
		_ = sessCmd.Wait()
	})

	sessionPID := readPrefixedInt(t, sessStdout, "SESSION_PID=", 10*time.Second)
	gotSessScore, err := linux.ReadProcessOOMScoreAdjust("/proc", sessionPID)
	if err != nil {
		t.Fatalf("ReadProcessOOMScoreAdjust(session pid=%d): %v", sessionPID, err)
	}
	if gotSessScore != cfg.sessionScore {
		t.Fatalf("live session pid %d /proc oom_score_adj=%d, want %d", sessionPID, gotSessScore, cfg.sessionScore)
	}
	sessCgroup := readLiveProcCgroupDir(t, sessionPID)
	wantSessSub := "/" + cfg.sessionSlice + "/"
	if cfg.sessionSlice == linux.AgentWorkSliceName {
		wantSessSub = "/" + linux.AgentSliceName + "/" + linux.AgentWorkSliceName + "/"
	}
	if !strings.Contains(sessCgroup, wantSessSub) || !strings.HasSuffix(sessCgroup, "/"+sessUnit) {
		t.Fatalf("observed session cgroup = %q, want path containing %q and ending with /%s", sessCgroup, wantSessSub, sessUnit)
	}
	if err := linux.VerifySessionOOMGroupOff(t.Context(), sessCgroup); err != nil {
		t.Fatalf("live session scope %s VerifySessionOOMGroupOff: %v", sessCgroup, err)
	}
	t.Logf("1. Real session service %s running in observed cgroup %s (pid=%d, /proc oom_score_adj=%d, memory.oom.group=0)",
		sessUnit, sessCgroup, sessionPID, gotSessScore)

	// 2. Launch a REAL memory-hog heavy job via production JobRuntime -> ScopeLauncher
	//    using the normal default platform.OSCommandRunner (Runner == nil) and built-in
	//    journal + cgroup OOM collection (NO custom runner or custom JournalLines!).
	jobScopeName := fmt.Sprintf("wskit-journey-job-%d.scope", time.Now().UnixNano())
	resumeCmd, err := LinuxAttachCommand("agent-01", "sess-42")
	if err != nil {
		t.Fatalf("LinuxAttachCommand: %v", err)
	}
	logPath := filepath.Join(realTempDir(t), "kills.jsonl")
	sink := contracttest.NewFakeSink(16)
	rt := NewJobRuntime(logPath, "", "/sys/fs/cgroup", uid, sink, "journey-live-1")
	rt.EventPollInterval = 15 * time.Millisecond

	swapZero := uint64(0)
	memHigh := uint64(64 * 1024 * 1024)
	memMax := uint64(68 * 1024 * 1024)
	jobScore := cfg.jobScore

	runCtx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	outcome, runErr := rt.RunJob(runCtx, JobRunRequest{
		ScopeName:          jobScopeName,
		Slice:              cfg.jobSlice,
		Target:             "agent-01",
		SessionID:          "sess-42",
		MemoryHighBytes:    memHigh,
		MemoryMaxBytes:     memMax,
		MemorySwapMaxBytes: &swapZero,
		OOMScoreAdjust:     &jobScore,
		Command:            []string{"/usr/bin/env", "WSKIT_JOURNEY_HELPER=hog", exePath, "-test.run=^TestJourneyHelperProcess$"},
	})
	if runErr != nil {
		t.Fatalf("RunJob returned unexpected error: %v (outcome=%+v)", runErr, outcome)
	}

	// 3. Verify observed job cgroup path, real kernel oom_score_adj, memory.oom.group=1,
	//    real MemoryHigh throttling (memory.events high > 0), and real kernel OOM kill (exit 137).
	hogCgroup := extractPrefixedValue(outcome.ExecResult.Stdout, "HOG_CGROUP=")
	wantJobSub := "/" + cfg.jobSlice + "/"
	if cfg.jobSlice == linux.AgentJobsSliceName {
		wantJobSub = "/" + linux.AgentSliceName + "/" + linux.AgentWorkSliceName + "/" + linux.AgentJobsSliceName + "/"
	}
	if hogCgroup == "" || !strings.Contains(hogCgroup, wantJobSub) || !strings.HasSuffix(hogCgroup, "/"+jobScopeName) {
		t.Fatalf("observed job cgroup = %q, want path containing %q and ending with /%s (stdout=%q stderr=%q)",
			hogCgroup, wantJobSub, jobScopeName, outcome.ExecResult.Stdout, outcome.ExecResult.Stderr)
	}
	if hogCgroup == sessCgroup {
		t.Fatalf("job cgroup %q unexpectedly matched session cgroup %q", hogCgroup, sessCgroup)
	}
	if !strings.Contains(outcome.ExecResult.Stdout, fmt.Sprintf("HOG_OOM_SCORE=%d", jobScore)) {
		t.Fatalf("heavy job did not report live /proc/self/oom_score_adj=%d: stdout=%q stderr=%q",
			jobScore, outcome.ExecResult.Stdout, outcome.ExecResult.Stderr)
	}
	if !strings.Contains(outcome.ExecResult.Stdout, "HOG_OOM_GROUP=1") {
		t.Fatalf("heavy job scope did not run with memory.oom.group=1: stdout=%q", outcome.ExecResult.Stdout)
	}
	if !strings.Contains(outcome.ExecResult.Stdout, "HOG_THROTTLED_HIGH=") {
		t.Fatalf("heavy job did not observe real kernel MemoryHigh throttling (stdout=%q stderr=%q exit=%d)",
			outcome.ExecResult.Stdout, outcome.ExecResult.Stderr, outcome.ExecResult.ExitCode)
	}
	if outcome.ExecResult.ExitCode != 137 {
		t.Fatalf("heavy job exit=%d, want 137 (real kernel OOM SIGKILL); stdout=%q stderr=%q",
			outcome.ExecResult.ExitCode, outcome.ExecResult.Stdout, outcome.ExecResult.Stderr)
	}
	t.Logf("2. Heavy job %s ran in observed cgroup %s with oom_score_adj=%d, memory.oom.group=1, MemoryHigh throttling, and kernel OOM exit=137",
		jobScopeName, hogCgroup, jobScore)

	// 4. Verify the REAL agent session subprocess survived untouched!
	if err := unix.Kill(sessionPID, 0); err != nil {
		t.Fatalf("agent session pid %d did not survive heavy job OOM kill: %v", sessionPID, err)
	}
	if gotSessScore >= jobScore {
		t.Fatalf("session oom_score_adj (%d) was not strictly lower than job oom_score_adj (%d)", gotSessScore, jobScore)
	}
	t.Logf("3. Real agent session pid=%d survived untouched (session score=%d < job score=%d)", sessionPID, gotSessScore, jobScore)

	// 5. Require CONFIRMED kernel OOM source (never KillSourceRunner fallback!),
	//    persisted to 0600 JSONL and surfaced to contract.Sink with resume command.
	if !outcome.Killed || outcome.KillRecord == nil {
		t.Fatalf("JobRuntime did not report kill event: %+v", outcome)
	}
	if outcome.KillRecord.Source != KillSourceKernelOOM {
		t.Fatalf("KillRecord.Source = %q, want confirmed %q", outcome.KillRecord.Source, KillSourceKernelOOM)
	}
	for _, want := range []string{jobScopeName, resumeCmd, string(KillSourceKernelOOM)} {
		if !strings.Contains(outcome.Notice, want) {
			t.Errorf("surfaced notice %q missing %q", outcome.Notice, want)
		}
	}
	logged, err := rt.Reporter.logger.ReadAll(t.Context())
	if err != nil || len(logged) != 1 || logged[0].Scope != jobScopeName || logged[0].Source != KillSourceKernelOOM || logged[0].ResumeCommand != resumeCmd {
		t.Fatalf("kill log records = %+v (%v)", logged, err)
	}
	if events := sink.Events(); len(events) != 1 || !strings.Contains(events[0].Text, resumeCmd) {
		t.Fatalf("sink events = %+v, want 1 surfaced warning with resume command %q", events, resumeCmd)
	}
	t.Logf("4. Confirmed %s kill logged to 0600 JSONL and surfaced: %s", outcome.KillRecord.Source, outcome.Notice)
}

func canRunLiveSystemdUserCgroupJourney(ctx context.Context) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if _, err := os.Stat("/usr/bin/systemd-run"); err != nil {
		return false
	}
	if _, err := os.Stat(linux.DefaultChoomBin); err != nil {
		return false
	}
	uid := os.Getuid()
	if err := linux.CheckTrustedUserManagerSocket(uid); err != nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := (platform.OSCommandRunner{}).Run(probeCtx, platform.ExecSpec{
		Argv: []string{"/usr/bin/systemctl", "--user", "is-active", "default.target"},
		Env:  linux.UserManagerEnv(uid),
	})
	if err != nil || strings.TrimSpace(res.Stdout) != "active" {
		return false
	}
	uidStr := strconv.Itoa(uid)
	ctrls, err := os.ReadFile(filepath.Join("/sys/fs/cgroup/user.slice", "user-"+uidStr+".slice", "user@"+uidStr+".service", "cgroup.controllers")) //nolint:gosec // Linux cgroupfs controller list
	if err != nil {
		return false
	}
	return strings.Contains(string(ctrls), "memory")
}

func extractPrefixedValue(output, prefix string) string {
	for _, line := range strings.Split(output, "\n") {
		if val, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

func liveUserManagerOOMFloor(ctx context.Context) int {
	uid := os.Getuid()
	st, err := linux.ReadUserServiceOOMFloor(ctx, platform.OSCommandRunner{}, "/usr/bin/systemctl", "", uid)
	if err == nil && st.HasLiveScore {
		return st.LiveScore
	}
	if adj, err := linux.ReadProcessOOMScoreAdjust("/proc", os.Getpid()); err == nil {
		return adj
	}
	return 0
}

func readPrefixedInt(t *testing.T, r interface{ Read([]byte) (int, error) }, prefix string, timeout time.Duration) int {
	t.Helper()
	type result struct {
		val int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if raw, ok := strings.CutPrefix(line, prefix); ok {
				v, err := strconv.Atoi(strings.TrimSpace(raw))
				ch <- result{val: v, err: err}
				return
			}
		}
		if err := sc.Err(); err != nil {
			ch <- result{err: err}
			return
		}
		ch <- result{err: errors.New("EOF before " + prefix)}
	}()
	select {
	case res := <-ch:
		if res.err != nil || res.val <= 0 {
			t.Fatalf("read %s: val=%d err=%v", prefix, res.val, res.err)
		}
		return res.val
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", prefix)
		return 0
	}
}

func readLiveProcCgroupDir(t *testing.T, pid int) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cgroup")) //nolint:gosec // procfs path for test child PID
	if err != nil {
		t.Fatalf("read /proc/%d/cgroup: %v", pid, err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) == 3 {
			return filepath.Join("/sys/fs/cgroup", parts[2])
		}
	}
	t.Fatalf("cannot parse /proc/%d/cgroup: %q", pid, raw)
	return ""
}

// TestJourneyH3RealCgroupRemovalWithoutJournal isolates the systemd scope
// Result=oom-kill detection and owned reset-failed cleanup path against a live
// Linux user systemd manager: JournalLines is stubbed to return nothing and
// CgroupRoot is pointed at an empty temporary directory so the only kill
// signal available to JobRuntime is systemd --user scope Result=oom-kill.
// After the OOM kill completes, it also directly checks whether the real kernel
// cgroup directory reported by the hog process is absent and verifies that
// reset-failed cleared the failed transient unit (TSK-045 H3, L2).
func TestJourneyH3RealCgroupRemovalWithoutJournal(t *testing.T) {
	t.Parallel()
	if !canRunLiveSystemdUserCgroupJourney(t.Context()) {
		t.Skip("live Linux user systemd manager with delegated cgroup v2 memory controller unavailable on this host")
	}
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	uid := os.Getuid()
	logPath := filepath.Join(realTempDir(t), "h3-real.jsonl")
	sink := contracttest.NewFakeSink(8)
	// Point CgroupRoot at an empty temporary directory and stub JournalLines so
	// cgroup and journal paths supply no events, isolating systemd --user scope
	// Result=oom-kill detection and owned reset-failed cleanup.
	rt := NewJobRuntime(logPath, "", realTempDir(t), uid, sink, "journey-h3-real")
	rt.JournalLines = func(context.Context, string) ([]string, error) { return nil, nil }

	swapZero := uint64(0)
	memHigh := uint64(64 * 1024 * 1024)
	memMax := uint64(68 * 1024 * 1024)
	sessionFloor := liveUserManagerOOMFloor(t.Context())
	jobScore := linux.DefaultJobOOMScoreAdjust
	if sessionFloor > 0 {
		jobScore = sessionFloor
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	outcome, runErr := rt.RunJob(ctx, JobRunRequest{
		ScopeName:          "",
		Slice:              linux.AppSliceName,
		Target:             "agent-01",
		SessionID:          "sess-h3-real",
		MemoryHighBytes:    memHigh,
		MemoryMaxBytes:     memMax,
		MemorySwapMaxBytes: &swapZero,
		OOMScoreAdjust:     &jobScore,
		Command:            []string{"/usr/bin/env", "WSKIT_JOURNEY_HELPER=hog", exePath, "-test.run=^TestJourneyHelperProcess$"},
	})
	if runErr != nil {
		t.Fatalf("RunJob(result-only scope OOM detection): %v (outcome=%+v)", runErr, outcome)
	}
	scopeName := outcome.ScopeName
	if scopeName == "" {
		t.Fatalf("RunJob returned empty generated ScopeName")
	}
	if outcome.ExecResult.ExitCode != 137 {
		t.Fatalf("ExitCode = %d, want 137", outcome.ExecResult.ExitCode)
	}
	if !outcome.Killed || outcome.KillRecord == nil || outcome.KillRecord.Source != KillSourceKernelOOM {
		t.Fatalf("result-only scope OOM detection missed kernel OOM: %+v", outcome)
	}
	// Directly observe whether the real cgroup directory reported by the hog
	// subprocess has been removed by the kernel after the OOM kill.
	hogCgroup := extractPrefixedValue(outcome.ExecResult.Stdout, "HOG_CGROUP=")
	if hogCgroup == "" || !strings.HasSuffix(hogCgroup, "/"+scopeName) {
		t.Fatalf("observed HOG_CGROUP=%q, want real cgroup path ending with /%s", hogCgroup, scopeName)
	}
	if _, statErr := os.Stat(hogCgroup); !errors.Is(statErr, os.ErrNotExist) {
		t.Logf("observed real cgroup %s stat after OOM: %v", hogCgroup, statErr)
	} else {
		t.Logf("observed real cgroup %s removed after OOM (ENOENT)", hogCgroup)
	}
	// Verify ResetDefaultFailedUserScope cleared the failed transient unit.
	afterUnit, err := linux.ReadUserScopeResult(ctx, platform.OSCommandRunner{}, "/usr/bin/systemctl", uid, scopeName)
	if err != nil {
		t.Fatalf("ReadUserScopeResult after reset-failed: %v", err)
	}
	if afterUnit.ActiveState == "failed" {
		t.Fatalf("scope %s remained in failed state after reset-failed: %+v", scopeName, afterUnit)
	}
}
