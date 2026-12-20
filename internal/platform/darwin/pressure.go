package darwin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Errors returned by the macOS memory-pressure runner and baseline parser.
var (
	ErrUnknownPressureLevel = errors.New("unknown macOS memory pressure level")
	ErrInvalidPSOutput      = errors.New("invalid ps RSS output")
	ErrPressureSourceNil    = errors.New("macOS memory pressure source is nil")
	ErrJobStopperNil        = errors.New("macOS job stopper is nil")
	ErrStaleTrackedJob      = errors.New("tracked macOS job is absent or PID was reused")
	ErrInvalidTrackedJob    = errors.New("invalid macOS tracked job")
	ErrInvalidRAMReading    = errors.New("invalid macOS hw.memsize reading")
	ErrApprovalRequired     = errors.New("macOS pressure stop requires preview approval digest")
	ErrApprovalMismatch     = errors.New("approved macOS job target does not match current preview")
	ErrApprovalTargetStale  = errors.New("approved macOS job target became stale; run a fresh preview")
	ErrStopUnconfirmed      = errors.New("sent SIGTERM to macOS job, but exit could not be confirmed after process identity changed; SIGKILL withheld")
)

// MemoryPressureLevel represents macOS VM memory-pressure states.
type MemoryPressureLevel string

// macOS memory-pressure levels (normal, warn, critical).
const (
	PressureNormal   MemoryPressureLevel = "normal"
	PressureWarn     MemoryPressureLevel = "warn"
	PressureCritical MemoryPressureLevel = "critical"

	defaultSysctlBin = "/usr/sbin/sysctl"
)

// Valid reports whether l is a known MemoryPressureLevel.
func (l MemoryPressureLevel) Valid() bool {
	return l == PressureNormal || l == PressureWarn || l == PressureCritical
}

// String returns the canonical level name.
func (l MemoryPressureLevel) String() string { return string(l) }

// ParseMemoryPressureLevel parses a textual or numeric macOS pressure reading
// (matching kern.memorystatus_vm_pressure_level: 1=normal, 2=warn, 4=critical).
func ParseMemoryPressureLevel(raw string) (MemoryPressureLevel, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "normal", "1":
		return PressureNormal, nil
	case "warn", "warning", "2":
		return PressureWarn, nil
	case "critical", "4":
		return PressureCritical, nil
	default:
		return "", fmt.Errorf("%w (expected normal, warn, or critical)", ErrUnknownPressureLevel)
	}
}

// PressureSource reads the current macOS memory-pressure level.
type PressureSource interface {
	Level(ctx context.Context) (MemoryPressureLevel, error)
}

// TrackedJob describes one running heavy job managed by the macOS runner.
type TrackedJob struct {
	JobID         string
	Command       string
	PID           int
	StartedAt     time.Time
	SessionID     string
	ResumeCommand string
	// Observed holds the verified live OS process identity captured during
	// read-only selection so preview approval digests and pre-signal/escalation
	// checks bind strictly to the observed start time and complete command line
	// rather than the looser tracked metadata (TSK-045 B5).
	Observed *ProcessIdentity
}

func isZeroOrPlaceholderTime(ts time.Time) bool {
	return ts.IsZero() || ts.UTC().Year() <= 1
}

func normaliseCommandLine(cmd string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(cmd)), " ")
}

// ValidateTrackedJob checks that a tracked job carries valid identity (including
// a non-zero start timestamp) and resume metadata so any stop can be verified
// and reported with a runnable resume command (TSK-045 M5, H6, H7).
func ValidateTrackedJob(job TrackedJob) error {
	if strings.TrimSpace(job.JobID) == "" {
		return fmt.Errorf("%w: job id is required", ErrInvalidTrackedJob)
	}
	if job.PID <= 0 {
		return fmt.Errorf("%w: pid must be a positive integer", ErrInvalidTrackedJob)
	}
	if isZeroOrPlaceholderTime(job.StartedAt) {
		return fmt.Errorf("%w: non-zero start timestamp is required", ErrInvalidTrackedJob)
	}
	if strings.TrimSpace(job.Command) == "" {
		return fmt.Errorf("%w: command is required", ErrInvalidTrackedJob)
	}
	if strings.TrimSpace(job.ResumeCommand) == "" {
		return fmt.Errorf("%w: resume command is required", ErrInvalidTrackedJob)
	}
	return nil
}

// JobIdentityDigest returns a deterministic 12-character hex digest binding a
// TrackedJob's identity (JobID, PID, verified live UTC start timestamp, and
// complete normalised observed command when Observed is populated, falling back
// to tracked fields otherwise) so preview approval can never silently stop a
// different or drifted process (TSK-045 B5).
func JobIdentityDigest(job TrackedJob) string {
	start := job.StartedAt
	cmd := job.Command
	if job.Observed != nil {
		start = job.Observed.StartedAt
		cmd = job.Observed.Command
	}
	h := sha256.New()
	payload := fmt.Sprintf("job=%s\x00pid=%d\x00start=%s\x00cmd=%s\n",
		strings.TrimSpace(job.JobID),
		job.PID,
		start.UTC().Format(time.RFC3339Nano),
		normaliseCommandLine(cmd),
	)
	_, _ = h.Write([]byte(payload))
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// ProcessIdentity describes the live OS process currently occupying a PID so
// SignalJobStopper can verify identity before SIGTERM and before SIGKILL.
type ProcessIdentity struct {
	PID       int
	StartedAt time.Time
	Command   string
}

// ProcessLookup inspects whether a PID is currently alive and returns its
// observed start time and command line. Returning found=false with nil error
// means the PID is not currently running.
type ProcessLookup interface {
	Lookup(ctx context.Context, pid int) (ProcessIdentity, bool, error)
}

// PSProcessLookup inspects a live PID using `/bin/ps -p <pid> -o lstart=,command=`
// under LC_ALL=C so timestamps parse predictably across locales.
type PSProcessLookup struct {
	PSBin  string
	Runner platform.CommandRunner
}

// Lookup queries ps for pid and parses its start timestamp and command line.
func (p PSProcessLookup) Lookup(ctx context.Context, pid int) (ProcessIdentity, bool, error) {
	if err := ctx.Err(); err != nil {
		return ProcessIdentity{}, false, fmt.Errorf("lookup pid %d: %w", pid, err)
	}
	if pid <= 0 {
		return ProcessIdentity{}, false, nil
	}
	bin := p.PSBin
	if bin == "" {
		bin = "/bin/ps"
	}
	runner := p.Runner
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv: []string{bin, "-p", strconv.Itoa(pid), "-o", "lstart=,command="},
		Env:  []string{"LC_ALL=C", "TZ=" + time.Local.String()},
	})
	if err != nil {
		return ProcessIdentity{}, false, fmt.Errorf("ps lookup pid %d: %w", pid, err)
	}
	trimmedOut := strings.TrimSpace(res.Stdout)
	if res.ExitCode != 0 {
		if trimmedOut == "" && strings.TrimSpace(res.Stderr) == "" {
			return ProcessIdentity{}, false, nil
		}
		return ProcessIdentity{}, false, fmt.Errorf("ps lookup pid %d exited %d: %s", pid, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	if trimmedOut == "" {
		return ProcessIdentity{}, false, nil
	}
	// Take the first non-empty line.
	firstLine := trimmedOut
	if idx := strings.IndexByte(firstLine, '\n'); idx >= 0 {
		firstLine = strings.TrimSpace(firstLine[:idx])
	}
	ident, err := ParsePSIdentityLine(pid, firstLine, time.Local)
	if err != nil {
		return ProcessIdentity{}, false, err
	}
	return ident, true, nil
}

// ParsePSIdentityLine parses one `ps -o lstart=,command=` output line rendered
// under LC_ALL=C (5 ANSIC date tokens followed by the command line).
func ParsePSIdentityLine(pid int, line string, loc *time.Location) (ProcessIdentity, error) {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 6 {
		return ProcessIdentity{}, fmt.Errorf("%w: expected lstart and command for pid %d", ErrInvalidPSOutput, pid)
	}
	if loc == nil {
		loc = time.Local
	}
	lstart := strings.Join(fields[:5], " ")
	started, err := time.ParseInLocation(time.ANSIC, lstart, loc)
	if err != nil {
		return ProcessIdentity{}, fmt.Errorf("%w: invalid lstart timestamp for pid %d (expected ANSIC format)", ErrInvalidPSOutput, pid)
	}
	return ProcessIdentity{
		PID:       pid,
		StartedAt: started,
		Command:   strings.Join(fields[5:], " "),
	}, nil
}

// MatchesTrackedJob performs initial metadata reconciliation verifying that
// live belongs to job by checking PID, non-zero start-time tolerance (2s to
// accommodate 1s ps lstart granularity, compared directly against both signed
// bounds so extreme dates cannot overflow), and command identity (including all
// tracked arguments) so PID reuse or missing/extreme start metadata never
// matches an unrelated process (TSK-045 H6).
func MatchesTrackedJob(live ProcessIdentity, job TrackedJob) bool {
	if live.PID <= 0 || live.PID != job.PID {
		return false
	}
	if isZeroOrPlaceholderTime(job.StartedAt) || isZeroOrPlaceholderTime(live.StartedAt) {
		return false
	}
	delta := live.StartedAt.Sub(job.StartedAt)
	if delta < -2*time.Second || delta > 2*time.Second {
		return false
	}
	return matchesTrackedCommand(live.Command, job.Command)
}

// MatchesObservedIdentity verifies exact equality between a fresh live process
// lookup and a previously observed/approved ProcessIdentity: same positive PID,
// non-zero identical start timestamps (zero drift tolerance), and identical
// complete normalised command lines (TSK-045 B5).
func MatchesObservedIdentity(live, expected ProcessIdentity) bool {
	if live.PID <= 0 || expected.PID <= 0 || live.PID != expected.PID {
		return false
	}
	if isZeroOrPlaceholderTime(live.StartedAt) || isZeroOrPlaceholderTime(expected.StartedAt) {
		return false
	}
	if !live.StartedAt.Equal(expected.StartedAt) {
		return false
	}
	liveCmd := normaliseCommandLine(live.Command)
	expCmd := normaliseCommandLine(expected.Command)
	return liveCmd != "" && liveCmd == expCmd
}

func matchesTrackedCommand(liveCmd, jobCmd string) bool {
	liveFields := strings.Fields(strings.TrimSpace(liveCmd))
	jobFields := strings.Fields(strings.TrimSpace(jobCmd))
	if len(liveFields) == 0 || len(jobFields) == 0 {
		return false
	}
	if commandBase(liveFields[0]) != commandBase(jobFields[0]) {
		return false
	}
	if len(jobFields) > 1 {
		if len(liveFields) < len(jobFields) {
			return false
		}
		for i := 1; i < len(jobFields); i++ {
			if liveFields[i] != jobFields[i] {
				return false
			}
		}
	}
	return true
}

// SelectNewestVerifiedJob validates every tracked job, orders them newest-first,
// and performs read-only process identity verification via lookup to return the
// newest live verified job (or nil when all tracked records are stale). Both
// preview and apply use this exact selection rule (TSK-045 B5).
func SelectNewestVerifiedJob(ctx context.Context, lookup ProcessLookup, jobs []TrackedJob) (*TrackedJob, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("select verified macOS job: %w", err)
	}
	for _, job := range jobs {
		if err := ValidateTrackedJob(job); err != nil {
			return nil, err
		}
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	if lookup == nil {
		lookup = PSProcessLookup{}
	}
	ordered := SortedNewestFirst(jobs)
	for i := range ordered {
		candidate := ordered[i]
		live, ok, err := lookup.Lookup(ctx, candidate.PID)
		if err != nil {
			return nil, fmt.Errorf("verify pid %d: %w", candidate.PID, err)
		}
		if ok && MatchesTrackedJob(live, candidate) {
			obs := ProcessIdentity{
				PID:       live.PID,
				StartedAt: live.StartedAt.UTC(),
				Command:   normaliseCommandLine(live.Command),
			}
			candidate.Observed = &obs
			return &candidate, nil
		}
	}
	return nil, nil
}

func commandBase(tok string) string {
	if idx := strings.LastIndexByte(tok, '/'); idx >= 0 {
		return tok[idx+1:]
	}
	return tok
}

// ReadTotalRAMBytes queries macOS physical RAM via `sysctl -n hw.memsize`.
func ReadTotalRAMBytes(ctx context.Context, runner platform.CommandRunner, sysctlBin string) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("read macOS RAM size: %w", err)
	}
	if sysctlBin == "" {
		sysctlBin = defaultSysctlBin
	}
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv: []string{sysctlBin, "-n", "hw.memsize"},
	})
	if err != nil {
		return 0, fmt.Errorf("sysctl hw.memsize: %w", err)
	}
	if res.ExitCode != 0 {
		return 0, fmt.Errorf("%w: sysctl exited %d: %s", ErrInvalidRAMReading, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	trimmed := strings.TrimSpace(res.Stdout)
	ramBytes, err := strconv.ParseUint(trimmed, 10, 64)
	if err != nil || ramBytes == 0 {
		return 0, fmt.Errorf("%w: expected positive integer byte count", ErrInvalidRAMReading)
	}
	return ramBytes, nil
}

// JobStopper stops a single tracked heavy job on macOS.
type JobStopper interface {
	Stop(ctx context.Context, job TrackedJob) error
}

// SysctlPressureSource reads macOS kern.memorystatus_vm_pressure_level through
// /usr/sbin/sysctl via a CommandRunner.
type SysctlPressureSource struct {
	SysctlBin string
	Runner    platform.CommandRunner
}

// Level queries kern.memorystatus_vm_pressure_level and parses the returned level.
func (s SysctlPressureSource) Level(ctx context.Context) (MemoryPressureLevel, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("read macOS memory pressure: %w", err)
	}
	bin := s.SysctlBin
	if bin == "" {
		bin = defaultSysctlBin
	}
	runner := s.Runner
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv: []string{bin, "-n", "kern.memorystatus_vm_pressure_level"},
	})
	if err != nil {
		return "", fmt.Errorf("sysctl kern.memorystatus_vm_pressure_level: %w", err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("%w: sysctl exited %d: %s", ErrUnknownPressureLevel, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return ParseMemoryPressureLevel(res.Stdout)
}

// SignalJobStopper sends SIGTERM to a verified tracked job process and
// escalates to SIGKILL after GracePeriod only if the same process identity is
// still alive.
type SignalJobStopper struct {
	GracePeriod time.Duration
	Signal      func(pid int, sig unix.Signal) error
	Lookup      ProcessLookup
}

// isConfirmedPIDReuseExit reports whether cur clearly proves that pinned has
// already exited and its PID was recycled by a newer process (start time
// strictly beyond 2s ps lstart granularity). Same-timestamp or within-tolerance
// command changes may be the same live process after exec/argv drift and never
// confirm exit (TSK-045 M15).
func isConfirmedPIDReuseExit(cur, pinned ProcessIdentity) bool {
	if isZeroOrPlaceholderTime(cur.StartedAt) || isZeroOrPlaceholderTime(pinned.StartedAt) {
		return false
	}
	return cur.StartedAt.Sub(pinned.StartedAt) > 2*time.Second
}

// Stop verifies job.PID matches job before sending SIGTERM, polls until exit
// or GracePeriod (default 10s), and re-verifies identity before escalating to
// SIGKILL. Absent or replaced PIDs before SIGTERM return ErrStaleTrackedJob.
// If a live process's observed identity drifts after SIGTERM without confirming
// exit, SIGKILL is withheld and ErrStopUnconfirmed is returned (TSK-045 M15).
func (s SignalJobStopper) Stop(ctx context.Context, job TrackedJob) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stop tracked job (pid %d): %w", job.PID, err)
	}
	if job.PID <= 0 {
		return fmt.Errorf("stop tracked job: pid must be a positive integer")
	}
	lookup := s.Lookup
	if lookup == nil {
		lookup = PSProcessLookup{}
	}
	live, ok, err := lookup.Lookup(ctx, job.PID)
	if err != nil {
		return fmt.Errorf("verify pid %d: %w", job.PID, err)
	}
	var pinned ProcessIdentity
	if job.Observed != nil {
		if !ok || !MatchesObservedIdentity(live, *job.Observed) {
			return fmt.Errorf("%w: pid %d", ErrStaleTrackedJob, job.PID)
		}
		pinned = *job.Observed
	} else {
		if !ok || !MatchesTrackedJob(live, job) {
			return fmt.Errorf("%w: pid %d", ErrStaleTrackedJob, job.PID)
		}
		pinned = ProcessIdentity{
			PID:       live.PID,
			StartedAt: live.StartedAt.UTC(),
			Command:   normaliseCommandLine(live.Command),
		}
	}
	sigFn := s.Signal
	if sigFn == nil {
		sigFn = unix.Kill
	}
	if err := sigFn(job.PID, unix.SIGTERM); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("%w: pid %d exited before SIGTERM", ErrStaleTrackedJob, job.PID)
		}
		return fmt.Errorf("SIGTERM pid %d: %w", job.PID, err)
	}
	grace := s.GracePeriod
	if grace <= 0 {
		grace = 10 * time.Second
	}
	deadline := time.Now().Add(grace)
	observedDrift := false
	for time.Now().Before(deadline) {
		cur, alive, lookupErr := lookup.Lookup(ctx, job.PID)
		if lookupErr != nil {
			return fmt.Errorf("verify pid %d during grace period: %w", job.PID, lookupErr)
		}
		if !alive || isConfirmedPIDReuseExit(cur, pinned) {
			return nil
		}
		if !MatchesObservedIdentity(cur, pinned) {
			observedDrift = true
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for pid %d exit: %w", job.PID, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	cur, alive, lookupErr := lookup.Lookup(ctx, job.PID)
	if lookupErr != nil {
		return fmt.Errorf("re-verify pid %d before SIGKILL: %w", job.PID, lookupErr)
	}
	if !alive || isConfirmedPIDReuseExit(cur, pinned) {
		return nil
	}
	if observedDrift || !MatchesObservedIdentity(cur, pinned) {
		return fmt.Errorf("%w: pid %d", ErrStopUnconfirmed, job.PID)
	}
	if err := sigFn(job.PID, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("SIGKILL pid %d: %w", job.PID, err)
	}
	return nil
}

// AdmissionDecision reports whether a new heavy job may start under the
// current macOS memory-pressure level.
type AdmissionDecision struct {
	Admitted bool                `json:"admitted"`
	Level    MemoryPressureLevel `json:"level"`
	Reason   string              `json:"reason"`
}

// StopEvent records a heavy job stopped by the macOS runner at critical memory
// pressure so it can be logged and surfaced with the session resume command.
type StopEvent struct {
	Timestamp     time.Time           `json:"timestamp"`
	JobID         string              `json:"job_id"`
	Command       string              `json:"command"`
	PID           int                 `json:"pid,omitempty"`
	PressureLevel MemoryPressureLevel `json:"pressure_level"`
	SessionID     string              `json:"session_id,omitempty"`
	ResumeCommand string              `json:"resume_command,omitempty"`
	Reason        string              `json:"reason"`
}

// PressureRunner applies macOS memory-pressure admission and critical-pressure
// stop policy (EPC-010 AC-12, TSK-045 AC-5, B5).
type PressureRunner struct {
	Source  PressureSource
	Stopper JobStopper
	// Lookup overrides the read-only ProcessLookup used by SelectTarget, Enforce,
	// and EnforceApproved. When nil and Stopper is a SignalJobStopper, that
	// stopper's Lookup (defaulting to PSProcessLookup) is used.
	Lookup ProcessLookup
	// OnStop, when set, is called for every StopEvent produced at critical
	// memory pressure so callers log and surface the stop immediately.
	OnStop func(ctx context.Context, ev StopEvent) error
	Now    func() time.Time
}

func (r *PressureRunner) processLookup() ProcessLookup {
	if r.Lookup != nil {
		return r.Lookup
	}
	switch s := r.Stopper.(type) {
	case SignalJobStopper:
		if s.Lookup != nil {
			return s.Lookup
		}
		return PSProcessLookup{}
	case *SignalJobStopper:
		if s != nil && s.Lookup != nil {
			return s.Lookup
		}
		return PSProcessLookup{}
	default:
		return nil
	}
}

// SelectTarget evaluates live macOS memory pressure and, at PressureCritical,
// selects the newest live verified heavy job using read-only process identity
// lookup (never sending signals or writing logs). Both preview and apply use
// this exact selection rule (TSK-045 B5).
func (r *PressureRunner) SelectTarget(ctx context.Context, jobs []TrackedJob) (AdmissionDecision, *TrackedJob, error) {
	for _, job := range jobs {
		if err := ValidateTrackedJob(job); err != nil {
			return AdmissionDecision{}, nil, err
		}
	}
	dec, err := r.Admit(ctx)
	if err != nil {
		return AdmissionDecision{}, nil, err
	}
	if dec.Level != PressureCritical || len(jobs) == 0 {
		return dec, nil, nil
	}
	if lookup := r.processLookup(); lookup != nil {
		selected, selErr := SelectNewestVerifiedJob(ctx, lookup, jobs)
		if selErr != nil {
			return dec, nil, selErr
		}
		return dec, selected, nil
	}
	ordered := SortedNewestFirst(jobs)
	candidate := ordered[0]
	return dec, &candidate, nil
}

// NewPressureRunner constructs a PressureRunner with source and stopper.
func NewPressureRunner(source PressureSource, stopper JobStopper) *PressureRunner {
	return &PressureRunner{
		Source:  source,
		Stopper: stopper,
		Now:     time.Now,
	}
}

// Admit checks whether a new heavy job should be admitted. It admits jobs only
// at PressureNormal; at PressureWarn and PressureCritical admission stops.
func (r *PressureRunner) Admit(ctx context.Context) (AdmissionDecision, error) {
	if err := ctx.Err(); err != nil {
		return AdmissionDecision{}, fmt.Errorf("admit macOS job: %w", err)
	}
	if r.Source == nil {
		return AdmissionDecision{}, ErrPressureSourceNil
	}
	level, err := r.Source.Level(ctx)
	if err != nil {
		return AdmissionDecision{}, fmt.Errorf("read macOS memory pressure: %w", err)
	}
	switch level {
	case PressureNormal:
		return AdmissionDecision{
			Admitted: true,
			Level:    level,
			Reason:   "memory pressure is normal; heavy job admitted",
		}, nil
	case PressureWarn:
		return AdmissionDecision{
			Admitted: false,
			Level:    level,
			Reason:   "memory pressure is at warn; paused admission of new heavy jobs",
		}, nil
	case PressureCritical:
		return AdmissionDecision{
			Admitted: false,
			Level:    level,
			Reason:   "memory pressure is critical; paused admission of new heavy jobs",
		}, nil
	default:
		return AdmissionDecision{}, fmt.Errorf("%w (expected normal, warn, or critical)", ErrUnknownPressureLevel)
	}
}

// EnforceOutcome pairs the single AdmissionDecision observed during enforcement
// with any StopEvent produced at critical pressure so callers always report
// the exact decision and reason that governed enforcement (TSK-045 M12).
type EnforceOutcome struct {
	Decision        AdmissionDecision
	StopEvent       *StopEvent
	NoLiveMatch     bool
	StopUnconfirmed bool
}

// Enforce checks the current pressure level and, at PressureCritical, stops the
// newest live heavy job selected by the shared read-only identity check and
// returns its StopEvent for logging and surfacing. At PressureNormal or
// PressureWarn, Enforce stops nothing and returns nil. Every supplied
// TrackedJob must pass ValidateTrackedJob; stale or reused PIDs are skipped
// without writing a false stop event.
func (r *PressureRunner) Enforce(ctx context.Context, jobs []TrackedJob) (*StopEvent, error) {
	out, err := r.enforceTargetWithDecision(ctx, jobs, "", false)
	return out.StopEvent, err
}

// EnforceApproved enforces critical-pressure stop ONLY against the exact job
// identity approved by approvedDigest (from JobIdentityDigest on the previewed
// job). If no job is verified live, or the current verified target differs from
// approvedDigest, or the approved job becomes stale before signalling, it
// refuses without signalling any other PID and requires a fresh preview
// (TSK-045 B5).
func (r *PressureRunner) EnforceApproved(ctx context.Context, jobs []TrackedJob, approvedDigest string) (*StopEvent, error) {
	out, err := r.enforceTargetWithDecision(ctx, jobs, strings.TrimSpace(approvedDigest), true)
	return out.StopEvent, err
}

// EnforceApprovedOutcome performs a single pressure reading and enforces
// critical-pressure stop ONLY against approvedDigest, returning both the
// governing AdmissionDecision and any StopEvent so callers never report a
// different reading than the one enforced (TSK-045 B5, M12).
func (r *PressureRunner) EnforceApprovedOutcome(ctx context.Context, jobs []TrackedJob, approvedDigest string) (EnforceOutcome, error) {
	return r.enforceTargetWithDecision(ctx, jobs, strings.TrimSpace(approvedDigest), true)
}

func (r *PressureRunner) enforceTargetWithDecision(ctx context.Context, jobs []TrackedJob, approvedDigest string, requireApproval bool) (EnforceOutcome, error) {
	if err := ctx.Err(); err != nil {
		return EnforceOutcome{}, fmt.Errorf("enforce macOS memory pressure: %w", err)
	}
	if r.Source == nil {
		return EnforceOutcome{}, ErrPressureSourceNil
	}
	for _, job := range jobs {
		if err := ValidateTrackedJob(job); err != nil {
			return EnforceOutcome{}, err
		}
	}
	dec, err := r.Admit(ctx)
	if err != nil {
		return EnforceOutcome{}, err
	}
	if dec.Level != PressureCritical || len(jobs) == 0 {
		return EnforceOutcome{Decision: dec}, nil
	}
	if r.Stopper == nil {
		return EnforceOutcome{Decision: dec}, ErrJobStopperNil
	}

	var candidate *TrackedJob
	if lookup := r.processLookup(); lookup != nil {
		sel, selErr := SelectNewestVerifiedJob(ctx, lookup, jobs)
		if selErr != nil {
			return EnforceOutcome{Decision: dec}, selErr
		}
		candidate = sel
	} else {
		ordered := SortedNewestFirst(jobs)
		first := ordered[0]
		candidate = &first
	}

	if candidate == nil {
		if requireApproval && approvedDigest != "" {
			return EnforceOutcome{Decision: dec, NoLiveMatch: true}, fmt.Errorf("%w: supplied --approve-plan digest no longer matches any live tracked job", ErrApprovalTargetStale)
		}
		return EnforceOutcome{Decision: dec, NoLiveMatch: true}, nil
	}
	if requireApproval {
		if approvedDigest == "" {
			return EnforceOutcome{Decision: dec}, fmt.Errorf("%w: run preview first and pass --approve-plan %s", ErrApprovalRequired, JobIdentityDigest(*candidate))
		}
		if gotDigest := JobIdentityDigest(*candidate); gotDigest != approvedDigest {
			return EnforceOutcome{Decision: dec}, fmt.Errorf("%w: supplied --approve-plan digest does not match current preview target (pid=%d, digest=%s)",
				ErrApprovalMismatch, candidate.PID, gotDigest)
		}
	}

	if err := r.Stopper.Stop(ctx, *candidate); err != nil {
		if errors.Is(err, ErrStaleTrackedJob) {
			if requireApproval {
				return EnforceOutcome{Decision: dec, NoLiveMatch: true}, fmt.Errorf("%w: %w", ErrApprovalTargetStale, err)
			}
			return EnforceOutcome{Decision: dec, NoLiveMatch: true}, nil
		}
		if errors.Is(err, ErrStopUnconfirmed) {
			return EnforceOutcome{Decision: dec, StopUnconfirmed: true}, fmt.Errorf("stop newest heavy job (pid=%d): %w", candidate.PID, err)
		}
		return EnforceOutcome{Decision: dec}, fmt.Errorf("stop newest heavy job (pid=%d): %w", candidate.PID, err)
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ev := &StopEvent{
		Timestamp:     nowFn().UTC(),
		JobID:         candidate.JobID,
		Command:       candidate.Command,
		PID:           candidate.PID,
		PressureLevel: dec.Level,
		SessionID:     candidate.SessionID,
		ResumeCommand: candidate.ResumeCommand,
		Reason:        "stopped newest heavy job at macOS critical memory pressure",
	}
	if r.OnStop != nil {
		if err := r.OnStop(ctx, *ev); err != nil {
			return EnforceOutcome{Decision: dec, StopEvent: ev}, fmt.Errorf("report macOS stop event (pid=%d): %w", candidate.PID, err)
		}
	}
	return EnforceOutcome{Decision: dec, StopEvent: ev}, nil
}

// SortedNewestFirst returns a copy of jobs ordered from newest StartedAt to
// oldest (breaking ties by JobID descending) without mutating the input slice.
func SortedNewestFirst(jobs []TrackedJob) []TrackedJob {
	out := slices.Clone(jobs)
	slices.SortFunc(out, func(a, b TrackedJob) int {
		if a.StartedAt.After(b.StartedAt) {
			return -1
		}
		if b.StartedAt.After(a.StartedAt) {
			return 1
		}
		if a.JobID > b.JobID {
			return -1
		}
		if b.JobID > a.JobID {
			return 1
		}
		return 0
	})
	return out
}

// ApproximateReading carries user-level macOS RSS baseline samples.
type ApproximateReading struct {
	Samples     []uint64
	Approximate bool
}

// ApproximateBaseline clones samples and marks them as an approximate macOS
// measurement (from ps RSS when root footprint is not available).
func ApproximateBaseline(samples []uint64) ApproximateReading {
	return ApproximateReading{
		Samples:     slices.Clone(samples),
		Approximate: true,
	}
}

// NonAgentPSFilter identifies agent processes and subtrees to exclude before
// aggregating macOS user-level ps RSS into a non-agent baseline sample.
type NonAgentPSFilter struct {
	// AgentUID, when non-nil, excludes every process owned by that Unix UID.
	AgentUID *int
	// AgentPIDs excludes these PIDs and every transitive child process under them.
	AgentPIDs []int
	// ExtraAgentNames adds process basenames to exclude in addition to default
	// agent CLI and runner names.
	ExtraAgentNames []string
}

type psProcessRow struct {
	pid   int
	ppid  int
	uid   int
	rssKB uint64
	comm  string
	args  string
}

// ParseNonAgentPSRSSBytes parses output from `ps -axo pid=,ppid=,uid=,rss=,comm=`
// (or with trailing args), filters out all agent processes (by UID, explicit
// PID, agent binary name, or transitive child ancestry of an agent process),
// and returns the remaining non-agent RSS total in bytes.
func ParseNonAgentPSRSSBytes(output string, filter NonAgentPSFilter) (uint64, error) {
	var rows []psProcessRow
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return 0, fmt.Errorf("%w: expected pid ppid uid rss comm in %q", ErrInvalidPSOutput, line)
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 0 {
			return 0, fmt.Errorf("%w: invalid pid %q", ErrInvalidPSOutput, fields[0])
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil || ppid < 0 {
			return 0, fmt.Errorf("%w: invalid ppid %q", ErrInvalidPSOutput, fields[1])
		}
		uid, err := strconv.Atoi(fields[2])
		if err != nil || uid < 0 {
			return 0, fmt.Errorf("%w: invalid uid %q", ErrInvalidPSOutput, fields[2])
		}
		rssKB, err := strconv.ParseUint(fields[3], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%w: invalid rss %q: %w", ErrInvalidPSOutput, fields[3], err)
		}
		comm := fields[4]
		args := ""
		if len(fields) > 5 {
			args = strings.Join(fields[5:], " ")
		}
		rows = append(rows, psProcessRow{
			pid:   pid,
			ppid:  ppid,
			uid:   uid,
			rssKB: rssKB,
			comm:  comm,
			args:  args,
		})
	}
	if len(rows) == 0 {
		return 0, fmt.Errorf("%w: empty output", ErrInvalidPSOutput)
	}

	agentCLIs := platform.RegisteredAgentCLIs()
	excluded := make(map[int]bool, len(filter.AgentPIDs))
	for _, pid := range filter.AgentPIDs {
		excluded[pid] = true
	}
	for _, row := range rows {
		if filter.AgentUID != nil && row.uid == *filter.AgentUID {
			excluded[row.pid] = true
			continue
		}
		if isAgentPSRow(row.comm, row.args, filter.ExtraAgentNames, agentCLIs) {
			excluded[row.pid] = true
		}
	}
	// Transitive descendant closure: any child spawned by an excluded agent
	// process (such as compilers, test runners, or Node workers) is also agent work.
	for changed := true; changed; {
		changed = false
		for _, row := range rows {
			if !excluded[row.pid] && excluded[row.ppid] {
				excluded[row.pid] = true
				changed = true
			}
		}
	}

	var totalKiB uint64
	for _, row := range rows {
		if excluded[row.pid] {
			continue
		}
		totalKiB += row.rssKB
	}
	return totalKiB * 1024, nil
}

func isAgentPSRow(comm, args string, extraNames, agentCLIs []string) bool {
	base := comm
	if idx := strings.LastIndexByte(base, '/'); idx >= 0 {
		base = base[idx+1:]
	}
	lowerBase := strings.ToLower(base)
	if isDefaultAgentName(lowerBase, agentCLIs) {
		return true
	}
	for _, extra := range extraNames {
		if extra != "" && lowerBase == strings.ToLower(extra) {
			return true
		}
	}
	if args != "" {
		lowerArgs := strings.ToLower(args)
		if strings.Contains(lowerArgs, "agent-job-") || strings.Contains(lowerArgs, "agent-work-runner") {
			return true
		}
		for _, tok := range strings.Fields(lowerArgs) {
			if idx := strings.LastIndexByte(tok, '/'); idx >= 0 {
				tok = tok[idx+1:]
			}
			if isDefaultAgentName(tok, agentCLIs) {
				return true
			}
		}
	}
	return false
}

func isDefaultAgentName(name string, agentCLIs []string) bool {
	return platform.MatchesAgentCLI(name, agentCLIs) ||
		name == "agent-work-runner" ||
		strings.HasPrefix(name, "agent-job-")
}

// ParsePSRSSBytes sums KiB RSS lines from `ps -axo rss=` into bytes.
// Prefer ParseNonAgentPSRSSBytes when building non-agent baseline samples so
// agent CLIs and child jobs are filtered before aggregation.
func ParsePSRSSBytes(output string) (uint64, error) {
	var totalKiB uint64
	count := 0
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		v, err := strconv.ParseUint(line, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%w: %q: %w", ErrInvalidPSOutput, line, err)
		}
		totalKiB += v
		count++
	}
	if count == 0 {
		return 0, fmt.Errorf("%w: empty output", ErrInvalidPSOutput)
	}
	return totalKiB * 1024, nil
}
