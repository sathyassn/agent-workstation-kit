package browsertunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	tunnelSchemaVersion = 1
	// cleanupTime bounds the steps that close a tunnel. They also run after the
	// command was cancelled.
	cleanupTime = 40 * time.Second
	// quietTime follows the last connection before the tunnel closes: a page can load more.
	quietTime = 3 * time.Second
	// checkTime is how often Wait looks at the sockets of this machine.
	checkTime = time.Second
	// overtime is how long Wait lets the job close the tunnel by itself.
	overtime = 10 * time.Second
)

// Event names defined by SPC-002.
const (
	EventForwardReady  = "tunnel.forward_ready"
	EventBrowserOpened = "tunnel.browser_opened"
	// EventConnectionEnded means that somebody on this machine connected to the port, and
	// that no connection is left. It does not say what went through.
	EventConnectionEnded = "tunnel.connection_ended"
	// EventPortUnknown means that nobody can tell now whether ssh still listens.
	EventPortUnknown = "tunnel.port_unknown"
	// EventConnectionsUnknown means that the connections to the port cannot be seen.
	EventConnectionsUnknown = "tunnel.connections_unknown"
	EventClosed             = "tunnel.closed"
)

// Reasons why a tunnel closed.
const (
	ReasonConnectionEnded = "connection ended"
	// ReasonOpensMore means that ssh began to listen somewhere else too.
	ReasonOpensMore = "opens more"
	ReasonDeadline  = "deadline"
	ReasonClose     = "close"
	ReasonCancelled = "cancelled"
	ReasonSSHExit   = "ssh exit"
	// ReasonClientGone means that the command of the person ended without closing it.
	ReasonClientGone = "client gone"
)

// TunnelEvent is emitted by the client tunnel lifecycle.
type TunnelEvent struct {
	Name   string
	Port   int
	Reason string
	// Detail says what failed, for the two events that something is unknown.
	Detail string
}

// TunnelRecord is the 0600 JSON record persisted before launching the supervisor
// job so a crash between launch and acknowledgement can be cleaned up (SPC-002).
// The job reads it and builds its own command for ssh.
type TunnelRecord struct {
	SchemaVersion int `json:"schema_version"`
	Forward
	Alias    string    `json:"alias"`
	JobName  string    `json:"job_name"`
	Deadline time.Time `json:"deadline"`
	// Page is set for a tunnel of Open, which stays through the connections of a page.
	Page bool `json:"page,omitempty"`
	// Env is the environment for ssh, such as the socket of the person's SSH agent.
	Env []string `json:"env,omitempty"`
}

// AckRecord is the 0600 JSON acknowledgement written by the supervisor job
// BEFORE starting ssh (EPC-006 AC-8, SPC-002). It records only the job name
// and exact deadline; the ssh process is reported separately in PIDRecord after
// ssh starts.
type AckRecord struct {
	SchemaVersion int       `json:"schema_version"`
	JobName       string    `json:"job_name"`
	Deadline      time.Time `json:"deadline"`
}

// PIDRecord is the 0600 JSON report written by the supervisor job AFTER ssh
// starts so the client can probe local socket ownership by PID (EPC-006 AC-2).
type PIDRecord struct {
	SchemaVersion int    `json:"schema_version"`
	JobName       string `json:"job_name"`
	// SSH also holds the start time, because the system gives a number away again.
	SSH platform.ProcessIdentity `json:"ssh"`
}

// EndRecord is what the job leaves when ssh has ended.
type EndRecord struct {
	SchemaVersion int    `json:"schema_version"`
	JobName       string `json:"job_name"`
	Reason        string `json:"reason"`
	// Detail is a sentence for the person: the last thing that ssh said, in plain ASCII, or
	// what went wrong in the job.
	Detail string `json:"detail,omitempty"`
}

// SupervisorSpec describes a tunnel supervisor job (systemd user unit on Linux
// or launchd agent job on macOS).
type SupervisorSpec struct {
	JobName    string
	Deadline   time.Time
	Timeout    time.Duration
	RecordFile string
	AckFile    string
	PIDFile    string
	LogFile    string
}

// Supervisor abstracts the OS user service manager (systemd --user / launchd)
// that owns each tunnel's lifetime and enforces the deadline watchdog even if
// the client process dies (EPC-006 AC-3, AC-8).
type Supervisor interface {
	JobName(port int) string
	Start(ctx context.Context, spec SupervisorSpec) error
	// Stop returns only when the job has ended. A job that is not there is no error.
	Stop(ctx context.Context, jobName string) error
	Alive(ctx context.Context, jobName string) (bool, error)
}

// PortAvailabilityChecker checks whether a loopback port is free before
// launching a forward (EPC-006 AC-4).
type PortAvailabilityChecker interface {
	// PortAvailable returns the loopback addresses that this machine has. free is false
	// when somebody uses the port on one of them.
	PortAvailable(port int) (addresses []string, free bool)
}

// DefaultPortChecker probes real TCP bind availability on both loopback addresses.
type DefaultPortChecker struct{}

// PortAvailable fails closed if either loopback family is in use (SPC-002 AC-4).
func (DefaultPortChecker) PortAvailable(port int) (addresses []string, free bool) {
	return portFree(port, net.Listen, func(network, addr string) (net.Conn, error) {
		return net.DialTimeout(network, addr, time.Second)
	})
}

// portFree also asks whether somebody answers: on a Mac, a port stays free for one
// address while a program listens on it for all of them. An address that this machine does
// not have is left out, such as the one of IPv6 on a machine without it.
func portFree(port int, listen func(network, addr string) (net.Listener, error), dial func(network, addr string) (net.Conn, error)) (addresses []string, free bool) {
	for _, pair := range [][2]string{{"tcp4", LoopbackIPv4}, {networkIPv6, LoopbackIPv6}} {
		network, at := pair[0], FormatHostPort(pair[1], port)
		if conn, err := dial(network, at); err == nil {
			_ = conn.Close()
			return nil, false
		}
		ln, err := listen(network, at)
		if err != nil && slices.ContainsFunc(
			[]error{syscall.EADDRNOTAVAIL, syscall.EAFNOSUPPORT, syscall.EPROTONOSUPPORT}, func(e error) bool { return errors.Is(err, e) }) {
			continue
		}
		if err != nil {
			return nil, false
		}
		_ = ln.Close()
		addresses = append(addresses, pair[1])
	}
	return addresses, true
}

// URLFetcher retrieves a sign-in URL from the workstation over SSH.
type URLFetcher func(ctx context.Context, alias, handle string) (string, error)

// BrowserOpener opens a URL in the client's local browser.
type BrowserOpener func(ctx context.Context, targetURL string) error

// SettingsReader returns the settings that ssh would use with args, one per line,
// as `ssh -G` prints them.
type SettingsReader func(ctx context.Context, args []string) (string, error)

// forwardArgs are the options of ssh for one tunnel. What the person's own settings
// say about the same options does not count.
func forwardArgs(f Forward, alias string) ([]string, error) {
	if err := ValidateAlias(alias); err != nil {
		return nil, err
	}
	if err := f.validate(); err != nil {
		return nil, err
	}
	args := []string{
		"-N", "-T",
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "ControlPersist=no",
		"-o", "GatewayPorts=no",
		"-o", "ForwardAgent=no",
		"-o", "ForwardX11=no",
		"-o", "PermitLocalCommand=no",
		"-o", "RemoteCommand=none",
		"-o", "Tunnel=no",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
	}
	for _, addr := range f.Listen {
		args = append(args, "-L", FormatHostPort(addr, f.Port)+":"+FormatHostPort(f.Target, f.Port))
	}
	return append(args, alias), nil
}

// BuildSSHArgs returns the arguments of ssh (no shell interpolation).
func BuildSSHArgs(f Forward, alias, logFile string) ([]string, error) {
	args, err := forwardArgs(f, alias)
	if err != nil {
		return nil, err
	}
	if err := validateNoControlChars(logFile); err != nil || logFile == "" {
		return nil, fmt.Errorf("%w: invalid ssh log file path", ErrInvalidConfig)
	}
	return append([]string{"-v", "-E", logFile}, args...), nil
}

func validateNoControlChars(s string) error {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return fmt.Errorf("contains control character")
		}
	}
	return nil
}

// CheckOnlyForward reads the settings that ssh prints with -G. An option on the
// command line does not take a forward of the person's settings away, so ssh would
// open that one too, and it can listen for everybody.
func CheckOnlyForward(settings string, f Forward) error {
	missing := map[string]bool{}
	for _, addr := range f.Listen {
		missing[fmt.Sprintf("[%s]:%d [%s]:%d", addr, f.Port, f.Target, f.Port)] = true
	}
	for _, line := range splitLines(settings) {
		key, value, _ := cutSpace(line)
		switch key {
		case "localforward":
			if !missing[value] {
				return fmt.Errorf("%w: they have LocalForward %s", ErrOtherForwards, strconv.QuoteToASCII(value))
			}
			delete(missing, value)
		case "remoteforward", "dynamicforward":
			return fmt.Errorf("%w: they have %s %s", ErrOtherForwards, key, strconv.QuoteToASCII(value))
		case "tunnel", "gatewayports", "permitlocalcommand", "forwardagent", "forwardx11", "controlmaster":
			if value != "no" && value != "false" {
				return fmt.Errorf("%w: ssh reads %s as %s", ErrOtherForwards, key, strconv.QuoteToASCII(value))
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: ssh does not name every forward of the tunnel", ErrOtherForwards)
	}
	return nil
}

// Client orchestrates SPC-002 tunnel lifecycle on the client machine.
type Client struct {
	RunDir       string
	Supervisor   Supervisor
	Probe        SocketProbe
	Processes    Processes
	PortChecker  PortAvailabilityChecker
	Settings     SettingsReader
	FetchURL     URLFetcher
	OpenBrowser  BrowserOpener
	AckTimeout   time.Duration
	ReadyTimeout time.Duration
	PollInterval time.Duration
	// Quiet is how long nobody is connected after a connection before Wait closes the
	// tunnel. Zero is three seconds.
	Quiet time.Duration
	// Check is how often Wait looks at the sockets of this machine. Zero is one second.
	Check time.Duration
	// Env is the environment for ssh.
	Env     []string
	Now     func() time.Time
	OnEvent func(TunnelEvent)

	lockMu sync.Mutex
	locks  map[int]*os.File
	// before are, for each port, the connections that were over when the browser opened.
	before map[int]map[string]bool
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now().UTC()
}

func (c *Client) emit(ev TunnelEvent) {
	if c.OnEvent != nil {
		c.OnEvent(ev)
	}
}

func orDefault(d, fallback time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return fallback
}

func (c *Client) pollInterval() time.Duration { return orDefault(c.PollInterval, 50*time.Millisecond) }

// AuthResult reports the outcome of Client.Auth.
type AuthResult struct {
	ForwardOpened bool
	Port          int
	Listen        []string
	JobName       string
	URLOpened     bool
}

// Auth executes the SPC-002 client sign-in flow:
//  1. Fetches the sign-in URL over SSH (never printing it).
//  2. Parses redirect_uri; if non-loopback, opens browser directly with NO forward (AC-1).
//  3. Otherwise opens a loopback-only supervised forward with per-port lock,
//     acknowledgement gate before ssh, and dual-signal spoof-proof readiness (AC-2, AC-4, AC-8).
//
// A tunnel that Auth opened stays open until Wait or Close, or until its time limit.
func (c *Client) Auth(ctx context.Context, alias, handle string, ttl time.Duration) (AuthResult, error) {
	if err := ValidateAlias(alias); err != nil {
		return AuthResult{}, err
	}
	if err := ValidateHandle(handle); err != nil {
		return AuthResult{}, err
	}
	if err := ValidateTimeLimit(ttl); err != nil {
		return AuthResult{}, err
	}
	if c.FetchURL == nil || c.OpenBrowser == nil {
		return AuthResult{}, fmt.Errorf("%w: FetchURL and OpenBrowser are required", ErrInvalidConfig)
	}
	authURL, err := c.FetchURL(ctx, alias, handle)
	if err != nil {
		return AuthResult{}, fmt.Errorf("fetch the sign-in address: %w", err)
	}
	redir, err := ParseRedirectURI(authURL)
	if err != nil {
		return AuthResult{}, err
	}
	if !redir.NeedsForward {
		if err := c.OpenBrowser(ctx, authURL); err != nil {
			return AuthResult{}, fmt.Errorf("open the browser: %w", err)
		}
		c.emit(TunnelEvent{Name: EventBrowserOpened, Port: 0})
		return AuthResult{ForwardOpened: false, URLOpened: true}, nil
	}

	rec, err := c.openSupervisedForward(ctx, alias, redir.Forward, ttl, false)
	if err != nil {
		return AuthResult{}, err
	}
	if err := c.OpenBrowser(ctx, authURL); err != nil {
		return AuthResult{}, errors.Join(fmt.Errorf("open the browser: %w", err), c.Close(ctx, redir.Port))
	}
	c.emit(TunnelEvent{Name: EventBrowserOpened, Port: redir.Port})
	return AuthResult{
		ForwardOpened: true,
		Port:          redir.Port,
		Listen:        rec.Listen,
		JobName:       rec.JobName,
		URLOpened:     true,
	}, nil
}

// Open opens the page of a program that listens on port of the workstation. The tunnel
// is like the one of a sign-in, but it stays until Wait or Close ends it, or until its
// time limit, however many connections the page makes.
func (c *Client) Open(ctx context.Context, alias string, port int, ttl time.Duration) error {
	if err := ValidateAlias(alias); err != nil {
		return err
	}
	if err := ValidatePort(port); err != nil {
		return err
	}
	if err := ValidateTimeLimit(ttl); err != nil {
		return err
	}
	if c.OpenBrowser == nil {
		return fmt.Errorf("%w: OpenBrowser is required", ErrInvalidConfig)
	}
	// The program there can listen on either address. The browser here gets one of them.
	f := Forward{Listen: []string{LoopbackIPv4}, Target: LoopbackHost, Port: port}
	if _, err := c.openSupervisedForward(ctx, alias, f, ttl, true); err != nil {
		return err
	}
	if err := c.OpenBrowser(ctx, schemeHTTP+"://"+FormatHostPort(LoopbackIPv4, port)+"/"); err != nil {
		return errors.Join(fmt.Errorf("open the browser: %w", err), c.Close(ctx, port))
	}
	c.emit(TunnelEvent{Name: EventBrowserOpened, Port: port})
	return nil
}

// Close stops the supervisor job for port and cleans up its record and lock.
func (c *Client) Close(ctx context.Context, port int) error {
	return c.closeWith(ctx, port, ReasonClose)
}

func (c *Client) closeWith(ctx context.Context, port int, reason string) error {
	if err := ValidatePort(port); err != nil {
		return err
	}
	if err := c.stopJob(ctx, port); err != nil {
		return err
	}
	c.releasePortLock(port)
	c.emit(TunnelEvent{Name: EventClosed, Port: port, Reason: reason})
	return nil
}

// stopJob ends the job of port and removes its files. It also works when ctx has
// ended, or a cancelled command would leave the tunnel open. The files stay while
// the job may still run, because nobody would find it without them.
func (c *Client) stopJob(ctx context.Context, port int) error {
	if c.Supervisor != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTime)
		defer cancel()
		name := c.Supervisor.JobName(port)
		if err := c.Supervisor.Stop(ctx, name); err != nil {
			return fmt.Errorf("the tunnel on port %d may still be open, because its job %s was not stopped. Run `wskit tunnel close %d`: %w", port, name, port, err)
		}
	}
	return filesOf(c.RunDir, port).remove()
}

// RecoverStaleJob handles a crash between supervisor launch and acknowledgement:
// if a stale record exists for port, it fails closed on Alive errors, stops any
// live recorded job first, and only then removes the record (SPC-002:130-132).
// The name of the job follows from the port, so a damaged record does not matter.
func (c *Client) RecoverStaleJob(ctx context.Context, port int) error {
	if _, err := os.Lstat(filesOf(c.RunDir, port).record); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("look for an earlier tunnel: %w", err)
	}
	if c.Supervisor == nil {
		return fmt.Errorf("%w: there is no service manager to ask about an earlier tunnel", ErrInvalidConfig)
	}
	name := c.Supervisor.JobName(port)
	alive, err := c.Supervisor.Alive(ctx, name)
	if err != nil {
		return fmt.Errorf("check stale tunnel job %s: %w", name, err)
	}
	if alive {
		return c.stopJob(ctx, port)
	}
	return filesOf(c.RunDir, port).remove()
}

// checkForward asks ssh whether it would open f and nothing else.
func (c *Client) checkForward(ctx context.Context, f Forward, alias string) error {
	args, err := forwardArgs(f, alias)
	if err != nil {
		return err
	}
	settings, err := c.Settings(ctx, args)
	if err != nil {
		return fmt.Errorf("read your SSH settings for %s: %w", alias, err)
	}
	return CheckOnlyForward(settings, f)
}

func (c *Client) openSupervisedForward(ctx context.Context, alias string, f Forward, ttl time.Duration, page bool) (_ TunnelRecord, err error) {
	none, port := TunnelRecord{}, f.Port
	if c.Supervisor == nil || c.Probe == nil || c.Processes == nil || c.Settings == nil {
		return none, fmt.Errorf("%w: Supervisor, Probe, Processes and Settings are required", ErrInvalidConfig)
	}
	if err := ensureSecureRunDir(c.RunDir); err != nil {
		return none, err
	}
	if err := c.checkForward(ctx, f, alias); err != nil {
		return none, err
	}

	// Per-port flock: concurrent opens of the same port are refused (AC-4),
	// and kernel releases the lock automatically on process crash.
	if err := c.acquirePortLock(port); err != nil {
		return none, err
	}
	defer func() {
		if err != nil {
			c.releasePortLock(port)
		}
	}()

	if err := c.RecoverStaleJob(ctx, port); err != nil {
		return none, err
	}

	checker := c.PortChecker
	if checker == nil {
		checker = DefaultPortChecker{}
	}
	here, free := checker.PortAvailable(port)
	if !free {
		return none, fmt.Errorf("%w: another program on this machine uses port %d, and the tunnel needs the same one. End that program and start again", ErrPortInUse, port)
	}
	// ssh ends when it cannot listen on one of its addresses, so it gets only those that
	// this machine has.
	f.Listen = slices.DeleteFunc(slices.Clone(f.Listen), func(addr string) bool { return !slices.Contains(here, addr) })
	if len(f.Listen) == 0 {
		return none, fmt.Errorf("%w: this machine does not have the address %s that the sign-in goes back to", ErrInvalidConfig, f.Target)
	}

	// What an earlier tunnel left would answer for this one.
	files := filesOf(c.RunDir, port)
	if err := files.remove(); err != nil {
		return none, err
	}
	jobName := c.Supervisor.JobName(port)
	deadline := c.now().Add(ttl).UTC()
	rec := TunnelRecord{
		SchemaVersion: tunnelSchemaVersion, Forward: f, Alias: alias, JobName: jobName, Deadline: deadline, Page: page, Env: c.Env,
	}
	if err := writeJSONSynced(files.record, rec); err != nil {
		return none, err
	}
	// The job can run although its start failed, so it is stopped in any case.
	defer func() {
		if err != nil {
			err = errors.Join(err, c.stopJob(ctx, port))
		}
	}()
	spec := SupervisorSpec{
		JobName: jobName, Deadline: deadline, Timeout: ttl,
		RecordFile: files.record, AckFile: files.ack, PIDFile: files.pid, LogFile: files.log,
	}
	if err := c.Supervisor.Start(ctx, spec); err != nil {
		return none, fmt.Errorf("start the job of the tunnel: %w", err)
	}

	// AC-8: Wait for pre-ssh supervisor acknowledgement matching exact jobName + deadline.
	if err := c.waitForAck(ctx, files, jobName, deadline); err != nil {
		return none, err
	}

	// AC-2: Spoof-proof readiness requires post-ssh PID report, local ssh -E
	// loopback readiness log, AND SocketProbe confirming ssh PID owns the sockets.
	if err := c.waitForForwardReady(ctx, files, rec); err != nil {
		return none, err
	}
	if !page {
		c.rememberFinished(ctx, port)
	}
	c.emit(TunnelEvent{Name: EventForwardReady, Port: port})
	return rec, nil
}

// rememberFinished keeps which connections to port are over while the browser is still
// closed. When nobody can tell, the first look of Wait does this.
func (c *Client) rememberFinished(ctx context.Context, port int) {
	found, err := c.Probe.Connections(ctx, port)
	if err != nil {
		return
	}
	c.lockMu.Lock()
	defer c.lockMu.Unlock()
	if c.before == nil {
		c.before = map[int]map[string]bool{}
	}
	c.before[port] = finished(found)
}

func (c *Client) acquirePortLock(port int) error {
	lf, err := os.OpenFile(filesOf(c.RunDir, port).lock, os.O_RDWR|os.O_CREATE, secretFilePerm)
	if err != nil {
		return fmt.Errorf("open port lock: %w", err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lf.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("%w: another `wskit tunnel` command uses port %d", ErrPortInUse, port)
		}
		return fmt.Errorf("flock port %d: %w", port, err)
	}
	c.lockMu.Lock()
	defer c.lockMu.Unlock()
	if c.locks == nil {
		c.locks = make(map[int]*os.File)
	}
	c.locks[port] = lf
	return nil
}

func (c *Client) releasePortLock(port int) {
	c.lockMu.Lock()
	lf := c.locks[port]
	delete(c.locks, port)
	delete(c.before, port)
	c.lockMu.Unlock()
	if lf != nil {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		_ = lf.Close()
	}
}

// poll asks done until it says yes, the job has ended, or the time is over. An error of
// done is what is missing now. Only ErrOpensMore ends the wait at once.
func (c *Client) poll(ctx context.Context, files tunnelFiles, jobName string, limit time.Duration, failure error, done func() (bool, error)) error {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	ticker := time.NewTicker(c.pollInterval())
	defer ticker.Stop()
	for {
		ok, missing := done()
		if ok {
			return nil
		}
		if errors.Is(missing, ErrOpensMore) {
			return fmt.Errorf("%w: %w", failure, missing)
		}
		if end, ok := files.ended(jobName); ok {
			return fmt.Errorf("%w: %s", failure, end.text())
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", failure, ctx.Err())
		case <-timer.C:
			if missing != nil {
				return fmt.Errorf("%w within %v: %w", failure, limit, missing)
			}
			return fmt.Errorf("%w within %v", failure, limit)
		case <-ticker.C:
		}
	}
}

func (c *Client) waitForAck(ctx context.Context, files tunnelFiles, wantJob string, wantDeadline time.Time) error {
	return c.poll(ctx, files, wantJob, orDefault(c.AckTimeout, DefaultAckTimeout), ErrSupervisorAck, func() (bool, error) {
		var ack AckRecord
		return readJSON(files.ack, &ack) && ack.SchemaVersion == tunnelSchemaVersion && ack.JobName == wantJob && ack.Deadline.Equal(wantDeadline), nil
	})
}

func (c *Client) waitForForwardReady(ctx context.Context, files tunnelFiles, rec TunnelRecord) error {
	return c.poll(ctx, files, rec.JobName, orDefault(c.ReadyTimeout, DefaultAckTimeout), ErrForwardNotReady, func() (bool, error) {
		log, err := os.ReadFile(files.log)
		if err != nil || !ParseForwardReadyLog(log, rec.Port) {
			return false, nil // ssh has not written it yet
		}
		state, err := c.listening(ctx, files, rec)
		return state == ListeningOwn, err
	})
}

// Wait stays until a connection to the port was made and is over, the time is over, ssh
// has ended or ctx ends. A tunnel of Open stays through its connections. Then Wait closes
// the tunnel and returns the reason, and a sentence with what ssh said if ssh ended by
// itself, with what went wrong, or with what else ssh opened. It never says that the answer of a sign-in arrived or that somebody is
// signed in, because it does not see that.
func (c *Client) Wait(ctx context.Context, port int) (reason, detail string, err error) {
	files := filesOf(c.RunDir, port)
	var rec TunnelRecord
	if !readJSON(files.record, &rec) {
		return ReasonClose, "", c.closeWith(ctx, port, ReasonClose)
	}
	ticker := time.NewTicker(c.pollInterval())
	defer ticker.Stop()
	// A job that was killed leaves no word. Its ssh is gone too, and look finds that.
	look := time.NewTicker(orDefault(c.Check, checkTime))
	defer look.Stop()
	c.lockMu.Lock()
	w := watch{callers: callers{before: c.before[port]}}
	c.lockMu.Unlock()
	for reason == "" {
		if end, ok := files.ended(rec.JobName); ok {
			reason, detail = end.Reason, end.Detail
			break
		}
		if _, err := os.Lstat(files.record); errors.Is(err, fs.ErrNotExist) {
			reason = ReasonClose // by `wskit tunnel close` in another window
			break
		}
		if c.now().After(rec.Deadline.Add(overtime)) {
			reason = ReasonDeadline
			break
		}
		select {
		case <-ctx.Done():
			reason = ReasonCancelled
		case <-look.C:
			reason, detail = c.look(ctx, files, rec, &w)
		case <-ticker.C:
		}
	}
	return reason, detail, c.closeWith(ctx, port, reason)
}

// Tunnel is one tunnel that has a record.
type Tunnel struct {
	Port     int
	Alias    string
	Deadline time.Time
	// Listening says whether ssh holds the port open now. With ListeningNot something is
	// left of a tunnel that did not close in order.
	Listening Listening
	// Problem says why that is not known, or what else is open.
	Problem error
}

var recordName = regexp.MustCompile(`^tunnel-([0-9]{4,5})\.json$`)

// RecordedPorts are the ports in dir that have a record.
func RecordedPorts(dir string) ([]int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the tunnels: %w", err)
	}
	var ports []int
	for _, e := range entries {
		m := recordName.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		if port, err := strconv.Atoi(m[1]); err == nil && ValidatePort(port) == nil {
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	return ports, nil
}

// Tunnels lists the tunnels of this account. It changes nothing.
func (c *Client) Tunnels(ctx context.Context) ([]Tunnel, error) {
	ports, err := RecordedPorts(c.RunDir)
	if err != nil {
		return nil, err
	}
	var out []Tunnel
	for _, port := range ports {
		files, t := filesOf(c.RunDir, port), Tunnel{Port: port}
		var rec TunnelRecord
		if readJSON(files.record, &rec) && rec.Port == port && rec.validate() == nil {
			t.Alias, t.Deadline = rec.Alias, rec.Deadline
			t.Listening, t.Problem = c.listening(ctx, files, rec)
		} else {
			t.Problem = errors.New("its record is damaged")
		}
		out = append(out, t)
	}
	return out, nil
}

func ensureSecureRunDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("%w: tunnel run directory is empty", ErrInvalidConfig)
	}
	if err := os.MkdirAll(dir, runDirPerm); err != nil {
		return fmt.Errorf("create client run dir: %w", err)
	}
	return checkRunDir(dir)
}

func checkRunDir(dir string) error {
	if err := platform.CheckPrivateDir(dir); err != nil {
		return fmt.Errorf("%w: the folder of the tunnels: %w", ErrInvalidConfig, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("look at the folder of the tunnels: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: only this account may open %s. Run `chmod 0700 %s`", ErrInvalidConfig, dir, dir)
	}
	return nil
}

// tunnelFiles are the files of one tunnel. The lock stays: another command can hold
// it while the name is removed.
type tunnelFiles struct{ record, log, ack, pid, end, lock string }

func filesOf(dir string, port int) tunnelFiles {
	base := filepath.Join(dir, "tunnel-"+strconv.Itoa(port))
	return tunnelFiles{
		record: base + ".json", log: base + ".log", ack: base + ".ack.json", pid: base + ".pid.json", end: base + ".end.json",
		lock: filepath.Join(dir, strconv.Itoa(port)+".lock"),
	}
}

// remove takes the record away last, so that a cut leaves a record that is found.
func (f tunnelFiles) remove() error {
	for _, path := range []string{f.log, f.ack, f.pid, f.end, f.record} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove a file of the tunnel: %w", err)
		}
	}
	return nil
}

// ended returns what the job said at its end.
func (f tunnelFiles) ended(jobName string) (EndRecord, bool) {
	var end EndRecord
	ok := readJSON(f.end, &end) && end.SchemaVersion == tunnelSchemaVersion && end.JobName == jobName
	return end, ok
}

func (e EndRecord) text() string {
	if e.Detail == "" {
		return e.Reason
	}
	return e.Reason + ". " + e.Detail
}

func readJSON(path string, v any) bool {
	raw, err := os.ReadFile(path) //nolint:gosec // a file in the private folder of the tunnels
	return err == nil && json.Unmarshal(raw, v) == nil
}

func writeJSONSynced(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, secretFilePerm) //nolint:gosec // controlled run dir
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}
