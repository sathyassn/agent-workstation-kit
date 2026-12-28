package heavyjob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// Exit codes the runner itself returns. Every other code is the job's own.
// A job can use the same numbers, so the runner also says in words what
// happened.
const (
	// ExitNotStarted means that the job never started, because there was no
	// room for it within the wait limit (EX_TEMPFAIL in <sysexits.h>).
	ExitNotStarted = 75
	// ExitStopped means that the runner stopped the job at the critical
	// memory level. The job did not fail by itself.
	ExitStopped = 79
	// ExitCannotRun and ExitNotFound follow the shell convention.
	ExitCannotRun = 126
	ExitNotFound  = 127
	// ExitCancelled means that the caller cancelled the job while it waited.
	ExitCancelled = 130
)

// EnvInside is set in the environment of every heavy job. A heavy job that
// starts another one already has its place, so the inner one must not wait
// for the outer one to end.
const EnvInside = "WSKIT_HEAVY_JOB"

// Default times.
const (
	DefaultWait = 30 * time.Minute

	defaultPoll       = 2 * time.Second
	defaultGrace      = 10 * time.Second
	defaultSettle     = 15 * time.Second
	defaultStaleAfter = 30 * time.Second
	gateTimeout       = 10 * time.Second

	maxNameLength = 64
)

// ErrRequest reports a request that cannot be run.
var ErrRequest = errors.New("invalid heavy-job request")

// Outcome says how a run ended.
type Outcome string

// Outcomes.
const (
	OutcomeFinished    Outcome = "finished"
	OutcomeStopped     Outcome = "stopped"
	OutcomeNotStarted  Outcome = "not-started"
	OutcomeCancelled   Outcome = "cancelled"
	OutcomeNotLaunched Outcome = "not-launched"
)

// Request is one heavy job.
type Request struct {
	Argv []string
	// Name is shown to other callers and written to the log. Empty means the
	// base name of the program. Arguments are never shown or logged.
	Name string
	Env  []string
	// The job gets these streams as they are.
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Limit is how many heavy jobs may run at the same time, and LimitReason
	// is why, in words for the caller.
	Limit       int
	LimitReason string
	// Wait is how long the job may wait for room. Zero means not at all.
	Wait time.Duration
}

// Result is how a run ended.
type Result struct {
	Outcome  Outcome
	ExitCode int
}

// Notice is one message for the caller. Progress marks one that a caller who
// asked for quiet does not need.
type Notice struct {
	Text     string
	Progress bool
}

// Runner starts heavy jobs. Zero durations use the defaults.
type Runner struct {
	StateDir  string
	Pressure  PressureSource
	Processes ProcessTable
	Notify    func(Notice)

	// Poll is how often the pressure is read.
	Poll time.Duration
	// Grace is how long a job may take to end after the polite stop.
	Grace time.Duration
	// Settle is how long after a stop the next job may be stopped, so that
	// the freed memory shows in the pressure first.
	Settle time.Duration
	// StaleAfter is how long a silent runner is still expected to act.
	StaleAfter time.Duration
}

// run is the state of one Run call.
type run struct {
	Runner
	req       Request
	store     *Store
	ticket    *ticket
	signals   <-chan os.Signal
	saidBlind bool
}

// Run waits for room, runs the job and supervises it. Signals from the
// caller cancel a waiting job and are passed on to a running one. An error
// means that the runner itself could not work, and that the job did not run.
func (r Runner) Run(ctx context.Context, req Request, signals <-chan os.Signal) (Result, error) {
	if len(req.Argv) == 0 || req.Argv[0] == "" {
		return Result{}, fmt.Errorf("%w: no command", ErrRequest)
	}
	if req.Limit < 1 || req.Wait < 0 {
		return Result{}, fmt.Errorf("%w: limit %d, wait %s", ErrRequest, req.Limit, req.Wait)
	}
	req.Name = jobName(req)
	r = r.withDefaults()
	c := &run{Runner: r, req: req, signals: signals}

	path, err := exec.LookPath(req.Argv[0])
	if err != nil {
		return c.notLaunched(err), nil
	}
	if c.store, err = openStore(r.StateDir, r.StaleAfter); err != nil {
		return Result{}, err
	}
	level, levelErr := r.Pressure.Level(ctx)
	if err := c.withStore(ctx, func(ctx context.Context) (err error) {
		c.ticket, err = c.store.join(ctx, req.Name, levelErr == nil)
		return err
	}); err != nil {
		return Result{}, err
	}
	stopped := false
	defer func() {
		// The caller's context may have ended; leaving still needs the gate.
		_ = c.withStore(context.WithoutCancel(ctx), func(ctx context.Context) error {
			return c.store.leave(ctx, c.ticket, stopped)
		})
	}()
	if levelErr != nil {
		c.sayBlind(levelErr)
		level = LevelUnknown
	}

	if res, started, err := c.waitForRoom(ctx, level); err != nil || !started {
		return res, err
	}
	j, err := startJob(path, req)
	if err != nil {
		return c.notLaunched(err), nil
	}
	res := c.supervise(ctx, j)
	stopped = res.Outcome == OutcomeStopped
	return res, nil
}

func (r Runner) withDefaults() Runner {
	orDefault := func(d *time.Duration, value time.Duration) {
		if *d <= 0 {
			*d = value
		}
	}
	orDefault(&r.Poll, defaultPoll)
	orDefault(&r.Grace, defaultGrace)
	orDefault(&r.Settle, defaultSettle)
	orDefault(&r.StaleAfter, defaultStaleAfter)
	if r.Notify == nil {
		r.Notify = func(Notice) {}
	}
	return r
}

// withStore bounds one use of the state folder.
func (c *run) withStore(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, gateTimeout)
	defer cancel()
	return fn(ctx)
}

func (c *run) say(format string, args ...any) {
	c.Notify(Notice{Text: fmt.Sprintf(format, args...)})
}

func (c *run) sayProgress(format string, args ...any) {
	c.Notify(Notice{Text: fmt.Sprintf(format, args...), Progress: true})
}

func (c *run) sayBlind(err error) {
	if c.saidBlind {
		return
	}
	c.saidBlind = true
	c.say("the memory pressure cannot be read here, so only the number of heavy jobs is limited and %s is not stopped when memory is critically short (%v)", c.req.Name, err)
}

// LaunchExitCode returns the shell's exit code for a program that could not
// be started: 127 when it was not found, 126 otherwise.
func LaunchExitCode(err error) int {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return ExitNotFound
	}
	return ExitCannotRun
}

func (c *run) notLaunched(err error) Result {
	c.say("%s did not start: %v", c.req.Name, err)
	return Result{Outcome: OutcomeNotLaunched, ExitCode: LaunchExitCode(err)}
}

// waitForRoom returns started once the job has its place. Otherwise the
// result says why the job never started.
func (c *run) waitForRoom(ctx context.Context, level Level) (res Result, started bool, err error) {
	arrived := time.Now()
	said := ""
	for {
		c.store.touch(c.ticket)
		var blocked blocker
		var running []string
		if err := c.withStore(ctx, func(ctx context.Context) (err error) {
			blocked, running, err = c.store.tryStart(ctx, c.ticket, c.req.Limit, level)
			return err
		}); err != nil {
			if ctx.Err() != nil {
				return c.cancelled(), false, nil
			}
			return Result{}, false, err
		}
		waited := time.Since(arrived)
		if blocked == blockedNot {
			if said != "" {
				c.sayProgress("starting %s after %s", c.req.Name, waited.Round(time.Second))
			}
			return Result{}, true, nil
		}
		why := c.explain(blocked, level, running)
		if waited >= c.req.Wait {
			c.say("%s did not start: %s; it waited %s, which is its limit. Exit %d. Run it again later, or allow a longer wait",
				c.req.Name, why, c.req.Wait, ExitNotStarted)
			return Result{Outcome: OutcomeNotStarted, ExitCode: ExitNotStarted}, false, nil
		}
		if why != said {
			said = why
			c.sayProgress("%s waits: %s. It starts when there is room and gives up after %s in total", c.req.Name, why, c.req.Wait)
		}

		timer := time.NewTimer(min(c.Poll, c.req.Wait-waited))
		select {
		case <-ctx.Done():
			timer.Stop()
			return c.cancelled(), false, nil
		case <-c.signals:
			timer.Stop()
			return c.cancelled(), false, nil
		case <-timer.C:
		}
		level = c.readLevel(ctx)
	}
}

func (c *run) cancelled() Result {
	c.say("%s was cancelled while it waited; it did not start", c.req.Name)
	return Result{Outcome: OutcomeCancelled, ExitCode: ExitCancelled}
}

func (c *run) explain(blocked blocker, level Level, running []string) string {
	switch blocked {
	case blockedPressure:
		return fmt.Sprintf("memory is short (pressure level %s, a heavy job starts only at %s)", level, LevelNormal)
	case blockedFull:
		return fmt.Sprintf("all places are taken (running: %s; the limit is %d: %s)",
			strings.Join(running, ", "), c.req.Limit, c.req.LimitReason)
	default:
		return "another heavy job has waited longer and goes first"
	}
}

// readLevel reads the pressure and tells the other runners when this one
// loses or regains the ability to read it.
func (c *run) readLevel(ctx context.Context) Level {
	level, err := c.Pressure.Level(ctx)
	if err != nil {
		level = LevelUnknown
	}
	if reads := err == nil; reads != c.ticket.entry.ReadsPressure && ctx.Err() == nil {
		if !reads {
			c.sayBlind(err)
		}
		_ = c.withStore(ctx, func(ctx context.Context) error {
			return c.store.setReadsPressure(ctx, c.ticket, reads)
		})
	}
	return level
}

// supervise waits for the job to end and stops it when memory is critically
// short and it is the newest heavy job.
func (c *run) supervise(ctx context.Context, j *job) Result {
	started := time.Now()
	ticker := time.NewTicker(c.Poll)
	defer ticker.Stop()
	callerGone := ctx.Done()
	// Once the caller's context has ended the job is asked to end, but it is
	// still supervised until it does.
	work := context.WithoutCancel(ctx)
	saidStore := false
	for {
		select {
		case <-j.done:
			return Result{Outcome: OutcomeFinished, ExitCode: j.exitCode}
		case sig := <-c.signals:
			j.forward(sig)
		case <-callerGone:
			callerGone = nil
			j.forward(syscall.SIGTERM)
		case <-ticker.C:
			c.store.touch(c.ticket)
			if c.readLevel(work) != LevelCritical {
				continue
			}
			claimed := false
			if err := c.withStore(work, func(ctx context.Context) (err error) {
				claimed, err = c.store.claimStop(ctx, c.ticket, c.Settle)
				return err
			}); err != nil && !saidStore {
				saidStore = true
				c.say("memory is critically short, but the runner cannot tell which heavy job is the newest, so it stops none (%v)", err)
			}
			if claimed {
				return c.stopJob(work, j, started)
			}
		}
	}
}

func (c *run) stopJob(ctx context.Context, j *job, started time.Time) Result {
	select {
	case <-j.done:
		// It ended by itself in the meantime.
		return Result{Outcome: OutcomeFinished, ExitCode: j.exitCode}
	default:
	}
	c.say("memory is critically short: stopping %s, the newest heavy job; it has %s to end by itself", c.req.Name, c.Grace)
	c.log("stopping", started, nil)
	firm, err := j.stop(ctx, c.Processes, c.Grace)
	event := "stopped"
	if firm {
		event = "stopped-by-force"
	}
	c.log(event, started, err)
	if err != nil {
		c.say("%s could not be stopped completely: %v", c.req.Name, err)
	}
	select {
	case <-j.done:
	case <-time.After(c.Grace):
	}
	c.say("%s was stopped because memory was critically short; it did not fail by itself. Exit %d. Run the same command again: it waits until there is room. Log: %s",
		c.req.Name, ExitStopped, c.store.logPath())
	return Result{Outcome: OutcomeStopped, ExitCode: ExitStopped}
}

func (c *run) log(event string, started time.Time, cause error) {
	rec := stopRecord{
		Time:      time.Now(),
		Event:     event,
		Name:      c.req.Name,
		Reason:    "memory pressure " + string(LevelCritical),
		RunnerPID: os.Getpid(),
		RanFor:    time.Since(started).Round(time.Second).String(),
	}
	if cause != nil {
		rec.Error = cause.Error()
	}
	if err := c.store.appendLog(rec); err != nil {
		c.say("the stop of %s could not be logged (%v)", c.req.Name, err)
	}
}

// jobName returns the name to show for a job: short, and without characters
// that could change another caller's terminal.
func jobName(req Request) string {
	name := req.Name
	if strings.TrimSpace(name) == "" {
		name = filepath.Base(req.Argv[0])
	}
	clean := []rune(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, name))
	return string(clean[:min(len(clean), maxNameLength)])
}
