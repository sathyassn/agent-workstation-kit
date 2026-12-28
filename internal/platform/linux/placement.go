package linux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Agent placement on Linux (TSK-046): the agent-work slice name, the
// process view by cgroup, the scope move for running agent work, and the
// files that start shells and apps inside the slice.

// AgentWorkSlice is the user-manager slice that holds agent work. The
// resources unit sets its ceiling; placement only puts processes in it.
const AgentWorkSlice = "agent-work.slice"

// DesktopMarker is the line that marks a desktop file override as written by
// the kit, so a person's own override is never replaced.
const DesktopMarker = "X-Wskit-Agent-Placement=true"

// ErrPlacement reports an invalid placement request or a failed move.
var ErrPlacement = errors.New("agent placement")

const (
	movedDescription = "Agent work moved into the agent-work ceiling"
	moveScopePrefix  = "wskit-agent-placed-"
	desktopGroup     = "[Desktop Entry]"
	execKey          = "Exec="
)

// validMoveScope matches the names MoveScopeName makes; nothing else is
// passed to the user manager.
var validMoveScope = regexp.MustCompile(`^wskit-agent-placed-[0-9]{1,10}\.scope$`)

// InAgentWork reports whether a cgroup v2 path is the agent-work slice or
// lies under it.
func InAgentWork(cgroup string) bool {
	return strings.HasSuffix(cgroup, "/"+AgentWorkSlice) || strings.Contains(cgroup, "/"+AgentWorkSlice+"/")
}

// CgroupProcess is one process with its cgroup v2 path.
type CgroupProcess struct {
	PID     int
	PPID    int
	UID     int
	Command string
	Cgroup  string
}

// ProcReader lists processes from /proc.
type ProcReader struct {
	// ProcRoot is /proc, or a fixture folder in tests.
	ProcRoot string
}

// Processes returns every process it can read, in PID order. A process that
// ends while it is read is left out.
func (r ProcReader) Processes(ctx context.Context) ([]CgroupProcess, error) {
	root := r.ProcRoot
	if root == "" {
		root = defaultProcRoot
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	var out []CgroupProcess
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("list processes: %w", err)
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		p, ok := readProcess(filepath.Join(root, e.Name()), pid)
		if ok {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b CgroupProcess) int { return a.PID - b.PID })
	return out, nil
}

// Lines of /proc/PID/status.
const (
	statusName   = "Name"
	statusParent = "PPid"
	statusUID    = "Uid"
)

func readProcess(dir string, pid int) (CgroupProcess, bool) {
	status, err := os.ReadFile(filepath.Join(dir, "status")) //nolint:gosec // a /proc entry
	if err != nil {
		return CgroupProcess{}, false
	}
	cgroup, err := os.ReadFile(filepath.Join(dir, "cgroup")) //nolint:gosec // a /proc entry
	if err != nil {
		return CgroupProcess{}, false
	}
	p := CgroupProcess{PID: pid, PPID: -1, UID: -1}
	for _, line := range strings.Split(string(status), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		switch key {
		case statusName:
			p.Command = strings.TrimSpace(value)
		case statusParent:
			if len(fields) > 0 {
				p.PPID, _ = strconv.Atoi(fields[0])
			}
		case statusUID:
			if len(fields) > 0 {
				p.UID, _ = strconv.Atoi(fields[0])
			}
		}
	}
	for _, line := range strings.Split(string(cgroup), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			p.Cgroup = path
		}
	}
	return p, p.UID >= 0 && p.PPID >= 0
}

// MoveScopeName names the new scope for agent work moved from a running
// session, after the first process moved.
func MoveScopeName(firstPID int) string {
	return moveScopePrefix + strconv.Itoa(firstPID) + ".scope"
}

// StartTransientUnitArgv is the busctl call that asks the user manager to
// start a scope in the agent-work slice holding pids. Memory those
// processes already use stays charged to their old cgroup until it is freed.
func StartTransientUnitArgv(busctl, scope string, pids []int) ([]string, error) {
	if !validMoveScope.MatchString(scope) {
		return nil, fmt.Errorf("%w: invalid scope name %q", ErrPlacement, scope)
	}
	if len(pids) == 0 {
		return nil, fmt.Errorf("%w: no processes to move", ErrPlacement)
	}
	argv := []string{
		busctl, flagUser, "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
		"org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))",
		scope, "fail", "3",
		"PIDs", "au", strconv.Itoa(len(pids)),
	}
	for _, pid := range pids {
		if pid <= 0 {
			return nil, fmt.Errorf("%w: invalid process ID %d", ErrPlacement, pid)
		}
		argv = append(argv, strconv.Itoa(pid))
	}
	argv = append(argv, "Slice", "s", AgentWorkSlice, "Description", "s", movedDescription, "0")
	return argv, nil
}

// ScopeMover moves running processes into a new scope in the agent-work
// slice through the user manager's StartTransientUnit.
type ScopeMover struct {
	// Busctl is the absolute path of busctl.
	Busctl string
	// Runner starts busctl.
	Runner platform.CommandRunner
	// RuntimeDir is the account's XDG_RUNTIME_DIR, which holds the user bus.
	RuntimeDir string
}

// Move puts pids in one new scope. The user manager can move only processes
// in cgroups it manages: a login session's processes stay where they are,
// and the error says so.
func (m ScopeMover) Move(ctx context.Context, pids []int) error {
	if len(pids) == 0 {
		return fmt.Errorf("%w: no processes to move", ErrPlacement)
	}
	argv, err := StartTransientUnitArgv(m.Busctl, MoveScopeName(pids[0]), pids)
	if err != nil {
		return err
	}
	var out, errOut bytes.Buffer
	res, err := m.Runner.Run(ctx, platform.ExecSpec{
		Argv: argv,
		Env: []string{
			supervisorPath, "XDG_RUNTIME_DIR=" + m.RuntimeDir,
			"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(m.RuntimeDir, "bus"),
		},
		Stdout: &out, Stderr: &errOut,
	})
	if err != nil {
		return fmt.Errorf("move processes %v: %w", pids, err)
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr + errOut.String())
		return fmt.Errorf("%w: the user manager refused to move processes %v (exit %d): %s", ErrPlacement, pids, res.ExitCode, msg)
	}
	return nil
}

// WrapperPaths are the absolute paths the Linux agent-work wrapper uses.
type WrapperPaths struct {
	SystemdRun string
	CgroupFile string
}

// DefaultWrapperPaths are the Ubuntu paths.
func DefaultWrapperPaths() WrapperPaths {
	return WrapperPaths{SystemdRun: DefaultBinaries().SystemdRun, CgroupFile: "/proc/self/cgroup"}
}

// InsideOnlyVar set to 1 makes agent-work-shell end with status 1 where it would
// start its command outside the ceiling. agentctl sets it; a login does not.
const InsideOnlyVar = "WSKIT_AGENT_INSIDE_ONLY"

// RenderShellWrapper renders agent-work-shell: a POSIX sh script that runs
// its arguments (by default the account's login shell) in a new scope in the
// agent-work slice. With --inside it only reports whether the caller is
// already in the slice. When the user manager is not reachable or scope
// startup fails before the command starts, it starts the shell anyway and
// says so, so a terminal or SSH login never fails because of placement. A
// marker directory removed by the placed trampoline ensures a command that
// already started and exited non-zero is never relaunched.
func RenderShellWrapper(p WrapperPaths) []byte {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# agent-work-shell: starts a shell inside the agent-work ceiling.\n")
	b.WriteString("# Written by wskit agent-placement; revert removes it. Do not edit.\n")
	b.WriteString("inside() {\n")
	b.WriteString("  while IFS= read -r line; do\n")
	b.WriteString("    case $line in\n")
	b.WriteString("      */" + AgentWorkSlice + "/*|*/" + AgentWorkSlice + ") return 0 ;;\n")
	b.WriteString("    esac\n")
	b.WriteString("  done < " + shellQuote(p.CgroupFile) + "\n")
	b.WriteString("  return 1\n")
	b.WriteString("} 2>/dev/null\n")
	b.WriteString("if [ \"${1:-}\" = --inside ]; then inside; exit; fi\n")
	// InsideOnlyVar makes the wrapper end with an error where it would start the
	// shell outside. It holds for this start only, not for what the shell starts.
	b.WriteString("inside_only=${" + InsideOnlyVar + ":-}; unset " + InsideOnlyVar + "\n")
	// A caller that sets this wrapper as its terminal shell passes options
	// only, such as -l; they belong to the login shell. That shell comes from
	// the account database, never from SHELL, which can name the wrapper
	// itself. A login shell that is missing, not a program or the wrapper
	// itself gives way to bash or sh, and the wrapper says so. A login shell that
	// is nologin or false ends the wrapper with an error.
	b.WriteString("if [ \"$#\" -eq 0 ]; then set -- -l; fi\n")
	b.WriteString("case $1 in\n")
	b.WriteString("  -*)\n")
	b.WriteString("    shell=$(getent passwd \"$(id -u)\" 2>/dev/null | cut -d: -f7)\n")
	b.WriteString("    case $shell in /*) ;; *) shell= ;; esac\n")
	// An account whose login is switched off gets no shell: that is a refusal, not a
	// missing entry.
	b.WriteString("    case $shell in */nologin|*/false)\n")
	b.WriteString("      echo \"agent-work-shell: this account has no login shell ($shell), so nothing starts.\" >&2\n")
	b.WriteString("      exit 1 ;;\n")
	b.WriteString("    esac\n")
	b.WriteString("    if [ -n \"$shell\" ] && { [ ! -x \"$shell\" ] || [ -d \"$shell\" ] || [ \"$shell\" -ef \"$0\" ]; }; then shell=; fi\n")
	b.WriteString("    if [ -z \"$shell\" ]; then\n")
	b.WriteString("      shell=/bin/sh\n")
	b.WriteString("      if [ -x /bin/bash ]; then shell=/bin/bash; fi\n")
	b.WriteString("      echo \"agent-work-shell: the account database names no login shell that can start here, so $shell starts.\" >&2\n")
	b.WriteString("    fi\n")
	b.WriteString("    SHELL=$shell; export SHELL\n")
	b.WriteString("    set -- \"$shell\" \"$@\"\n")
	b.WriteString("    ;;\n")
	b.WriteString("esac\n")
	b.WriteString("WSKIT_AGENT_PLACED=1; export WSKIT_AGENT_PLACED\n")
	b.WriteString("if inside; then exec \"$@\"; fi\n")
	b.WriteString(": \"${XDG_RUNTIME_DIR:=/run/user/$(id -u)}\"; export XDG_RUNTIME_DIR\n")
	b.WriteString("if [ -x " + shellQuote(p.SystemdRun) + " ] && [ -S \"$XDG_RUNTIME_DIR/bus\" ]; then\n")
	b.WriteString("  _wskit_mark=\"$XDG_RUNTIME_DIR/.wskit-place.$$\"\n")
	b.WriteString("  if ! mkdir \"$_wskit_mark\" 2>/dev/null; then\n")
	b.WriteString("    _wskit_tmp=\"${TMPDIR:-/tmp}\"\n")
	b.WriteString("    _wskit_mark=$(mktemp -d \"${_wskit_tmp%/}/.wskit-place.XXXXXX\" 2>/dev/null || :)\n")
	b.WriteString("  fi\n")
	b.WriteString("  if [ -n \"$_wskit_mark\" ] && [ -d \"$_wskit_mark\" ]; then\n")
	b.WriteString("    " + shellQuote(p.SystemdRun) + " --user --scope --quiet --slice=" + AgentWorkSlice +
		" -- /bin/sh -c 'rmdir -- \"$1\" 2>/dev/null; shift; exec \"$@\"' _ \"$_wskit_mark\" \"$@\"\n")
	b.WriteString("    _wskit_rc=$?\n")
	b.WriteString("    if [ ! -d \"$_wskit_mark\" ]; then\n")
	b.WriteString("      exit \"$_wskit_rc\"\n")
	b.WriteString("    fi\n")
	b.WriteString("    rmdir -- \"$_wskit_mark\" 2>/dev/null || :\n")
	b.WriteString("  fi\n")
	b.WriteString("fi\n")
	b.WriteString("if [ \"$inside_only\" = 1 ]; then\n")
	b.WriteString("  echo 'agent-work-shell: the user service manager is not reachable or refused scope placement, so nothing starts outside the agent-work ceiling.' >&2\n")
	b.WriteString("  exit 1\n")
	b.WriteString("fi\n")
	b.WriteString("echo 'agent-work-shell: the user service manager is not reachable or refused scope placement, so this shell runs outside the agent-work ceiling.' >&2\n")
	b.WriteString("WSKIT_AGENT_PLACED=0\n") // exported above; 1 would say that the shell is inside
	b.WriteString("exec \"$@\"\n")
	return []byte(b.String())
}

// RenderServiceDropIn renders the user-unit drop-in that starts a service in
// the agent-work slice.
func RenderServiceDropIn() []byte {
	return []byte("# Written by wskit agent-placement; revert removes it.\n[Service]\nSlice=" + AgentWorkSlice + "\n")
}

// IsDesktopOverride reports whether a desktop file is a kit override.
func IsDesktopOverride(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimRight(line, "\r") == DesktopMarker {
			return true
		}
	}
	return false
}

// RenderDesktopOverride turns an application's desktop file into a per-user
// override whose every Exec line starts the app in the agent-work slice.
// D-Bus activation would bypass Exec, so it is turned off in the override.
// Rendering an existing override again returns it unchanged.
func RenderDesktopOverride(src []byte, systemdRun string) ([]byte, error) {
	prefix := systemdRun + " --user --scope --quiet --slice=" + AgentWorkSlice + " -- "
	lines := strings.SplitAfter(string(src), "\n")
	var b strings.Builder
	sawGroup, sawExec, marked := false, false, IsDesktopOverride(src)
	for _, raw := range lines {
		line := strings.TrimRight(raw, "\r\n")
		ending := raw[len(line):]
		key, val, hasEq := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch {
		case line == desktopGroup && !sawGroup:
			sawGroup = true
			b.WriteString(raw)
			if !marked {
				b.WriteString(DesktopMarker + "\n")
			}
			continue
		case hasEq && key == "Exec":
			if val == "" {
				return nil, fmt.Errorf("%w: the desktop file has an empty Exec line", ErrPlacement)
			}
			sawExec = true
			if !strings.HasPrefix(val, prefix) {
				val = prefix + val
			}
			b.WriteString(execKey + val + ending)
			continue
		case hasEq && key == "DBusActivatable" && strings.EqualFold(val, "true"):
			b.WriteString("DBusActivatable=false" + ending)
			continue
		}
		b.WriteString(raw)
	}
	if !sawGroup || !sawExec {
		return nil, fmt.Errorf("%w: the desktop file has no [Desktop Entry] group with an Exec line", ErrPlacement)
	}
	return []byte(b.String()), nil
}

// FindDesktopFile returns the first desktop file named id in dirs, the
// XDG data directories' applications folders in priority order.
func FindDesktopFile(dirs []string, id string) ([]byte, string, error) {
	for _, dir := range dirs {
		path := filepath.Join(dir, id)
		data, err := os.ReadFile(path) //nolint:gosec // an applications folder and a validated file name
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, "", fmt.Errorf("read %q: %w", path, err)
		}
		return data, path, nil
	}
	return nil, "", fmt.Errorf("%w: no installed desktop file named %q", ErrPlacement, id)
}

// DefaultDesktopDirs are the system applications folders on Ubuntu, in the
// XDG priority order, including snap and Flatpak exports.
func DefaultDesktopDirs() []string {
	return []string{
		"/usr/local/share/applications",
		"/usr/share/applications",
		"/var/lib/snapd/desktop/applications",
		"/var/lib/flatpak/exports/share/applications",
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
