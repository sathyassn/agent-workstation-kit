package resourcelimits

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

// KillSource names what terminated a job or process across supported OSes.
type KillSource string

// Cross-platform kill and stop sources.
const (
	KillSourceKernelOOM              KillSource = "kernel-oom"
	KillSourceOOMD                   KillSource = "systemd-oomd"
	KillSourceRunner                 KillSource = "runner"
	KillSourceDarwinCriticalPressure KillSource = "macos-critical-memory-pressure"

	killLogPerm    fs.FileMode = 0o600
	killLogDirPerm fs.FileMode = 0o700
)

var validAgentctlToken = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

// LinuxAttachCommand formats the operator resume command required by
// agentctl/agentctl-session (`agentctl attach <target> <session>`).
func LinuxAttachCommand(target, sessionID string) (string, error) {
	if !validAgentctlToken.MatchString(target) {
		return "", fmt.Errorf("%w: invalid agentctl target (expected alphanumeric identifier)", ErrInvalidConfig)
	}
	if !validAgentctlToken.MatchString(sessionID) {
		return "", fmt.Errorf("%w: invalid agentctl session (expected alphanumeric identifier)", ErrInvalidConfig)
	}
	return "agentctl attach " + target + " " + sessionID, nil
}

// KillRecord is the durable, surfaced record for every kernel OOM kill,
// systemd-oomd kill, runner kill, or macOS critical-pressure stop.
type KillRecord struct {
	Timestamp     time.Time  `json:"timestamp"`
	Platform      string     `json:"platform"`
	Source        KillSource `json:"source"`
	Scope         string     `json:"scope"`
	Command       string     `json:"command"`
	PID           int        `json:"pid,omitempty"`
	SessionID     string     `json:"session_id,omitempty"`
	ResumeCommand string     `json:"resume_command"`
	Reason        string     `json:"reason"`
}

func redactKillRecord(rec KillRecord) KillRecord {
	rec.Scope = redact.Line(rec.Scope)
	rec.Command = redact.CommandSummary(rec.Command)
	rec.SessionID = redact.Line(rec.SessionID)
	rec.ResumeCommand = redact.Line(rec.ResumeCommand)
	rec.Reason = redact.Line(rec.Reason)
	return rec
}

// FromLinuxKill converts a Linux kill event into a redacted unified KillRecord.
func FromLinuxKill(ev linux.KillEvent) KillRecord {
	src := KillSourceRunner
	switch ev.Source {
	case linux.KillSourceKernelOOM:
		src = KillSourceKernelOOM
	case linux.KillSourceOOMD:
		src = KillSourceOOMD
	case linux.KillSourceRunner:
		src = KillSourceRunner
	}
	return redactKillRecord(KillRecord{
		Timestamp:     ev.Timestamp.UTC(),
		Platform:      osLinux,
		Source:        src,
		Scope:         ev.Scope,
		Command:       ev.Command,
		PID:           ev.PID,
		SessionID:     ev.SessionID,
		ResumeCommand: ev.ResumeCommand,
		Reason:        ev.Reason,
	})
}

// FromDarwinStop converts a macOS critical-pressure stop event into a redacted
// unified KillRecord so macOS stops are logged and surfaced the same way as
// Linux kills.
func FromDarwinStop(ev darwin.StopEvent) KillRecord {
	return redactKillRecord(KillRecord{
		Timestamp:     ev.Timestamp.UTC(),
		Platform:      osDarwin,
		Source:        KillSourceDarwinCriticalPressure,
		Scope:         ev.JobID,
		Command:       ev.Command,
		PID:           ev.PID,
		SessionID:     ev.SessionID,
		ResumeCommand: ev.ResumeCommand,
		Reason:        ev.Reason,
	})
}

// KillLogger persists redacted kill and stop records as append-only JSON lines
// with enforced mode 0600 and no-follow file handling.
type KillLogger struct {
	path string
}

// NewKillLogger constructs a KillLogger writing to path.
func NewKillLogger(path string) *KillLogger {
	return &KillLogger{path: path}
}

// Log redacts secrets and control characters from rec and appends it durably
// to the 0600 JSONL kill log without following symlinks. Any pre-existing
// regular file owned by the caller with looser permissions is tightened to 0600.
func (l *KillLogger) Log(ctx context.Context, rec KillRecord) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("log kill record: %w", err)
	}
	if l.path == "" {
		return fmt.Errorf("%w: kill log path is empty", ErrInvalidConfig)
	}
	rec = redactKillRecord(rec)
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	} else {
		rec.Timestamp = rec.Timestamp.UTC()
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode kill record: %w", err)
	}
	line = append(line, '\n')

	f, err := openPrivateAppendFile(l.path)
	if err != nil {
		return fmt.Errorf("open kill log %q: %w", l.path, err)
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return fmt.Errorf("write kill log %q: %w", l.path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync kill log %q: %w", l.path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close kill log %q: %w", l.path, err)
	}
	return nil
}

// ReadAll returns every recorded KillRecord in chronological append order
// without following symlinks.
func (l *KillLogger) ReadAll(ctx context.Context) ([]KillRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read kill log: %w", err)
	}
	f, err := openPrivateReadFile(l.path)
	if err != nil {
		return nil, fmt.Errorf("open kill log %q: %w", l.path, err)
	}
	if f == nil {
		return nil, nil
	}
	defer func() { _ = f.Close() }()

	var out []KillRecord
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue
		}
		var rec KillRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return nil, fmt.Errorf("decode kill log record: %w", err)
		}
		out = append(out, rec)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan kill log %q: %w", l.path, err)
	}
	return out, nil
}

// SurfaceKill redacts secrets and control characters, formats a single-line
// plain-language notice naming the scope/job, command, kill source, and session
// resume command, and delivers it to sink when present (contract.Event.Text is
// always redacted and single-line).
func SurfaceKill(rec KillRecord, sink contract.Sink, runID contract.RunID) string {
	safe := redactKillRecord(rec)
	scope := safe.Scope
	cmd := safe.Command
	resume := safe.ResumeCommand
	reason := safe.Reason

	if cmd == "" {
		cmd = "(unknown command)"
	}
	if resume == "" {
		resume = "(no resume command recorded)"
	}
	notice := redact.Line(fmt.Sprintf("Memory limit event (%s): scope %s running %q stopped (%s). Resume session: %s",
		safe.Source, scope, cmd, reason, resume))

	if sink != nil {
		ts := safe.Timestamp.UTC()
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		sink.Deliver(contract.Event{
			Time:  ts,
			RunID: runID,
			Unit:  contract.UnitResourceLimits,
			Step:  contract.StepVerify,
			Kind:  contract.EventWarning,
			Text:  notice,
			Data: map[contract.DataKey]string{
				contract.DataPath:   scope,
				contract.DataAction: string(safe.Source),
				contract.DataArgv0:  cmd,
			},
		})
	}
	return notice
}

// KillReporter correlates Linux kernel/oomd/runner kills and macOS
// critical-pressure stops with tracked jobs, logs each event to a private
// redacted KillLogger, and surfaces a redacted warning to the event sink
// (TSK-045 AC-5).
type KillReporter struct {
	logger *KillLogger
	sink   contract.Sink
	runID  contract.RunID

	mu      sync.Mutex
	tracked map[string]linux.JobMetadata
}

// NewKillReporter creates a KillReporter connected to logger and sink.
func NewKillReporter(logger *KillLogger, sink contract.Sink, runID contract.RunID) *KillReporter {
	return &KillReporter{
		logger:  logger,
		sink:    sink,
		runID:   runID,
		tracked: make(map[string]linux.JobMetadata),
	}
}

// RegisterJob records launch metadata for a running heavy job scope so later
// kernel or systemd-oomd kill events carry the real command and resume command.
func (r *KillReporter) RegisterJob(meta linux.JobMetadata) {
	if meta.Scope == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tracked[meta.Scope] = meta
}

// UnregisterJob removes a completed job scope from correlation tracking.
func (r *KillReporter) UnregisterJob(scope string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tracked, scope)
}

func (r *KillReporter) trackedSnapshot() []linux.JobMetadata {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]linux.JobMetadata, 0, len(r.tracked))
	for _, m := range r.tracked {
		out = append(out, m)
	}
	return out
}

// ReportLinuxKill correlates ev with tracked jobs, logs it, and surfaces it.
func (r *KillReporter) ReportLinuxKill(ctx context.Context, ev linux.KillEvent) (KillRecord, string, error) {
	enriched := linux.CorrelateKillEvent(ev, r.trackedSnapshot())
	rec := FromLinuxKill(enriched)
	return r.emit(ctx, rec)
}

// ReportLinuxJournalLine parses one systemd-oomd or kernel oom-kill log line,
// correlates it with tracked jobs, logs it, and surfaces it. Returns ok=false
// when the line is not a kill event.
func (r *KillReporter) ReportLinuxJournalLine(ctx context.Context, line string, ts time.Time) (KillRecord, string, bool, error) {
	return r.ReportLinuxJournalLineForScope(ctx, line, "", ts)
}

// ReportLinuxJournalLineForScope parses one systemd-oomd or kernel oom-kill log
// line and, when wantScope is non-empty, matches only events whose scope equals
// wantScope so earlier kills of unrelated scopes are never misattributed.
func (r *KillReporter) ReportLinuxJournalLineForScope(ctx context.Context, line, wantScope string, ts time.Time) (KillRecord, string, bool, error) {
	return r.ReportLinuxJournalLineForTarget(ctx, line, wantScope, "", -1, ts)
}

// ReportLinuxJournalLineForTarget parses one systemd-oomd or kernel oom-kill
// log line and matches only events belonging to wantScope and, when the event
// carries a cgroup path, matching wantCgroupPath (or wantUID's user-<uid>.slice
// prefix when wantCgroupPath is empty). This prevents kills of an identically
// named scope under another account or slice from being misattributed (TSK-045 H3).
func (r *KillReporter) ReportLinuxJournalLineForTarget(ctx context.Context, line, wantScope, wantCgroupPath string, wantUID int, ts time.Time) (KillRecord, string, bool, error) {
	ev, ok := linux.ParseOOMDKillLine(line, ts)
	if !ok {
		ev, ok = linux.ParseKernelOOMLine(line, ts)
		if !ok {
			return KillRecord{}, "", false, nil
		}
	}
	if !journalEventMatchesTarget(ev, wantScope, wantCgroupPath, wantUID) {
		return KillRecord{}, "", false, nil
	}
	rec, notice, err := r.ReportLinuxKill(ctx, ev)
	return rec, notice, true, err
}

func journalEventMatchesTarget(ev linux.KillEvent, wantScope, wantCgroupPath string, wantUID int) bool {
	if wantScope != "" && ev.Scope != wantScope {
		return false
	}
	evPath := normaliseCgroupPath(ev.CgroupPath)
	wantPath := normaliseCgroupPath(wantCgroupPath)
	if evPath != "" {
		if wantPath != "" {
			return evPath == wantPath
		}
		if wantUID >= 0 {
			return strings.Contains(evPath, fmt.Sprintf("/user-%d.slice/", wantUID))
		}
		return true
	}
	// systemd-oomd lines always include a cgroup path; refuse pathless oomd events
	// when a target path or UID constraint is requested.
	if ev.Source == linux.KillSourceOOMD && (wantPath != "" || wantUID >= 0) {
		return false
	}
	return true
}

func normaliseCgroupPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	return strings.TrimRight(trimmed, "/")
}

// ReportLinuxCgroupKill detects a cgroup memory.events kill transition on
// scope, correlates it with tracked job metadata, logs it, and surfaces it.
func (r *KillReporter) ReportLinuxCgroupKill(ctx context.Context, before, after linux.CgroupMemoryEvents, scope string, now time.Time) (KillRecord, string, bool, error) {
	ev, killed := linux.DetectCgroupOOMKill(before, after, scope, "", "", "", now)
	if !killed {
		return KillRecord{}, "", false, nil
	}
	rec, notice, err := r.ReportLinuxKill(ctx, ev)
	return rec, notice, true, err
}

// ReportDarwinStop converts a macOS critical-pressure StopEvent into a unified
// KillRecord, logs it, and surfaces it.
func (r *KillReporter) ReportDarwinStop(ctx context.Context, ev darwin.StopEvent) (KillRecord, string, error) {
	rec := FromDarwinStop(ev)
	return r.emit(ctx, rec)
}

// AttachDarwinRunner wires runner.OnStop directly to ReportDarwinStop so every
// macOS critical-pressure stop is automatically logged and surfaced.
func (r *KillReporter) AttachDarwinRunner(runner *darwin.PressureRunner) {
	if runner == nil {
		return
	}
	runner.OnStop = func(ctx context.Context, ev darwin.StopEvent) error {
		_, _, err := r.ReportDarwinStop(ctx, ev)
		return err
	}
}

// DarwinEnforceResult pairs the single AdmissionDecision that governed macOS
// enforcement with any logged KillRecord and surfaced notice (TSK-045 M12, M15).
type DarwinEnforceResult struct {
	Decision        darwin.AdmissionDecision
	Record          *KillRecord
	Notice          string
	NoLiveMatch     bool
	StopUnconfirmed bool
}

// EnforceDarwinPressure runs runner.Enforce and guarantees any StopEvent is
// logged and surfaced through this reporter. Even when persisting the log fails,
// the warning is delivered to sink and the record/notice are returned with the error.
func (r *KillReporter) EnforceDarwinPressure(ctx context.Context, runner *darwin.PressureRunner, jobs []darwin.TrackedJob) (*KillRecord, string, error) {
	res, err := r.enforceDarwin(ctx, runner, jobs, "", false)
	return res.Record, res.Notice, err
}

// EnforceDarwinPressureApproved runs runner.EnforceApproved bound to
// approvedDigest so only the exact previewed job identity can be stopped
// (TSK-045 B5).
func (r *KillReporter) EnforceDarwinPressureApproved(ctx context.Context, runner *darwin.PressureRunner, jobs []darwin.TrackedJob, approvedDigest string) (*KillRecord, string, error) {
	res, err := r.enforceDarwin(ctx, runner, jobs, approvedDigest, true)
	return res.Record, res.Notice, err
}

// EnforceDarwinPressureApprovedWithDecision runs runner.EnforceApprovedOutcome
// and returns the governing AdmissionDecision alongside any logged KillRecord
// and notice so callers never read pressure twice (TSK-045 B5, M12).
func (r *KillReporter) EnforceDarwinPressureApprovedWithDecision(ctx context.Context, runner *darwin.PressureRunner, jobs []darwin.TrackedJob, approvedDigest string) (DarwinEnforceResult, error) {
	return r.enforceDarwin(ctx, runner, jobs, approvedDigest, true)
}

func (r *KillReporter) enforceDarwin(ctx context.Context, runner *darwin.PressureRunner, jobs []darwin.TrackedJob, approvedDigest string, requireApproval bool) (DarwinEnforceResult, error) {
	if runner == nil {
		return DarwinEnforceResult{}, fmt.Errorf("%w: macOS pressure runner is nil", ErrInvalidConfig)
	}
	var (
		outcome darwin.EnforceOutcome
		err     error
	)
	if requireApproval {
		outcome, err = runner.EnforceApprovedOutcome(ctx, jobs, approvedDigest)
	} else {
		var ev *darwin.StopEvent
		ev, err = runner.Enforce(ctx, jobs)
		outcome.StopEvent = ev
	}
	res := DarwinEnforceResult{
		Decision:        outcome.Decision,
		NoLiveMatch:     outcome.NoLiveMatch,
		StopUnconfirmed: outcome.StopUnconfirmed,
	}
	ev := outcome.StopEvent
	if err != nil {
		if ev != nil && runner.OnStop != nil {
			rec := FromDarwinStop(*ev)
			res.Record = &rec
			res.Notice = SurfaceKill(rec, nil, r.runID)
			return res, fmt.Errorf("enforce macOS pressure: %w", err)
		}
		return res, fmt.Errorf("enforce macOS pressure: %w", err)
	}
	if ev == nil {
		return res, nil
	}
	if runner.OnStop != nil {
		// OnStop already logged and surfaced the event during Enforce; return the
		// redacted record and formatted notice without double-writing.
		rec := FromDarwinStop(*ev)
		res.Record = &rec
		res.Notice = SurfaceKill(rec, nil, r.runID)
		return res, nil
	}
	rec, notice, repErr := r.ReportDarwinStop(ctx, *ev)
	res.Record = &rec
	res.Notice = notice
	if repErr != nil {
		return res, repErr
	}
	return res, nil
}

func (r *KillReporter) emit(ctx context.Context, rec KillRecord) (KillRecord, string, error) {
	safe := redactKillRecord(rec)
	// Always surface the warning to the event sink BEFORE writing the log so a
	// log-file I/O or permission error never suppresses the person's warning.
	notice := SurfaceKill(safe, r.sink, r.runID)
	if r.logger != nil {
		if err := r.logger.Log(ctx, safe); err != nil {
			return safe, notice, err
		}
	}
	return safe, notice, nil
}
