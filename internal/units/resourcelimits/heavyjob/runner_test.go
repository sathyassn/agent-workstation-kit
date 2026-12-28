package heavyjob

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	// waitForFile holds a job until the file named by its first argument exists.
	waitForFile = `echo up; while [ ! -e "$1" ]; do sleep 0.02; done`
	runForever  = `while :; do sleep 0.02; done`
)

func touchFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLevelFromMacOS(t *testing.T) {
	t.Parallel()
	for value, want := range map[uint32]Level{1: LevelNormal, 2: LevelWarn, 4: LevelCritical} {
		if got, err := LevelFromMacOS(value); err != nil || got != want {
			t.Errorf("LevelFromMacOS(%d) = %s (%v), want %s", value, got, err, want)
		}
	}
	for _, value := range []uint32{0, 3, 5, 8} {
		if got, err := LevelFromMacOS(value); !errors.Is(err, ErrUnknownLevel) || got != LevelUnknown {
			t.Errorf("LevelFromMacOS(%d) = %s (%v), want an error", value, got, err)
		}
	}
}

func TestOutputInputAndExitCodePassThrough(t *testing.T) {
	t.Parallel()
	for script, want := range map[string]int{
		`cat; echo problem >&2; exit 7`:     7,
		`cat; echo problem >&2`:             0,
		`cat; echo problem >&2; kill -9 $$`: 137,
		// The job may use the runner's own numbers.
		`cat; echo problem >&2; exit 75`: 75,
	} {
		t.Run(strconv.Itoa(want), func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			var said notices
			dir := stateDir(t)
			r := testRunner(dir, pressure(LevelNormal))
			r.Notify = said.add
			res, err := r.Run(t.Context(), Request{
				Argv: []string{"/bin/sh", "-c", script}, Env: os.Environ(), Limit: 1,
				Stdin: strings.NewReader("in\n"), Stdout: &stdout, Stderr: &stderr,
			}, nil)
			if err != nil || res != (Result{Outcome: OutcomeFinished, ExitCode: want}) {
				t.Fatalf("result = %+v (%v), want finished with %d", res, err, want)
			}
			if stdout.String() != "in\n" || stderr.String() != "problem\n" || said.all() != "" {
				t.Errorf("stdout %q, stderr %q, notices %q", stdout.String(), stderr.String(), said.all())
			}
			if files := jobFiles(t, dir); len(files) != 0 {
				t.Errorf("files left behind: %v", files)
			}
		})
	}
}

func TestJobWaitsWhileMemoryIsShort(t *testing.T) {
	t.Parallel()
	for _, level := range []Level{LevelWarn, LevelCritical} {
		t.Run(string(level), func(t *testing.T) {
			t.Parallel()
			source := pressure(level)
			c := start(t, testRunner(stateDir(t), source), Request{Name: "full-test"}, `echo ran`)
			c.notices.waitFor(t, "full-test waits", "pressure level "+string(level))
			time.Sleep(5 * testPoll)
			if out := c.output(t); out != "" {
				t.Fatalf("the job ran at %s: %q", level, out)
			}
			source.set(LevelNormal)
			if res := c.wait(t); res.Outcome != OutcomeFinished || c.output(t) != "ran\n" {
				t.Fatalf("result %+v, output %q", res, c.output(t))
			}
			c.notices.waitFor(t, "starting full-test after")
		})
	}
}

func TestWaitHasALimit(t *testing.T) {
	t.Parallel()
	for _, wait := range []time.Duration{0, 5 * testPoll} {
		t.Run(wait.String(), func(t *testing.T) {
			t.Parallel()
			dir, mark := stateDir(t), filepath.Join(t.TempDir(), "ran")
			var said notices
			r := testRunner(dir, pressure(LevelWarn))
			r.Notify = said.add
			begin := time.Now()
			res, err := r.Run(t.Context(), Request{Argv: []string{"/usr/bin/touch", mark}, Limit: 1, Wait: wait}, nil)
			if err != nil || res != (Result{Outcome: OutcomeNotStarted, ExitCode: ExitNotStarted}) {
				t.Fatalf("result = %+v (%v), want not started with %d", res, err, ExitNotStarted)
			}
			if waited := time.Since(begin); waited < wait {
				t.Errorf("gave up after %s, before the limit of %s", waited, wait)
			}
			for _, want := range []string{"did not start", "memory is short", "Exit 75"} {
				if !strings.Contains(said.all(), want) {
					t.Errorf("notices do not say %q:\n%s", want, said.all())
				}
			}
			if exists(mark) || len(jobFiles(t, dir)) != 0 {
				t.Errorf("job ran: %v, files left: %v", exists(mark), jobFiles(t, dir))
			}
		})
	}
}

func TestCancelledWaitingJobLeavesTheQueue(t *testing.T) {
	t.Parallel()
	dir, source := stateDir(t), pressure(LevelWarn)
	bySignal := start(t, testRunner(dir, source), Request{Name: "first"}, `echo ran`)
	bySignal.notices.waitFor(t, "first waits")

	ctx, cancel := context.WithCancel(t.Context())
	byContext := make(chan Result, 1)
	go func() {
		res, err := testRunner(dir, source).Run(ctx, Request{Argv: []string{"/bin/sh", "-c", "exit 3"}, Limit: 1, Wait: testTimeout}, nil)
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		byContext <- res
	}()
	eventually(t, "second waiting job", func() bool { return len(jobFiles(t, dir)) == 2 })

	want := Result{Outcome: OutcomeCancelled, ExitCode: ExitCancelled}
	bySignal.signals <- syscall.SIGINT
	if res := bySignal.wait(t); res != want {
		t.Errorf("after a signal: %+v, want %+v", res, want)
	}
	cancel()
	if res := <-byContext; res != want {
		t.Errorf("after the context ended: %+v, want %+v", res, want)
	}
	if out := bySignal.output(t); out != "" {
		t.Errorf("the cancelled job ran: %q", out)
	}
	if files := jobFiles(t, dir); len(files) != 0 {
		t.Errorf("files left behind: %v", files)
	}

	source.set(LevelNormal)
	if res := start(t, testRunner(dir, source), Request{}, `echo next`).wait(t); res.ExitCode != 0 {
		t.Errorf("the next job: %+v", res)
	}
}

func TestJobWaitsForAFreePlaceAndSaysWhy(t *testing.T) {
	t.Parallel()
	dir, release := stateDir(t), filepath.Join(t.TempDir(), "release")
	r := testRunner(dir, pressure(LevelNormal))
	first := start(t, r, Request{Name: "one"}, waitForFile, release)
	first.waitOutput(t, "up")
	second := start(t, r, Request{Name: "two", LimitReason: "because of cores"}, `echo ran`)
	second.notices.waitFor(t, "two waits", "running: one;", "the limit is 1: because of cores")
	if out := second.output(t); out != "" {
		t.Fatalf("the second job ran early: %q", out)
	}
	touchFile(t, release)
	if res := first.wait(t); res.ExitCode != 0 {
		t.Errorf("first: %+v", res)
	}
	if res := second.wait(t); res.ExitCode != 0 || second.output(t) != "ran\n" {
		t.Errorf("second: %+v, output %q", res, second.output(t))
	}
}

func TestParallelRunnersKeepTheLimit(t *testing.T) {
	t.Parallel()
	const jobs, limit = 6, 2
	r := testRunner(stateDir(t), pressure(LevelNormal))
	track := filepath.Join(t.TempDir(), "track")
	callers := make([]*caller, jobs)
	for i := range callers {
		callers[i] = start(t, r, Request{Limit: limit}, `echo begin >>"$1"; sleep 0.1; echo end >>"$1"`, track)
	}
	for _, c := range callers {
		if res := c.wait(t); res.ExitCode != 0 {
			t.Errorf("result %+v", res)
		}
	}
	data, err := os.ReadFile(track) //nolint:gosec // a test file
	if err != nil {
		t.Fatal(err)
	}
	now, most, total := 0, 0, 0
	for _, line := range strings.Fields(string(data)) {
		if line == "begin" {
			now, total = now+1, total+1
		} else {
			now--
		}
		most = max(most, now)
	}
	if total != jobs || most > limit {
		t.Fatalf("%d of %d jobs ran, up to %d at once; the limit is %d", total, jobs, most, limit)
	}
}

// At the critical level the newest job is stopped, its caller hears it, and
// the older job runs on to its own end.
func TestCriticalStopsTheNewestJobOnly(t *testing.T) {
	t.Parallel()
	dir, release := stateDir(t), filepath.Join(t.TempDir(), "release")
	source := pressure(LevelNormal)
	r := testRunner(dir, source)
	r.Grace = testTimeout // the polite stop must be enough, also on a busy machine
	older := start(t, r, Request{Name: "older", Limit: 2}, waitForFile+`; exit 3`, release)
	older.waitOutput(t, "up")
	newer := start(t, r, Request{Name: "newer", Limit: 2},
		`trap 'echo tidy; exit 0' TERM; echo up; `+runForever, "private-value")
	newer.waitOutput(t, "up")

	source.set(LevelCritical)
	if res := newer.wait(t); res != (Result{Outcome: OutcomeStopped, ExitCode: ExitStopped}) {
		t.Fatalf("newer: %+v, want stopped with %d", res, ExitStopped)
	}
	if out := newer.output(t); !strings.Contains(out, "tidy") {
		t.Errorf("the job got no polite stop first: %q", out)
	}
	for _, want := range []string{"stopping newer", "it did not fail by itself", "Exit 79", "Run the same command again", stopLogFile} {
		if !strings.Contains(newer.notices.all(), want) {
			t.Errorf("notices do not say %q:\n%s", want, newer.notices.all())
		}
	}
	log := readLog(t, dir)
	for _, want := range []string{`"event":"stopping"`, `"event":"stopped"`, `"name":"newer"`, `memory pressure critical`} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not hold %s:\n%s", want, log)
		}
	}
	if strings.Contains(log, "private-value") {
		t.Errorf("the log holds an argument of the job:\n%s", log)
	}

	time.Sleep(5 * testPoll) // still critical, inside the settle time
	touchFile(t, release)
	if res := older.wait(t); res != (Result{Outcome: OutcomeFinished, ExitCode: 3}) {
		t.Errorf("older: %+v, want its own exit code 3", res)
	}
}

func readLog(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, stopLogFile)) //nolint:gosec // a test file
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestJobThatIgnoresThePoliteStopIsEnded(t *testing.T) {
	t.Parallel()
	dir, source := stateDir(t), pressure(LevelNormal)
	c := start(t, testRunner(dir, source), Request{Name: "stubborn"},
		`trap '' TERM; (trap '' TERM; echo child; `+runForever+`) & echo "pid $$"; `+runForever)
	c.waitOutput(t, "child")
	c.waitOutput(t, "pid ")
	begin := time.Now()
	source.set(LevelCritical)
	if res := c.wait(t); res.ExitCode != ExitStopped {
		t.Fatalf("result %+v, want %d", res, ExitStopped)
	}
	if took := time.Since(begin); took < testGrace {
		t.Errorf("stopped after %s, before the grace of %s was over", took, testGrace)
	}
	if log := readLog(t, dir); !strings.Contains(log, `"event":"stopped-by-force"`) {
		t.Errorf("the log does not say that force was needed:\n%s", log)
	}
	_, after, _ := strings.Cut(c.output(t), "pid ")
	pid, err := strconv.Atoi(strings.Fields(after)[0])
	if err != nil {
		t.Fatal(err)
	}
	// The whole process group is gone, the child included.
	eventually(t, "end of the job's group", func() bool { return syscall.Kill(-pid, 0) != nil })
}

func TestSignalsReachTheRunningJob(t *testing.T) {
	t.Parallel()
	c := start(t, testRunner(stateDir(t), pressure(LevelNormal)), Request{}, `trap 'exit 9' TERM; echo up; `+runForever)
	c.waitOutput(t, "up")
	c.signals <- syscall.SIGTERM
	if res := c.wait(t); res != (Result{Outcome: OutcomeFinished, ExitCode: 9}) {
		t.Fatalf("result %+v, want the job's own exit code 9", res)
	}
}

// Without a readable pressure only the number of jobs is limited, and the
// caller is told once.
func TestUnreadablePressureStillLimitsTheNumber(t *testing.T) {
	t.Parallel()
	dir, release := stateDir(t), filepath.Join(t.TempDir(), "release")
	source := &fakePressure{level: LevelCritical, err: errors.New("not permitted")}
	r := testRunner(dir, source)
	first := start(t, r, Request{Name: "one"}, waitForFile, release)
	first.waitOutput(t, "up")
	second := start(t, r, Request{Name: "two"}, `echo ran`)
	second.notices.waitFor(t, "two waits", "the limit is 1")
	time.Sleep(5 * testPoll)
	touchFile(t, release)
	for name, c := range map[string]*caller{"one": first, "two": second} {
		if res := c.wait(t); res.ExitCode != 0 {
			t.Errorf("%s: %+v", name, res)
		}
		if n := strings.Count(c.notices.all(), "cannot be read here"); n != 1 {
			t.Errorf("%s was told %d times that the pressure cannot be read, want once:\n%s", name, n, c.notices.all())
		}
	}
}

func TestProgramThatCannotStart(t *testing.T) {
	t.Parallel()
	plain := filepath.Join(t.TempDir(), "plain-file")
	touchFile(t, plain)
	for program, want := range map[string]int{
		"no-such-program-for-this-test": ExitNotFound,
		plain:                           ExitCannotRun,
	} {
		dir := stateDir(t)
		var said notices
		r := testRunner(dir, pressure(LevelNormal))
		r.Notify = said.add
		res, err := r.Run(t.Context(), Request{Argv: []string{program}, Limit: 1}, nil)
		if err != nil || res != (Result{Outcome: OutcomeNotLaunched, ExitCode: want}) {
			t.Errorf("%s: %+v (%v), want %d", program, res, err, want)
		}
		if !strings.Contains(said.all(), "did not start") {
			t.Errorf("%s: notices %q", program, said.all())
		}
	}
}

func TestInvalidRequestRunsNothing(t *testing.T) {
	t.Parallel()
	r := testRunner(stateDir(t), pressure(LevelNormal))
	for name, req := range map[string]Request{
		"no command":    {Limit: 1},
		"no limit":      {Argv: []string{"/bin/sh"}},
		"negative wait": {Argv: []string{"/bin/sh"}, Limit: 1, Wait: -1},
	} {
		if _, err := r.Run(t.Context(), req, nil); !errors.Is(err, ErrRequest) {
			t.Errorf("%s: %v, want ErrRequest", name, err)
		}
	}
}

func TestJobNameIsShortAndPrintable(t *testing.T) {
	t.Parallel()
	for want, req := range map[string]Request{
		"make":                  {Argv: []string{"/usr/bin/make", "secret"}},
		"a?[31mb":               {Argv: []string{"x"}, Name: "a\x1b[31mb"},
		strings.Repeat("n", 64): {Argv: []string{"x"}, Name: strings.Repeat("n", 200)},
	} {
		if got := jobName(req); got != want {
			t.Errorf("name = %q, want %q", got, want)
		}
	}
}
