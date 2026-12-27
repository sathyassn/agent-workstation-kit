package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/browsertunnel"
)

const (
	cmdTunnel       = "tunnel"
	cmdTunnelAuth   = "auth"
	cmdTunnelOpen   = "open"
	cmdTunnelStatus = "status"
	cmdTunnelClose  = "close"
	cmdTunnelHook   = "hook"
	cmdTunnelFetch  = browsertunnel.FetchWord
	cmdTunnelJob    = "run-job"

	flagTunnelHost   = "host"
	flagTunnelHandle = "handle"
	flagTunnelLimit  = "time-limit"

	browserEnv = "BROWSER="

	ruleTunnelAccount = "tunnel-runs-as-a-person"
	ruleOneForward    = "only-one-local-port"

	openTool    = "/usr/bin/open"
	xdgOpenTool = "/usr/bin/xdg-open"
	// browserStart is how long the command waits for the program that opens the
	// browser. Some of them stay until the browser ends.
	browserStart = 5 * time.Second
)

// tunnelHost is what the commands of the tunnel need from the machine. Tests replace
// it. A zero field is the real one.
type tunnelHost struct {
	os      string
	program string
	// runtimeDir is the folder of systemd for the account.
	runtimeDir string
	runner     platform.CommandRunner
	processes  browsertunnel.Processes
	environ    func() []string
	now        func() time.Time
	// client changes the client before its first use.
	client func(*browsertunnel.Client)
	// job runs one tunnel.
	job browsertunnel.Job
}

func (o Options) tunnelHost() tunnelHost {
	h := tunnelHost{}
	if o.tunnel != nil {
		h = *o.tunnel
	}
	if h.os == "" {
		h.os = partOS()
	}
	if h.runtimeDir == "" {
		h.runtimeDir = browsertunnel.RuntimeDir(h.os, os.Getuid())
	}
	if h.runner == nil {
		h.runner = platform.OSCommandRunner{}
	}
	if h.environ == nil {
		h.environ = os.Environ
	}
	if h.now == nil {
		h.now = time.Now
	}
	return h
}

// withProcesses fills in how this machine tells processes apart.
func (h tunnelHost) withProcesses() (tunnelHost, error) {
	if h.processes == nil {
		inspector, err := userProcessInspector()
		if err != nil {
			return h, err
		}
		var ok bool
		if h.processes, ok = inspector.(browsertunnel.Processes); !ok {
			return h, errors.New("this system cannot tell when a process started")
		}
	}
	if h.job.Processes == nil {
		h.job.Processes = h.processes
	}
	return h, nil
}

// newTunnelCommand returns the commands that a person and the hook of browser-tunnel
// use for one sign-in. None of them changes a setting.
func newTunnelCommand(opts Options, flags *sharedFlags) *cobra.Command {
	group := newGroupCommand(cmdTunnel, "Finish the sign-in of a remote program in your own browser")
	add := func(use, short, long string, args cobra.PositionalArgs, run func(tunnelRun, []string) error) *cobra.Command {
		cmd := &cobra.Command{Use: use, Short: short, Long: long, Args: args}
		cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
			if err := refuseJSON(flags, cmd); err != nil {
				return err
			}
			r, err := newTunnelRun(cmd, opts)
			if err != nil {
				return err
			}
			return tunnelError(run(r, args))
		})
		group.AddCommand(cmd)
		return cmd
	}

	var auth struct {
		host, handle string
		limit        int
	}
	cmd := add(cmdTunnelAuth, "Open a sign-in of a workstation in your own browser",
		"Run this on your own machine. The workstation prints the whole command. It fetches the address of the sign-in over SSH, "+
			"opens a tunnel for the answer if the sign-in needs one, and opens your browser. The tunnel listens only on this machine. "+
			"It closes when a connection to it was made and has ended, with Ctrl-C, and at the time limit.",
		cobra.NoArgs, func(r tunnelRun, _ []string) error {
			return r.auth(auth.host, auth.handle, time.Duration(auth.limit)*time.Second)
		})
	cmd.Flags().StringVar(&auth.host, flagTunnelHost, "", "the workstation, as SSH knows it")
	cmd.Flags().StringVar(&auth.handle, flagTunnelHandle, "", "the handle that the workstation printed")
	cmd.Flags().IntVar(&auth.limit, flagTunnelLimit, browsertunnel.DefaultTimeoutSeconds, "seconds after which the tunnel closes, from 30 to 3600")

	var page struct {
		host  string
		limit int
	}
	cmd = add(cmdTunnelOpen+" PORT", "Open a page of a workstation in your own browser",
		"Run this on your own machine. It opens a tunnel to a program that listens on PORT of the workstation, and opens its page in your browser. "+
			"The tunnel listens only on this machine. It closes with Ctrl-C, and at the time limit.",
		cobra.ExactArgs(1), func(r tunnelRun, args []string) error {
			return r.open(page.host, args[0], time.Duration(page.limit)*time.Second)
		})
	cmd.Flags().StringVar(&page.host, flagTunnelHost, "", "the workstation, as SSH knows it")
	cmd.Flags().IntVar(&page.limit, flagTunnelLimit, browsertunnel.DefaultTimeoutSeconds, "seconds after which the tunnel closes, from 30 to 3600")

	add(cmdTunnelStatus, "Show the open tunnels of this account", "", cobra.NoArgs, func(r tunnelRun, _ []string) error { return r.status() })
	add(cmdTunnelClose+" PORT", "Close the tunnel on a port of this machine", "", cobra.ExactArgs(1), func(r tunnelRun, args []string) error { return r.close(args[0]) })

	var hook struct {
		host  string
		limit int
	}
	// The function refuses an address among the arguments: cobra would repeat it.
	cmd = add(cmdTunnelHook, "Keep the address of a sign-in and print the command for your own machine",
		"The hook of browser-tunnel runs this on the workstation and writes the address to its standard input. It never prints the address.",
		cobra.ArbitraryArgs, func(r tunnelRun, args []string) error {
			if len(args) > 0 {
				return NewError(ClassUsage, fmt.Errorf("%w: give the address on standard input. Other accounts can read a command line", ErrUsage))
			}
			return r.hook(hook.host, time.Duration(hook.limit)*time.Second)
		})
	cmd.Flags().StringVar(&hook.host, flagTunnelHost, "", "the name of this workstation on your own machine")
	cmd.Flags().IntVar(&hook.limit, flagTunnelLimit, browsertunnel.DefaultTimeoutSeconds, "seconds for which the address is kept, from 30 to 3600")

	add(cmdTunnelFetch+" HANDLE", "Hand the address of a sign-in over, once",
		"`"+programName+" "+cmdTunnel+" "+cmdTunnelAuth+"` runs this on the workstation over SSH. It prints the address and deletes it.",
		cobra.ExactArgs(1), func(r tunnelRun, args []string) error { return r.fetch(args[0]) })

	add(cmdTunnelJob+" RECORD", "Hold one tunnel open until its time limit", "", cobra.ExactArgs(1), func(r tunnelRun, args []string) error {
		ctx, stop := signal.NotifyContext(r.cmd.Context(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		defer stop()
		return r.host.job.Run(ctx, args[0]) //nolint:wrapcheck // the errors name the tunnel
	}).Hidden = true
	return group
}

// tunnelError gives the errors of the tunnel their exit codes.
func tunnelError(err error) error {
	var known *Error
	switch {
	case err == nil || errors.As(err, &known):
		return err
	case errors.Is(err, browsertunnel.ErrOtherForwards), errors.Is(err, browsertunnel.ErrOpensMore), errors.Is(err, browsertunnel.ErrPortInUse):
		return NewRefusal(ruleOneForward, err)
	case errors.Is(err, context.Canceled):
		return NewError(ClassCancelled, err)
	}
	for _, usage := range []error{browsertunnel.ErrInvalidConfig, browsertunnel.ErrInvalidAlias, browsertunnel.ErrInvalidHandle, browsertunnel.ErrInvalidPort} {
		if errors.Is(err, usage) {
			return NewError(ClassUsage, err)
		}
	}
	return err
}

// tunnelRun is one command of the tunnel in the account that runs it.
type tunnelRun struct {
	cmd  *cobra.Command
	opts Options
	host tunnelHost
	// dirs are the folders for what lives as long as a sign-in. New files go into the
	// first one.
	dirs []string
}

func newTunnelRun(cmd *cobra.Command, opts Options) (tunnelRun, error) {
	r := tunnelRun{cmd: cmd, opts: opts, host: opts.tunnelHost()}
	if opts.effectiveUID() == 0 {
		return r, NewRefusal(ruleTunnelAccount, errors.New("a sign-in belongs to one account. Run this as that account, not as root"))
	}
	home := opts.Getenv(homeEnv)
	if !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return r, NewRefusal(ruleTunnelAccount, fmt.Errorf("this needs %s with the home folder of the account", homeEnv))
	}
	home, err := filepath.EvalSymlinks(home)
	if err != nil {
		return r, NewRefusal(ruleTunnelAccount, fmt.Errorf("find the home folder of the account: %w", err))
	}
	r.dirs = browsertunnel.RunDirs(home, r.host.runtimeDir)
	if r.host, err = r.host.withProcesses(); err != nil {
		return r, fmt.Errorf("prepare the tunnel: %w", err)
	}
	return r, nil
}

// closed refuses a folder in which others could put files of their own.
func (r tunnelRun) closed() error {
	if reason := unsafeFolders(r.dirs[0]); reason != "" {
		return NewRefusal(ruleLooseFolders, fmt.Errorf("nothing was opened or kept: %s", reason))
	}
	return nil
}

func (r tunnelRun) say(lines ...string) error {
	if _, err := io.WriteString(r.cmd.OutOrStdout(), strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("write the answer: %w", err)
	}
	return nil
}

// client is the tunnel in the folder dir.
func (r tunnelRun) client(dir string) (*browsertunnel.Client, error) {
	program := r.host.program
	if program == "" {
		var err error
		if program, err = os.Executable(); err != nil {
			return nil, fmt.Errorf("find the program %s: %w", programName, err)
		}
	}
	env := browsertunnel.EnvForSSH(r.opts.Getenv)
	job := []string{program, cmdTunnel, cmdTunnelJob}
	c := &browsertunnel.Client{
		RunDir: dir, Env: env, Settings: sshSettings(r.host.runner, env, r.opts.Stderr), FetchURL: r.fetchOver(env), OpenBrowser: r.openBrowser,
		Processes: r.host.processes, Now: r.host.now, OnEvent: r.tell,
	}
	if r.host.os == osMacOS {
		c.Supervisor = browsertunnel.Launchd{Runner: r.host.runner, UID: os.Getuid(), Command: job, Dir: dir}
		c.Probe = browsertunnel.MacProbe{Host: platform.HostReader{Runner: r.host.runner}}
	} else {
		if bus := r.opts.Getenv("DBUS_SESSION_BUS_ADDRESS"); bus != "" {
			env = append(slices.Clone(env), "DBUS_SESSION_BUS_ADDRESS="+bus)
		}
		c.Supervisor = browsertunnel.Systemd{Runner: r.host.runner, Command: job, Env: env}
		c.Probe = browsertunnel.ProcProbe{}
	}
	if r.host.client != nil {
		r.host.client(c)
	}
	return c, nil
}

// tell says what a person must know while the tunnel is open. The tunnel stays open then,
// so it also says how it closes.
func (r tunnelRun) tell(ev browsertunnel.TunnelEvent) {
	text := ""
	switch ev.Name {
	case browsertunnel.EventPortUnknown:
		text = "The check whether the tunnel still listens only for this machine failed: " + ev.Detail + ". The tunnel stays open for now."
	case browsertunnel.EventConnectionsUnknown:
		text = "The check who is connected to the tunnel failed: " + ev.Detail + ". So the tunnel does not close by itself after the sign-in."
	default:
		return
	}
	// A terminal that takes no text is no reason to leave the tunnel alone.
	_, _ = io.WriteString(r.cmd.ErrOrStderr(), text+" It closes at its time limit at the latest. Ctrl-C closes it now.\n")
}

// sshSettings asks ssh itself which settings it would use. That opens nothing.
func sshSettings(runner platform.CommandRunner, env []string, stderr io.Writer) browsertunnel.SettingsReader {
	return func(ctx context.Context, args []string) (string, error) {
		res, err := runner.Run(ctx, platform.ExecSpec{Argv: append([]string{browsertunnel.SSHProgram, "-G"}, args...), Env: env, Stderr: stderr})
		if err != nil {
			return "", fmt.Errorf("ask ssh: %w", err)
		}
		if res.ExitCode != 0 {
			return "", fmt.Errorf("`ssh -G` ended with %d", res.ExitCode)
		}
		return res.Stdout, nil
	}
}

// fetchOver fetches the address of a sign-in over SSH. ssh can ask for a passphrase at
// the terminal. The address goes only to this program.
func (r tunnelRun) fetchOver(env []string) browsertunnel.URLFetcher {
	return func(ctx context.Context, alias, handle string) (string, error) {
		argv := []string{browsertunnel.SSHProgram, "-T"}
		for _, option := range []string{
			"ClearAllForwardings=yes", "ForwardAgent=no", "ForwardX11=no", "PermitLocalCommand=no", "ControlMaster=no",
			"ControlPath=none", "RemoteCommand=none", "Tunnel=no", "ConnectTimeout=20",
		} {
			argv = append(argv, "-o", option)
		}
		argv = append(argv, alias, browsertunnel.HookFilename, cmdTunnelFetch, handle)
		res, err := r.host.runner.Run(ctx, platform.ExecSpec{Argv: argv, Env: env, Stderr: r.opts.Stderr})
		if err != nil {
			return "", fmt.Errorf("start ssh: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("connect to %s: %w", alias, err)
		}
		if res.ExitCode != 0 {
			return "", fmt.Errorf("%s did not hand it over, and ssh ended with status %d. Start the sign-in there again, and check that `ssh %s true` works", alias, res.ExitCode, alias)
		}
		// A startup file of the shell there can print something before.
		lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
		return strings.TrimSpace(lines[len(lines)-1]), nil
	}
}

// openBrowser shows who asks for the sign-in, and opens the page. In a session over
// SSH, BROWSER can name the hook of this part, which would only print a command.
func (r tunnelRun) openBrowser(ctx context.Context, address string) error {
	who, err := browsertunnel.SignInHost(address)
	if err != nil {
		return err //nolint:wrapcheck // it says what is wrong with the address
	}
	if err := r.say("Opening the sign-in of " + who + " in your browser."); err != nil {
		return err
	}
	return r.startBrowser(ctx, address)
}

func (r tunnelRun) startBrowser(ctx context.Context, address string) error {
	tool := xdgOpenTool
	if r.host.os == osMacOS {
		tool = openTool
	}
	env := slices.DeleteFunc(slices.Clone(r.host.environ()), func(v string) bool { return strings.HasPrefix(v, browserEnv) })
	type answer struct {
		res platform.ExecResult
		err error
	}
	done := make(chan answer, 1)
	go func() {
		// Its own group and no end with this command: Ctrl-C must not close the browser.
		res, err := r.host.runner.Run(context.WithoutCancel(ctx), platform.ExecSpec{Argv: []string{tool, address}, Env: env, NoCapture: true, Group: true})
		done <- answer{res, err}
	}()
	select {
	case a := <-done:
		if a.err != nil {
			return fmt.Errorf("start %s: %w", tool, a.err)
		}
		if a.res.ExitCode != 0 {
			return fmt.Errorf("%s ended with status %d", tool, a.res.ExitCode)
		}
	case <-time.After(browserStart):
	case <-ctx.Done():
		return fmt.Errorf("open the browser: %w", ctx.Err())
	}
	return nil
}

func (r tunnelRun) auth(alias, handle string, limit time.Duration) error {
	if alias == "" || handle == "" {
		return NewError(ClassUsage, fmt.Errorf("%w: give --%s and --%s, as the workstation printed them", ErrUsage, flagTunnelHost, flagTunnelHandle))
	}
	if err := r.closed(); err != nil {
		return err
	}
	c, err := r.client(r.dirs[0])
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(r.cmd.Context(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	res, err := c.Auth(ctx, alias, handle, limit)
	if err != nil {
		return err //nolint:wrapcheck // the errors name the step
	}
	if !res.ForwardOpened {
		return r.say("This sign-in needs no tunnel. Go on in the browser.")
	}
	reason, why, err := r.hold(ctx, c, alias, res.Port,
		fmt.Sprintf("It closes when a connection to this port was made and has ended, or after %d seconds. Ctrl-C closes it now.", int(limit/time.Second)))
	if err != nil {
		return err
	}
	// This machine sees that somebody connected, and nothing of what the program there made
	// of it.
	outcome := "The program on " + alias + " says whether the sign-in worked"
	switch reason {
	case browsertunnel.ReasonConnectionEnded:
		return r.say(fmt.Sprintf("A connection to port %d of this machine was made and has ended, and the tunnel is closed.", res.Port), outcome+".")
	case browsertunnel.ReasonDeadline:
		return fmt.Errorf("the time limit of %d seconds is over, and the tunnel is closed. %s. If it did not, start the sign-in there again", int(limit/time.Second), outcome)
	case browsertunnel.ReasonSSHExit:
		return fmt.Errorf("the connection to %s ended, and the tunnel is closed.%s %s. If it did not, start the sign-in there again", alias, why, outcome)
	case browsertunnel.ReasonOpensMore:
		return openedMore(why)
	default:
		return NewError(ClassCancelled, fmt.Errorf("the tunnel is closed. %s", outcome))
	}
}

func openedMore(what string) error {
	return NewRefusal(ruleOneForward, errors.New("the tunnel is closed."+what))
}

// hold says that the tunnel is open and how it closes, and waits until it is closed.
// why is a sentence for a message, or empty.
func (r tunnelRun) hold(ctx context.Context, c *browsertunnel.Client, alias string, port int, closes string) (reason, why string, err error) {
	if err := r.say(fmt.Sprintf("A tunnel to %s is open on port %d of this machine, for this machine only.", alias, port), closes); err != nil {
		return "", "", errors.Join(err, c.Close(ctx, port))
	}
	reason, detail, err := c.Wait(ctx, port)
	if err != nil {
		return "", "", err //nolint:wrapcheck // it says that the tunnel can still be open
	}
	if detail != "" {
		detail = " " + strings.TrimSuffix(detail, ".") + "."
	}
	return reason, detail, nil
}

// open shows a page of a program on the workstation. Nothing is fetched there first.
func (r tunnelRun) open(alias, text string, limit time.Duration) error {
	if alias == "" {
		return NewError(ClassUsage, fmt.Errorf("%w: give --%s with the name of the workstation", ErrUsage, flagTunnelHost))
	}
	port, err := tunnelPort(text)
	if err != nil {
		return err
	}
	if err := r.closed(); err != nil {
		return err
	}
	c, err := r.client(r.dirs[0])
	if err != nil {
		return err
	}
	c.OpenBrowser = func(ctx context.Context, address string) error {
		if err := r.say("Opening " + address + " in your browser."); err != nil {
			return err
		}
		return r.startBrowser(ctx, address)
	}
	ctx, stop := signal.NotifyContext(r.cmd.Context(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := c.Open(ctx, alias, port, limit); err != nil {
		return err //nolint:wrapcheck // the errors name the step
	}
	seconds := int(limit / time.Second)
	reason, why, err := r.hold(ctx, c, alias, port, fmt.Sprintf("It closes after %d seconds at the latest. Ctrl-C closes it now.", seconds))
	if err != nil {
		return err
	}
	switch reason {
	case browsertunnel.ReasonDeadline:
		return r.say(fmt.Sprintf("The time limit of %d seconds is over, and the tunnel is closed.", seconds))
	case browsertunnel.ReasonSSHExit:
		return fmt.Errorf("the connection to %s ended, and the tunnel is closed.%s", alias, why)
	case browsertunnel.ReasonOpensMore:
		return openedMore(why)
	case browsertunnel.ReasonCancelled:
		return NewError(ClassCancelled, errors.New("the tunnel is closed"))
	default:
		return r.say("The tunnel is closed.")
	}
}

func tunnelPort(text string) (int, error) {
	port, err := strconv.Atoi(text)
	if err != nil {
		return 0, NewError(ClassUsage, fmt.Errorf("%w: %q is not a port", ErrUsage, text))
	}
	return port, nil
}

func (r tunnelRun) status() error {
	var lines []string
	for _, dir := range r.dirs {
		c, err := r.client(dir)
		if err != nil {
			return err
		}
		tunnels, err := c.Tunnels(r.cmd.Context())
		if err != nil {
			return err //nolint:wrapcheck // it names the folder
		}
		for _, t := range tunnels {
			lines = append(lines, tunnelLine(t))
		}
	}
	if len(lines) == 0 {
		lines = []string{"No tunnel is open."}
	}
	return r.say(lines...)
}

func tunnelLine(t browsertunnel.Tunnel) string {
	closeIt := fmt.Sprintf("`%s %s %s %d`", programName, cmdTunnel, cmdTunnelClose, t.Port)
	switch t.Listening {
	case browsertunnel.ListeningOwn:
		return fmt.Sprintf("Port %d: open to %s until %s at the latest.", t.Port, t.Alias, t.Deadline.In(time.Local).Format(time.TimeOnly))
	case browsertunnel.ListeningNot:
		return fmt.Sprintf("Port %d: not open, or just starting. If it stays like this, clean up with %s.", t.Port, closeIt)
	case browsertunnel.ListeningMore:
		return fmt.Sprintf("Port %d: open to %s, and %v. Close it with %s.", t.Port, t.Alias, t.Problem, closeIt)
	case browsertunnel.ListeningUnknown:
	}
	return fmt.Sprintf("Port %d: wskit cannot tell whether it is open: %v. Close it with %s.", t.Port, t.Problem, closeIt)
}

// close also stops the job of a port without a record, because the name of the job
// follows from the port.
func (r tunnelRun) close(text string) error {
	port, err := tunnelPort(text)
	if err != nil {
		return err
	}
	had := false
	for _, dir := range r.dirs {
		ports, err := browsertunnel.RecordedPorts(dir)
		if err != nil {
			return err //nolint:wrapcheck // it names the folder
		}
		had = had || slices.Contains(ports, port)
		c, err := r.client(dir)
		if err != nil {
			return err
		}
		if err := c.Close(r.cmd.Context(), port); err != nil {
			return err //nolint:wrapcheck // it says that the tunnel can still be open
		}
	}
	if !had {
		return r.say(fmt.Sprintf("No tunnel was recorded on port %d, and none is open now.", port))
	}
	return r.say(fmt.Sprintf("The tunnel on port %d is closed.", port))
}

// hook reads the address from standard input, because every account of the machine can
// read a command line.
func (r tunnelRun) hook(alias string, limit time.Duration) error {
	if err := browsertunnel.ValidateTimeLimit(limit); err != nil {
		return err //nolint:wrapcheck // it names the bounds
	}
	if err := r.closed(); err != nil {
		return err
	}
	// More than the longest address is read, so that a longer one is refused and not cut.
	address, err := io.ReadAll(io.LimitReader(r.cmd.InOrStdin(), 2*browsertunnel.MaxURLBytes))
	if err != nil {
		return fmt.Errorf("read the address of the sign-in: %w", err)
	}
	out, err := browsertunnel.NewHandleStore(r.dirs[0]).Hook(alias, string(address), limit, r.host.now())
	if err != nil {
		return fmt.Errorf("keep the address of the sign-in: %w", err)
	}
	return r.say(out.HandoverLine, out.SignalLine)
}

func (r tunnelRun) fetch(handle string) error {
	var err error
	for _, dir := range r.dirs {
		var address string
		if address, err = browsertunnel.NewHandleStore(dir).Fetch(handle, r.host.now()); err == nil {
			return r.say(address)
		}
		if !errors.Is(err, browsertunnel.ErrHandleNotFound) {
			break
		}
	}
	return err //nolint:wrapcheck // it says what is wrong with the handle
}

// openTunnelPorts are the ports with a record in the account with this home folder.
func openTunnelPorts(home string) ([]int, error) {
	var ports []int
	for _, dir := range browsertunnel.RunDirs(home, browsertunnel.RuntimeDir(partOS(), os.Getuid())) {
		found, err := browsertunnel.RecordedPorts(dir)
		if err != nil {
			return nil, fmt.Errorf("look for open tunnels: %w", err)
		}
		ports = append(ports, found...)
	}
	return ports, nil
}
