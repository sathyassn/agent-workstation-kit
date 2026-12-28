package platformtest

import (
	"context"
	"html"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Exit codes and paths the fake launchctl uses, as macOS does.
const (
	launchctlPath     = "/bin/launchctl"
	launchctlNotFound = 113
	launchctlNoDomain = 125
	launchctlIOError  = 5
	launchctlPrint    = "print"

	launchctlPrintDisabled = "print-disabled"
	launchctlBootstrap     = "bootstrap"
	launchctlBootout       = "bootout"
)

// LaunchdReads returns the texts below key in a file for launchd, such as
// ProgramArguments or EnvironmentVariables, as launchd of macOS 26.5.2 took them (the
// log of 25 December 2026): a text ended where a line break was written as &#xA;. A quote
// or a tab that was written as a number arrived whole, and so did a line break as it is.
func LaunchdReads(file []byte, key string) []string {
	_, list, found := strings.Cut(string(file), "<key>"+key+"</key>")
	if !found {
		return nil
	}
	list = strings.TrimLeft(list, "\n\t ")
	end := "</array>"
	if strings.HasPrefix(list, "<dict>") {
		end = "</dict>"
	}
	list, _, _ = strings.Cut(list, end)
	var texts []string
	for {
		_, rest, more := strings.Cut(list, "<string>")
		if !more {
			return texts
		}
		text, after, _ := strings.Cut(rest, "</string>")
		text, _, _ = strings.Cut(text, "&#xA;")
		texts, list = append(texts, html.UnescapeString(text)), after
	}
}

// UserLaunchctl is an in-memory launchctl for one label in one account's desktop
// session. It implements platform.CommandRunner and starts no process.
type UserLaunchctl struct {
	mu        sync.Mutex
	target    string
	domain    string
	label     string
	signedOut bool
	disabled  bool
	loaded    bool
	pid       int
	nextPID   int
	arguments []string
	path      string
	failNext  int
	onStart   func(arguments []string, pid int)
	other     func(argv []string) (platform.ExecResult, bool)
	calls     [][]string
}

// NewUserLaunchctl returns a launchctl with a signed-in account and no job.
func NewUserLaunchctl(uid int, label string) *UserLaunchctl {
	domain := "gui/" + strconv.Itoa(uid)
	return &UserLaunchctl{target: domain + "/" + label, domain: domain, label: label, nextPID: 4000}
}

// OnStart sets what the started program does.
func (l *UserLaunchctl) OnStart(fn func(arguments []string, pid int)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onStart = fn
}

// Other answers commands that are not launchctl.
func (l *UserLaunchctl) Other(fn func(argv []string) (platform.ExecResult, bool)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.other = fn
}

// SetSignedOut ends or starts the desktop session. A sign-out unloads the job.
func (l *UserLaunchctl) SetSignedOut(out bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.signedOut = out
	if out {
		l.loaded, l.pid = false, 0
	}
}

// SetDisabled switches the label off or on.
func (l *UserLaunchctl) SetDisabled(off bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.disabled = off
}

// FailBootstraps makes the next n bootstrap calls fail.
func (l *UserLaunchctl) FailBootstraps(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failNext = n
}

// Crash ends the program and leaves the job loaded.
func (l *UserLaunchctl) Crash() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pid = 0
}

// Unload removes the job, as a person with launchctl would.
func (l *UserLaunchctl) Unload() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loaded, l.pid = false, 0
}

// Running returns the loaded arguments, the process ID and the file the job
// was loaded from. The arguments are nil when nothing is loaded.
func (l *UserLaunchctl) Running() (arguments []string, pid int, path string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.loaded {
		return nil, 0, ""
	}
	return slices.Clone(l.arguments), l.pid, l.path
}

// Changes returns the bootstrap, bootout and enable calls so far.
func (l *UserLaunchctl) Changes() [][]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out [][]string
	for _, argv := range l.calls {
		if len(argv) > 1 && !strings.HasPrefix(argv[1], "print") {
			out = append(out, slices.Clone(argv))
		}
	}
	return out
}

// Run answers one command.
func (l *UserLaunchctl) Run(_ context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	argv := spec.Argv
	if len(argv) == 0 {
		return platform.ExecResult{}, platform.ErrCommandEmpty
	}
	if argv[0] != launchctlPath || len(argv) < 3 {
		if l.other != nil {
			if res, ok := l.other(argv); ok {
				return res, nil
			}
		}
		return platform.ExecResult{ExitCode: 127}, nil
	}
	l.calls = append(l.calls, slices.Clone(argv))
	if l.signedOut {
		return platform.ExecResult{ExitCode: launchctlNoDomain, Stderr: "Domain does not support specified action"}, nil
	}
	verb, subject := argv[1], argv[2]
	switch {
	case verb == launchctlPrint && subject == l.domain:
		return platform.ExecResult{Stdout: l.domain + " = {\n}\n"}, nil
	case verb == launchctlPrint && subject == l.target && l.loaded:
		return platform.ExecResult{Stdout: l.print()}, nil
	case verb == launchctlPrintDisabled && subject == l.domain:
		state := "enabled"
		if l.disabled {
			state = "disabled"
		}
		return platform.ExecResult{Stdout: "\tdisabled services = {\n\t\t\"" + l.label + "\" => " + state + "\n\t}\n"}, nil
	case verb == launchctlBootout && subject == l.target && l.loaded:
		l.loaded, l.pid = false, 0
		return platform.ExecResult{}, nil
	case verb == launchctlBootstrap && subject == l.domain && len(argv) == 4:
		return l.bootstrap(argv[3]), nil
	}
	return platform.ExecResult{ExitCode: launchctlNotFound}, nil
}

func (l *UserLaunchctl) bootstrap(path string) platform.ExecResult {
	failed := platform.ExecResult{ExitCode: launchctlIOError, Stderr: "Bootstrap failed: 5: Input/output error"}
	if l.failNext > 0 {
		l.failNext--
		return failed
	}
	data, err := os.ReadFile(path) //nolint:gosec // a test's own file
	if err != nil || l.disabled || l.loaded {
		return failed
	}
	arguments := LaunchdReads(data, "ProgramArguments")
	if arguments == nil {
		return failed
	}
	l.arguments = arguments
	l.nextPID++
	l.loaded, l.pid, l.path = true, l.nextPID, path
	if l.onStart != nil {
		l.onStart(slices.Clone(l.arguments), l.pid)
	}
	return platform.ExecResult{}
}

// print follows the layout of a real `launchctl print` of a launch agent.
func (l *UserLaunchctl) print() string {
	var b strings.Builder
	b.WriteString(l.target + " = {\n\tactive count = 1\n\tpath = " + l.path + "\n\ttype = LaunchAgent\n")
	if l.pid > 0 {
		b.WriteString("\tstate = running\n")
	} else {
		b.WriteString("\tstate = spawn scheduled\n")
	}
	b.WriteString("\n\tprogram = " + l.arguments[0] + "\n\targuments = {\n")
	for _, a := range l.arguments {
		b.WriteString("\t\t" + a + "\n")
	}
	b.WriteString("\t}\n\n\tinherited environment = {\n\t\tSSH_AUTH_SOCK => /private/tmp/made-up\n\t}\n")
	if l.pid > 0 {
		b.WriteString("\tpid = " + strconv.Itoa(l.pid) + "\n")
	}
	b.WriteString("}\n")
	return b.String()
}
