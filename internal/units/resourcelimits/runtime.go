package resourcelimits

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

const (
	defaultFreezePollInterval = 250 * time.Millisecond
	defaultEventPollInterval  = 10 * time.Millisecond
	defaultJournalctlBin      = "/usr/bin/journalctl"
	defaultSystemctlBin       = "/usr/bin/systemctl"
	flagJournalNoPager        = "--no-pager"
	flagJournalShowCursor     = "--show-cursor"
	flagJournalOutputPrecise  = "--output=short-iso-precise"
	flagJournalOOMDUnit       = "--unit=systemd-oomd.service"
	envTrustedPath            = "PATH=/usr/bin:/bin"
	envLocaleC                = "LC_ALL=C"
	thawCleanupTimeout        = 5 * time.Second
	journalCursorPrefix       = "-- cursor:"
	maxJournalDiagBytes       = 8 << 10
	maxJournalLineBytes       = 64 << 10
	maxRetainedJournalMatches = 16
	maxJournalErrSnippetBytes = 512
	systemdResultOOMKill      = "oom-kill"
	systemdStateFailed        = "failed"
)

// JobRunRequest describes one heavy Linux job launched under JobRuntime.
type JobRunRequest struct {
	ScopeName          string
	Slice              string
	Target             string
	SessionID          string
	ResumeCommand      string
	MemoryHighBytes    uint64
	MemoryMaxBytes     uint64
	MemorySwapMaxBytes *uint64
	PageSize           uint64
	OOMScoreAdjust     *int
	// Stdout and Stderr, when non-nil, stream the heavy job's output live while
	// MaxCaptureBytes bounds the in-memory tail retained in ExecResult (M6).
	Stdout          io.Writer
	Stderr          io.Writer
	MaxCaptureBytes int
	// RunnerStopTrigger, when non-nil, lets the runner itself cancel and stop
	// the running job with a reason string (reported as KillSourceRunner).
	RunnerStopTrigger <-chan string
	Command           []string
}

// ResolveJobResumeCommand validates and derives the session resume command
// required before starting a heavy job so any kill notification always carries
// a runnable resume command (TSK-045 M5).
func ResolveJobResumeCommand(target, sessionID, explicit string) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed, nil
	}
	target = strings.TrimSpace(target)
	sessionID = strings.TrimSpace(sessionID)
	if target != "" && sessionID != "" {
		return LinuxAttachCommand(target, sessionID)
	}
	if target != "" || sessionID != "" {
		return "", fmt.Errorf("%w: both target and session ID are required when --resume-command is omitted", ErrInvalidConfig)
	}
	return "", fmt.Errorf("%w: resume command (or both target and session ID) is required before launching a heavy job", ErrInvalidConfig)
}

// JobRunOutcome summarises the execution and any kill/freeze events observed
// for a managed heavy job.
type JobRunOutcome struct {
	ScopeName   string
	ExecResult  platform.ExecResult
	Killed      bool
	KillRecord  *KillRecord
	Notice      string
	FreezeState linux.FreezeAction
}

// JobRuntime connects Linux job-scope launching, live cgroup/journal kill
// detection, optional policy-driven live pressure freezing with guaranteed
// thaw, private 0600 kill logging, and event-sink surfacing
// (TSK-045 AC-3, AC-5, AC-7).
type JobRuntime struct {
	Launcher           linux.ScopeLauncher
	Reporter           *KillReporter
	Freezer            *linux.PressureFreezeController
	CgroupRoot         string
	AgentUID           int
	PolicyPath         string
	JournalctlBin      string
	SystemctlBin       string
	FreezePollInterval time.Duration
	EventPollInterval  time.Duration
	Now                func() time.Time
	JournalLines       func(ctx context.Context, scopeName string) ([]string, error)
	ScopeResult        func(ctx context.Context, scopeName string) (linux.ScopeUnitResult, error)
	ResetFailedScope   func(ctx context.Context, scopeName string) error

	defaultJournalLines func(ctx context.Context, scopeName string) ([]string, error)

	scopeMu        sync.Mutex
	inFlightScopes map[string]struct{}

	monOpMu          sync.Mutex
	monMu            sync.Mutex
	activeJobs       int
	liveJobs         int
	monCancel        context.CancelFunc
	monDone          chan struct{}
	lastFreezeAction linux.FreezeAction
	lastFreezeErr    error
}

type journalSnapshot struct {
	since      time.Time
	until      time.Time
	userCursor string
	oomdCursor string
	userErr    error
	oomdErr    error
}

// NewJobRuntime constructs a Linux JobRuntime connected to a private KillLogger
// (defaulting to writable private user state for non-root callers), a default
// systemd journal collector, and contract.Sink, loading policyPath when present
// to drive the optional live pressure freezer.
func NewJobRuntime(logPath, policyPath, cgroupRoot string, agentUID int, sink contract.Sink, runID contract.RunID) *JobRuntime {
	if logPath == "" {
		logPath = ResolveDefaultKillLogPath(os.Getenv)
	}
	if cgroupRoot == "" {
		cgroupRoot = defaultCgroupRoot
	}
	if policyPath == "" {
		policyPath = PathResourcePolicyConf
	}
	uidCopy := agentUID
	reporter := NewKillReporter(NewKillLogger(logPath), sink, runID)
	rt := &JobRuntime{
		Launcher:           linux.ScopeLauncher{UID: &uidCopy},
		Reporter:           reporter,
		CgroupRoot:         cgroupRoot,
		AgentUID:           agentUID,
		PolicyPath:         policyPath,
		JournalctlBin:      defaultJournalctlBin,
		SystemctlBin:       defaultSystemctlBin,
		FreezePollInterval: defaultFreezePollInterval,
		EventPollInterval:  defaultEventPollInterval,
		Now:                time.Now,
	}
	defaultFn := rt.readSystemdJournalLines
	rt.defaultJournalLines = defaultFn
	rt.JournalLines = defaultFn
	jobsDir := filepath.Join(cgroupRoot, "user.slice",
		"user-"+strconv.Itoa(agentUID)+".slice",
		"user@"+strconv.Itoa(agentUID)+".service",
		linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName)
	if ctrl, err := linux.NewPressureFreezeControllerFromPolicy(policyPath, jobsDir); err == nil {
		rt.Freezer = ctrl
	}
	return rt
}

func (r *JobRuntime) usesDefaultJournalCollector() bool {
	if r.JournalLines == nil || r.defaultJournalLines == nil {
		return false
	}
	return reflect.ValueOf(r.JournalLines).Pointer() == reflect.ValueOf(r.defaultJournalLines).Pointer()
}

func (r *JobRuntime) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func (r *JobRuntime) freezePollInterval() time.Duration {
	if r.FreezePollInterval > 0 {
		return r.FreezePollInterval
	}
	return defaultFreezePollInterval
}

func (r *JobRuntime) eventPollInterval() time.Duration {
	if r.EventPollInterval > 0 {
		return r.EventPollInterval
	}
	return defaultEventPollInterval
}

func (r *JobRuntime) journalctlBin() string {
	if r.JournalctlBin != "" {
		return r.JournalctlBin
	}
	return defaultJournalctlBin
}

func (r *JobRuntime) systemctlBin() string {
	if r.SystemctlBin != "" {
		return r.SystemctlBin
	}
	return defaultSystemctlBin
}

func (r *JobRuntime) effectiveRunner() platform.CommandRunner {
	if r.Launcher.Runner != nil {
		return r.Launcher.Runner
	}
	return platform.OSCommandRunner{}
}

// ReadDefaultUserScopeResult queries systemd --user for scopeName's
// ActiveState, SubState, and Result so OOM kills remain observable even after
// the kernel removes the scope's cgroup v2 directory (TSK-045 H3).
func (r *JobRuntime) ReadDefaultUserScopeResult(ctx context.Context, scopeName string) (linux.ScopeUnitResult, error) {
	res, err := linux.ReadUserScopeResult(ctx, r.effectiveRunner(), r.systemctlBin(), r.AgentUID, scopeName)
	if err != nil {
		return linux.ScopeUnitResult{}, fmt.Errorf("read default user scope result %q: %w", scopeName, err)
	}
	return res, nil
}

// ResetDefaultFailedUserScope clears the failed state of a transient job scope
// after its OOM result has been recorded.
func (r *JobRuntime) ResetDefaultFailedUserScope(ctx context.Context, scopeName string) error {
	if err := linux.ResetFailedUserScope(ctx, r.effectiveRunner(), r.systemctlBin(), r.AgentUID, scopeName); err != nil {
		return fmt.Errorf("reset failed user scope %q: %w", scopeName, err)
	}
	return nil
}

func (r *JobRuntime) readScopeResult(ctx context.Context, scopeName string) (linux.ScopeUnitResult, error) {
	var (
		res linux.ScopeUnitResult
		err error
	)
	if r.ScopeResult != nil {
		res, err = r.ScopeResult(ctx, scopeName)
	} else {
		res, err = r.ReadDefaultUserScopeResult(ctx, scopeName)
	}
	if err != nil {
		return linux.ScopeUnitResult{}, err
	}
	if !res.Valid() {
		return linux.ScopeUnitResult{}, fmt.Errorf("%w: scope lookup %q returned incomplete unit state (missing required LoadState, ActiveState, SubState, or Result)", linux.ErrResourceHostInvalid, scopeName)
	}
	return res, nil
}

func (r *JobRuntime) resetFailedScope(ctx context.Context, scopeName string) error {
	if r.ResetFailedScope != nil {
		return r.ResetFailedScope(ctx, scopeName)
	}
	return r.ResetDefaultFailedUserScope(ctx, scopeName)
}

func newUniqueJobScopeName() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("agent-job-%d.scope", time.Now().UTC().UnixNano())
	}
	return fmt.Sprintf("agent-job-%d-%s.scope", time.Now().UTC().UnixNano(), hex.EncodeToString(raw[:]))
}

func newJobInvocationDescription() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("wskit-job-%d", time.Now().UTC().UnixNano())
	}
	return "wskit-job-" + hex.EncodeToString(raw[:])
}

func (r *JobRuntime) acquireInFlightScope(scopeName string) (func(), bool) {
	if scopeName == "" {
		return func() {}, true
	}
	r.scopeMu.Lock()
	defer r.scopeMu.Unlock()
	if r.inFlightScopes == nil {
		r.inFlightScopes = make(map[string]struct{})
	}
	if _, busy := r.inFlightScopes[scopeName]; busy {
		return nil, false
	}
	r.inFlightScopes[scopeName] = struct{}{}
	return func() {
		r.scopeMu.Lock()
		delete(r.inFlightScopes, scopeName)
		r.scopeMu.Unlock()
	}, true
}

func scopeOwnedByInvocation(post linux.ScopeUnitResult, wantDesc, preInvocationID string) bool {
	if wantDesc == "" || post.Description != wantDesc {
		return false
	}
	if preInvocationID != "" && post.InvocationID == preInvocationID {
		return false
	}
	return true
}

// scopeForeignOwner reports whether post proves a different invocation owns or
// replaced scopeName (so journal lines, cgroup counters, and scope results must
// not be attributed to this launch). A cleanly absent or unloaded unit
// (LoadState=not-found, ActiveState=inactive, empty InvocationID, Description
// empty or equal to scopeName) returns false (TSK-045 H8).
func scopeForeignOwner(post linux.ScopeUnitResult, scopeName, wantDesc, preInvocationID string) bool {
	if scopeOwnedByInvocation(post, wantDesc, preInvocationID) {
		return false
	}
	if post.Occupied() {
		return true
	}
	if post.LoadState == "loaded" {
		return true
	}
	if post.InvocationID != "" {
		return true
	}
	if post.Description != "" && post.Description != scopeName {
		return true
	}
	return false
}

func isSystemdRunScopeRejected(stderr, scopeName string) bool {
	for _, rawLine := range strings.Split(stderr, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if scopeName != "" && strings.Contains(line, "Unit "+scopeName+" already exists") {
			return true
		}
		if strings.HasPrefix(line, "Failed to start transient scope unit:") {
			if scopeName != "" && strings.Contains(line, ".scope") && !strings.Contains(line, scopeName) {
				continue
			}
			return true
		}
	}
	return false
}

func (r *JobRuntime) captureJournalSnapshot(ctx context.Context) journalSnapshot {
	snap := journalSnapshot{since: r.now().UTC()}
	runner := r.effectiveRunner()
	bin := r.journalctlBin()

	userRes, uErr := runner.Run(ctx, platform.ExecSpec{
		Argv:            []string{bin, flagSystemctlUser, "-n", "0", flagJournalShowCursor, flagJournalNoPager},
		Env:             linux.UserManagerEnv(r.AgentUID),
		MaxCaptureBytes: maxJournalDiagBytes,
	})
	if uErr != nil {
		snap.userErr = fmt.Errorf("capture user journal cursor: %w", uErr)
	} else if userRes.ExitCode != 0 {
		snap.userErr = fmt.Errorf("capture user journal cursor: journalctl exited %d: %s", userRes.ExitCode, boundedDiagnostic(userRes.Stderr))
	} else {
		snap.userCursor = parseJournalCursor(userRes.Stdout)
	}

	oomdRes, oErr := runner.Run(ctx, platform.ExecSpec{
		Argv:            []string{bin, "-n", "0", flagJournalShowCursor, flagJournalNoPager, flagJournalOOMDUnit},
		Env:             []string{envTrustedPath, envLocaleC},
		MaxCaptureBytes: maxJournalDiagBytes,
	})
	if oErr != nil {
		snap.oomdErr = fmt.Errorf("capture systemd-oomd journal cursor: %w", oErr)
	} else if oomdRes.ExitCode != 0 {
		snap.oomdErr = fmt.Errorf("capture systemd-oomd journal cursor: journalctl exited %d: %s", oomdRes.ExitCode, boundedDiagnostic(oomdRes.Stderr))
	} else {
		snap.oomdCursor = parseJournalCursor(oomdRes.Stdout)
	}

	return snap
}

func parseJournalCursor(out string) string {
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, journalCursorPrefix) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, journalCursorPrefix))
		}
	}
	return ""
}

func formatJournalSince(ts time.Time) string {
	return ts.UTC().Format("2006-01-02 15:04:05.000000 UTC")
}

func formatJournalUntil(ts time.Time) string {
	u := ts.UTC()
	trunc := u.Truncate(time.Microsecond)
	if u.After(trunc) {
		trunc = trunc.Add(time.Microsecond)
	}
	return trunc.Format("2006-01-02 15:04:05.000000 UTC")
}

func parseJournalLineTimestamp(line string) (time.Time, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return time.Time{}, false
	}
	tok := trimmed
	if idx := strings.IndexAny(tok, " \t"); idx > 0 {
		tok = tok[:idx]
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999-0700",
		"2006-01-02T15:04:05-0700",
	} {
		if ts, err := time.Parse(layout, tok); err == nil {
			return ts.UTC(), true
		}
	}
	return time.Time{}, false
}

func boundedDiagnostic(raw string) string {
	clean := redact.Line(raw)
	if len(clean) <= maxJournalErrSnippetBytes {
		return clean
	}
	return clean[:maxJournalErrSnippetBytes] + "..."
}

type streamCountWriter struct {
	w io.Writer
	n int64
}

func (s *streamCountWriter) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	s.n += int64(n)
	if err != nil {
		return n, fmt.Errorf("stream journal: %w", err)
	}
	return n, nil
}

func isMatchingJournalKillLine(line, wantScope, wantCgroupPath string, wantUID int) bool {
	ev, ok := linux.ParseOOMDKillLine(line, time.Time{})
	if !ok {
		ev, ok = linux.ParseKernelOOMLine(line, time.Time{})
		if !ok {
			return false
		}
	}
	return journalEventMatchesTarget(ev, wantScope, wantCgroupPath, wantUID)
}

func (r *JobRuntime) readSystemdJournalLines(ctx context.Context, scopeName string) ([]string, error) {
	return r.readSystemdJournalLinesSince(ctx, scopeName, r.scopeCgroupPath("", scopeName), journalSnapshot{since: r.now().UTC()})
}

func (r *JobRuntime) readSystemdJournalLinesSince(ctx context.Context, scopeName, wantCgroupPath string, snap journalSnapshot) ([]string, error) {
	if scopeName == "" {
		return nil, nil
	}
	runner := r.effectiveRunner()
	bin := r.journalctlBin()
	var lines []string
	var errs []error
	if snap.userErr != nil {
		errs = append(errs, snap.userErr)
	}
	if snap.oomdErr != nil {
		errs = append(errs, snap.oomdErr)
	}

	// 1. User manager journal for the transient job scope, bounded to entries
	//    emitted after this launch (and at or before observed exit/disappearance)
	//    with sub-second fallback and bounded streaming capture (TSK-045 H3, H8, M8, M9, M14).
	userArgv := []string{bin, flagSystemctlUser, flagJournalNoPager, flagJournalOutputPrecise, "--unit=" + scopeName}
	if snap.userCursor != "" {
		userArgv = append(userArgv, "--after-cursor="+snap.userCursor)
	} else {
		userArgv = append(userArgv, "--since="+formatJournalSince(snap.since))
	}
	if !snap.until.IsZero() {
		userArgv = append(userArgv, "--until="+formatJournalUntil(snap.until))
	}
	userMatches, uErr := runBoundedJournalQuery(ctx, runner, userArgv, linux.UserManagerEnv(r.AgentUID),
		scopeName, wantCgroupPath, r.AgentUID, snap.since, snap.until)
	lines = append(lines, userMatches...)
	if uErr != nil {
		errs = append(errs, fmt.Errorf("read user journal for %q: %w", scopeName, uErr))
	}

	// 2. System systemd-oomd journal, similarly bounded and streamed.
	oomdArgv := []string{bin, flagJournalNoPager, flagJournalOutputPrecise, flagJournalOOMDUnit}
	if snap.oomdCursor != "" {
		oomdArgv = append(oomdArgv, "--after-cursor="+snap.oomdCursor)
	} else {
		oomdArgv = append(oomdArgv, "--since="+formatJournalSince(snap.since))
	}
	if !snap.until.IsZero() {
		oomdArgv = append(oomdArgv, "--until="+formatJournalUntil(snap.until))
	}
	oomdMatches, oErr := runBoundedJournalQuery(ctx, runner, oomdArgv, []string{envTrustedPath, envLocaleC},
		scopeName, wantCgroupPath, r.AgentUID, snap.since, snap.until)
	lines = append(lines, oomdMatches...)
	if oErr != nil {
		errs = append(errs, fmt.Errorf("read systemd-oomd journal: %w", oErr))
	}

	if len(errs) > 0 {
		return lines, errors.Join(errs...)
	}
	return lines, nil
}

// journalLineWriter buffers at most maxJournalLineBytes per line and emits only
// complete newline-terminated lines (or a trailing non-overflow line on Flush).
// Oversized fragments are discarded through the next newline so an incomplete
// chunk is never promoted to a complete line on a failed stream (TSK-045 M14).
type journalLineWriter struct {
	mu       sync.Mutex
	onLine   func(string)
	partial  []byte
	overflow bool
}

func newJournalLineWriter(onLine func(string)) *journalLineWriter {
	return &journalLineWriter{onLine: onLine}
}

func (w *journalLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, b := range p {
		if b == '\n' {
			if !w.overflow {
				w.emitLocked()
			} else {
				w.partial = w.partial[:0]
				w.overflow = false
			}
			continue
		}
		if w.overflow {
			continue
		}
		if len(w.partial) >= maxJournalLineBytes {
			w.partial = w.partial[:0]
			w.overflow = true
			continue
		}
		w.partial = append(w.partial, b)
	}
	return len(p), nil
}

func (w *journalLineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.overflow && len(w.partial) > 0 {
		w.emitLocked()
	}
	w.partial = w.partial[:0]
	w.overflow = false
}

func (w *journalLineWriter) emitLocked() {
	line := string(bytes.TrimSuffix(w.partial, []byte{'\r'}))
	w.partial = w.partial[:0]
	if w.onLine != nil {
		w.onLine(line)
	}
}

func consumeJournalBuffer(raw string, flushTrailing bool, consume func(string)) {
	jw := newJournalLineWriter(consume)
	_, _ = jw.Write([]byte(raw))
	if flushTrailing {
		jw.Flush()
	}
}

func runBoundedJournalQuery(
	ctx context.Context,
	runner platform.CommandRunner,
	argv, env []string,
	scopeName, wantCgroupPath string,
	wantUID int,
	since, until time.Time,
) ([]string, error) {
	var matched []string
	consume := func(line string) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || trimmed == "-- No entries --" {
			return
		}
		// Require a valid timestamp within [since, until] in BOTH cursor and
		// --since modes so neither pre-launch events nor post-disappearance
		// events from subsequent same-name runs can be misattributed (TSK-045 M8, H8).
		evTS, ok := parseJournalLineTimestamp(trimmed)
		if !ok || evTS.Before(since) {
			return
		}
		if !until.IsZero() && evTS.After(until) {
			return
		}
		if !isMatchingJournalKillLine(trimmed, scopeName, wantCgroupPath, wantUID) {
			return
		}
		if len(matched) < maxRetainedJournalMatches {
			matched = append(matched, trimmed)
		}
	}

	lw := newJournalLineWriter(consume)
	streamCounter := &streamCountWriter{w: lw}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv:            argv,
		Env:             env,
		Stdout:          streamCounter,
		MaxCaptureBytes: maxJournalDiagBytes,
	})
	if err != nil {
		if streamCounter.n == 0 && res.Stdout != "" {
			consumeJournalBuffer(res.Stdout, false, consume)
		}
		return matched, fmt.Errorf("run journalctl: %w", err)
	}
	if res.ExitCode != 0 {
		if streamCounter.n == 0 && res.Stdout != "" {
			consumeJournalBuffer(res.Stdout, false, consume)
		}
		return matched, fmt.Errorf("journalctl exited %d: %s", res.ExitCode, boundedDiagnostic(res.Stderr))
	}
	lw.Flush()
	// Support non-streaming fake runners in unit tests that populate ExecResult.Stdout directly.
	if streamCounter.n == 0 && res.Stdout != "" {
		consumeJournalBuffer(res.Stdout, true, consume)
	}
	return matched, nil
}

// startFreezeMonitorLocked starts the background freeze monitor when live jobs
// remain and no monitor is currently running. Caller must hold r.monMu.
func (r *JobRuntime) startFreezeMonitorLocked() {
	if r.liveJobs > 0 && r.monCancel == nil {
		monCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		r.monCancel = cancel
		r.monDone = done
		r.lastFreezeErr = nil
		interval := r.freezePollInterval()
		go r.runFreezeMonitorLoop(monCtx, done, interval)
	}
}

// stopFreezeMonitorAndThaw stops the background freeze monitor goroutine BEFORE
// thawing frozen job scopes so no racing ticker cycle can re-freeze a scope
// during shutdown (TSK-045 M1). Caller must hold r.monOpMu.
func (r *JobRuntime) stopFreezeMonitorAndThawLocked(ctx context.Context) error {
	r.monMu.Lock()
	cancel := r.monCancel
	done := r.monDone
	r.monCancel = nil
	r.monDone = nil
	r.monMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	if r.Freezer != nil {
		thawCtx, thawCancel := context.WithTimeout(context.WithoutCancel(ctx), thawCleanupTimeout)
		defer thawCancel()
		if err := r.Freezer.ThawAll(thawCtx); err != nil {
			return fmt.Errorf("thaw frozen job scopes: %w", err)
		}
	}
	return nil
}

// handleJobCancel coordinates thawing and monitor continuity when a single job
// is cancelled or stopped by the runner. If other live jobs remain on this
// runtime, it excludes the cancelling scope, thaws it if frozen, and restarts
// monitoring immediately so surviving jobs remain protected (TSK-045 M1, M7).
func (r *JobRuntime) handleJobCancel(ctx context.Context, scopeName string) error {
	if r.Freezer == nil || !r.Freezer.Policy.PressureFreezeLargestJob {
		return nil
	}
	r.monOpMu.Lock()
	defer r.monOpMu.Unlock()

	if scopeName != "" {
		r.Freezer.ExcludeScope(scopeName)
	}
	r.monMu.Lock()
	if r.liveJobs > 0 {
		r.liveJobs--
	}
	surviving := r.liveJobs > 0
	cancel := r.monCancel
	done := r.monDone
	r.monCancel = nil
	r.monDone = nil
	r.monMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}

	thawCtx, thawCancel := context.WithTimeout(context.WithoutCancel(ctx), thawCleanupTimeout)
	defer thawCancel()
	if surviving {
		var thawErr error
		if err := r.Freezer.ThawScope(thawCtx, scopeName); err != nil {
			thawErr = fmt.Errorf("thaw cancelling job scope %q: %w", scopeName, err)
		}
		r.monMu.Lock()
		r.startFreezeMonitorLocked()
		r.monMu.Unlock()
		return thawErr
	}
	if err := r.Freezer.ThawAll(thawCtx); err != nil {
		return fmt.Errorf("thaw frozen job scopes: %w", err)
	}
	return nil
}

// Close stops any active live pressure-freeze monitor and guarantees every
// frozen job scope is thawed before shutdown.
func (r *JobRuntime) Close(ctx context.Context) error {
	r.monOpMu.Lock()
	defer r.monOpMu.Unlock()

	r.monMu.Lock()
	r.activeJobs = 0
	r.liveJobs = 0
	r.monMu.Unlock()

	if err := r.stopFreezeMonitorAndThawLocked(ctx); err != nil {
		return fmt.Errorf("on shutdown: %w", err)
	}
	return nil
}

func (r *JobRuntime) acquireFreezeMonitor() {
	if r.Freezer == nil || !r.Freezer.Policy.PressureFreezeLargestJob {
		return
	}
	r.monOpMu.Lock()
	defer r.monOpMu.Unlock()

	r.monMu.Lock()
	r.activeJobs++
	r.liveJobs++
	r.startFreezeMonitorLocked()
	r.monMu.Unlock()
}

func (r *JobRuntime) runFreezeMonitorLoop(ctx context.Context, done chan struct{}, interval time.Duration) {
	defer close(done)
	r.reconcileFreezeOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.reconcileFreezeOnce(ctx)
		}
	}
}

func (r *JobRuntime) reconcileFreezeOnce(ctx context.Context) {
	if r.Freezer == nil || !r.Freezer.Policy.PressureFreezeLargestJob {
		return
	}
	action, _, err := r.Freezer.Reconcile(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		// Never leave a job stranded frozen if pressure monitoring fails.
		thawCtx, thawCancel := context.WithTimeout(context.Background(), thawCleanupTimeout)
		thawErr := r.Freezer.ThawAll(thawCtx)
		thawCancel()
		combined := errors.Join(err, thawErr)
		r.monMu.Lock()
		r.lastFreezeErr = combined
		r.monMu.Unlock()
		if r.Reporter != nil && r.Reporter.sink != nil {
			r.Reporter.sink.Deliver(contract.Event{
				Time:  r.now(),
				RunID: r.Reporter.runID,
				Unit:  contract.UnitResourceLimits,
				Step:  contract.StepVerify,
				Kind:  contract.EventWarning,
				Text:  redact.Line("Pressure freeze monitor error (thawed frozen jobs): " + combined.Error()),
			})
		}
		return
	}
	if action != linux.FreezeActionNone {
		r.monMu.Lock()
		r.lastFreezeAction = action
		r.monMu.Unlock()
	}
}

func (r *JobRuntime) releaseFreezeMonitor(ctx context.Context, scopeName string, alreadyCancelled bool) (linux.FreezeAction, error) {
	if r.Freezer == nil || !r.Freezer.Policy.PressureFreezeLargestJob {
		return linux.FreezeActionNone, nil
	}
	r.monOpMu.Lock()
	defer r.monOpMu.Unlock()

	if scopeName != "" {
		r.Freezer.ClearExcludedScope(scopeName)
	}
	r.monMu.Lock()
	if r.activeJobs > 0 {
		r.activeJobs--
	}
	if !alreadyCancelled && r.liveJobs > 0 {
		r.liveJobs--
	}
	lastAct := r.lastFreezeAction
	lastErr := r.lastFreezeErr
	var cancel context.CancelFunc
	var done chan struct{}
	stopNow := r.liveJobs == 0
	if stopNow {
		cancel = r.monCancel
		done = r.monDone
		r.monCancel = nil
		r.monDone = nil
	} else if r.monCancel == nil {
		r.startFreezeMonitorLocked()
	}
	r.monMu.Unlock()

	if !stopNow {
		return lastAct, lastErr
	}
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	thawCtx, thawCancel := context.WithTimeout(context.WithoutCancel(ctx), thawCleanupTimeout)
	defer thawCancel()
	if thawErr := r.Freezer.ThawAll(thawCtx); thawErr != nil {
		lastErr = errors.Join(lastErr, fmt.Errorf("thaw frozen job scopes: %w", thawErr))
	}
	return lastAct, lastErr
}

// RunJob verifies that req.ScopeName is not already occupied, binds a fresh
// per-invocation ownership marker on the transient systemd job scope (which
// omits --collect so failed OOM-killed scopes retain Result=oom-kill after the
// kernel removes the cgroup directory), monitors cgroup memory.events and
// optional live pressure freezing while the job runs, classifies kill evidence
// from post-launch journal entries, retained cgroup counters, owned scope
// Result=oom-kill, or runner-initiated stop (without misclassifying a plain
// external exit 137 or unrelated failed scopes), surfaces the warning to
// contract.Sink, persists to the 0600 log, and resets an owned failed scope
// only after durable persistence succeeds (TSK-045 AC-3, AC-5, H8, M8, M11, M13, M14).
func (r *JobRuntime) RunJob(ctx context.Context, req JobRunRequest) (JobRunOutcome, error) {
	scopeName := strings.TrimSpace(req.ScopeName)
	uniqueScope := false
	if scopeName == "" {
		scopeName = newUniqueJobScopeName()
		uniqueScope = true
	}
	if err := ctx.Err(); err != nil {
		return JobRunOutcome{ScopeName: scopeName}, fmt.Errorf("run job %q: %w", scopeName, err)
	}
	if len(req.Command) == 0 {
		return JobRunOutcome{ScopeName: scopeName}, fmt.Errorf("%w: job command is empty", ErrInvalidConfig)
	}
	resume, err := ResolveJobResumeCommand(req.Target, req.SessionID, req.ResumeCommand)
	if err != nil {
		return JobRunOutcome{ScopeName: scopeName}, err
	}
	memHigh := req.MemoryHighBytes
	memMax := req.MemoryMaxBytes
	if memMax == 0 && r.PolicyPath != "" {
		if cfg, err := linux.ReadResourcePolicyConfig(r.PolicyPath); err == nil {
			memHigh = cfg.JobMemoryHighBytes
			memMax = cfg.JobMemoryMaxBytes
		}
	}

	releaseScope, ok := r.acquireInFlightScope(scopeName)
	if !ok {
		return JobRunOutcome{ScopeName: scopeName}, fmt.Errorf("%w: %q is already in flight on this runtime", ErrScopeOccupied, scopeName)
	}
	defer releaseScope()

	var preInvocationID string
	if scopeName != "" {
		preScope, preErr := r.readScopeResult(ctx, scopeName)
		if preErr != nil {
			return JobRunOutcome{ScopeName: scopeName}, fmt.Errorf("preflight scope lookup %q: %w", scopeName, preErr)
		}
		if preScope.Occupied() {
			return JobRunOutcome{ScopeName: scopeName}, fmt.Errorf("%w: %q (active=%s result=%s)", ErrScopeOccupied, scopeName, preScope.ActiveState, preScope.Result)
		}
		preInvocationID = preScope.InvocationID
	}
	invocationDesc := newJobInvocationDescription()

	rawCmd := strings.Join(req.Command, " ")
	meta := linux.JobMetadata{
		Scope:         scopeName,
		Command:       redact.CommandSummary(rawCmd),
		SessionID:     req.SessionID,
		ResumeCommand: resume,
	}
	if r.Reporter != nil {
		r.Reporter.RegisterJob(meta)
		defer r.Reporter.UnregisterJob(scopeName)
	}

	var (
		useDefaultJournal = r.usesDefaultJournalCollector()
		jSnap             journalSnapshot
	)
	if useDefaultJournal {
		jSnap = r.captureJournalSnapshot(ctx)
	}

	scopeDir := r.scopeCgroupDir(req.Slice, scopeName)
	var (
		beforeEvents   linux.CgroupMemoryEvents
		heldEventsFile *os.File
	)
	if scopeDir != "" {
		if st, err := linux.ReadCgroupMemoryState(ctx, scopeDir); err == nil && st.HasEvents {
			beforeEvents = st.Events
		}
		if f, err := os.Open(filepath.Join(scopeDir, "memory.events")); err == nil { //nolint:gosec // bounded cgroup events file
			heldEventsFile = f
		}
	}

	// Start live pressure-freeze monitor while any job is active.
	r.acquireFreezeMonitor()

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	// If the caller cancels ctx or triggers a runner stop while a job is frozen,
	// thaw this job without disabling monitoring for any surviving concurrent
	// jobs (TSK-045 M1, M7).
	var (
		cancelThawMu  sync.Mutex
		cancelThawErr error
		cancelOnce    sync.Once
		wasCancelled  atomic.Bool
		jobStarted    atomic.Bool
		launchDone    atomic.Bool
	)
	triggerJobCancel := func() {
		cancelOnce.Do(func() {
			wasCancelled.Store(true)
			if err := r.handleJobCancel(ctx, scopeName); err != nil {
				cancelThawMu.Lock()
				cancelThawErr = errors.Join(cancelThawErr, err)
				cancelThawMu.Unlock()
			}
		})
	}
	cancelWatchStop := make(chan struct{})
	cancelWatchDone := make(chan struct{})
	go func() {
		defer close(cancelWatchDone)
		select {
		case <-ctx.Done():
			triggerJobCancel()
		case <-cancelWatchStop:
		}
	}()

	// Optional runner-initiated stop trigger (produces authentic KillSourceRunner
	// only when a started child is actually terminated; TSK-045 M17).
	var runnerStopMu sync.Mutex
	var runnerStopReason string
	stopTriggerDone := make(chan struct{})
	if req.RunnerStopTrigger != nil {
		go func() {
			defer close(stopTriggerDone)
			select {
			case reason, ok := <-req.RunnerStopTrigger:
				if ok && !launchDone.Load() {
					if strings.TrimSpace(reason) == "" {
						reason = "stopped by heavy-job runner"
					}
					runnerStopMu.Lock()
					runnerStopReason = reason
					runnerStopMu.Unlock()
					triggerJobCancel()
					runCancel()
				}
			case <-runCtx.Done():
			}
		}()
	} else {
		close(stopTriggerDone)
	}

	// Watch scope memory.events during execution (using inotify on Linux plus
	// periodic polling, holding an open fd once the file exists) and always
	// merge retained readings independently of path presence (TSK-045 H3).
	var peakMu sync.Mutex
	peakEvents := beforeEvents
	eventWatchCtx, eventWatchCancel := context.WithCancel(context.Background())
	eventWatchDone := make(chan struct{})
	if scopeDir != "" {
		interval := r.eventPollInterval()
		go func() {
			defer close(eventWatchDone)
			sample := func() {
				var (
					liveEvents linux.CgroupMemoryEvents
					hasLive    bool
				)
				if st, err := linux.ReadCgroupMemoryState(eventWatchCtx, scopeDir); err == nil && st.HasEvents {
					liveEvents = st.Events
					hasLive = true
				}
				peakMu.Lock()
				if hasLive {
					peakEvents = maxMemoryEvents(peakEvents, liveEvents)
					if heldEventsFile == nil {
						if f, oErr := os.Open(filepath.Join(scopeDir, "memory.events")); oErr == nil { //nolint:gosec // bounded cgroup events file
							heldEventsFile = f
						}
					}
				}
				if heldEventsFile != nil {
					if ev, hErr := readHeldMemoryEvents(heldEventsFile); hErr == nil {
						peakEvents = maxMemoryEvents(peakEvents, ev)
					}
				}
				peakMu.Unlock()
			}
			watchScopeMemoryEvents(eventWatchCtx, scopeDir, interval, sample)
		}()
	} else {
		close(eventWatchDone)
	}

	// Capture the journal lower bound immediately before launching the job so
	// delays during cursor collection or setup never open the window before
	// actual launch (TSK-045 M8).
	jSnap.since = r.now().UTC().Truncate(time.Microsecond)

	execRes, execErr := r.Launcher.LaunchJob(runCtx, linux.JobScopeSpec{
		UnitName:           scopeName,
		Slice:              req.Slice,
		Description:        invocationDesc,
		MemoryHighBytes:    memHigh,
		MemoryMaxBytes:     memMax,
		MemorySwapMaxBytes: req.MemorySwapMaxBytes,
		PageSize:           req.PageSize,
		OOMScoreAdjust:     req.OOMScoreAdjust,
		Stdout:             req.Stdout,
		Stderr:             req.Stderr,
		MaxCaptureBytes:    req.MaxCaptureBytes,
		OnStart: func(pid int) {
			if pid > 0 {
				jobStarted.Store(true)
			}
		},
		Command: req.Command,
	})
	launchDone.Store(true)

	eventWatchCancel()
	<-eventWatchDone
	runCancel()
	<-stopTriggerDone
	close(cancelWatchStop)
	<-cancelWatchDone

	freezeAction, freezeErr := r.releaseFreezeMonitor(ctx, scopeName, wasCancelled.Load())
	cancelThawMu.Lock()
	freezeErr = errors.Join(freezeErr, cancelThawErr)
	cancelThawMu.Unlock()

	outcome := JobRunOutcome{
		ScopeName:   scopeName,
		ExecResult:  execRes,
		FreezeState: freezeAction,
	}

	// Final cgroup memory.events read: check the live path (only when memory.events
	// actually exists) AND independently merge any retained fd reading so immediate
	// scope removal never discards confirmed OOM counters (TSK-045 H3).
	peakMu.Lock()
	afterEvents := peakEvents
	held := heldEventsFile
	heldEventsFile = nil
	peakMu.Unlock()
	if scopeDir != "" {
		if afterSt, err := linux.ReadCgroupMemoryState(context.WithoutCancel(ctx), scopeDir); err == nil && afterSt.HasEvents {
			afterEvents = maxMemoryEvents(afterEvents, afterSt.Events)
		}
	}
	if held != nil {
		if ev, hErr := readHeldMemoryEvents(held); hErr == nil {
			afterEvents = maxMemoryEvents(afterEvents, ev)
		}
		_ = held.Close()
	}

	runnerStopMu.Lock()
	stoppedByRunner := runnerStopReason
	runnerStopMu.Unlock()

	// Distinguish an accepted stop request from a child that actually started
	// and was stopped: preserve startup failures, pre-start cancellations, and
	// normal exits racing a stop request (TSK-045 M17).
	startedChild := jobStarted.Load()
	runnerConfirmedStop := false
	if stoppedByRunner != "" {
		if execErr != nil {
			if errors.Is(execErr, context.Canceled) && execRes.ExitCode != 0 &&
				(startedChild || execRes.ExitCode == 143 || execRes.ExitCode == 137) {
				runnerConfirmedStop = true
			}
		} else if execRes.ExitCode != 0 && (startedChild || execRes.ExitCode == 143 || execRes.ExitCode == 137) {
			runnerConfirmedStop = true
		}
	}

	// A failed launch (including startup failure or pre-start cancellation even
	// when a stop trigger arrived) never establishes scope ownership; exclude
	// all evidence sources and skip cleanup (TSK-045 H8, M17).
	if execErr != nil && !runnerConfirmedStop {
		return outcome, errors.Join(freezeErr, fmt.Errorf("launch job %q: %w", scopeName, execErr))
	}

	var (
		reportErr  error
		resetErr   error
		journalErr error
		scopeErr   error
	)
	if r.Reporter != nil {
		now := r.now()
		repCtx := context.WithoutCancel(ctx)
		wantCgroupPath := r.scopeCgroupPath(req.Slice, scopeName)

		// Query systemd scope Result after launch to establish invocation
		// ownership, detect conflicting owners, bound disappearance time for
		// journal attribution, and surface unexpected manager failures or
		// incomplete responses (TSK-045 H3, H8, H9, H10, M13, M16).
		var (
			scopeUnitRes      linux.ScopeUnitResult
			scopeOwned        bool
			scopeForeign      bool
			ownedInvocationID string
		)
		if execErr == nil && scopeName != "" {
			res, sErr := r.readScopeResult(repCtx, scopeName)
			if sErr != nil {
				if r.Reporter.sink != nil {
					r.Reporter.sink.Deliver(contract.Event{
						Time:  now,
						RunID: r.Reporter.runID,
						Unit:  contract.UnitResourceLimits,
						Step:  contract.StepVerify,
						Kind:  contract.EventWarning,
						Text:  redact.Line("Scope inspection failed (kill classification may be incomplete): " + sErr.Error()),
					})
				}
				scopeErr = fmt.Errorf("inspect job scope %q: %w", scopeName, sErr)
			} else {
				scopeUnitRes = res
				scopeOwned = scopeOwnedByInvocation(res, invocationDesc, preInvocationID)
				scopeForeign = scopeForeignOwner(res, scopeName, invocationDesc, preInvocationID)
				if scopeOwned {
					ownedInvocationID = res.InvocationID
				}
				// Capture the upper journal timestamp bound when post-exit scope
				// state is observed so events created by a subsequent run of the
				// same scope name after observed disappearance are excluded while
				// delayed retrieval of earlier events still succeeds (TSK-045 H8).
				jSnap.until = r.now().UTC()
			}
		}

		// Positive manager ownership always takes precedence over mixed child
		// stderr so a nested command diagnostic cannot suppress or erase an
		// owned OOM kill (TSK-045 H10).
		launchRejected := !scopeOwned && execErr == nil && execRes.ExitCode != 0 && isSystemdRunScopeRejected(execRes.Stderr, scopeName)
		if launchRejected || scopeForeign {
			runnerConfirmedStop = false
		}

		// Gate ALL OOM evidence sources (journal, cgroup counters, scope Result)
		// on launch and invocation ownership: exclude rejected launches and
		// foreign/replacement owners while preserving authentic evidence when
		// our scope cleanly disappears or stays owned (TSK-045 H8, H10).
		evidenceAllowed := execErr == nil && !scopeForeign && !launchRejected

		// 1. Check post-launch journal lines strictly matching this scope,
		//    cgroup path/account, and [since, until] window (TSK-045 H3, H8, M8, M9, M14).
		if evidenceAllowed && r.JournalLines != nil {
			var (
				lines []string
				jErr  error
			)
			if useDefaultJournal {
				lines, jErr = r.readSystemdJournalLinesSince(repCtx, scopeName, wantCgroupPath, jSnap)
			} else {
				lines, jErr = r.JournalLines(repCtx, scopeName)
			}
			for _, line := range lines {
				rec, notice, matched, repErr := r.Reporter.ReportLinuxJournalLineForTarget(repCtx, line, scopeName, wantCgroupPath, r.AgentUID, now)
				if matched {
					outcome.Killed = true
					outcome.KillRecord = &rec
					outcome.Notice = notice
					reportErr = repErr
					break
				}
			}
			if jErr != nil {
				if r.Reporter.sink != nil {
					r.Reporter.sink.Deliver(contract.Event{
						Time:  now,
						RunID: r.Reporter.runID,
						Unit:  contract.UnitResourceLimits,
						Step:  contract.StepVerify,
						Kind:  contract.EventWarning,
						Text:  redact.Line("Journal inspection failed (kill classification may be incomplete): " + jErr.Error()),
					})
				}
				if !outcome.Killed && execRes.ExitCode != 0 {
					journalErr = fmt.Errorf("inspect journal for job %q: %w", scopeName, jErr)
				}
			}
		}
		// 2. Check retained cgroup memory.events oom_kill / oom_group_kill transition.
		if evidenceAllowed && !outcome.Killed && scopeDir != "" {
			rec, notice, killed, repErr := r.Reporter.ReportLinuxCgroupKill(repCtx, beforeEvents, afterEvents, scopeName, now)
			if killed {
				outcome.Killed = true
				outcome.KillRecord = &rec
				outcome.Notice = notice
				reportErr = repErr
			}
		}
		// 2b. Check authoritative owned systemd scope unit Result=oom-kill
		//     (reliable even when a scope is created and removed between polls
		//     with no journal, while refusing unowned/colliding scopes).
		if evidenceAllowed && !outcome.Killed && scopeOwned && scopeUnitRes.Result == systemdResultOOMKill {
			rec, notice, repErr := r.Reporter.ReportLinuxKill(repCtx, linux.KillEvent{
				Timestamp:     now,
				Source:        linux.KillSourceKernelOOM,
				Scope:         scopeName,
				CgroupPath:    wantCgroupPath,
				Command:       meta.Command,
				SessionID:     req.SessionID,
				ResumeCommand: resume,
				Reason:        "killed by Linux kernel OOM killer (systemd scope result=oom-kill)",
			})
			outcome.Killed = true
			outcome.KillRecord = &rec
			outcome.Notice = notice
			reportErr = repErr
		}
		// 3. Authentic runner-initiated stop of a started child only (never
		//    fabricate a runner kill from an unexplained exit 137, a failed
		//    start, pre-start cancellation, or a normal exit; TSK-045 M17).
		if !outcome.Killed && runnerConfirmedStop {
			rec, notice, repErr := r.Reporter.ReportLinuxKill(repCtx, linux.KillEvent{
				Timestamp:     now,
				Source:        linux.KillSourceRunner,
				Scope:         scopeName,
				Command:       meta.Command,
				SessionID:     req.SessionID,
				ResumeCommand: resume,
				Reason:        stoppedByRunner,
			})
			outcome.Killed = true
			outcome.KillRecord = &rec
			outcome.Notice = notice
			reportErr = repErr
		}
		// 4. Clean up an owned failed scope ONLY when:
		//    - this run owns a runtime-generated unique per-invocation scope
		//      name (skip automatic name-only reset-failed on caller-supplied
		//      reusable names where cross-runtime or external reuse cannot be
		//      excluded),
		//    - an owned failed unit with a known non-empty InvocationID was
		//      observed,
		//    - durable recording succeeded (requiring an actual recorded kill
		//      when Result=oom-kill), and
		//    - a fresh post-persistence scope recheck confirms the exact same
		//      Description, known non-empty InvocationID, and ActiveState=failed
		//      (TSK-045 H8, H9, H10, M11).
		oomRecorded := scopeUnitRes.Result != systemdResultOOMKill || (outcome.Killed && outcome.KillRecord != nil)
		if uniqueScope && scopeOwned && ownedInvocationID != "" &&
			scopeUnitRes.ActiveState == systemdStateFailed &&
			reportErr == nil && oomRecorded {
			curScope, recheckErr := r.readScopeResult(repCtx, scopeName)
			if recheckErr != nil {
				if r.Reporter.sink != nil {
					r.Reporter.sink.Deliver(contract.Event{
						Time:  now,
						RunID: r.Reporter.runID,
						Unit:  contract.UnitResourceLimits,
						Step:  contract.StepVerify,
						Kind:  contract.EventWarning,
						Text:  redact.Line("Scope cleanup skipped (recheck failed): " + recheckErr.Error()),
					})
				}
			} else if scopeOwnedByInvocation(curScope, invocationDesc, preInvocationID) &&
				curScope.InvocationID != "" &&
				curScope.InvocationID == ownedInvocationID &&
				curScope.ActiveState == systemdStateFailed {
				if err := r.resetFailedScope(repCtx, scopeName); err != nil {
					resetErr = fmt.Errorf("reset failed job scope %q: %w", scopeName, err)
				}
			}
		}
	}

	if outcome.Killed {
		journalErr = nil
		scopeErr = nil
	}
	if combined := errors.Join(reportErr, resetErr, freezeErr, journalErr, scopeErr); combined != nil {
		return outcome, combined
	}
	return outcome, nil
}

func watchScopeMemoryEventsTicker(ctx context.Context, interval time.Duration, sample func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sample()
		}
	}
}

func readHeldMemoryEvents(f *os.File) (linux.CgroupMemoryEvents, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return linux.CgroupMemoryEvents{}, fmt.Errorf("seek memory.events: %w", err)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return linux.CgroupMemoryEvents{}, fmt.Errorf("read memory.events: %w", err)
	}
	if len(raw) == 0 {
		return linux.CgroupMemoryEvents{}, io.EOF
	}
	ev, err := linux.ParseMemoryEvents(raw)
	if err != nil {
		return linux.CgroupMemoryEvents{}, fmt.Errorf("parse memory.events: %w", err)
	}
	return ev, nil
}

func (r *JobRuntime) scopeCgroupPath(sliceName, scopeName string) string {
	if r.AgentUID < 0 || scopeName == "" {
		return ""
	}
	uidStr := strconv.Itoa(r.AgentUID)
	userBase := "/user.slice/user-" + uidStr + ".slice/user@" + uidStr + ".service"
	if sliceName == "" || sliceName == linux.AgentJobsSliceName {
		return userBase + "/" + linux.AgentSliceName + "/" + linux.AgentWorkSliceName + "/" + linux.AgentJobsSliceName + "/" + scopeName
	}
	return userBase + "/" + sliceName + "/" + scopeName
}

func maxMemoryEvents(a, b linux.CgroupMemoryEvents) linux.CgroupMemoryEvents {
	return linux.CgroupMemoryEvents{
		Low:          max(a.Low, b.Low),
		High:         max(a.High, b.High),
		Max:          max(a.Max, b.Max),
		OOM:          max(a.OOM, b.OOM),
		OOMKill:      max(a.OOMKill, b.OOMKill),
		OOMGroupKill: max(a.OOMGroupKill, b.OOMGroupKill),
	}
}

// ProcessJournalStream reads systemd-oomd and kernel OOM lines from reader and
// reports every matched kill through the connected KillReporter.
func (r *JobRuntime) ProcessJournalStream(ctx context.Context, reader io.Reader) ([]KillRecord, error) {
	if r.Reporter == nil {
		return nil, fmt.Errorf("%w: kill reporter is nil", ErrInvalidConfig)
	}
	var out []KillRecord
	sc := bufio.NewScanner(reader)
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return out, fmt.Errorf("process journal stream: %w", err)
		}
		rec, _, matched, err := r.Reporter.ReportLinuxJournalLine(ctx, sc.Text(), r.now())
		if matched {
			out = append(out, rec)
		}
		if err != nil {
			return out, err
		}
	}
	if err := sc.Err(); err != nil {
		return out, fmt.Errorf("scan journal stream: %w", err)
	}
	return out, nil
}

func (r *JobRuntime) scopeCgroupDir(sliceName, scopeName string) string {
	if r.CgroupRoot == "" || r.AgentUID < 0 || scopeName == "" {
		return ""
	}
	uidStr := strconv.Itoa(r.AgentUID)
	userBase := filepath.Join(r.CgroupRoot, "user.slice", "user-"+uidStr+".slice", "user@"+uidStr+".service")
	if sliceName == "" || sliceName == linux.AgentJobsSliceName {
		return filepath.Join(userBase, linux.AgentSliceName, linux.AgentWorkSliceName, linux.AgentJobsSliceName, scopeName)
	}
	return filepath.Join(userBase, sliceName, scopeName)
}

// DarwinPressureMonitor wires darwin.PressureRunner directly to KillReporter so
// every macOS critical-pressure stop is logged to the private 0600 JSONL kill
// log (defaulting to writable private user state for ordinary users) and
// surfaced to contract.Sink with the session's resume command
// (TSK-045 AC-5, EPC-010 AC-12).
type DarwinPressureMonitor struct {
	Runner   *darwin.PressureRunner
	Reporter *KillReporter
}

// NewDarwinPressureMonitor constructs a macOS pressure monitor with OnStop
// attached to a KillReporter writing to logPath and sink.
func NewDarwinPressureMonitor(source darwin.PressureSource, stopper darwin.JobStopper, logPath string, sink contract.Sink, runID contract.RunID) *DarwinPressureMonitor {
	if source == nil {
		source = darwin.SysctlPressureSource{}
	}
	if stopper == nil {
		stopper = darwin.SignalJobStopper{}
	}
	if logPath == "" {
		logPath = ResolveDefaultKillLogPath(os.Getenv)
	}
	runner := darwin.NewPressureRunner(source, stopper)
	reporter := NewKillReporter(NewKillLogger(logPath), sink, runID)
	reporter.AttachDarwinRunner(runner)
	return &DarwinPressureMonitor{
		Runner:   runner,
		Reporter: reporter,
	}
}

// Admit checks whether a new heavy job may start under the current macOS memory
// pressure level.
func (m *DarwinPressureMonitor) Admit(ctx context.Context) (darwin.AdmissionDecision, error) {
	dec, err := m.Runner.Admit(ctx)
	if err != nil {
		return dec, fmt.Errorf("darwin pressure admit: %w", err)
	}
	return dec, nil
}

// Preview evaluates live macOS memory pressure and uses the exact same
// read-only identity selection as CheckAndEnforceApproved to identify which
// tracked heavy job (if any) would be stopped at critical pressure (TSK-045 B5).
func (m *DarwinPressureMonitor) Preview(ctx context.Context, jobs []darwin.TrackedJob) (darwin.AdmissionDecision, *darwin.TrackedJob, error) {
	dec, target, err := m.Runner.SelectTarget(ctx, jobs)
	if err != nil {
		return dec, nil, fmt.Errorf("darwin pressure preview: %w", err)
	}
	return dec, target, nil
}

// CheckAndEnforce evaluates live macOS memory pressure and, at critical
// pressure, stops the newest heavy job and logs/surfaces the StopEvent to both
// the 0600 kill log and the event sink.
func (m *DarwinPressureMonitor) CheckAndEnforce(ctx context.Context, jobs []darwin.TrackedJob) (*KillRecord, string, error) {
	return m.Reporter.EnforceDarwinPressure(ctx, m.Runner, jobs)
}

// CheckAndEnforceApproved evaluates live macOS memory pressure and stops ONLY
// the exact verified job matching approvedDigest, refusing without signalling
// any other PID if the previewed target changed or became stale (TSK-045 B5).
func (m *DarwinPressureMonitor) CheckAndEnforceApproved(ctx context.Context, jobs []darwin.TrackedJob, approvedDigest string) (*KillRecord, string, error) {
	return m.Reporter.EnforceDarwinPressureApproved(ctx, m.Runner, jobs, approvedDigest)
}

// CheckAndEnforceApprovedWithDecision evaluates live macOS memory pressure once
// and returns the governing AdmissionDecision alongside any logged KillRecord
// and notice so callers report the exact decision enforced (TSK-045 B5, M12).
func (m *DarwinPressureMonitor) CheckAndEnforceApprovedWithDecision(ctx context.Context, jobs []darwin.TrackedJob, approvedDigest string) (DarwinEnforceResult, error) {
	return m.Reporter.EnforceDarwinPressureApprovedWithDecision(ctx, m.Runner, jobs, approvedDigest)
}
