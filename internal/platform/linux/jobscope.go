package linux

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// ErrInvalidScopeSpec reports an invalid session-scope or job-scope launch specification.
var ErrInvalidScopeSpec = errors.New("invalid systemd scope specification")

// ErrOOMScoreMismatch reports an unexpected process /proc/<pid>/oom_score_adj value.
var ErrOOMScoreMismatch = errors.New("process oom_score_adj mismatch")

// Slice names, unit paths, and OOM score bounds for softer memory behaviour.
const (
	AgentSliceName     = "agent.slice"
	AgentWorkSliceName = "agent-work.slice"
	AgentJobsSliceName = "agent-work-jobs.slice"
	SessionSliceName   = "session.slice"
	AppSliceName       = "app.slice"
	UserSliceName      = "user.slice"

	// DefaultChoomBin is the standard util-linux helper used to reset a heavy
	// job process's /proc/self/oom_score_adj back up to 0 inside a transient
	// systemd job scope (raising oom_score_adj from a negative session floor to
	// 0 always succeeds unprivileged under Linux fs/proc/base.c).
	DefaultChoomBin = "/usr/bin/choom"

	// DefaultAgentOOMScoreAdjust protects agent CLIs relative to child jobs
	// without making them OOM-immune (-1000 is refused).
	DefaultAgentOOMScoreAdjust = -200
	MinAgentOOMScoreAdjust     = -999
	MaxAgentOOMScoreAdjust     = -1
	DefaultJobOOMScoreAdjust   = 0

	// ManagedOOMPreference values recognised by systemd-oomd.
	OOMPreferenceNone  = "none"
	OOMPreferenceAvoid = "avoid"
	OOMPreferenceOmit  = "omit"

	// OOMPolicy values recognised by systemd for scope and service units.
	OOMPolicyContinue = "continue"
	OOMPolicyKill     = "kill"

	propFlag           = "-p"
	scopeFlag          = "--scope"
	quietFlag          = "--quiet"
	waitFlag           = "--wait"
	collectFlag        = "--collect"
	pipeFlag           = "--pipe"
	ptyFlag            = "--pty"
	doubleDashArg      = "--"
	choomAdjustArg     = "-n"
	propOOMScoreAdjust = "OOMScoreAdjust"
	usrUserSvcDropDir  = "/usr/lib/systemd/system/user@.service.d"
	libUserSvcDropDir  = "/lib/systemd/system/user@.service.d"
	etcUserSvcDropDir  = "/etc/systemd/system/user@.service.d"

	// DefaultJobCaptureBytes bounds the in-memory stdout/stderr tail retained in
	// ExecResult for heavy jobs launched by ScopeLauncher.LaunchJob while still
	// streaming every byte to JobScopeSpec.Stdout and JobScopeSpec.Stderr.
	DefaultJobCaptureBytes = 64 << 10
)

var (
	validTransientUnit        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:@-]{0,127}\.scope$`)
	validTransientSessionUnit = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:@-]{0,127}\.service$`)
)

// SessionScopeSpec configures a user-manager transient service unit for an
// interactive agent CLI session inside agent-work.slice. Because Linux requires
// CAP_SYS_RESOURCE to lower oom_score_adj below oom_score_adj_min and systemd
// excludes OOMScoreAdjust= on .scope units, agent sessions launch as transient
// .service units spawned by user@<uid>.service (whose root-owned drop-in sets
// the OOMScoreAdjust floor to AgentOOMScoreAdjust).
type SessionScopeSpec struct {
	UnitName       string
	Slice          string
	OOMScoreAdjust int
	PTY            bool
	KeepBackground bool
	Command        []string
}

// ValidateSessionOOMScoreAdjust checks that adj is negative without making the
// process OOM-immune (-1000 is explicitly forbidden).
func ValidateSessionOOMScoreAdjust(adj int) error {
	if adj < MinAgentOOMScoreAdjust || adj > MaxAgentOOMScoreAdjust {
		return fmt.Errorf("%w: agent OOMScoreAdjust must be in [%d, %d] (never -1000 immune)", ErrInvalidScopeSpec, MinAgentOOMScoreAdjust, MaxAgentOOMScoreAdjust)
	}
	return nil
}

// SessionScopeArgv builds a systemd-run command line for an agent CLI session.
// It launches a transient user .service unit inside agent-work.slice with
// OOMPolicy=continue (memory.oom.group=0), ManagedOOMPreference=avoid, and
// OOMScoreAdjust=<adj> (strictly in [-999, -1], never -1000), which succeeds
// unprivileged once resource-limits installs the OOMScoreAdjust floor drop-in
// on user@<uid>.service.
func SessionScopeArgv(systemdRunBin string, spec SessionScopeSpec) ([]string, error) {
	if err := ValidateSessionOOMScoreAdjust(spec.OOMScoreAdjust); err != nil {
		return nil, err
	}
	return buildSessionServiceArgv(systemdRunBin, spec)
}

// SessionServiceArgvForFloor builds the same transient session .service command
// line with an explicit OOMScoreAdjust (in [-999, 1000]), used by controlled
// unprivileged host verification when the host's user@<uid>.service has not yet
// lowered its floor below zero.
func SessionServiceArgvForFloor(systemdRunBin string, spec SessionScopeSpec) ([]string, error) {
	if spec.OOMScoreAdjust < MinAgentOOMScoreAdjust || spec.OOMScoreAdjust > 1000 {
		return nil, fmt.Errorf("%w: session OOMScoreAdjust must be in [%d, 1000]", ErrInvalidScopeSpec, MinAgentOOMScoreAdjust)
	}
	return buildSessionServiceArgv(systemdRunBin, spec)
}

func buildSessionServiceArgv(systemdRunBin string, spec SessionScopeSpec) ([]string, error) {
	if systemdRunBin == "" {
		systemdRunBin = DefaultBinaries().SystemdRun
	}
	if !validTransientSessionUnit.MatchString(spec.UnitName) {
		return nil, fmt.Errorf("%w: invalid session service unit name (must end with .service)", ErrInvalidScopeSpec)
	}
	if len(spec.Command) == 0 {
		return nil, fmt.Errorf("%w: command is empty", ErrInvalidScopeSpec)
	}
	sliceName := spec.Slice
	if sliceName == "" {
		sliceName = AgentWorkSliceName
	}
	ioFlag := pipeFlag
	if spec.PTY {
		ioFlag = ptyFlag
	}
	argv := []string{
		systemdRunBin,
		flagUser,
		quietFlag,
		collectFlag,
		waitFlag,
		ioFlag,
		"--slice=" + sliceName,
		"--unit=" + spec.UnitName,
		propFlag, "OOMPolicy=" + OOMPolicyContinue,
		propFlag, "ManagedOOMPreference=" + OOMPreferenceAvoid,
		propFlag, "OOMScoreAdjust=" + strconv.Itoa(spec.OOMScoreAdjust),
	}
	if spec.KeepBackground {
		argv = append(argv, propFlag, "KillMode=process")
	}
	argv = append(argv, doubleDashArg)
	return append(argv, spec.Command...), nil
}

// JobScopeSpec configures a dedicated transient scope for one heavy job under
// agent-work-jobs.slice (a child of agent-work.slice).
type JobScopeSpec struct {
	UnitName           string
	Slice              string
	Description        string
	MemoryHighBytes    uint64
	MemoryMaxBytes     uint64
	MemorySwapMaxBytes *uint64
	PageSize           uint64
	// OOMScoreAdjust overrides DefaultJobOOMScoreAdjust (0) when non-nil.
	OOMScoreAdjust *int
	// ChoomBin overrides DefaultChoomBin when non-empty.
	ChoomBin string
	// Stdout and Stderr receive streamed job output when non-nil so verbose
	// builds never accumulate unbounded buffers in the supervising process.
	Stdout io.Writer
	Stderr io.Writer
	// MaxCaptureBytes caps in-memory capture in ExecResult (defaults to
	// DefaultJobCaptureBytes when zero).
	MaxCaptureBytes int
	// OnStart, when non-nil, is called with the child PID once the command
	// process has actually started (TSK-045 M17).
	OnStart func(pid int)
	Command []string
}

// JobScopeArgv builds a systemd-run command line that isolates one heavy job in
// its own scope under agent-work-jobs.slice with its own page-aligned
// MemoryHigh/MemoryMax, ManagedOOMPreference=none, and OOMPolicy=kill.
// Process-level choom -n 0 resets oom_score_adj up from the agent CLI's
// negative score to 0 without privileges or unsupported scope properties.
func JobScopeArgv(systemdRunBin string, spec JobScopeSpec) ([]string, error) {
	if systemdRunBin == "" {
		systemdRunBin = DefaultBinaries().SystemdRun
	}
	choomBin := spec.ChoomBin
	if choomBin == "" {
		choomBin = DefaultChoomBin
	}
	if !validTransientUnit.MatchString(spec.UnitName) {
		return nil, fmt.Errorf("%w: invalid unit name (must end with .scope and use safe systemd unit characters)", ErrInvalidScopeSpec)
	}
	desc := strings.TrimSpace(spec.Description)
	if strings.ContainsAny(desc, "\r\n\x00") {
		return nil, fmt.Errorf("%w: invalid scope description", ErrInvalidScopeSpec)
	}
	if len(spec.Command) == 0 {
		return nil, fmt.Errorf("%w: command is empty", ErrInvalidScopeSpec)
	}
	if spec.MemoryMaxBytes == 0 {
		return nil, fmt.Errorf("%w: job MemoryMaxBytes must be positive", ErrInvalidScopeSpec)
	}
	if spec.MemoryHighBytes > 0 && spec.MemoryHighBytes >= spec.MemoryMaxBytes {
		return nil, fmt.Errorf("%w: job MemoryHighBytes must be below MemoryMaxBytes", ErrInvalidScopeSpec)
	}
	sliceName := spec.Slice
	if sliceName == "" {
		sliceName = AgentJobsSliceName
	}
	jobScore := DefaultJobOOMScoreAdjust
	if spec.OOMScoreAdjust != nil {
		if *spec.OOMScoreAdjust < 0 || *spec.OOMScoreAdjust > 1000 {
			return nil, fmt.Errorf("%w: job OOMScoreAdjust must be in [0, 1000]", ErrInvalidScopeSpec)
		}
		jobScore = *spec.OOMScoreAdjust
	}
	// Omit --collect on job scopes so a failed OOM-killed scope retains
	// Result=oom-kill in systemd --user even when the kernel removes the cgroup
	// directory immediately before any poll or journal read (TSK-045 H3).
	// Successful scopes still unload automatically; JobRuntime resets failed
	// scopes after recording their result.
	argv := []string{
		systemdRunBin,
		flagUser,
		scopeFlag,
		quietFlag,
		"--slice=" + sliceName,
		"--unit=" + spec.UnitName,
	}
	if desc != "" {
		argv = append(argv, "--description="+desc)
	}
	argv = append(argv,
		propFlag, "ManagedOOMPreference="+OOMPreferenceNone,
		propFlag, "OOMPolicy="+OOMPolicyKill,
	)
	if spec.MemoryHighBytes > 0 {
		argv = append(argv, propFlag, "MemoryHigh="+strconv.FormatUint(AlignDownPageSize(spec.MemoryHighBytes, spec.PageSize), 10))
	}
	argv = append(argv, propFlag, "MemoryMax="+strconv.FormatUint(AlignDownPageSize(spec.MemoryMaxBytes, spec.PageSize), 10))
	if spec.MemorySwapMaxBytes != nil {
		argv = append(argv, propFlag, "MemorySwapMax="+strconv.FormatUint(AlignDownPageSize(*spec.MemorySwapMaxBytes, spec.PageSize), 10))
	}
	argv = append(argv,
		doubleDashArg,
		choomBin,
		choomAdjustArg, strconv.Itoa(jobScore),
		doubleDashArg,
	)
	return append(argv, spec.Command...), nil
}

// UserManagerEnv returns the minimal trusted environment needed for
// `systemd-run --user`, `systemctl --user`, and `journalctl --user` to talk to
// uid's lingering user manager when run via platform.OSCommandRunner (which
// clears the inherited environment).
func UserManagerEnv(uid int) []string {
	runtimeDir := fmt.Sprintf("/run/user/%d", uid)
	return []string{
		supervisorPath,
		hostnamectlLocaleEnv,
		"XDG_RUNTIME_DIR=" + runtimeDir,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + runtimeDir + "/bus",
	}
}

// CheckTrustedUserManagerSocket verifies that /run/user/<uid> is a real
// directory owned by uid (not group/world-writable, not a symlink) and that
// /run/user/<uid>/bus is a Unix socket owned by uid.
func CheckTrustedUserManagerSocket(uid int) error {
	if uid < 0 {
		return fmt.Errorf("%w: negative uid %d", ErrInvalidScopeSpec, uid)
	}
	runtimeDir := fmt.Sprintf("/run/user/%d", uid)
	dirInfo, err := os.Lstat(runtimeDir)
	if err != nil {
		return fmt.Errorf("%w: user runtime dir %s unavailable: %w", ErrCgroupUnavailable, runtimeDir, err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return fmt.Errorf("%w: %s is not a regular directory", ErrInvalidScopeSpec, runtimeDir)
	}
	if dirInfo.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: %s has unsafe permissions %o", ErrInvalidScopeSpec, runtimeDir, dirInfo.Mode().Perm())
	}
	var dirStat unix.Stat_t
	if err := unix.Lstat(runtimeDir, &dirStat); err != nil {
		return fmt.Errorf("stat %s: %w", runtimeDir, err)
	}
	// #nosec G115 -- uid is checked non-negative above.
	if dirStat.Uid != uint32(uid) {
		return fmt.Errorf("%w: %s owned by uid %d, want %d", ErrInvalidScopeSpec, runtimeDir, dirStat.Uid, uid)
	}
	busPath := filepath.Join(runtimeDir, "bus")
	busInfo, err := os.Lstat(busPath)
	if err != nil {
		return fmt.Errorf("%w: user bus socket %s unavailable: %w", ErrCgroupUnavailable, busPath, err)
	}
	if busInfo.Mode()&os.ModeSymlink != 0 || busInfo.Mode()&fs.ModeSocket == 0 {
		return fmt.Errorf("%w: %s is not a socket", ErrInvalidScopeSpec, busPath)
	}
	var busStat unix.Stat_t
	if err := unix.Lstat(busPath, &busStat); err != nil {
		return fmt.Errorf("stat %s: %w", busPath, err)
	}
	// #nosec G115 -- uid is checked non-negative above.
	if busStat.Uid != uint32(uid) {
		return fmt.Errorf("%w: %s owned by uid %d, want %d", ErrInvalidScopeSpec, busPath, busStat.Uid, uid)
	}
	return nil
}

// ScopeLauncher runs transient agent session and job scopes through a
// CommandRunner using the supported systemd-run command lines with an explicit
// trusted user-manager environment.
type ScopeLauncher struct {
	SystemdRunBin string
	ChoomBin      string
	// UID selects which user manager (/run/user/<uid>/bus) to target; nil uses os.Getuid().
	UID *int
	// Env overrides the default UserManagerEnv when non-empty.
	Env    []string
	Runner platform.CommandRunner
}

func (l ScopeLauncher) targetUID() int {
	if l.UID != nil {
		return *l.UID
	}
	return os.Getuid()
}

func (l ScopeLauncher) runner(ctx context.Context) (platform.CommandRunner, bool) {
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		return r, false
	}
	if l.Runner != nil {
		return l.Runner, false
	}
	return platform.OSCommandRunner{}, true
}

func (l ScopeLauncher) launchEnv(isRealOS bool) ([]string, error) {
	if len(l.Env) > 0 {
		return l.Env, nil
	}
	uid := l.targetUID()
	if isRealOS {
		if err := CheckTrustedUserManagerSocket(uid); err != nil {
			return nil, err
		}
	}
	return UserManagerEnv(uid), nil
}

// LaunchSession validates spec, builds the transient session service argv, and
// executes it via Runner with a trusted user-manager environment.
func (l ScopeLauncher) LaunchSession(ctx context.Context, spec SessionScopeSpec) (platform.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return platform.ExecResult{}, fmt.Errorf("launch session %q: %w", spec.UnitName, err)
	}
	argv, err := SessionScopeArgv(l.SystemdRunBin, spec)
	if err != nil {
		return platform.ExecResult{}, err
	}
	r, isRealOS := l.runner(ctx)
	env, err := l.launchEnv(isRealOS)
	if err != nil {
		return platform.ExecResult{}, fmt.Errorf("launch session %q: %w", spec.UnitName, err)
	}
	res, err := r.Run(ctx, platform.ExecSpec{Argv: argv, Env: env})
	if err != nil {
		return res, fmt.Errorf("launch session %q: %w", spec.UnitName, err)
	}
	return res, nil
}

// LaunchSessionForFloor runs a transient session service at an explicit
// OOMScoreAdjust floor (used by unprivileged host probes where root has not yet
// lowered user@<uid>.service's OOMScoreAdjust below zero) via the normal
// CommandRunner and trusted user-manager connection.
func (l ScopeLauncher) LaunchSessionForFloor(ctx context.Context, spec SessionScopeSpec) (platform.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return platform.ExecResult{}, fmt.Errorf("launch session %q: %w", spec.UnitName, err)
	}
	argv, err := SessionServiceArgvForFloor(l.SystemdRunBin, spec)
	if err != nil {
		return platform.ExecResult{}, err
	}
	r, isRealOS := l.runner(ctx)
	env, err := l.launchEnv(isRealOS)
	if err != nil {
		return platform.ExecResult{}, fmt.Errorf("launch session %q: %w", spec.UnitName, err)
	}
	res, err := r.Run(ctx, platform.ExecSpec{Argv: argv, Env: env})
	if err != nil {
		return res, fmt.Errorf("launch session %q: %w", spec.UnitName, err)
	}
	return res, nil
}

// LaunchJob validates spec, builds the job scope argv, and executes it via
// Runner with a trusted user-manager environment.
func (l ScopeLauncher) LaunchJob(ctx context.Context, spec JobScopeSpec) (platform.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return platform.ExecResult{}, fmt.Errorf("launch job scope %q: %w", spec.UnitName, err)
	}
	if spec.ChoomBin == "" && l.ChoomBin != "" {
		spec.ChoomBin = l.ChoomBin
	}
	argv, err := JobScopeArgv(l.SystemdRunBin, spec)
	if err != nil {
		return platform.ExecResult{}, err
	}
	r, isRealOS := l.runner(ctx)
	env, err := l.launchEnv(isRealOS)
	if err != nil {
		return platform.ExecResult{}, fmt.Errorf("launch job scope %q: %w", spec.UnitName, err)
	}
	maxCap := spec.MaxCaptureBytes
	if maxCap <= 0 {
		maxCap = DefaultJobCaptureBytes
	}
	res, err := r.Run(ctx, platform.ExecSpec{
		Argv:            argv,
		Env:             env,
		Stdout:          spec.Stdout,
		Stderr:          spec.Stderr,
		MaxCaptureBytes: maxCap,
		OnStart:         spec.OnStart,
	})
	if err != nil {
		return res, fmt.Errorf("launch job scope %q: %w", spec.UnitName, err)
	}
	return res, nil
}

// ScopeUnitResult captures the systemd user-manager status and ownership
// metadata for a transient job scope. Without --collect, an OOM-killed scope
// stays loaded with ActiveState=failed, Result=oom-kill, and its invocation
// Description and InvocationID even after its cgroup v2 directory is removed
// by the kernel (TSK-045 H3, H8).
type ScopeUnitResult struct {
	LoadState    string
	ActiveState  string
	SubState     string
	Result       string
	InvocationID string
	Description  string
}

// Valid reports whether r carries the required core systemd unit state fields
// (LoadState, ActiveState, SubState, and Result) needed to distinguish an
// authentic absent, active, or failed unit from an empty or incomplete lookup
// response (TSK-045 M16).
func (r ScopeUnitResult) Valid() bool {
	return r.LoadState != "" && r.ActiveState != "" && r.SubState != "" && r.Result != ""
}

// Occupied reports whether the queried transient unit currently exists in an
// active, transitioning, or failed state so a new launch must not reuse the
// unit name or clear its state (TSK-045 H8).
func (r ScopeUnitResult) Occupied() bool {
	switch r.ActiveState {
	case "active", "activating", "reloading", "deactivating", "failed":
		return true
	}
	return r.Result != "" && r.Result != "success"
}

// ReadUserScopeResult queries `systemctl --user show` for scopeName's
// LoadState, ActiveState, SubState, Result, InvocationID, and Description
// under uid's user manager.
func ReadUserScopeResult(ctx context.Context, runner platform.CommandRunner, systemctlBin string, uid int, scopeName string) (ScopeUnitResult, error) {
	if err := ctx.Err(); err != nil {
		return ScopeUnitResult{}, fmt.Errorf("read user scope result %q: %w", scopeName, err)
	}
	if !validTransientUnit.MatchString(scopeName) {
		return ScopeUnitResult{}, fmt.Errorf("%w: invalid scope name", ErrInvalidScopeSpec)
	}
	if systemctlBin == "" {
		systemctlBin = defaultSystemctlBin
	}
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv:            []string{systemctlBin, flagUser, systemctlShow, "--property=LoadState,ActiveState,SubState,Result,InvocationID,Description", doubleDashArg, scopeName},
		Env:             UserManagerEnv(uid),
		MaxCaptureBytes: 8 << 10,
	})
	if err != nil {
		return ScopeUnitResult{}, fmt.Errorf("systemctl --user show %s: %w", scopeName, err)
	}
	if res.ExitCode != 0 {
		return ScopeUnitResult{}, fmt.Errorf("systemctl --user show %s exited %d: %s", scopeName, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	var out ScopeUnitResult
	for _, line := range strings.Split(res.Stdout, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "LoadState":
			out.LoadState = strings.TrimSpace(v)
		case "ActiveState":
			out.ActiveState = strings.TrimSpace(v)
		case "SubState":
			out.SubState = strings.TrimSpace(v)
		case "Result":
			out.Result = strings.TrimSpace(v)
		case "InvocationID":
			out.InvocationID = strings.TrimSpace(v)
		case "Description":
			out.Description = strings.TrimSpace(v)
		}
	}
	if !out.Valid() {
		return ScopeUnitResult{}, fmt.Errorf("%w: systemctl --user show %s returned incomplete unit state (missing required LoadState, ActiveState, SubState, or Result)", ErrResourceHostInvalid, scopeName)
	}
	return out, nil
}

// ResetFailedUserScope clears the failed state of a transient job scope after
// its OOM result has been recorded so failed transient scopes do not accumulate.
// Nonzero exit codes from systemctl are returned as errors (TSK-045 M11).
func ResetFailedUserScope(ctx context.Context, runner platform.CommandRunner, systemctlBin string, uid int, scopeName string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("reset failed user scope %q: %w", scopeName, err)
	}
	if !validTransientUnit.MatchString(scopeName) {
		return fmt.Errorf("%w: invalid scope name", ErrInvalidScopeSpec)
	}
	if systemctlBin == "" {
		systemctlBin = defaultSystemctlBin
	}
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv:            []string{systemctlBin, flagUser, "reset-failed", doubleDashArg, scopeName},
		Env:             UserManagerEnv(uid),
		MaxCaptureBytes: 4 << 10,
	})
	if err != nil {
		return fmt.Errorf("systemctl --user reset-failed %s: %w", scopeName, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("systemctl --user reset-failed %s exited %d: %s", scopeName, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// UserServiceOOMFloorState summarises the configured and live OOMScoreAdjust
// floor on user@<uid>.service (TSK-045 B3).
type UserServiceOOMFloorState struct {
	ConfiguredScore int
	HasConfigured   bool
	MainPID         int
	LiveScore       int
	HasLiveScore    bool
}

// ReadUserServiceOOMFloorOffline resolves the configured OOMScoreAdjust for
// user@<uid>.service purely from on-disk drop-in precedence under root.
func ReadUserServiceOOMFloorOffline(ctx context.Context, root string, uid int) (UserServiceOOMFloorState, error) {
	if err := ctx.Err(); err != nil {
		return UserServiceOOMFloorState{}, fmt.Errorf("read offline user service oom floor: %w", err)
	}
	realPath := func(p string) string {
		if root == "" {
			return p
		}
		return filepath.Join(root, p)
	}
	dropDirs := []string{
		usrUserSvcDropDir,
		libUserSvcDropDir,
		etcUserSvcDropDir,
		fmt.Sprintf("/etc/systemd/system/user@%d.service.d", uid),
	}
	byName := make(map[string]string)
	for _, dir := range dropDirs {
		entries, err := os.ReadDir(realPath(dir))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return UserServiceOOMFloorState{}, fmt.Errorf("read %s: %w", dir, err)
		}
		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".conf") {
				continue
			}
			byName[name] = realPath(filepath.Join(dir, name))
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	var st UserServiceOOMFloorState
	for _, name := range names {
		raw, ok, err := readOptionalCgroupFile(byName[name])
		if err != nil {
			return UserServiceOOMFloorState{}, err
		}
		if !ok {
			continue
		}
		curSection := ""
		for _, rawLine := range strings.Split(string(raw), "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
				continue
			}
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				curSection = strings.TrimSpace(line[1 : len(line)-1])
				continue
			}
			if curSection != OOMDSectionService {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok || strings.TrimSpace(k) != propOOMScoreAdjust {
				continue
			}
			val, perr := strconv.Atoi(strings.TrimSpace(v))
			if perr != nil {
				return UserServiceOOMFloorState{}, fmt.Errorf("%w: invalid OOMScoreAdjust %q in %s", ErrResourceHostInvalid, v, name)
			}
			st.ConfiguredScore = val
			st.HasConfigured = true
		}
	}
	return st, nil
}

// ReadUserServiceOOMFloor queries the live system manager for user@<uid>.service's
// MainPID and OOMScoreAdjust and, when MainPID > 0, reads the live kernel
// /proc/<MainPID>/oom_score_adj so Verify can distinguish an active negative
// floor from a running manager that still needs a fresh session (TSK-045 B3).
func ReadUserServiceOOMFloor(ctx context.Context, runner platform.CommandRunner, systemctlBin, root string, uid int) (UserServiceOOMFloorState, error) {
	if err := ctx.Err(); err != nil {
		return UserServiceOOMFloorState{}, fmt.Errorf("read user service oom floor: %w", err)
	}
	if runner == nil {
		return UserServiceOOMFloorState{}, fmt.Errorf("%w: live OOMScoreAdjust verification requires a command runner", ErrResourceHostInvalid)
	}
	if systemctlBin == "" {
		systemctlBin = defaultSystemctlBin
	}
	unit := fmt.Sprintf("user@%d.service", uid)
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv: []string{systemctlBin, systemctlShow, "--property=MainPID,OOMScoreAdjust", doubleDashArg, unit},
		Env:  systemdEnv(),
	})
	if err != nil {
		return UserServiceOOMFloorState{}, fmt.Errorf("systemctl show %s: %w", unit, err)
	}
	if res.ExitCode != 0 {
		return UserServiceOOMFloorState{}, fmt.Errorf("%w: systemctl show %s exited %d: %s",
			ErrResourceHostInvalid, unit, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	var st UserServiceOOMFloorState
	sawMainPID := false
	for _, line := range strings.Split(res.Stdout, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "MainPID":
			pid, perr := strconv.Atoi(v)
			if perr != nil || pid < 0 {
				return UserServiceOOMFloorState{}, fmt.Errorf("%w: invalid MainPID %q on %s", ErrResourceHostInvalid, v, unit)
			}
			st.MainPID = pid
			sawMainPID = true
		case propOOMScoreAdjust:
			score, perr := strconv.Atoi(v)
			if perr != nil {
				return UserServiceOOMFloorState{}, fmt.Errorf("%w: invalid OOMScoreAdjust %q on %s", ErrResourceHostInvalid, v, unit)
			}
			st.ConfiguredScore = score
			st.HasConfigured = true
		}
	}
	if !sawMainPID || !st.HasConfigured {
		return UserServiceOOMFloorState{}, fmt.Errorf("%w: systemctl show %s omitted MainPID or OOMScoreAdjust", ErrResourceHostInvalid, unit)
	}
	if st.MainPID > 0 {
		procRoot := defaultProcRoot
		if root != "" {
			procRoot = filepath.Join(root, "proc")
		}
		liveScore, rerr := ReadProcessOOMScoreAdjust(procRoot, st.MainPID)
		if rerr != nil {
			return UserServiceOOMFloorState{}, fmt.Errorf("read live %s pid %d oom_score_adj: %w", unit, st.MainPID, rerr)
		}
		st.LiveScore = liveScore
		st.HasLiveScore = true
	}
	return st, nil
}

// ReadProcessOOMScoreAdjust reads /proc/<pid>/oom_score_adj under procRoot
// (default "/proc") without following symlinks.
func ReadProcessOOMScoreAdjust(procRoot string, pid int) (int, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("%w: invalid pid %d", ErrInvalidScopeSpec, pid)
	}
	if procRoot == "" {
		procRoot = defaultProcRoot
	}
	path := filepath.Join(procRoot, strconv.Itoa(pid), "oom_score_adj")
	raw, ok, err := readOptionalCgroupFile(path)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("%w: %s missing", ErrCgroupUnavailable, path)
	}
	val, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, fmt.Errorf("%w: oom_score_adj %q: %w", ErrInvalidCgroupValue, strings.TrimSpace(string(raw)), err)
	}
	return val, nil
}

// VerifyProcessOOMScoreAdjust confirms that pid carries the expected
// /proc/<pid>/oom_score_adj value.
func VerifyProcessOOMScoreAdjust(procRoot string, pid int, want int) error {
	got, err := ReadProcessOOMScoreAdjust(procRoot, pid)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%w: pid %d oom_score_adj=%d, want %d", ErrOOMScoreMismatch, pid, got, want)
	}
	return nil
}

// AgentWorkSliceConfig holds the rendered settings for agent-work.slice.
type AgentWorkSliceConfig struct {
	ConditionUser     string
	MemoryHighBytes   uint64
	MemoryMaxBytes    uint64
	MemorySwapMaxByte uint64
	CPUQuotaPercent   int
	TasksMax          int
}

// RenderAgentWorkSlice renders /etc/systemd/user/agent-work.slice.
// ManagedOOMMemoryPressure is set to auto here because systemd-oomd is enabled
// only on the child agent-work-jobs.slice so session scopes are never wiped
// before job scopes.
func RenderAgentWorkSlice(cfg AgentWorkSliceConfig) []byte {
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (resource-limits).\n")
	b.WriteString("[Unit]\n")
	b.WriteString("Description=Agent workstation workload ceiling\n")
	if cfg.ConditionUser != "" {
		b.WriteString("ConditionUser=" + cfg.ConditionUser + "\n")
	}
	b.WriteString("\n[Slice]\n")
	b.WriteString("MemoryAccounting=yes\n")
	b.WriteString("CPUAccounting=yes\n")
	b.WriteString("TasksAccounting=yes\n")
	b.WriteString("MemoryLow=0\n")
	b.WriteString("MemoryHigh=" + strconv.FormatUint(cfg.MemoryHighBytes, 10) + "\n")
	b.WriteString("MemoryMax=" + strconv.FormatUint(cfg.MemoryMaxBytes, 10) + "\n")
	b.WriteString("MemorySwapMax=" + strconv.FormatUint(cfg.MemorySwapMaxByte, 10) + "\n")
	if cfg.CPUQuotaPercent > 0 {
		b.WriteString("CPUQuota=" + strconv.Itoa(cfg.CPUQuotaPercent) + "%\n")
	}
	if cfg.TasksMax > 0 {
		b.WriteString("TasksMax=" + strconv.Itoa(cfg.TasksMax) + "\n")
	}
	b.WriteString("ManagedOOMMemoryPressure=auto\n")
	b.WriteString("ManagedOOMSwap=auto\n")
	return []byte(b.String())
}

// AgentJobsSliceConfig holds the rendered settings for agent-work-jobs.slice.
type AgentJobsSliceConfig struct {
	ConditionUser       string
	OOMDEnabled         bool
	OOMDPressurePercent int
}

// RenderAgentJobsSlice renders /etc/systemd/user/agent-work-jobs.slice, a child
// of agent-work.slice where heavy job scopes run and where systemd-oomd acts
// first under memory pressure.
func RenderAgentJobsSlice(cfg AgentJobsSliceConfig) []byte {
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (resource-limits).\n")
	b.WriteString("[Unit]\n")
	b.WriteString("Description=Agent workstation heavy job scopes\n")
	if cfg.ConditionUser != "" {
		b.WriteString("ConditionUser=" + cfg.ConditionUser + "\n")
	}
	b.WriteString("\n[Slice]\n")
	b.WriteString("MemoryAccounting=yes\n")
	b.WriteString("MemoryLow=0\n")
	if cfg.OOMDEnabled {
		b.WriteString("ManagedOOMMemoryPressure=kill\n")
		b.WriteString("ManagedOOMMemoryPressureLimit=" + strconv.Itoa(cfg.OOMDPressurePercent) + "%\n")
	}
	b.WriteString("ManagedOOMSwap=auto\n")
	return []byte(b.String())
}

// RenderAgentParentDropIn renders the agent.slice CPUWeight and MemoryLow=0 drop-in.
func RenderAgentParentDropIn(cpuWeight int) []byte {
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (resource-limits).\n")
	b.WriteString("[Slice]\n")
	b.WriteString("MemoryLow=0\n")
	b.WriteString("CPUWeight=" + strconv.Itoa(cpuWeight) + "\n")
	return []byte(b.String())
}

// RenderMemoryLowDropIn renders a user-slice drop-in protecting session.slice
// or app.slice with MemoryLow aligned to the host's page size.
func RenderMemoryLowDropIn(sliceName string, memoryLowBytes uint64) []byte {
	return RenderMemoryLowDropInWithPageSize(sliceName, memoryLowBytes, HostPageSize())
}

// RenderMemoryLowDropInWithPageSize renders a user-slice drop-in protecting
// session.slice or app.slice with MemoryLow aligned down to pageSize.
func RenderMemoryLowDropInWithPageSize(sliceName string, memoryLowBytes, pageSize uint64) []byte {
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (resource-limits): protect " + sliceName + " during memory reclaim.\n")
	b.WriteString("[Slice]\n")
	b.WriteString("MemoryAccounting=yes\n")
	b.WriteString("MemoryLow=" + strconv.FormatUint(AlignDownPageSize(memoryLowBytes, pageSize), 10) + "\n")
	return []byte(b.String())
}

// RenderAncestorMemoryLowDropIn renders a system-manager drop-in propagating
// MemoryLow= along an ancestor unit aligned to the host's page size.
func RenderAncestorMemoryLowDropIn(unitName, section string, memoryLowBytes uint64) ([]byte, error) {
	return RenderAncestorMemoryLowDropInWithPageSize(unitName, section, memoryLowBytes, HostPageSize())
}

// RenderAncestorMemoryLowDropInWithPageSize renders a system-manager drop-in
// propagating MemoryLow= along an ancestor unit (user.slice, user-<UID>.slice
// with [Slice], or user@<UID>.service with [Service]) aligned to pageSize.
func RenderAncestorMemoryLowDropInWithPageSize(unitName, section string, memoryLowBytes, pageSize uint64) ([]byte, error) {
	if section != OOMDSectionSlice && section != OOMDSectionService {
		return nil, fmt.Errorf("%w: unsupported ancestor MemoryLow section %q", ErrInvalidScopeSpec, section)
	}
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (resource-limits): propagate MemoryLow ancestor protection to " + unitName + ".\n")
	b.WriteString("[" + section + "]\n")
	b.WriteString("MemoryAccounting=yes\n")
	b.WriteString("MemoryLow=" + strconv.FormatUint(AlignDownPageSize(memoryLowBytes, pageSize), 10) + "\n")
	return []byte(b.String()), nil
}

// RenderUserServiceOOMFloorDropIn renders a root-owned drop-in on
// user@<uid>.service establishing the negative non-immune OOMScoreAdjust floor
// so the user manager can spawn agent CLI sessions with OOMScoreAdjust=<adj>
// unprivileged (and child jobs can raise their score back to 0).
func RenderUserServiceOOMFloorDropIn(oomScoreAdjust int) ([]byte, error) {
	if err := ValidateSessionOOMScoreAdjust(oomScoreAdjust); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (resource-limits): establish OOMScoreAdjust floor for agent CLI sessions.\n")
	b.WriteString("[Service]\n")
	b.WriteString("OOMScoreAdjust=" + strconv.Itoa(oomScoreAdjust) + "\n")
	return []byte(b.String()), nil
}

// RenderUserSliceCeilingDropIn renders the root-owned hard ceiling drop-in on
// user-<uid>.slice for separate-account (agent-host) topology (TSK-030).
func RenderUserSliceCeilingDropIn(cfg AgentWorkSliceConfig) []byte {
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (resource-limits): hard ceiling on user-<uid>.slice in separate topology.\n")
	b.WriteString("[Slice]\n")
	b.WriteString("MemoryAccounting=yes\n")
	b.WriteString("CPUAccounting=yes\n")
	b.WriteString("TasksAccounting=yes\n")
	b.WriteString("MemoryHigh=" + strconv.FormatUint(cfg.MemoryHighBytes, 10) + "\n")
	b.WriteString("MemoryMax=" + strconv.FormatUint(cfg.MemoryMaxBytes, 10) + "\n")
	b.WriteString("MemorySwapMax=" + strconv.FormatUint(cfg.MemorySwapMaxByte, 10) + "\n")
	if cfg.CPUQuotaPercent > 0 {
		b.WriteString("CPUQuota=" + strconv.Itoa(cfg.CPUQuotaPercent) + "%\n")
	}
	if cfg.TasksMax > 0 {
		b.WriteString("TasksMax=" + strconv.Itoa(cfg.TasksMax) + "\n")
	}
	return []byte(b.String())
}

// RenderOOMDVendorOverride renders an /etc/systemd/system drop-in that disables
// broad vendor oomd rules so systemd-oomd acts only on agent-work-jobs.slice.
// section must be OOMDSectionService for user@.service.d or OOMDSectionSlice
// for -.slice.d.
func RenderOOMDVendorOverride(section string) ([]byte, error) {
	if section != OOMDSectionService && section != OOMDSectionSlice {
		return nil, fmt.Errorf("%w: unsupported vendor oomd override section %q", ErrInvalidScopeSpec, section)
	}
	return []byte("# Managed by agent-workstation-kit (resource-limits): narrow systemd-oomd to agent-work-jobs.slice.\n[" + section + "]\nManagedOOMMemoryPressure=auto\nManagedOOMSwap=auto\n"), nil
}

// ResourcePolicyConfig holds the runtime policy persisted by resource-limits
// for the job runner and optional pressure-based freezer controller.
type ResourcePolicyConfig struct {
	DesktopMemoryLow         bool
	PressureFreezeLargestJob bool
	JobMemoryHighBytes       uint64
	JobMemoryMaxBytes        uint64
	AgentOOMScoreAdjust      int
	OOMDPressurePercent      int
}

// RenderResourcePolicyConfig renders /etc/agent-workstation-kit/resource-limits.conf
// aligned to the host's page size.
func RenderResourcePolicyConfig(cfg ResourcePolicyConfig) []byte {
	return RenderResourcePolicyConfigWithPageSize(cfg, HostPageSize())
}

// RenderResourcePolicyConfigWithPageSize renders
// /etc/agent-workstation-kit/resource-limits.conf aligned to pageSize.
func RenderResourcePolicyConfigWithPageSize(cfg ResourcePolicyConfig, pageSize uint64) []byte {
	var b strings.Builder
	b.WriteString("# Managed by agent-workstation-kit (resource-limits).\n")
	b.WriteString("desktop_memory_low=" + strconv.FormatBool(cfg.DesktopMemoryLow) + "\n")
	b.WriteString("pressure_freeze_largest_job=" + strconv.FormatBool(cfg.PressureFreezeLargestJob) + "\n")
	b.WriteString("job_memory_high_bytes=" + strconv.FormatUint(AlignDownPageSize(cfg.JobMemoryHighBytes, pageSize), 10) + "\n")
	b.WriteString("job_memory_max_bytes=" + strconv.FormatUint(AlignDownPageSize(cfg.JobMemoryMaxBytes, pageSize), 10) + "\n")
	b.WriteString("agent_oom_score_adjust=" + strconv.Itoa(cfg.AgentOOMScoreAdjust) + "\n")
	b.WriteString("oomd_pressure_percent=" + strconv.Itoa(cfg.OOMDPressurePercent) + "\n")
	return []byte(b.String())
}

// ParseResourcePolicyConfig parses a rendered resource-limits.conf payload.
func ParseResourcePolicyConfig(data []byte) (ResourcePolicyConfig, error) {
	cfg := ResourcePolicyConfig{
		DesktopMemoryLow:    true,
		AgentOOMScoreAdjust: DefaultAgentOOMScoreAdjust,
		OOMDPressurePercent: 60,
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return ResourcePolicyConfig{}, fmt.Errorf("%w: malformed policy line %q", ErrInvalidScopeSpec, line)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "desktop_memory_low":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return ResourcePolicyConfig{}, fmt.Errorf("%w: desktop_memory_low=%q: %w", ErrInvalidScopeSpec, v, err)
			}
			cfg.DesktopMemoryLow = b
		case "pressure_freeze_largest_job":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return ResourcePolicyConfig{}, fmt.Errorf("%w: pressure_freeze_largest_job=%q: %w", ErrInvalidScopeSpec, v, err)
			}
			cfg.PressureFreezeLargestJob = b
		case "job_memory_high_bytes":
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return ResourcePolicyConfig{}, fmt.Errorf("%w: job_memory_high_bytes=%q: %w", ErrInvalidScopeSpec, v, err)
			}
			cfg.JobMemoryHighBytes = n
		case "job_memory_max_bytes":
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return ResourcePolicyConfig{}, fmt.Errorf("%w: job_memory_max_bytes=%q: %w", ErrInvalidScopeSpec, v, err)
			}
			cfg.JobMemoryMaxBytes = n
		case "agent_oom_score_adjust":
			n, err := strconv.Atoi(v)
			if err != nil {
				return ResourcePolicyConfig{}, fmt.Errorf("%w: agent_oom_score_adjust=%q: %w", ErrInvalidScopeSpec, v, err)
			}
			cfg.AgentOOMScoreAdjust = n
		case "oomd_pressure_percent":
			n, err := strconv.Atoi(v)
			if err != nil {
				return ResourcePolicyConfig{}, fmt.Errorf("%w: oomd_pressure_percent=%q: %w", ErrInvalidScopeSpec, v, err)
			}
			cfg.OOMDPressurePercent = n
		}
	}
	if err := sc.Err(); err != nil {
		return ResourcePolicyConfig{}, fmt.Errorf("scan resource policy: %w", err)
	}
	return cfg, nil
}

// ReadResourcePolicyConfig reads and parses path without following symlinks.
func ReadResourcePolicyConfig(path string) (ResourcePolicyConfig, error) {
	raw, ok, err := readOptionalCgroupFile(path)
	if err != nil {
		return ResourcePolicyConfig{}, err
	}
	if !ok {
		return ResourcePolicyConfig{}, fmt.Errorf("%w: resource policy %q missing", ErrCgroupUnavailable, path)
	}
	return ParseResourcePolicyConfig(raw)
}
