package darwin

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Agent placement on macOS (TSK-046). macOS has no group memory ceiling, so
// agent work is placed by QoS and nice only: newly started shells and apps
// get the utility QoS clamp (taskpolicy -c utility, Mach priority 20) and
// nice 5; already-running processes moved after launch get Darwin background
// policy (taskpolicy -b -p PID, PRIO_DARWIN_BG, Mach priority 4) and nice 5
// because Apple's taskpolicy does not support -c clamp in -p PID mode.

// ErrPlacement reports an invalid placement request or a failed move.
var ErrPlacement = errors.New("agent placement")

// AgentNice is the minimum nice level agent work runs at.
const AgentNice = 5

// AgentMaxPriority is the highest Mach scheduling priority (from ps -o pri=)
// allowed for placed macOS agent work. Utility QoS clamps base priority from
// 31 down to 20; PRIO_DARWIN_BG (taskpolicy -b -p) lowers it to 4.
const AgentMaxPriority = 20

const (
	agentQoS         = "utility"
	launcherPrefix   = "wskit.agent-placement."
	defaultPS        = "/bin/ps"
	psAllWithFields  = "-axo"
	defaultTaskpol   = "/usr/sbin/taskpolicy"
	defaultNice      = "/usr/bin/nice"
	defaultRenice    = "/usr/bin/renice"
	appExecutableDir = ".app/Contents/MacOS/"
)

var validLauncherLabel = regexp.MustCompile(`^wskit\.agent-placement\.[a-z0-9][a-z0-9-]{0,62}$`)

// Placed reports whether a process has both the agent nice level (>= 5) and
// a lowered Mach priority (<= 20, covering utility QoS at 20 and Darwin
// background at 4). Checking nice alone would accept unclamped processes
// (priority 31) that were only reniced.
func Placed(nice, pri int) bool { return nice >= AgentNice && pri <= AgentMaxPriority }

// NiceProcess is one process from ps.
type NiceProcess struct {
	PID      int
	PPID     int
	UID      int
	Nice     int
	Priority int
	Command  string
}

// PSArgv lists every process with the fields ParsePS reads.
func PSArgv() []string {
	return []string{defaultPS, psAllWithFields, "pid=,ppid=,uid=,nice=,pri=,comm="}
}

// ParsePS parses PSArgv output. The command is the rest of the line, because the path
// of a program can hold blanks. It is reduced to its base name without the leading dash
// of a login shell.
func ParsePS(out string) ([]NiceProcess, error) {
	var procs []NiceProcess
	for _, line := range strings.Split(out, "\n") {
		rest := strings.TrimSpace(line)
		if rest == "" {
			continue
		}
		var nums [5]int
		for i := range nums {
			end := strings.IndexFunc(rest, unicode.IsSpace)
			if end < 0 {
				return nil, fmt.Errorf("%w: unexpected ps line %q", ErrPlacement, line)
			}
			n, err := strconv.Atoi(rest[:end])
			if err != nil {
				return nil, fmt.Errorf("%w: unexpected ps line %q", ErrPlacement, line)
			}
			nums[i], rest = n, strings.TrimSpace(rest[end:])
		}
		cmd := filepath.Base(strings.TrimPrefix(rest, "-"))
		procs = append(procs, NiceProcess{
			PID: nums[0], PPID: nums[1], UID: nums[2], Nice: nums[3], Priority: nums[4], Command: cmd,
		})
	}
	return procs, nil
}

// ProcessLister lists processes through ps.
type ProcessLister struct {
	Runner platform.CommandRunner
}

// Processes runs ps and parses its output.
func (l ProcessLister) Processes(ctx context.Context) ([]NiceProcess, error) {
	var out bytes.Buffer
	res, err := l.Runner.Run(ctx, platform.ExecSpec{Argv: PSArgv(), Env: launchctlEnv(), Stdout: &out})
	if err != nil {
		return nil, fmt.Errorf("list processes: %w", err)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("%w: ps exited %d", ErrPlacement, res.ExitCode)
	}
	text := out.String()
	if text == "" {
		text = res.Stdout
	}
	return ParsePS(text)
}

// QoSMover lowers a running process to the agent QoS and nice level.
type QoSMover struct {
	Runner platform.CommandRunner
}

// Move applies Darwin background policy (taskpolicy -b -p, PRIO_DARWIN_BG)
// and nice 5 to pid. Apple's taskpolicy does not support -c utility in -p
// PID mode, so moving an already-running process uses -b (Mach priority 4)
// rather than -c utility (used when spawning new processes). If renice is
// refused because the process is already at nice > 5, Move keeps that higher
// nice level.
func (m QoSMover) Move(ctx context.Context, pid int) error {
	if pid <= 0 {
		return fmt.Errorf("%w: invalid process ID %d", ErrPlacement, pid)
	}
	id := strconv.Itoa(pid)
	bgArgv := []string{defaultTaskpol, "-b", "-p", id}
	if err := m.runStep(ctx, pid, bgArgv); err != nil {
		return err
	}
	reniceArgv := []string{defaultRenice, strconv.Itoa(AgentNice), "-p", id}
	if err := m.runStep(ctx, pid, reniceArgv); err != nil {
		if cur, ok := processNice(pid); ok && cur >= AgentNice {
			return nil
		}
		return err
	}
	return nil
}

func (m QoSMover) runStep(ctx context.Context, pid int, argv []string) error {
	res, err := m.Runner.Run(ctx, platform.ExecSpec{Argv: argv, Env: launchctlEnv()})
	if err != nil {
		return fmt.Errorf("move process %d: %w", pid, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: %s refused process %d (exit %d): %s",
			ErrPlacement, filepath.Base(argv[0]), pid, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// WrapperPaths are the absolute paths the macOS agent-work wrapper uses.
type WrapperPaths struct {
	Taskpolicy string
	Nice       string
	PS         string
}

// DefaultWrapperPaths are the macOS system paths.
func DefaultWrapperPaths() WrapperPaths {
	return WrapperPaths{Taskpolicy: defaultTaskpol, Nice: defaultNice, PS: defaultPS}
}

// InsideOnlyVar set to 1 makes agent-work-shell end with status 1 where it would
// start its command at the default priority. agentctl sets it; a login does not.
const InsideOnlyVar = "WSKIT_AGENT_INSIDE_ONLY"

// RenderShellWrapper renders agent-work-shell for macOS: a POSIX sh script
// that runs its arguments (by default the account's login shell) at the
// utility QoS and at least nice 5. Arguments that start with an option, such
// as -l, go to the login shell. It computes the nice increment relative
// to the caller's current nice value so processes inherited at negative nice
// still reach nice 5 and processes already at nice > 5 keep their nice level.
// With --inside it reports whether the caller already runs at nice 5 or more
// AND Mach priority 20 or lower (utility or background QoS).
func RenderShellWrapper(p WrapperPaths) []byte {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# agent-work-shell: starts a shell at the agent QoS (utility) and nice 5.\n")
	b.WriteString("# Written by wskit agent-placement; revert removes it. Do not edit.\n")
	b.WriteString("cur_nice=''\n")
	b.WriteString("cur_pri=''\n")
	b.WriteString("read_proc() {\n")
	b.WriteString("  cur_nice=''\n")
	b.WriteString("  cur_pri=''\n")
	b.WriteString("  out=$(" + shellQuote(p.PS) + " -o nice=,pri= -p $$) || return 1\n")
	b.WriteString("  set -- $out\n")
	b.WriteString("  [ \"$#\" -eq 2 ] || return 1\n")
	b.WriteString("  case $1 in -*) n=${1#-} ;; *) n=$1 ;; esac\n")
	b.WriteString("  case $n in ''|*[!0-9]*) return 1 ;; esac\n")
	b.WriteString("  case $2 in -*) p=${2#-} ;; *) p=$2 ;; esac\n")
	b.WriteString("  case $p in ''|*[!0-9]*) return 1 ;; esac\n")
	b.WriteString("  cur_nice=$1\n")
	b.WriteString("  cur_pri=$2\n")
	b.WriteString("} 2>/dev/null\n")
	b.WriteString("inside() {\n")
	b.WriteString("  read_proc || return 1\n")
	b.WriteString("  [ \"$cur_nice\" -ge " + strconv.Itoa(AgentNice) + " ] && [ \"$cur_pri\" -le " + strconv.Itoa(AgentMaxPriority) + " ]\n")
	b.WriteString("} 2>/dev/null\n")
	b.WriteString("if [ \"${1:-}\" = --inside ]; then inside; exit; fi\n")
	// InsideOnlyVar makes the wrapper end with an error where it would start the
	// shell at the default priority. It holds for this start only.
	b.WriteString("inside_only=${" + InsideOnlyVar + ":-}; unset " + InsideOnlyVar + "\n")
	// A caller that sets this wrapper as its terminal shell passes options
	// only, such as -l; they belong to the login shell. SHELL can then name
	// the wrapper itself, which must never start itself again.
	b.WriteString("shell=${SHELL:-/bin/zsh}\n")
	b.WriteString("case $shell in */agent-work-shell) shell=/bin/zsh ;; esac\n")
	b.WriteString("if [ \"$#\" -eq 0 ]; then set -- -l; fi\n")
	b.WriteString("case $1 in -*) set -- \"$shell\" \"$@\" ;; esac\n")
	b.WriteString("WSKIT_AGENT_PLACED=1; export WSKIT_AGENT_PLACED\n")
	b.WriteString("if inside; then exec \"$@\"; fi\n")
	b.WriteString("if [ -x " + shellQuote(p.Taskpolicy) + " ]; then\n")
	b.WriteString("  delta=" + strconv.Itoa(AgentNice) + "\n")
	b.WriteString("  if [ -n \"$cur_nice\" ]; then\n")
	b.WriteString("    delta=$((" + strconv.Itoa(AgentNice) + " - (cur_nice)))\n")
	b.WriteString("    if [ \"$delta\" -lt 0 ]; then delta=0; fi\n")
	b.WriteString("  fi\n")
	b.WriteString("  exec " + shellQuote(p.Taskpolicy) + " -c " + agentQoS + " " + shellQuote(p.Nice) +
		" -n \"$delta\" \"$@\"\n")
	b.WriteString("fi\n")
	b.WriteString("if [ \"$inside_only\" = 1 ]; then\n")
	b.WriteString("  echo 'agent-work-shell: taskpolicy is missing, so nothing starts at the default priority.' >&2\n")
	b.WriteString("  exit 1\n")
	b.WriteString("fi\n")
	b.WriteString("echo 'agent-work-shell: taskpolicy is missing, so this shell runs at the default priority.' >&2\n")
	b.WriteString("WSKIT_AGENT_PLACED=0\n") // exported above; 1 would say that the shell is inside
	b.WriteString("exec \"$@\"\n")
	return []byte(b.String())
}

// LauncherLabel derives the LaunchAgent label for an app executable, which
// must be the executable inside an app bundle.
func LauncherLabel(executable string) (string, error) {
	if !filepath.IsAbs(executable) || filepath.Clean(executable) != executable {
		return "", fmt.Errorf("%w: %q must be a clean absolute path", ErrPlacement, executable)
	}
	bundle, exe, ok := strings.Cut(executable, appExecutableDir)
	if !ok || exe == "" || strings.Contains(exe, "/") {
		return "", fmt.Errorf("%w: %q must be an executable in an app bundle's Contents/MacOS folder", ErrPlacement, executable)
	}
	var slug strings.Builder
	dash := false
	for _, r := range strings.ToLower(filepath.Base(bundle)) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			slug.WriteRune(r)
			dash = false
		case slug.Len() > 0 && !dash:
			slug.WriteByte('-')
			dash = true
		}
	}
	label := launcherPrefix + strings.TrimSuffix(slug.String(), "-")
	if !validLauncherLabel.MatchString(label) {
		return "", fmt.Errorf("%w: cannot derive a launcher name from %q", ErrPlacement, executable)
	}
	return label, nil
}

// IsLauncherLabel reports whether a LaunchAgent label belongs to a kit
// launcher.
func IsLauncherLabel(label string) bool { return validLauncherLabel.MatchString(label) }

// RenderLaunchAgent renders a per-user LaunchAgent that starts a GUI app at
// login at the agent QoS and nice level.
func RenderLaunchAgent(label, executable string) ([]byte, error) {
	if !validLauncherLabel.MatchString(label) {
		return nil, fmt.Errorf("%w: invalid launcher label %q", ErrPlacement, label)
	}
	if _, err := LauncherLabel(executable); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := writeLaunchAgentHead(&b, "", label, []string{defaultTaskpol, "-c", agentQoS, defaultNice, "-n", strconv.Itoa(AgentNice), executable}); err != nil {
		return nil, err
	}
	b.WriteString("<key>EnvironmentVariables</key>\n<dict>\n")
	b.WriteString("<key>WSKIT_AGENT_PLACED</key><string>1</string>\n</dict>\n")
	b.WriteString("<key>LimitLoadToSessionType</key><string>Aqua</string>\n")
	b.WriteString("<key>RunAtLoad</key><true/>\n<key>KeepAlive</key><false/>\n</dict>\n</plist>\n")
	return b.Bytes(), nil
}

// writeLaunchAgentHead writes a LaunchAgent up to the end of its
// ProgramArguments. A comment, when given, stands above the plist element.
func writeLaunchAgentHead(b *bytes.Buffer, comment, label string, argv []string) error {
	name, err := PlistLine(label)
	if err != nil {
		return fmt.Errorf("the name of the LaunchAgent: %w", err)
	}
	b.WriteString(xml.Header)
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	if comment != "" {
		b.WriteString("<!-- " + comment + " -->\n")
	}
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	b.WriteString("<key>Label</key><string>" + name + "</string>\n")
	b.WriteString("<key>ProgramArguments</key>\n<array>\n")
	for _, a := range argv {
		text, err := PlistLine(a) // each one is a program, a path or an option
		if err != nil {
			return fmt.Errorf("the LaunchAgent %s: %w", label, err)
		}
		b.WriteString("<string>" + text + "</string>\n")
	}
	b.WriteString("</array>\n")
	return nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
