package browsertunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	systemdRunTool = "/usr/bin/systemd-run"
	systemctlTool  = "/usr/bin/systemctl"
	unitSuffix     = ".service"
	// unitUnknown is what systemctl returns for a unit that is not loaded.
	unitUnknown = 5
	stopSeconds = 5
	toolTime    = 20 * time.Second
)

// ErrServiceManager reports an answer of systemd or launchd that the kit does not
// take for a success.
var ErrServiceManager = errors.New("browser-tunnel: the service manager did not do it")

// Systemd starts each tunnel as a transient unit of the account. systemd ends every
// process of the unit at the time limit, and also when its main process is killed.
type Systemd struct {
	Runner platform.CommandRunner
	// Command is wskit with the arguments that run a job. The record comes last.
	Command []string
	// Env must hold XDG_RUNTIME_DIR, through which systemctl finds the account.
	Env []string
}

var _ Supervisor = Systemd{}

// JobName is the name of the unit without its ending.
func (Systemd) JobName(port int) string { return systemdJobName(port) }

func (s Systemd) tool(ctx context.Context, argv ...string) (platform.ExecResult, error) {
	runner := s.Runner
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	ctx, cancel := context.WithTimeout(ctx, toolTime)
	defer cancel()
	res, err := runner.Run(ctx, platform.ExecSpec{Argv: argv, Env: s.Env})
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return res, fmt.Errorf("%s: %w", filepath.Base(argv[0]), err)
	}
	return res, nil
}

func refused(tool string, res platform.ExecResult) error {
	return fmt.Errorf("%w: %s ended with %d: %s", ErrServiceManager, tool, res.ExitCode, strings.TrimSpace(res.Stderr))
}

// Start implements Supervisor.
func (s Systemd) Start(ctx context.Context, spec SupervisorSpec) error {
	argv := []string{
		systemdRunTool, "--user", "--quiet", "--collect", "--unit=" + spec.JobName, "--description=Browser tunnel of wskit",
		"--property=RuntimeMaxSec=" + strconv.Itoa(int(spec.Timeout/time.Second)),
		"--property=KillMode=control-group", "--property=TimeoutStopSec=" + strconv.Itoa(stopSeconds), "--property=Restart=no", "--",
	}
	res, err := s.tool(ctx, append(append(argv, s.Command...), spec.RecordFile)...)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return refused("systemd-run", res)
	}
	return nil
}

// Stop implements Supervisor. systemctl waits until every process has ended.
func (s Systemd) Stop(ctx context.Context, jobName string) error {
	res, err := s.tool(ctx, systemctlTool, "--user", "stop", jobName+unitSuffix)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 && res.ExitCode != unitUnknown {
		return refused("systemctl stop", res)
	}
	alive, err := s.Alive(ctx, jobName)
	if err != nil {
		return err
	}
	if alive {
		return fmt.Errorf("%w: %s still runs", ErrServiceManager, jobName)
	}
	return nil
}

// Alive implements Supervisor. A word that the kit does not know is an error.
func (s Systemd) Alive(ctx context.Context, jobName string) (bool, error) {
	res, err := s.tool(ctx, systemctlTool, "--user", "show", "--property=ActiveState", "--value", jobName+unitSuffix)
	if err != nil {
		return false, err
	}
	if res.ExitCode != 0 {
		return false, refused("systemctl show", res)
	}
	switch state := strings.TrimSpace(res.Stdout); state {
	case "inactive", "failed":
		return false, nil
	case "active", "activating", "deactivating", "reloading", "refreshing", "maintenance":
		return true, nil
	default:
		return false, fmt.Errorf("%w: systemctl names the state %q", ErrServiceManager, state)
	}
}

// Launchd starts each tunnel as a job in the desktop session of the account. The job
// is not in ~/Library/LaunchAgents, so it does not come back after a sign-in. launchd
// ends the process group of a job whose main process is gone.
type Launchd struct {
	Runner platform.CommandRunner
	UID    int
	// Command is wskit with the arguments that run a job. The record comes last.
	Command []string
	// Dir is the private folder for the definitions of the jobs.
	Dir string
	// StopWait and Poll are for tests.
	StopWait, Poll time.Duration
}

var _ Supervisor = Launchd{}

// JobName is the label of the job.
func (Launchd) JobName(port int) string { return launchdJobName(port) }

func (l Launchd) agent(jobName string) *darwin.UserAgent {
	return &darwin.UserAgent{
		Runner: l.Runner, UID: l.UID, Label: jobName, Definition: filepath.Join(l.Dir, jobName+".plist"), CopyDir: l.Dir,
		UnloadWait: l.StopWait, Poll: l.Poll,
	}
}

// Start implements Supervisor.
func (l Launchd) Start(ctx context.Context, spec SupervisorSpec) error {
	agent := l.agent(spec.JobName)
	arguments := append(append([]string{}, l.Command...), spec.RecordFile)
	data, err := renderJob(spec.JobName, arguments)
	if err != nil {
		return err
	}
	if err := os.WriteFile(agent.Definition, data, secretFilePerm); err != nil {
		return fmt.Errorf("write the definition of the job: %w", err)
	}
	if err := agent.Write(ctx, darwin.UserAgentKey(spec.JobName), darwin.UserAgentLoaded(arguments)); err != nil {
		return fmt.Errorf("start %s: %w", spec.JobName, err)
	}
	return nil
}

// Stop implements Supervisor. It returns only when launchd does not know the job any
// more.
func (l Launchd) Stop(ctx context.Context, jobName string) error {
	agent := l.agent(jobName)
	if err := agent.Write(ctx, darwin.UserAgentKey(jobName), darwin.UserAgentAbsent()); err != nil {
		return fmt.Errorf("stop %s: %w", jobName, err)
	}
	if err := os.Remove(agent.Definition); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the definition of the job: %w", err)
	}
	return nil
}

// Alive implements Supervisor. A job whose program has ended stays loaded, and it
// counts, because it must go before the next one.
func (l Launchd) Alive(ctx context.Context, jobName string) (bool, error) {
	state, err := l.agent(jobName).Read(ctx, darwin.UserAgentKey(jobName))
	if err != nil {
		return false, fmt.Errorf("look at %s: %w", jobName, err)
	}
	return state != darwin.UserAgentAbsent(), nil
}

func renderJob(label string, arguments []string) ([]byte, error) {
	var b bytes.Buffer
	name, err := darwin.PlistLine(label)
	if err != nil {
		return nil, fmt.Errorf("write the definition of the job: %w", err)
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n" +
		`<plist version="1.0">` + "\n<dict>\n<key>Label</key><string>" + name + "</string>\n<key>ProgramArguments</key>\n<array>\n")
	for _, argument := range arguments {
		text, err := darwin.PlistLine(argument) // each one is a program, a path or a word
		if err != nil {
			return nil, fmt.Errorf("write the definition of the job: %w", err)
		}
		b.WriteString("<string>" + text + "</string>\n")
	}
	b.WriteString("</array>\n<key>RunAtLoad</key><true/>\n<key>KeepAlive</key><false/>\n<key>AbandonProcessGroup</key><false/>\n" +
		"<key>ExitTimeOut</key><integer>" + strconv.Itoa(stopSeconds) + "</integer>\n</dict>\n</plist>\n")
	return b.Bytes(), nil
}
