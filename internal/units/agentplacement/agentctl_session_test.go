package agentplacement

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// modernBash is a bash of version 4.4 or later. agentctl-session expands an empty array
// under set -u, which an older bash, such as the one of macOS, refuses.
func modernBash(t *testing.T) string {
	t.Helper()
	for _, path := range []string{"/usr/bin/bash", "/bin/bash", "/opt/homebrew/bin/bash", "/usr/local/bin/bash"} {
		check := exec.CommandContext(t.Context(), path, "-c", "((BASH_VERSINFO[0] > 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] >= 4)))") // #nosec G204 -- test shells
		if check.Run() == nil {
			return path
		}
	}
	t.Skip("needs bash 4.4 or later for agentctl-session")
	return ""
}

// The cases of a start: the program that the account has under the name claude, or
// what is wrong with the work shell.
const (
	toolRuns      = "runs"
	toolMissing   = "missing"
	toolEnds      = "ends at once"
	noWorkShell   = "and no work shell"
	paneOutside   = "and a pane that cannot be placed"
	insideOnlyVar = "WSKIT_AGENT_INSIDE_ONLY"
)

// agentctl start runs the check and the start of a tool through the work shell, which
// starts the interactive zsh of the agent account inside the limits; the block leaves
// a shell with a command alone. The tool is found only by a line of the account itself
// after the block, as with mise. With the program there, the program itself runs in
// the session, once, inside. Without it, the start says that it is not installed and
// fails. A program that ends at once is not reported as started, also where tmux keeps
// its dead pane (remain-on-exit). Where the work shell is missing or cannot place the
// check or the pane, nothing starts outside: agentctl says so and fails. Both with the
// resource limits applied and without them.
func testAgentctlStartsTheTool(t *testing.T, osName string) {
	bash := modernBash(t)
	if _, err := os.Stat("/bin/zsh"); err != nil {
		t.Skip("agentctl-session starts /bin/zsh")
	}
	data, err := fs.ReadFile(wskit.AgentctlFS(), "agentctl/agentctl-session")
	must(t, err)
	for _, name := range []string{linux.InsideOnlyVar, darwin.InsideOnlyVar} {
		if name != insideOnlyVar || !strings.Contains(string(data), name+"=1") {
			t.Fatal("agentctl-session and the work shells name another variable")
		}
	}
	// An earlier script, to see the cases fail on it.
	if earlier := os.Getenv("WSKIT_TEST_AGENTCTL_SESSION"); earlier != "" {
		data, err = os.ReadFile(earlier) //nolint:gosec // a file that the person running the test names
		must(t, err)
		t.Logf("the script of %s", earlier)
	}
	for _, sliced := range []bool{false, true} {
		for _, tool := range []string{toolRuns, toolMissing, toolEnds, noWorkShell, paneOutside} {
			name := "limits " + strconv.FormatBool(sliced) + ", claude " + tool
			t.Run(name, func(t *testing.T) {
				j := newJourney(t, osName, contract.TopologySeparate)
				dir := t.TempDir()
				// The path of a socket has room for about 100 characters.
				short, err := os.MkdirTemp("", "ac")
				must(t, err)
				t.Cleanup(func() { _ = os.RemoveAll(short) })
				run := filepath.Join(short, "u")
				must(t, os.MkdirAll(filepath.Join(run, strconv.Itoa(os.Getuid())), 0o700))
				script := strings.NewReplacer(
					"/etc/agentctl/target.conf", filepath.Join(dir, "target.conf"),
					"/usr/local/libexec/agentctl-policy", filepath.Join(dir, "policy"),
					"/etc/systemd/user/agent-work.slice", filepath.Join(dir, "agent-work.slice"),
					"/run/user/", run+"/",
				).Replace(string(data))
				writeExec(t, filepath.Join(dir, "agentctl-session"), script)
				write(t, filepath.Join(dir, "target.conf"), "AGENTCTL_TARGET='lab'\nAGENTCTL_ACCOUNT='agent-01'\n")
				write(t, filepath.Join(dir, "policy"), "agentctl_is_operator() { return 0; }\nagentctl_is_viewer() { return 0; }\n")
				if sliced {
					write(t, filepath.Join(dir, "agent-work.slice"), "[Slice]\n")
					l, err := net.Listen("unix", filepath.Join(run, strconv.Itoa(os.Getuid()), "bus"))
					if err != nil {
						t.Skipf("unix socket: %v", err) // the sandbox of local runs refuses them
					}
					t.Cleanup(func() { _ = l.Close() })
				}
				ran := filepath.Join(dir, "ran")
				fakes := filepath.Join(dir, "bin")
				must(t, os.Mkdir(fakes, 0o700))
				writeExec(t, filepath.Join(fakes, "getent"), "#!/bin/sh\nprintf 'agent-01:x:1:1::%s:/bin/zsh\\n' '"+j.home+"'\n")
				writeExec(t, filepath.Join(fakes, "logger"), "#!/bin/sh\nexit 0\n")
				writeExec(t, filepath.Join(fakes, "systemd-run"), "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n")
				// tmux starts the command of a new session in the background and keeps its
				// process number. As with remain-on-exit, the session stays when the
				// command ends; only its pane is dead then.
				sessions := filepath.Join(dir, "sessions")
				must(t, os.Mkdir(sessions, 0o700))
				// The pane alone cannot be placed: the tools of the work shell stop
				// working between the check and the start.
				outside := ""
				if tool == paneOutside {
					placers := filepath.Dir(j.log)
					outside = "chmod -x '" + filepath.Join(placers, "taskpolicy") + "' '" + filepath.Join(placers, "systemd-run") + "' 2>/dev/null\n"
				}
				// A hook of the person's tmux keeps another pane of the session alive, so
				// only the pane of the tool tells whether the tool runs. A session named
				// keep... runs a program that stays, in place of a shell.
				writeExec(t, filepath.Join(fakes, "tmux"), "#!/bin/sh\nsessions='"+sessions+"'\ncase $1 in\n"+
					"  new-session) shift ;;\n"+
					"  has-session) [ -f \"$sessions/${3#=}\" ]; exit ;;\n"+
					"  list-panes) [ -f \"$sessions/${4#=}\" ] || exit 1; echo 0; exit ;;\n"+
					"  display-message) case $4 in %[0-9]*) ;; *) exit 1 ;; esac\n"+
					"    if kill -0 \"${4#%}\" 2>/dev/null; then echo 0; else echo 1; fi; exit ;;\n"+
					"  *) exit 1 ;;\nesac\nname= print=\n"+
					"while [ $# -gt 0 ]; do case $1 in -d) shift ;; -P) print=1; shift ;; -s) name=$2; shift 2 ;; -c|-e|-F) shift 2 ;; *) break ;; esac; done\n"+
					"case $name in keep*) set -- sleep 5 ;; esac\n"+
					outside+
					"\"$@\" </dev/null >>'"+ran+"' 2>&1 &\necho $! >\"$sessions/$name\"\n"+
					// The pane id, and a line that a hook of the person's tmux prints.
					"[ -z \"$print\" ] || printf '%%%s\\nhook of the person: ready\\n' \"$!\"\n")
				t.Cleanup(func() { // the sessions that still run, by their numbers
					for _, s := range []string{"s1", "keep"} {
						if pid, err := os.ReadFile(filepath.Join(sessions, s)); err == nil { //nolint:gosec // test file
							if n, err := strconv.Atoi(strings.TrimSpace(string(pid))); err == nil {
								_ = syscall.Kill(n, syscall.SIGKILL)
							}
						}
					}
				})
				// The account finds its tools by a line of its own, after the block.
				tools := filepath.Join(j.home, "agent-tools")
				must(t, os.Mkdir(tools, 0o700))
				zshrc := filepath.Join(j.home, ".zshrc")
				own, err := os.ReadFile(zshrc) //nolint:gosec // test file
				must(t, err)
				write(t, zshrc, string(own)+"path=('"+tools+"' $path)\n")
				// The tool also says whether the variable of agentctl reached it.
				tell := "#!/bin/sh\nprintf 'claude %s inside=%s only=%s\\n' \"$#\" \"${FAKE_CEILING:-0}\" \"${" + insideOnlyVar + ":-}\"\n"
				switch tool {
				case toolMissing:
				case toolEnds:
					writeExec(t, filepath.Join(tools, "claude"), tell)
				default:
					writeExec(t, filepath.Join(tools, "claude"), tell+"exec sleep 5\n")
				}
				if tool == noWorkShell {
					must(t, os.Remove(j.u.WrapperPath()))
				}

				cmd := exec.CommandContext(t.Context(), bash, filepath.Join(dir, "agentctl-session"), "start", "lab", "s1", "claude") // #nosec G204 -- test script
				cmd.Env = []string{"HOME=" + j.home, "SUDO_USER=lab", "PATH=" + fakes + ":/usr/bin:/bin", "TERM=dumb"}
				cmd.Stdin = strings.NewReader("")
				cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				out, err := cmd.CombinedOutput()
				code := 0
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					code = exit.ExitCode()
				} else if err != nil {
					t.Fatal(err)
				}
				got, _ := os.ReadFile(ran) //nolint:gosec // test file
				started := strings.Contains(string(out), "Started claude")
				refused := func(why, words string, session string) {
					if code == 0 || started || !strings.Contains(string(out), words) || string(got) != session {
						t.Errorf("%s: status %d, %q, session %q", why, code, out, got)
					}
				}
				const placedTool = "claude 0 inside=1 only=\n"
				switch placed := osName == darwinOS || sliced; {
				case tool == noWorkShell:
					refused("without the work shell", "is missing or cannot run, so claude does not start", "")
					// A plain shell still starts. Without the slice of the limits it says
					// that it runs without the limits; in the slice it does not.
					shell := exec.CommandContext(t.Context(), bash, filepath.Join(dir, "agentctl-session"), "start", "lab", "keep", "shell") // #nosec G204 -- test script
					shell.Env, shell.Stdin, shell.SysProcAttr = cmd.Env, strings.NewReader(""), &syscall.SysProcAttr{Setsid: true}
					out, err := shell.CombinedOutput()
					if warned := strings.Contains(string(out), "This shell runs without the agent-work limits"); err != nil ||
						!strings.Contains(string(out), "Started shell in session keep") || warned == sliced {
						t.Errorf("a plain shell without the work shell, limits %t: %v, %q", sliced, err, out)
					}
				// On Ubuntu the wrapper finds a user bus in the folder that agentctl-session
				// names only where the limits are applied.
				case !placed:
					refused("not placed", "cannot start claude inside the limits, so it does not start", "")
				case tool == toolMissing:
					refused("without claude", "command is not installed: claude", "")
				case tool == toolEnds:
					refused("claude ends at once", "claude ended at once in session s1", placedTool)
				case tool == paneOutside: // the work shell says why in the pane, and claude never runs
					if code == 0 || started || !strings.Contains(string(out), "claude ended at once in session s1") ||
						!strings.Contains(string(got), "so nothing starts") || strings.Contains(string(got), "claude 0") {
						t.Errorf("the pane outside: status %d, %q, session %q", code, out, got)
					}
				default:
					if code != 0 || !strings.Contains(string(out), "Started claude in session s1") || string(got) != placedTool {
						t.Errorf("with claude: status %d, %q, session %q", code, out, got)
					}
				}
			})
		}
	}
}

func TestAgentctlStartsTheToolMac(t *testing.T)   { testAgentctlStartsTheTool(t, darwinOS) }
func TestAgentctlStartsTheToolLinux(t *testing.T) { testAgentctlStartsTheTool(t, linuxOS) }
