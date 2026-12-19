package browsertunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const tunnelSchemaVersion = 1

// Event names defined by SPC-002.
const (
	EventForwardReady      = "tunnel.forward_ready"
	EventBrowserOpened     = "tunnel.browser_opened"
	EventCallbackDelivered = "tunnel.callback_delivered"
	EventClosed            = "tunnel.closed"
)

// TunnelEvent is emitted by the client tunnel lifecycle.
type TunnelEvent struct {
	Name   string
	Port   int
	Reason string
}

// TunnelRecord is the 0600 JSON record persisted before launching the supervisor
// job so a crash between launch and acknowledgement can be cleaned up (SPC-002).
type TunnelRecord struct {
	SchemaVersion int       `json:"schema_version"`
	Port          int       `json:"port"`
	BindAddr      string    `json:"bind_addr"`
	Alias         string    `json:"alias"`
	JobName       string    `json:"job_name"`
	Deadline      time.Time `json:"deadline"`
	LogFile       string    `json:"log_file"`
	AckFile       string    `json:"ack_file"`
	PIDFile       string    `json:"pid_file"`
}

// AckRecord is the 0600 JSON acknowledgement written by the supervisor job
// BEFORE starting ssh (EPC-006 AC-8, SPC-002). It records only the job name
// and exact deadline; the ssh PID is reported separately in PIDRecord after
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
	SSHPID        int    `json:"ssh_pid"`
}

// SupervisorSpec describes a tunnel supervisor job (systemd user unit on Linux
// or launchd agent job on macOS).
type SupervisorSpec struct {
	JobName  string
	Deadline time.Time
	Timeout  time.Duration
	SSHArgs  []string
	AckFile  string
	PIDFile  string
	LogFile  string
}

// Supervisor abstracts the OS user service manager (systemd --user / launchd)
// that owns each tunnel's lifetime and enforces the deadline watchdog even if
// the client process dies (EPC-006 AC-3, AC-8).
type Supervisor interface {
	JobName(port int) string
	Start(ctx context.Context, spec SupervisorSpec) error
	Stop(ctx context.Context, jobName string) error
	Alive(ctx context.Context, jobName string) (bool, error)
}

// ListenerProbe verifies that a specific local ssh PID owns a TCP LISTEN
// socket on addr:port (Linux /proc socket inode; macOS lsof) so workstation
// stdout can never spoof readiness (EPC-006 AC-2).
type ListenerProbe interface {
	OwnsListener(ctx context.Context, pid int, addr string, port int) (bool, error)
}

// PortAvailabilityChecker checks whether a loopback port is free before
// launching a forward (EPC-006 AC-4).
type PortAvailabilityChecker interface {
	PortAvailable(addr string, port int) bool
}

// DefaultPortChecker probes real TCP bind availability on addr:port.
type DefaultPortChecker struct{}

// PortAvailable returns true only when BOTH 127.0.0.1:port and [::1]:port are
// unbound (failing closed if either loopback family is in use, SPC-002 AC-4).
func (DefaultPortChecker) PortAvailable(_ string, port int) bool {
	for _, pair := range [][2]string{
		{"tcp4", FormatHostPort(LoopbackIPv4, port)},
		{"tcp6", FormatHostPort(LoopbackIPv6, port)},
	} {
		ln, err := net.Listen(pair[0], pair[1])
		if err != nil {
			return false
		}
		_ = ln.Close()
	}
	return true
}

// URLFetcher retrieves a sign-in URL from the workstation over SSH.
type URLFetcher func(ctx context.Context, alias, handle string) (string, error)

// BrowserOpener opens a URL in the client's local browser.
type BrowserOpener func(ctx context.Context, targetURL string) error

// BuildSSHArgs returns the exact SPC-002 ssh argv (no shell interpolation).
func BuildSSHArgs(bindAddr string, port int, alias, logFile string) ([]string, error) {
	if err := ValidateAlias(alias); err != nil {
		return nil, err
	}
	if err := ValidatePort(port); err != nil {
		return nil, err
	}
	if bindAddr != LoopbackIPv4 && bindAddr != LoopbackIPv6 {
		return nil, fmt.Errorf("%w: non-loopback bind address %q forbidden", ErrInvalidConfig, bindAddr)
	}
	if err := validateNoControlChars(logFile); err != nil || logFile == "" {
		return nil, fmt.Errorf("%w: invalid ssh log file path", ErrInvalidConfig)
	}
	hp := FormatHostPort(bindAddr, port)
	fwd := hp + ":" + hp
	return []string{
		"-N", "-v",
		"-E", logFile,
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ControlMaster=no",
		"-o", "ControlPersist=no",
		"-L", fwd,
		alias,
	}, nil
}

// ParseForwardReadyLog checks the local ssh -E debug log for the exact SPC-002
// readiness line anchored to `^debug1: Local connections to ` with a strictly
// loopback HOST (127.0.0.1, localhost, [::1], or ::1).
func ParseForwardReadyLog(logData []byte, port int) bool {
	pat := regexp.MustCompile(`(?m)^debug1: Local connections to (127\.0\.0\.1|localhost|\[::1\]|::1):` + strconv.Itoa(port) + ` forwarded to remote address\b`)
	return pat.Match(logData)
}

// ParseCallbackDelivered checks the local ssh -E debug log for a forwarded
// connection open and close on port (SPC-002).
func ParseCallbackDelivered(logData []byte, port int) bool {
	s := string(logData)
	p := strconv.Itoa(port)
	hasOpen := strings.Contains(s, "Connection to port "+p+" forwarding") ||
		strings.Contains(s, "direct-tcpip: listening port "+p)
	hasClose := strings.Contains(s, "channel_free") || strings.Contains(s, "free: direct-tcpip")
	return hasOpen && hasClose
}

// Client orchestrates SPC-002 tunnel lifecycle on the client machine.
type Client struct {
	RunDir       string
	Supervisor   Supervisor
	Probe        ListenerProbe
	PortChecker  PortAvailabilityChecker
	FetchURL     URLFetcher
	OpenBrowser  BrowserOpener
	AckTimeout   time.Duration
	ReadyTimeout time.Duration
	PollInterval time.Duration
	Now          func() time.Time
	OnEvent      func(TunnelEvent)

	lockMu sync.Mutex
	locks  map[int]*os.File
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

func (c *Client) ackTimeout() time.Duration {
	if c.AckTimeout > 0 {
		return c.AckTimeout
	}
	return DefaultAckTimeout
}

func (c *Client) readyTimeout() time.Duration {
	if c.ReadyTimeout > 0 {
		return c.ReadyTimeout
	}
	return DefaultAckTimeout
}

func (c *Client) pollInterval() time.Duration {
	if c.PollInterval > 0 {
		return c.PollInterval
	}
	return 20 * time.Millisecond
}

// AuthResult reports the outcome of Client.Auth.
type AuthResult struct {
	ForwardOpened bool
	Port          int
	BindAddr      string
	JobName       string
	URLOpened     bool
}

// Auth executes the SPC-002 client sign-in flow:
//  1. Fetches the sign-in URL over SSH (never printing it).
//  2. Parses redirect_uri; if non-loopback, opens browser directly with NO forward (AC-1).
//  3. Otherwise opens a loopback-only supervised forward with per-port lock,
//     acknowledgement gate before ssh, and dual-signal spoof-proof readiness (AC-2, AC-4, AC-8).
func (c *Client) Auth(ctx context.Context, alias, handle string, ttl time.Duration) (AuthResult, error) {
	if err := ValidateAlias(alias); err != nil {
		return AuthResult{}, err
	}
	if err := ValidateHandle(handle); err != nil {
		return AuthResult{}, err
	}
	if c.FetchURL == nil || c.OpenBrowser == nil {
		return AuthResult{}, fmt.Errorf("%w: FetchURL and OpenBrowser are required", ErrInvalidConfig)
	}
	authURL, err := c.FetchURL(ctx, alias, handle)
	if err != nil {
		return AuthResult{}, fmt.Errorf("fetch sign-in URL: %w", err)
	}
	redir, err := ParseRedirectURI(authURL)
	if err != nil {
		return AuthResult{}, err
	}
	if !redir.NeedsForward {
		if err := c.OpenBrowser(ctx, authURL); err != nil {
			return AuthResult{}, fmt.Errorf("open browser: %w", err)
		}
		c.emit(TunnelEvent{Name: EventBrowserOpened, Port: 0})
		return AuthResult{ForwardOpened: false, URLOpened: true}, nil
	}

	jobName, err := c.openSupervisedForward(ctx, alias, redir.BindAddr, redir.Port, ttl)
	if err != nil {
		return AuthResult{}, err
	}
	if err := c.OpenBrowser(ctx, authURL); err != nil {
		_ = c.Close(ctx, redir.Port)
		return AuthResult{}, fmt.Errorf("open browser: %w", err)
	}
	c.emit(TunnelEvent{Name: EventBrowserOpened, Port: redir.Port})
	return AuthResult{
		ForwardOpened: true,
		Port:          redir.Port,
		BindAddr:      redir.BindAddr,
		JobName:       jobName,
		URLOpened:     true,
	}, nil
}

// Close stops the supervisor job for port and cleans up its record and lock.
func (c *Client) Close(ctx context.Context, port int) error {
	if err := ValidatePort(port); err != nil {
		return err
	}
	recPath := c.recordPath(port)
	var jobName string
	if raw, err := os.ReadFile(recPath); err == nil { //nolint:gosec // controlled run dir
		var rec TunnelRecord
		if json.Unmarshal(raw, &rec) == nil {
			jobName = rec.JobName
		}
	}
	if jobName == "" && c.Supervisor != nil {
		jobName = c.Supervisor.JobName(port)
	}
	if c.Supervisor != nil && jobName != "" {
		if err := c.Supervisor.Stop(ctx, jobName); err != nil {
			return fmt.Errorf("stop tunnel job %s: %w", jobName, err)
		}
	}
	_ = os.Remove(recPath)
	c.releasePortLock(port)
	c.emit(TunnelEvent{Name: EventClosed, Port: port, Reason: "close"})
	return nil
}

// RecoverStaleJob handles a crash between supervisor launch and acknowledgement:
// if a stale record exists for port, it fails closed on Alive errors, stops any
// live recorded job first, and only then removes the record (SPC-002:130-132).
func (c *Client) RecoverStaleJob(ctx context.Context, port int) error {
	recPath := c.recordPath(port)
	raw, err := os.ReadFile(recPath) //nolint:gosec // controlled run dir
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read stale tunnel record: %w", err)
	}
	var rec TunnelRecord
	var jobName string
	if err := json.Unmarshal(raw, &rec); err == nil {
		jobName = rec.JobName
	}
	if jobName == "" && c.Supervisor != nil {
		jobName = c.Supervisor.JobName(port)
	}
	if jobName != "" && c.Supervisor != nil {
		alive, aliveErr := c.Supervisor.Alive(ctx, jobName)
		if aliveErr != nil {
			return fmt.Errorf("check stale tunnel job %s: %w", jobName, aliveErr)
		}
		if alive {
			if err := c.Supervisor.Stop(ctx, jobName); err != nil {
				return fmt.Errorf("stop stale tunnel job %s: %w", jobName, err)
			}
		}
	}
	_ = os.Remove(recPath)
	return nil
}

func (c *Client) openSupervisedForward(ctx context.Context, alias, bindAddr string, port int, ttl time.Duration) (string, error) {
	if c.Supervisor == nil || c.Probe == nil {
		return "", fmt.Errorf("%w: Supervisor and ListenerProbe are required", ErrInvalidConfig)
	}
	if ttl <= 0 {
		ttl = time.Duration(DefaultTimeoutSeconds) * time.Second
	}
	if err := ensureSecureRunDir(c.RunDir); err != nil {
		return "", err
	}

	// Per-port flock: concurrent opens of the same port are refused (AC-4),
	// and kernel releases the lock automatically on process crash.
	if err := c.acquirePortLock(port); err != nil {
		return "", err
	}
	cleanupLock := true
	defer func() {
		if cleanupLock {
			c.releasePortLock(port)
		}
	}()

	if err := c.RecoverStaleJob(ctx, port); err != nil {
		return "", err
	}

	checker := c.PortChecker
	if checker == nil {
		checker = DefaultPortChecker{}
	}
	if !checker.PortAvailable(bindAddr, port) {
		return "", fmt.Errorf("%w: %s is already bound", ErrPortInUse, FormatHostPort(bindAddr, port))
	}

	jobName := c.Supervisor.JobName(port)
	deadline := c.now().Add(ttl).UTC()
	logFile := filepath.Join(c.RunDir, fmt.Sprintf("tunnel-%d.log", port))
	ackFile := filepath.Join(c.RunDir, fmt.Sprintf("tunnel-%d.ack.json", port))
	pidFile := filepath.Join(c.RunDir, fmt.Sprintf("tunnel-%d.pid.json", port))
	_ = os.Remove(ackFile)
	_ = os.Remove(pidFile)

	sshArgs, err := BuildSSHArgs(bindAddr, port, alias, logFile)
	if err != nil {
		return "", err
	}

	rec := TunnelRecord{
		SchemaVersion: tunnelSchemaVersion,
		Port:          port,
		BindAddr:      bindAddr,
		Alias:         alias,
		JobName:       jobName,
		Deadline:      deadline,
		LogFile:       logFile,
		AckFile:       ackFile,
		PIDFile:       pidFile,
	}
	if err := writeJSONSynced(c.recordPath(port), rec); err != nil {
		return "", err
	}

	spec := SupervisorSpec{
		JobName:  jobName,
		Deadline: deadline,
		Timeout:  ttl,
		SSHArgs:  sshArgs,
		AckFile:  ackFile,
		PIDFile:  pidFile,
		LogFile:  logFile,
	}
	if err := c.Supervisor.Start(ctx, spec); err != nil {
		_ = os.Remove(c.recordPath(port))
		return "", fmt.Errorf("start supervisor job: %w", err)
	}

	// AC-8: Wait for pre-ssh supervisor acknowledgement matching exact jobName + deadline.
	if err := c.waitForAck(ctx, ackFile, jobName, deadline); err != nil {
		_ = c.Supervisor.Stop(ctx, jobName)
		_ = os.Remove(c.recordPath(port))
		return "", err
	}

	// AC-2: Spoof-proof readiness requires post-ssh PID report, local ssh -E
	// loopback readiness log, AND ListenerProbe confirming ssh PID owns the socket.
	if err := c.waitForForwardReady(ctx, logFile, pidFile, jobName, bindAddr, port); err != nil {
		_ = c.Supervisor.Stop(ctx, jobName)
		_ = os.Remove(c.recordPath(port))
		return "", err
	}

	cleanupLock = false
	c.emit(TunnelEvent{Name: EventForwardReady, Port: port})
	return jobName, nil
}

func (c *Client) acquirePortLock(port int) error {
	lockPath := c.lockPath(port)
	lf, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, secretFilePerm) //nolint:gosec // controlled 0700 run dir
	if err != nil {
		return fmt.Errorf("open port lock: %w", err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lf.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("%w: port %d lock is held", ErrPortInUse, port)
		}
		return fmt.Errorf("flock port %d: %w", port, err)
	}
	c.lockMu.Lock()
	if c.locks == nil {
		c.locks = make(map[int]*os.File)
	}
	c.locks[port] = lf
	c.lockMu.Unlock()
	return nil
}

func (c *Client) releasePortLock(port int) {
	c.lockMu.Lock()
	lf := c.locks[port]
	delete(c.locks, port)
	c.lockMu.Unlock()
	if lf != nil {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		_ = lf.Close()
	}
}

func (c *Client) waitForAck(ctx context.Context, ackFile, wantJob string, wantDeadline time.Time) error {
	timer := time.NewTimer(c.ackTimeout())
	defer timer.Stop()
	ticker := time.NewTicker(c.pollInterval())
	defer ticker.Stop()

	for {
		if raw, err := os.ReadFile(ackFile); err == nil { //nolint:gosec // controlled run dir
			var ack AckRecord
			if json.Unmarshal(raw, &ack) == nil &&
				ack.SchemaVersion == tunnelSchemaVersion &&
				ack.JobName == wantJob &&
				ack.Deadline.Equal(wantDeadline) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrSupervisorAck, ctx.Err())
		case <-timer.C:
			return fmt.Errorf("%w: timed out waiting for %s", ErrSupervisorAck, wantJob)
		case <-ticker.C:
		}
	}
}

func (c *Client) waitForForwardReady(ctx context.Context, logFile, pidFile, wantJob, bindAddr string, port int) error {
	timer := time.NewTimer(c.readyTimeout())
	defer timer.Stop()
	ticker := time.NewTicker(c.pollInterval())
	defer ticker.Stop()

	for {
		if pidRaw, pErr := os.ReadFile(pidFile); pErr == nil { //nolint:gosec // controlled run dir
			var pidRec PIDRecord
			if json.Unmarshal(pidRaw, &pidRec) == nil &&
				pidRec.SchemaVersion == tunnelSchemaVersion &&
				pidRec.JobName == wantJob &&
				pidRec.SSHPID > 0 {
				if raw, err := os.ReadFile(logFile); err == nil && ParseForwardReadyLog(raw, port) { //nolint:gosec // controlled run dir
					owns, oErr := c.Probe.OwnsListener(ctx, pidRec.SSHPID, bindAddr, port)
					if oErr == nil && owns {
						return nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrForwardNotReady, ctx.Err())
		case <-timer.C:
			return fmt.Errorf("%w: timed out waiting for loopback listener on %s", ErrForwardNotReady, FormatHostPort(bindAddr, port))
		case <-ticker.C:
		}
	}
}

func ensureSecureRunDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("%w: tunnel run directory is empty", ErrInvalidConfig)
	}
	if err := os.MkdirAll(dir, runDirPerm); err != nil {
		return fmt.Errorf("create client run dir: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("lstat client run dir: %w", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: client run dir %s must be a real directory", ErrInvalidConfig, dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: client run dir %s must have mode 0700 (got %04o)", ErrInvalidConfig, dir, fi.Mode().Perm())
	}
	return nil
}

func (c *Client) recordPath(port int) string {
	return filepath.Join(c.RunDir, fmt.Sprintf("tunnel-%d.json", port))
}

func (c *Client) lockPath(port int) string {
	return filepath.Join(c.RunDir, fmt.Sprintf("%d.lock", port))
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
