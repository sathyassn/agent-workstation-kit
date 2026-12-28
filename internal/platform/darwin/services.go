package darwin

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	plutilTool        = "/usr/bin/plutil"
	binaryPlistPrefix = "bplist"
	plistKeyDisabled  = "Disabled"
	plistKeyProgram   = "Program"
	plistKeyProgArgs  = "ProgramArguments"
	// disabledHeading is in every answer of print-disabled, also without a job.
	disabledHeading = "disabled services"

	daemonWait = 20 * time.Second
	daemonPoll = 100 * time.Millisecond
)

// ErrDaemonOff reports a job that launchd refuses to load because it is off.
var ErrDaemonOff = errors.New("the service is off, so launchd does not start it")

var daemonPlist = regexp.MustCompile(`^/[A-Za-z0-9._/+-]+\.plist$`)

// Daemon is a job of the system.
type Daemon struct {
	Label string
	// Plist is the canonical path of its definition.
	Plist string
}

// restartScript restarts a job only when it is loaded.
const restartScript = `"$1" print "$2" >/dev/null 2>&1; case $? in 0) exec "$1" kickstart -k "$2";; 113) exit 0;; esac; exit 1`

// RestartDaemon is the command that restarts the job label if it is loaded, so
// that its program reads its own files again. It does nothing for one that is
// not loaded. launchd does not read a changed definition with it: use Reload of
// the services for that. sshd needs neither, because each connection starts a
// new one.
func RestartDaemon(label string) []string {
	return []string{shellBin, "-c", restartScript, "sh", launchctlBin, domainSystem + "/" + label}
}

// NewServices returns the launchd jobs of a part. The provider is
// contract.ProviderLaunchd. The zero host is this machine.
//
// launchd keeps for each job whether somebody turned it on or off, and offers no
// way to forget it. So an undo turns a job off or on again, and that entry
// stays.
func NewServices(host platform.HostReader, daemons ...Daemon) (*platform.Services, error) {
	m := systemJobs{host: host, plists: map[string]string{}}
	names := make([]string, 0, len(daemons))
	for _, d := range daemons {
		if !daemonPlist.MatchString(d.Plist) || filepath.Clean(d.Plist) != d.Plist {
			return nil, fmt.Errorf("launchd: %w: definition %q", platform.ErrServiceName, d.Plist)
		}
		m.plists[d.Label] = d.Plist
		names = append(names, d.Label)
	}
	s, err := platform.NewServices(contract.ProviderLaunchd, m, names...)
	if err != nil {
		return nil, fmt.Errorf("launchd: %w", err)
	}
	return s, nil
}

// systemJobs are the jobs in the system domain of launchd.
type systemJobs struct {
	host   platform.HostReader
	plists map[string]string
}

var _ platform.ServiceManager = systemJobs{}

func (m systemJobs) launchctl(ctx context.Context, args ...string) (platform.ExecResult, error) {
	res, err := m.host.Within(ctx).RunTool(ctx, append([]string{launchctlBin}, args...)...)
	if err != nil {
		return res, fmt.Errorf("launchctl %s: %w", strings.Join(args, " "), err)
	}
	return res, nil
}

func refused(res platform.ExecResult, args ...string) error {
	detail, _, _ := strings.Cut(strings.TrimSpace(res.Stderr), "\n")
	return fmt.Errorf("%w: launchctl %s ended with %d: %s", platform.ErrProviderCommandFailed, strings.Join(args, " "), res.ExitCode, detail)
}

// loaded says whether launchd has the job, and its process if there is one.
func (m systemJobs) loaded(ctx context.Context, label string) (bool, int, error) {
	args := []string{"print", domainSystem + "/" + label}
	res, err := m.launchctl(ctx, args...)
	switch {
	case err != nil:
		return false, 0, err
	case res.ExitCode == launchctlNotFound:
		return false, 0, nil
	case res.ExitCode != 0:
		return false, 0, refused(res, args...)
	}
	pid := 0
	if match := printPID.FindStringSubmatch(res.Stdout); match != nil {
		if pid, err = strconv.Atoi(match[1]); err != nil {
			return false, 0, fmt.Errorf("process of %s: %w", label, err)
		}
	}
	return true, pid, nil
}

func (m systemJobs) Look(ctx context.Context, label string) (platform.ServiceState, error) {
	state := platform.ServiceState{Boot: platform.ServiceOff, Running: platform.ServiceStopped}
	loaded, pid, err := m.loaded(ctx, label)
	if err != nil {
		return platform.ServiceState{}, err
	}
	if loaded {
		state.Running, state.PID = platform.ServiceRunning, pid
	}
	installed, on, err := m.definition(ctx, m.plists[label])
	if err != nil {
		return platform.ServiceState{}, err
	}
	state.Installed = installed
	out, err := m.host.Within(ctx).Tool(ctx, launchctlBin, "print-disabled", domainSystem)
	if err != nil {
		return platform.ServiceState{}, fmt.Errorf("read which jobs are off: %w", err)
	}
	if !strings.Contains(out, disabledHeading) {
		return platform.ServiceState{}, fmt.Errorf("%w: launchctl does not say which jobs are off", platform.ErrProviderCommandFailed)
	}
	// What somebody set counts before what the definition says.
	for _, match := range launchOverride.FindAllStringSubmatch(out, -1) {
		if match[1] == label {
			on = match[2] == wordEnabled || match[2] == plistTagFalse
		}
	}
	if on {
		state.Boot = platform.ServiceOn
	}
	return state, nil
}

// definition says whether the file of the job exists and whether the job is on
// when nobody turned it on or off.
func (m systemJobs) definition(ctx context.Context, path string) (installed, on bool, err error) {
	host := m.host.Within(ctx)
	text, err := host.TextOfSystem(path)
	if err != nil {
		return false, false, fmt.Errorf("read the definition: %w", err)
	}
	if text == "" {
		return false, false, nil
	}
	dict, err := parseDefinition(ctx, host, path, text)
	if err != nil {
		return false, false, err
	}
	off, _ := dict[plistKeyDisabled].(bool)
	return true, !off, nil
}

func parseDefinition(ctx context.Context, host platform.HostReader, path, text string) (map[string]any, error) {
	if strings.HasPrefix(text, binaryPlistPrefix) {
		var err error
		if text, err = host.Tool(ctx, plutilTool, "-convert", "xml1", "-o", "-", host.Path(path)); err != nil {
			return nil, fmt.Errorf("read the definition: %w", err)
		}
	}
	dict, err := parsePlistXML([]byte(text))
	if err != nil {
		return nil, fmt.Errorf("read the definition %s: %w", path, err)
	}
	return dict, nil
}

// daemonExecutable returns the absolute executable path that launchd starts for
// dict, preferring Program over ProgramArguments[0] as launchd.plist(5) does.
func daemonExecutable(dict map[string]any, plist string) (string, error) {
	if raw, ok := dict[plistKeyProgram]; ok {
		prog, ok := raw.(string)
		if !ok || !filepath.IsAbs(prog) {
			return "", fmt.Errorf("%w: definition %s has an invalid %s", platform.ErrUntrustedBinary, plist, plistKeyProgram)
		}
		return prog, nil
	}
	if raw, ok := dict[plistKeyProgArgs]; ok {
		args, ok := raw.([]any)
		if ok && len(args) > 0 {
			if prog, ok := args[0].(string); ok && filepath.IsAbs(prog) {
				return prog, nil
			}
		}
		return "", fmt.Errorf("%w: definition %s has an invalid %s", platform.ErrUntrustedBinary, plist, plistKeyProgArgs)
	}
	return "", fmt.Errorf("%w: definition %s names no executable", platform.ErrUntrustedBinary, plist)
}

// CheckDaemon validates the plist file and the executable it names before
// launchd enables or starts the job, checking root ownership and write
// permissions along the full symlink path of both.
func CheckDaemon(ctx context.Context, host platform.HostReader, plist string) error {
	realPlist, err := host.CheckTrustedFile(plist)
	if err != nil {
		return fmt.Errorf("validate daemon definition %s: %w", plist, err)
	}
	text, err := host.Text(realPlist)
	if err != nil {
		return fmt.Errorf("read the definition: %w", err)
	}
	if text == "" {
		return fmt.Errorf("%w: definition %s is empty", platform.ErrUntrustedBinary, plist)
	}
	dict, err := parseDefinition(ctx, host, realPlist, text)
	if err != nil {
		return err
	}
	exe, err := daemonExecutable(dict, plist)
	if err != nil {
		return err
	}
	if host.CheckTool != nil {
		if err := host.CheckTool(exe); err != nil {
			return fmt.Errorf("validate daemon executable %s: %w", exe, err)
		}
		return nil
	}
	if err := host.CheckTrustedBinary(exe); err != nil {
		return fmt.Errorf("validate daemon executable %s: %w", exe, err)
	}
	return nil
}

func (m systemJobs) SetBoot(ctx context.Context, label string, now platform.ServiceState, want string) error {
	verb := "disable"
	if want == platform.ServiceOn {
		if !now.Installed {
			return fmt.Errorf("%w: %s", platform.ErrServiceMissing, label)
		}
		if err := CheckDaemon(ctx, m.host.Within(ctx), m.plists[label]); err != nil {
			return err
		}
		verb = "enable"
	}
	args := []string{verb, domainSystem + "/" + label}
	res, err := m.launchctl(ctx, args...)
	if err == nil && res.ExitCode != 0 {
		err = refused(res, args...)
	}
	return err
}

func (m systemJobs) SetRunning(ctx context.Context, label string, now platform.ServiceState, running bool) error {
	args := []string{"bootout", domainSystem + "/" + label}
	if running {
		switch {
		case !now.Installed:
			return fmt.Errorf("%w: %s", platform.ErrServiceMissing, label)
		case now.Boot != platform.ServiceOn:
			return fmt.Errorf("%w: %s", ErrDaemonOff, label)
		}
		if err := CheckDaemon(ctx, m.host.Within(ctx), m.plists[label]); err != nil {
			return err
		}
		args = []string{launchctlBootstrap, domainSystem, m.plists[label]}
	}
	res, err := m.launchctl(ctx, args...)
	if err != nil {
		return err
	}
	// The status is not the last word: bootout can report that it is still at
	// work, and bootstrap fails when somebody else has just loaded the job.
	limit := daemonWait
	if running && res.ExitCode != 0 {
		limit = 0
	}
	done, err := m.wait(ctx, label, running, limit)
	if err != nil {
		return err
	}
	if !done {
		return refused(res, args...)
	}
	return nil
}

// wait looks until the job is loaded, or is gone, at least once.
func (m systemJobs) wait(ctx context.Context, label string, want bool, limit time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, limit+daemonPoll+hostCallLimit)
	defer cancel()
	for end := time.Now().Add(limit); ; {
		loaded, _, err := m.loaded(ctx, label)
		if err != nil || loaded == want {
			return err == nil, err
		}
		if !time.Now().Before(end) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("wait for %s: %w", label, ctx.Err())
		case <-time.After(daemonPoll):
		}
	}
}

// hostCallLimit is the time for the last look of a wait.
const hostCallLimit = 10 * time.Second

// Reload unloads and loads a loaded job, so that launchd reads its definition
// again.
func (m systemJobs) Reload(ctx context.Context, label string) error {
	now, err := m.Look(ctx, label)
	if err != nil || now.Running != platform.ServiceRunning {
		return err
	}
	// Refuse before the job is gone.
	switch {
	case !now.Installed:
		return fmt.Errorf("%w: %s", platform.ErrServiceMissing, label)
	case now.Boot != platform.ServiceOn:
		return fmt.Errorf("%w: %s", ErrDaemonOff, label)
	}
	if err := CheckDaemon(ctx, m.host.Within(ctx), m.plists[label]); err != nil {
		return err
	}
	if err := m.SetRunning(ctx, label, now, false); err != nil {
		return err
	}
	return m.SetRunning(ctx, label, now, true)
}

func (m systemJobs) Command(label, value string) string {
	job := domainSystem + "/" + label
	args := map[string]string{
		platform.ServiceOn:      "enable " + job,
		platform.ServiceOff:     "disable " + job,
		platform.ServiceRunning: launchctlBootstrap + " " + domainSystem + " " + m.plists[label],
		platform.ServiceStopped: "bootout " + job,
	}[value]
	if args == "" {
		return ""
	}
	return "sudo " + launchctlBin + " " + args
}
