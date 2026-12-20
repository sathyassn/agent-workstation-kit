package darwin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// TaskpolicyBin is the absolute macOS taskpolicy path.
const TaskpolicyBin = "/usr/sbin/taskpolicy"

// QoSClass names a macOS taskpolicy quality-of-service class.
type QoSClass string

// Supported macOS agent QoS classes.
const (
	QoSUtility    QoSClass = "utility"
	QoSBackground QoSClass = "background"
	QoSDefault    QoSClass = "default"
)

// Valid reports whether q is a supported QoSClass.
func (q QoSClass) Valid() bool {
	return q == QoSUtility || q == QoSBackground || q == QoSDefault
}

// Sentinel errors returned by macOS ceiling helpers.
var (
	ErrInvalidQoS          = errors.New("invalid macOS QoS class")
	ErrRestartNotTriggered = errors.New("agent restart requires an explicit person trigger")
	ErrAgentNotAllowlisted = errors.New("launchd agent is not in the restart-safe allowlist")
	ErrSystemDaemonRefused = errors.New("system launchd daemons are never restarted by this action")
	ErrLaunchctlFailed     = errors.New("launchctl command failed")
)

var validAgentLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func isRefusedSystemLaunchdTarget(label string) bool {
	if strings.HasPrefix(label, domainSystem+"/") || strings.Contains(label, "/") {
		return true
	}
	switch label {
	case "com.apple.mDNSResponder", "com.openssh.sshd", "com.apple.WindowServer",
		"com.apple.configd", "com.apple.syslogd", "com.apple.opendirectoryd",
		"com.apple.securityd", "com.apple.fseventsd", "com.apple.mds":
		return true
	default:
		return false
	}
}

// QoSJobRunner starts agent jobs under the configured macOS QoS class.
// By default (Disabled == false) it applies QoS (defaulting to utility).
type QoSJobRunner struct {
	Runner        platform.CommandRunner
	TaskpolicyBin string
	QoS           QoSClass
	Disabled      bool
}

func (r *QoSJobRunner) bin() string {
	if r.TaskpolicyBin != "" {
		return r.TaskpolicyBin
	}
	return TaskpolicyBin
}

func (r *QoSJobRunner) qos() QoSClass {
	if r.QoS == "" {
		return QoSUtility
	}
	return r.QoS
}

func (r *QoSJobRunner) runner() platform.CommandRunner {
	if r.Runner != nil {
		return r.Runner
	}
	return platform.OSCommandRunner{}
}

// BuildArgv constructs the argv for running command under the configured QoS class.
// Apple's taskpolicy -c accepts utility/background/maintenance clamps and rejects
// "default"; QoSDefault therefore executes command directly with default scheduling.
func (r *QoSJobRunner) BuildArgv(command []string) ([]string, error) {
	if len(command) == 0 {
		return nil, platform.ErrCommandEmpty
	}
	if strings.HasPrefix(command[0], "-") {
		return nil, fmt.Errorf("%w: command %q must not start with '-'", platform.ErrUntrustedBinary, command[0])
	}
	if r.Disabled {
		return append([]string(nil), command...), nil
	}
	q := r.qos()
	if !q.Valid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidQoS, q)
	}
	if q == QoSDefault {
		return append([]string(nil), command...), nil
	}
	argv := []string{r.bin(), "-c", string(q), "--"}
	argv = append(argv, command...)
	return argv, nil
}

// JobIO controls optional process stream attachment for macOS QoS job execution.
type JobIO struct {
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
	DirectIO bool
}

// Run executes command through r.Runner under the configured QoS class.
func (r *QoSJobRunner) Run(ctx context.Context, command, env []string, dir string) (platform.ExecResult, error) {
	return r.RunWithIO(ctx, command, env, dir, JobIO{})
}

// RunWithIO executes command through r.Runner with explicit stream attachment.
func (r *QoSJobRunner) RunWithIO(ctx context.Context, command, env []string, dir string, streams JobIO) (platform.ExecResult, error) {
	argv, err := r.BuildArgv(command)
	if err != nil {
		return platform.ExecResult{}, err
	}
	res, err := r.runner().Run(ctx, platform.ExecSpec{
		Argv:     argv,
		Env:      env,
		Dir:      dir,
		Stdin:    streams.Stdin,
		Stdout:   streams.Stdout,
		Stderr:   streams.Stderr,
		DirectIO: streams.DirectIO,
	})
	if err != nil {
		return res, fmt.Errorf("run macOS QoS job: %w", err)
	}
	return res, nil
}

// UserLaunchd controls allowlisted user launchd agents in the gui/<uid> domain.
type UserLaunchd struct {
	Runner       platform.CommandRunner
	LaunchctlBin string
	UID          int
}

func (u *UserLaunchd) bin() string {
	if u.LaunchctlBin != "" {
		return u.LaunchctlBin
	}
	return launchctlBin
}

func (u *UserLaunchd) runner() platform.CommandRunner {
	if u.Runner != nil {
		return u.Runner
	}
	return platform.OSCommandRunner{}
}

// RestartAllowlistedAgent kickstarts a restart-safe user agent only when triggered by a person.
func (u *UserLaunchd) RestartAllowlistedAgent(ctx context.Context, label string, allowlist []string, triggeredByPerson bool) error {
	if !triggeredByPerson {
		return fmt.Errorf("%w: %s", ErrRestartNotTriggered, label)
	}
	if isRefusedSystemLaunchdTarget(label) {
		return fmt.Errorf("%w: %s", ErrSystemDaemonRefused, label)
	}
	if !validAgentLabel.MatchString(label) || strings.Contains(label, "..") {
		return fmt.Errorf("%w: %q", ErrAgentNotAllowlisted, label)
	}
	if !slices.Contains(allowlist, label) {
		return fmt.Errorf("%w: %s", ErrAgentNotAllowlisted, label)
	}
	target := domainGUIPref + strconv.Itoa(u.UID) + "/" + label
	argv := []string{u.bin(), "kickstart", "-k", target}
	res, err := u.runner().Run(ctx, platform.ExecSpec{
		Argv: argv,
		Env:  launchctlEnv(),
	})
	if err != nil {
		return fmt.Errorf("launchctl kickstart -k %s: %w", target, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: launchctl kickstart -k %s exited %d", ErrLaunchctlFailed, target, res.ExitCode)
	}
	return nil
}
