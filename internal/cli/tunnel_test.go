package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
	"github.com/sathyassn/agent-workstation-kit/internal/units/browsertunnel"
)

const (
	signInAddress    = "https://auth.example.test/authorize?state=PRIVATE&redirect_uri=http%3A%2F%2F127.0.0.1%3A8400%2Fcb"
	localhostAddress = "https://auth.example.test/authorize?state=PRIVATE&redirect_uri=http%3A%2F%2Flocalhost%3A8400%2Fcb"
	plainAddress     = "https://auth.example.test/device?state=PRIVATE"
	someHandle       = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"

	// tunnelSSH opens nothing. It writes what ssh would write, and then does what the
	// file mode says.
	tunnelSSH = `#!/bin/sh
echo "$$" > "$HOME/ssh-pid"
echo 'debug1: Local connections to 127.0.0.1:8400 forwarded to remote address 127.0.0.1:8400' >> "$3"
case $(/bin/cat "$HOME/mode") in
end)
  while [ ! -f "$HOME/opened" ]; do /bin/sleep 0.02; done
  echo 'Connection to lab closed by remote host.' >> "$3"
  exit 255 ;;
esac
exec /bin/sleep 60
`
)

// jobsHere runs the real job of a tunnel in this process, in place of systemd and
// launchd.
type jobsHere struct {
	job  browsertunnel.Job
	mu   sync.Mutex
	runs map[string]jobHere
}

type jobHere struct {
	stop context.CancelFunc
	done chan struct{}
}

func (*jobsHere) JobName(port int) string { return "wskit-tunnel-" + strconv.Itoa(port) }

func (j *jobsHere) Start(_ context.Context, spec browsertunnel.SupervisorSpec) error {
	ctx, stop := context.WithCancel(context.Background())
	run := jobHere{stop: stop, done: make(chan struct{})}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.runs[spec.JobName] = run
	go func() {
		defer close(run.done)
		_ = j.job.Run(ctx, spec.RecordFile) // the record of its end says the same
	}()
	return nil
}

func (j *jobsHere) Stop(_ context.Context, name string) error {
	j.mu.Lock()
	run, ok := j.runs[name]
	delete(j.runs, name)
	j.mu.Unlock()
	if ok {
		run.stop()
		<-run.done
	}
	return nil
}

func (j *jobsHere) Alive(_ context.Context, name string) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, ok := j.runs[name]
	return ok, nil
}

// socketsHere is the table of the sockets of the person's machine.
type socketsHere struct {
	mu        sync.Mutex
	listeners []string
	callers   []browsertunnel.Connection
	err       error
	// failed counts the looks at the connections that failed, and onFailed hears of
	// each.
	failed   int
	onFailed func(failed int)
}

func (s *socketsHere) Listeners(context.Context, int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.listeners), s.err
}

func (s *socketsHere) Connections(context.Context, int) ([]browsertunnel.Connection, error) {
	s.mu.Lock()
	found, err := slices.Clone(s.callers), s.err
	if err != nil {
		s.failed++
	}
	failed, onFailed := s.failed, s.onFailed
	s.mu.Unlock()
	if err != nil && onFailed != nil {
		onFailed(failed)
	}
	return found, err
}

func (*socketsHere) PortAvailable(int) ([]string, bool) { return []string{"127.0.0.1", "::1"}, true }

func (s *socketsHere) change(edit func(s *socketsHere)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	edit(s)
}

// processesHere looks at real processes, but gives all of them the same start. The
// sandbox of an agent refuses the real one on a Mac.
type processesHere struct{}

func (processesHere) Identity(_ context.Context, pid int) (platform.ProcessIdentity, error) {
	return platform.ProcessIdentity{BootID: "boot", PID: pid, StartTime: "1"}, nil
}

func (processesHere) Alive(_ context.Context, id platform.ProcessIdentity) (bool, error) {
	return syscall.Kill(id.PID, 0) == nil, nil
}

// oneIsOver is a browser that connected to the port and is done.
func oneIsOver(s *socketsHere) { s.callers = []browsertunnel.Connection{{Peer: "127.0.0.1:50000"}} }

// signIn is a workstation, the machine of a person, and the ssh between them.
type signIn struct {
	*recoveryHome
	t           *testing.T
	workstation *recoveryHome
	runner      *platformtest.Runner
	jobs        *jobsHere
	sockets     *socketsHere
	// stdin is the standard input of the next commands, and variables are more of their
	// environment.
	stdin     string
	variables map[string]string
	// late is how far the clock is ahead.
	late atomic.Int64
	// settings are more lines of `ssh -G`, and opened runs when the browser opens.
	settings   string
	opened     func()
	fetchExit  int
	browserEnd int
	// status is what a second window saw.
	status chan string
}

func newSignIn(t *testing.T, mode string) *signIn {
	t.Helper()
	s := &signIn{recoveryHome: newTunnelHome(t, osMacOS, clientOptions), t: t, status: make(chan string, 1)}
	there := s.path("workstation")
	ssh := s.path("bin/ssh")
	s.write(t, "mode", mode)
	s.write(t, "bin/ssh", tunnelSSH)
	if err := errors.Join(os.Mkdir(there, 0o700), os.Chmod(ssh, 0o700)); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	now := func() time.Time { return time.Now().Add(time.Duration(s.late.Load())) }
	s.workstation = &recoveryHome{t: t, home: there, table: s.table, tunnel: &tunnelHost{os: osLinuxName, now: now, runtimeDir: filepath.Join(there, "run-user")}}
	s.tunnel.processes = processesHere{}
	s.jobs = &jobsHere{job: browsertunnel.Job{SSH: ssh, Processes: processesHere{}, Now: now, Tick: 5 * time.Millisecond}, runs: map[string]jobHere{}}
	s.sockets = &socketsHere{listeners: []string{"127.0.0.1:8400"}}
	s.runner = platformtest.NewRunner(s.answer)
	s.tunnel.runner, s.tunnel.now = s.runner, now
	s.tunnel.environ = func() []string { return []string{"BROWSER=/somewhere/hook", "DISPLAY=:0"} }
	s.tunnel.client = func(c *browsertunnel.Client) {
		c.Supervisor, c.Probe, c.PortChecker = s.jobs, s.sockets, s.sockets
		c.PollInterval, c.Check, c.Quiet = 5*time.Millisecond, 5*time.Millisecond, 20*time.Millisecond
	}
	return s
}

// answer is the ssh and the browser of this machine.
func (s *signIn) answer(argv []string) (platform.ExecResult, error) {
	switch {
	case argv[0] == openTool:
		if s.opened != nil {
			s.opened()
		}
		s.write(s.t, "opened", argv[1])
		return platform.ExecResult{ExitCode: s.browserEnd}, nil
	case argv[1] == "-G" && argv[2] == "-F": // the part asks where ssh would connect to
		return platform.OSCommandRunner{}.Run(s.t.Context(), platform.ExecSpec{Argv: argv, Env: []string{"HOME=" + s.home}})
	case argv[1] == "-G":
		text := ""
		for i, arg := range argv {
			if arg == "-L" {
				here, there, _ := strings.Cut(argv[i+1], ":8400:")
				text += "localforward [" + strings.Trim(here, "[]") + "]:8400 [" + strings.TrimSuffix(there, ":8400") + "]:8400\n"
			}
		}
		return platform.ExecResult{Stdout: text + s.settings}, nil
	}
	if s.fetchExit != 0 {
		return platform.ExecResult{ExitCode: s.fetchExit}, nil
	}
	// The shell of the workstation starts the hook with these words.
	remote := argv[slices.Index(argv, "lab")+1:]
	if len(remote) != 3 || remote[0] != hookFile || remote[1] != browsertunnel.FetchWord {
		s.t.Errorf("ssh runs %q", remote)
	}
	r := s.at(s.t.Context(), s.workstation, cmdTunnel, cmdTunnelFetch, "--", remote[2])
	return platform.ExecResult{ExitCode: int(ExitCodeFor(r.err)), Stdout: "Welcome to the workstation\n" + r.stdout}, nil
}

func (s *signIn) at(ctx context.Context, h *recoveryHome, args ...string) result {
	var out, errOut bytes.Buffer
	self := h.table.Spawn()
	defer h.table.Kill(self)
	opts := h.options(self)
	opts.Stdin, opts.Stdout, opts.Stderr = strings.NewReader(s.stdin), &out, &errOut
	env := opts.Getenv
	opts.Getenv = func(key string) string {
		if value, ok := s.variables[key]; ok {
			return value
		}
		return env(key)
	}
	err := Execute(ctx, args, opts)
	return result{err: err, stdout: out.String(), stderr: errOut.String()}
}

var handover = regexp.MustCompile(`(?m)^wskit (tunnel auth --host lab --handle [A-Z2-7]{26})$`)

// start is the hook of the workstation. It returns the command for the person.
func (s *signIn) start(address string) []string {
	s.t.Helper()
	s.stdin = address + "\n"
	r := s.at(s.t.Context(), s.workstation, cmdTunnel, cmdTunnelHook, "--host", "lab")
	s.stdin = ""
	m := handover.FindStringSubmatch(r.stdout)
	if r.err != nil || m == nil || strings.Count(r.stdout, "\n") != 2 {
		s.t.Fatalf("the hook: %v\n%s%s", r.err, r.stdout, r.stderr)
	}
	s.noSecret(r)
	return strings.Fields(m[1])
}

func (s *signIn) noSecret(r result) {
	s.t.Helper()
	if strings.Contains(r.stdout+r.stderr, "PRIVATE") {
		s.t.Errorf("the address is shown:\n%s%s", r.stdout, r.stderr)
	}
}

// nothingOpen checks that ssh is gone and that only the empty lock stays.
func (s *signIn) nothingOpen() {
	s.t.Helper()
	if text := strings.TrimSpace(s.read(s.t, "ssh-pid")); text != "(absent)" {
		pid, err := strconv.Atoi(text)
		if err != nil {
			s.t.Fatal(err)
		}
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			s.t.Errorf("ssh still runs: %v", err)
		}
	}
	s.jobs.mu.Lock()
	defer s.jobs.mu.Unlock()
	if len(s.jobs.runs) != 0 {
		s.t.Errorf("%d jobs are left", len(s.jobs.runs))
	}
	left, err := filepath.Glob(filepath.Join(browsertunnel.RunDirs(s.home, "")[0], "tunnel-*"))
	if err != nil || len(left) != 0 {
		s.t.Errorf("files are left: %q, %v", left, err)
	}
}

func TestSignInOverTheTunnel(t *testing.T) {
	const outcome = "The program on lab says whether the sign-in worked"
	for name, tc := range map[string]struct {
		mode string
		// opened is what happens when the page is open.
		opened func(s *signIn, stop func())
		code   contract.ExitCode
		want   []string
	}{
		"somebody connected and is done": {"wait", func(s *signIn, _ func()) { s.sockets.change(oneIsOver) }, contract.ExitDone, []string{
			"Opening the sign-in of https://auth.example.test in your browser.",
			"open on port 8400 of this machine, for this machine only",
			"A connection to port 8400 of this machine was made and has ended, and the tunnel is closed.\n" + outcome + ".\n",
		}},
		"the time is over": {"wait", func(s *signIn, _ func()) { s.late.Store(int64(2 * time.Hour)) }, contract.ExitFailed, []string{
			"the time limit of 600 seconds is over, and the tunnel is closed. " + outcome,
		}},
		"ssh ends": {"end", nil, contract.ExitFailed, []string{
			"the connection to lab ended, and the tunnel is closed. ssh said: Connection to lab closed by remote host. " + outcome,
		}},
		"Ctrl-C": {"wait", func(_ *signIn, stop func()) { stop() }, contract.ExitCancelled, nil},
		"nobody can look at the sockets": {"wait", func(s *signIn, stop func()) {
			// A look warns of both checks at its second failure, and the third look
			// comes after that warning.
			s.sockets.change(func(s *socketsHere) {
				s.err = errors.New("no list")
				s.onFailed = func(failed int) {
					if failed == 3 {
						stop()
					}
				}
			})
		}, contract.ExitCancelled, []string{
			"The check whether the tunnel still listens only for this machine failed: no list. The tunnel stays open for now. It closes at its time limit at the latest.",
			"The check who is connected to the tunnel failed: no list. So the tunnel does not close by itself after the sign-in. It closes at its time limit at the latest.",
		}},
		"ssh opens more": {"wait", func(s *signIn, _ func()) {
			s.sockets.change(func(s *socketsHere) { s.listeners = append(s.listeners, "*:9000") })
		}, contract.ExitRefused, []string{"the tunnel is closed.", "ssh opened more than this tunnel", "*:9000"}},
		"closed in another window": {"wait", func(s *signIn, _ func()) {
			says(s.t, s.at(s.t.Context(), s.recoveryHome, cmdTunnel, cmdTunnelStatus).stdout, "Port 8400: open to lab until")
			says(s.t, s.ok(s.t, "browser-tunnel", "revert"), "Nothing to undo")
			says(s.t, s.at(s.t.Context(), s.recoveryHome, cmdTunnel, cmdTunnelClose, "8400").stdout, "The tunnel on port 8400 is closed.")
		}, contract.ExitCancelled, []string{"the tunnel is closed. " + outcome}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSignIn(t, tc.mode)
			ctx, stop := context.WithTimeout(t.Context(), time.Minute)
			defer stop()
			if tc.opened != nil {
				s.opened = func() { tc.opened(s, stop) }
			}
			r := s.at(ctx, s.recoveryHome, s.start(signInAddress)...)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatal("the sign-in did not end within a minute")
			}
			if ExitCodeFor(r.err) != tc.code {
				t.Errorf("it ended with %v, want %d", r.err, tc.code)
			}
			says(t, r.stdout+r.stderr, tc.want...)
			if strings.Contains(r.stdout+r.stderr, "answer") {
				t.Errorf("it speaks of an answer that it cannot see:\n%s%s", r.stdout, r.stderr)
			}
			s.noSecret(r)
			s.nothingOpen()
			calls, envs := s.runner.Calls(), s.runner.Envs()
			if last := len(calls) - 1; !slices.Equal(calls[last], []string{openTool, signInAddress}) || !slices.Equal(envs[last], []string{"DISPLAY=:0"}) {
				t.Errorf("the browser got %q with %q", calls[last], envs[last])
			}
			fetch := strings.Join(calls[0], " ")
			says(t, fetch, "/usr/bin/ssh -T", "-o ClearAllForwardings=yes", "-o ForwardAgent=no", "-o ControlPath=none", "-o PermitLocalCommand=no")
			says(t, s.at(t.Context(), s.recoveryHome, cmdTunnel, cmdTunnelStatus).stdout, "No tunnel is open.")
		})
	}
}

// A sign-in that goes back to localhost uses both addresses of this machine, from the
// hook to the end.
func TestSignInForLocalhost(t *testing.T) {
	s := newSignIn(t, "wait")
	s.sockets.listeners = []string{"127.0.0.1:8400", "[::1]:8400"}
	s.opened = func() { s.sockets.change(oneIsOver) }
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	r := s.at(ctx, s.recoveryHome, s.start(localhostAddress)...)
	if r.err != nil {
		t.Errorf("%v\n%s%s", r.err, r.stdout, r.stderr)
	}
	s.nothingOpen()
	for _, call := range s.runner.Calls() {
		if call[1] == "-G" {
			says(t, strings.Join(call, " "), " -L 127.0.0.1:8400:localhost:8400 -L [::1]:8400:localhost:8400 lab")
		}
	}
}

// A tunnel for a page stays through its connections. It fetches nothing.
func TestOpenAPageOfTheWorkstation(t *testing.T) {
	const page, otherWindow = "http://127.0.0.1:8400/", "closed in another window"
	closeLater := func(s *signIn, _ func()) {
		s.sockets.change(oneIsOver)
		go func() { // the browser is open now, and the command waits next
			time.Sleep(300 * time.Millisecond)
			s.status <- s.at(s.t.Context(), s.recoveryHome, cmdTunnel, cmdTunnelStatus).stdout
			s.at(s.t.Context(), s.recoveryHome, cmdTunnel, cmdTunnelClose, "8400")
		}()
	}
	for name, tc := range map[string]struct {
		mode    string
		opened  func(s *signIn, stop func())
		change  func(s *signIn)
		code    contract.ExitCode
		want    []string
		browser bool
	}{
		otherWindow: {"wait", closeLater, nil, contract.ExitDone, []string{
			"Opening " + page + " in your browser.", "A tunnel to lab is open on port 8400 of this machine, for this machine only.",
			"It closes after 600 seconds at the latest.", "The tunnel is closed.",
		}, true},
		"the time is over": {"wait", func(s *signIn, _ func()) { s.late.Store(int64(2 * time.Hour)) }, nil, contract.ExitDone, []string{
			"The time limit of 600 seconds is over, and the tunnel is closed.",
		}, true},
		"ssh ends":    {"end", nil, nil, contract.ExitFailed, []string{"the connection to lab ended, and the tunnel is closed. ssh said: Connection to lab closed by remote host."}, true},
		"Ctrl-C":      {"wait", func(_ *signIn, stop func()) { stop() }, nil, contract.ExitCancelled, nil, true},
		"no browser":  {"wait", nil, func(s *signIn) { s.browserEnd = 1 }, contract.ExitFailed, []string{"/usr/bin/open ended with status 1"}, true},
		"one forward": {"wait", nil, func(s *signIn) { s.settings = "dynamicforward 1080\n" }, contract.ExitRefused, []string{"your SSH settings would open more than this tunnel"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSignIn(t, tc.mode)
			ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
			defer stop()
			if tc.opened != nil {
				s.opened = func() { tc.opened(s, stop) }
			}
			if tc.change != nil {
				tc.change(s)
			}
			r := s.at(ctx, s.recoveryHome, cmdTunnel, cmdTunnelOpen, "--host", "lab", "8400")
			if ExitCodeFor(r.err) != tc.code {
				t.Errorf("it ended with %v, want %d", r.err, tc.code)
			}
			says(t, r.stdout+r.stderr, tc.want...)
			if name == otherWindow { // its connection was over long before
				select {
				case text := <-s.status:
					says(t, text, "Port 8400: open to lab until")
				case <-ctx.Done():
					t.Error("the second window saw nothing")
				}
			}
			s.nothingOpen()
			calls := s.runner.Calls()
			if got := slices.Equal(calls[len(calls)-1], []string{openTool, page}); got != tc.browser || calls[0][1] != "-G" {
				t.Errorf("it started %q", calls)
			}
		})
	}
}

// Where no tunnel may open, the browser stays closed too.
func TestSignInWithoutATunnel(t *testing.T) {
	for name, tc := range map[string]struct {
		address string
		change  func(s *signIn)
		code    contract.ExitCode
		opened  bool
		want    string
	}{
		"none is needed":            {plainAddress, func(*signIn) {}, contract.ExitDone, true, "This sign-in needs no tunnel."},
		"the workstation says no":   {signInAddress, func(s *signIn) { s.fetchExit = 255 }, contract.ExitFailed, false, "lab did not hand it over, and ssh ended with status 255"},
		"another forward":           {signInAddress, func(s *signIn) { s.settings = "localforward [0:0:0:0]:80 [db]:80\n" }, contract.ExitRefused, false, "your SSH settings would open more than this tunnel"},
		"the browser does not open": {signInAddress, func(s *signIn) { s.browserEnd = 1 }, contract.ExitFailed, true, "/usr/bin/open ended with status 1"},
		"a folder for everybody": {signInAddress, func(s *signIn) {
			if err := errors.Join(os.MkdirAll(s.path(".local/state"), 0o700), os.Chmod(s.path(".local/state"), 0o777)); err != nil { //nolint:gosec // that is the fault
				s.t.Fatal(err)
			}
		}, contract.ExitRefused, false, "nothing was opened or kept"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSignIn(t, "wait")
			args := s.start(tc.address)
			tc.change(s)
			r := s.at(t.Context(), s.recoveryHome, args...)
			if ExitCodeFor(r.err) != tc.code {
				t.Errorf("it ended with %v, want %d", r.err, tc.code)
			}
			says(t, r.stdout+r.stderr, tc.want)
			s.noSecret(r)
			s.nothingOpen()
			if got := s.read(t, "opened") != "(absent)"; got != tc.opened {
				t.Errorf("the browser opened: %t", got)
			}
		})
	}
}

// The hook and the fetch find the same address, whatever XDG_RUNTIME_DIR says in the one
// shell and in the other, and also when the folder of systemd comes in between.
func TestHookAndFetchAgreeOnTheFolder(t *testing.T) {
	for name, tc := range map[string]struct {
		hookSees, fetchSees string
		// before and between are whether systemd has made its folder.
		before, between bool
	}{
		"neither has the variable":           {"", "", true, true},
		"only the hook has it":               {"elsewhere", "", true, true},
		"only the fetch has it":              {"", "elsewhere", true, true},
		"both have another one":              {"elsewhere", "somewhere", true, true},
		"without a folder of systemd":        {"elsewhere", "", false, false},
		"the folder of systemd comes later":  {"", "elsewhere", false, true},
		"the variable names the real folder": {"run-user", "", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSignIn(t, "wait")
			make7 := func(dir string) {
				if err := os.MkdirAll(s.workstation.path(dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			see := func(dir string) {
				s.variables = map[string]string{"XDG_RUNTIME_DIR": ""}
				if dir != "" {
					s.variables["XDG_RUNTIME_DIR"] = s.workstation.path(dir)
				}
			}
			make7("elsewhere")
			make7("somewhere")
			if tc.before {
				make7("run-user")
			}
			see(tc.hookSees)
			args := s.start(signInAddress)
			if tc.between {
				make7("run-user")
			}
			see(tc.fetchSees)
			if r := s.at(t.Context(), s.workstation, cmdTunnel, cmdTunnelFetch, "--", args[len(args)-1]); r.err != nil || r.stdout != signInAddress+"\n" {
				t.Errorf("the fetch: %v, %q", r.err, r.stdout)
			}
			for _, dir := range []string{"elsewhere", "somewhere"} {
				if left, err := os.ReadDir(s.workstation.path(dir)); err != nil || len(left) != 0 {
					t.Errorf("something is in the folder of the variable: %v, %v", left, err)
				}
			}
		})
	}
}

// An address is handed over once, and not after its time.
func TestHookKeepsAnAddressForOneFetch(t *testing.T) {
	s := newSignIn(t, "wait")
	fetch := func(handle string) result {
		return s.at(t.Context(), s.workstation, cmdTunnel, cmdTunnelFetch, "--", handle)
	}
	args := s.start(signInAddress)
	handle := args[len(args)-1]
	if r := fetch(handle); r.err != nil || r.stdout != signInAddress+"\n" {
		t.Errorf("the first fetch: %v, %q", r.err, r.stdout)
	}
	if r := fetch(handle); r.err == nil || r.stdout != "" {
		t.Errorf("the second fetch: %v, %q", r.err, r.stdout)
	}
	args = s.start(signInAddress)
	s.late.Store(int64(time.Hour))
	if r := fetch(args[len(args)-1]); r.err == nil || r.stdout != "" {
		t.Errorf("a fetch after an hour: %v, %q", r.err, r.stdout)
	}
	if r := fetch("../../etc/passwd"); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Errorf("a path as a handle: %v", r.err)
	}
}

func TestTunnelRefusesWrongUse(t *testing.T) {
	s := newSignIn(t, "wait")
	for name, args := range map[string][]string{
		"no workstation":   {"auth", "--handle", someHandle},
		"no handle":        {"auth", "--host", "lab"},
		"an option":        {"auth", "--host", "-oProxyCommand=id", "--handle", someHandle},
		"another handle":   {"auth", "--host", "lab", "--handle", "x"},
		"too long":         {"auth", "--host", "lab", "--handle", someHandle, "--time-limit", "3601"},
		"no address":       {"hook", "--host", "lab"},
		"an open address":  {"hook", "--host", "lab", "--", plainAddress},
		"not a port":       {"close", "http"},
		"a system port":    {"close", "22"},
		"another record":   {"run-job", s.path("options.toml")},
		"no page":          {"open", "--host", "lab"},
		"no machine":       {"open", "8400"},
		"a page by name":   {"open", "--host", "lab", "http"},
		"a system page":    {"open", "--host", "lab", "80"},
		"an option as one": {"open", "--host", "-oProxyCommand=id", "8400"},
		"a page too long":  {"open", "--host", "lab", "--time-limit", "3601", "8400"},
		"an unknown word":  {"host"},
		"something behind": {"status", "now"},
	} {
		r := s.at(t.Context(), s.recoveryHome, append([]string{cmdTunnel}, args...)...)
		if ExitCodeFor(r.err) != contract.ExitRefused || r.stdout != "" {
			t.Errorf("%s: %v\n%s", name, r.err, r.stdout)
		}
		s.noSecret(r)
	}
	for name, tc := range map[string]struct {
		stdin string
		args  []string
	}{
		"a file":                 {"file:///etc/passwd\n", []string{"--host", "lab"}},
		"a script":               {"javascript:alert(1)\n", []string{"--host", "lab"}},
		"two addresses":          {plainAddress + "\n" + plainAddress + "\n", []string{"--host", "lab"}},
		"an address without end": {plainAddress + strings.Repeat("x", 100<<10), []string{"--host", "lab"}},
		"too short":              {plainAddress + "\n", []string{"--host", "lab", "--time-limit", "1"}},
		"no name":                {plainAddress + "\n", nil},
	} {
		s.stdin = tc.stdin
		r := s.at(t.Context(), s.workstation, append([]string{cmdTunnel, cmdTunnelHook}, tc.args...)...)
		if ExitCodeFor(r.err) != contract.ExitRefused || r.stdout != "" {
			t.Errorf("the hook with %s: %v\n%s", name, r.err, r.stdout)
		}
		s.noSecret(r)
	}
	s.stdin = ""
	// The refusal itself is JSON then.
	if r := s.at(t.Context(), s.recoveryHome, cmdTunnel, cmdTunnelAuth, "--host", "lab", "--handle", someHandle, "--json"); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Errorf("as JSON: %v", r.err)
	}
	if calls := s.runner.Calls(); len(calls) != 0 {
		t.Errorf("it started %q", calls)
	}
	opts := s.options(s.table.Spawn())
	opts.geteuid = func() int { return 0 }
	for _, args := range [][]string{{"hook", "--host", "lab"}, {"fetch", someHandle}, {"open", "--host", "lab", "8400"}, {"close", "8400"}, {"status"}} {
		if r := runCLIWithOpts(opts, append([]string{cmdTunnel}, args...)...); ExitCodeFor(r.err) != contract.ExitRefused || !strings.Contains(r.stderr, "not as root") {
			t.Errorf("%s as root: %v\n%s", args[0], r.err, r.stderr)
		}
	}
	says(t, s.at(t.Context(), s.recoveryHome, cmdTunnel, cmdTunnelClose, "8400").stdout, "No tunnel was recorded on port 8400, and none is open now.")
	if help := s.at(t.Context(), s.recoveryHome, cmdTunnel, "--help").stdout; strings.Contains(help, cmdTunnelJob) || !strings.Contains(help, cmdTunnelAuth) {
		t.Errorf("the help:\n%s", help)
	}
}

// Something is left of a tunnel after a crash. Status names it, the undo of the part
// too, and close cleans it up.
func TestWhatACrashLeftIsNamedAndClosed(t *testing.T) {
	s := newSignIn(t, "wait")
	s.ok(t, s.withOptions(applyTunnel...)...)
	dir := browsertunnel.RunDirs(s.home, "")[0]
	record := filepath.Join(dir, "tunnel-8400.json")
	if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(record, []byte("{"), 0o600)); err != nil {
		t.Fatal(err)
	}
	says(t, s.ok(t, cmdTunnel, cmdTunnelStatus), "Port 8400: wskit cannot tell whether it is open: its record is damaged.", "wskit tunnel close 8400")
	says(t, s.ok(t, revertTunnel...), "A tunnel on port 8400 has a record.", "wskit tunnel close 8400")
	says(t, s.ok(t, cmdTunnel, cmdTunnelClose, "8400"), "The tunnel on port 8400 is closed.")
	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record: %v", err)
	}
	if text := s.ok(t, revertTunnel...); strings.Contains(text, "8400") {
		t.Errorf("the undo still names a tunnel:\n%s", text)
	}
}

// Each system has its own service manager and its own way to see an open port.
func TestTunnelUsesTheManagerOfTheSystem(t *testing.T) {
	h := newTunnelHome(t, osLinuxName, "")
	for system, mac := range map[string]bool{osLinuxName: false, osMacOS: true} {
		h.tunnel.os = system
		run := tunnelRun{opts: h.options(h.table.Spawn())}
		run.host = run.opts.tunnelHost()
		c, err := run.client(h.home)
		if err != nil {
			t.Fatal(err)
		}
		launchd, isLaunchd := c.Supervisor.(browsertunnel.Launchd)
		systemd, isSystemd := c.Supervisor.(browsertunnel.Systemd)
		if isLaunchd != mac || isSystemd == mac {
			t.Errorf("on %s the job belongs to %T", system, c.Supervisor)
		}
		if command := append(launchd.Command, systemd.Command...); !slices.Equal(command, []string{h.path("bin/wskit"), cmdTunnel, cmdTunnelJob}) {
			t.Errorf("on %s the job is %q", system, command)
		}
		if _, isMac := c.Probe.(browsertunnel.MacProbe); isMac != mac {
			t.Errorf("on %s the port is read by %T", system, c.Probe)
		}
	}
}

// Status says what it knows, and that it does not know something.
func TestTunnelLines(t *testing.T) {
	problem := errors.New("no list")
	for state, want := range map[browsertunnel.Listening]string{
		browsertunnel.ListeningOwn:     "Port 8400: open to lab until ",
		browsertunnel.ListeningNot:     "Port 8400: not open, or just starting.",
		browsertunnel.ListeningMore:    "Port 8400: open to lab, and no list. Close it with `wskit tunnel close 8400`.",
		browsertunnel.ListeningUnknown: "Port 8400: wskit cannot tell whether it is open: no list. Close it with `wskit tunnel close 8400`.",
	} {
		says(t, tunnelLine(browsertunnel.Tunnel{Port: 8400, Alias: "lab", Listening: state, Problem: problem}), want)
	}
}
