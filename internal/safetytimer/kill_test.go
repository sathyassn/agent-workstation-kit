package safetytimer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// These tests run the kit as real processes and kill them with SIGKILL, which
// runs no deferred code. The parts of the made-up machine that a process needs
// are files in its folder, so they survive the process.

// How the test talks to its child process.
const (
	envDir  = "WSKIT_SAFETY_TIMER_DIR"
	envDo   = "WSKIT_SAFETY_TIMER_DO"
	envStop = "WSKIT_SAFETY_TIMER_STOP_AT"

	doChange  = "change"
	doConfirm = "confirm"
	doCheck   = "check"

	// hang in front of a step makes the child wait there instead of being killed.
	hang = "hang:"
	// deaf is as hang, for a child that ignores a request to end.
	deaf = "deaf:"
	// inside kills the child in the next write of the confirmation: as soon as the
	// new file is there under its first name.
	inside = "inside:"

	killTimeout = 60 * time.Second
)

// The confirmation in the journal, in place and while it is being written.
const (
	writtenAnswer    = "journal/backups/*/confirmed.json"
	unfinishedAnswer = "journal/backups/*/.confirmed.json.wskit-tmp-*"
)

// diskMachine is a made-up machine that several processes share.
type diskMachine struct {
	dir string
	// connection is the number of the connection that a process belongs to.
	connection int
}

func (d *diskMachine) path(name string) string { return filepath.Join(d.dir, name) }

func (d *diskMachine) get(name string) (string, error) {
	data, err := os.ReadFile(d.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

func (d *diskMachine) set(name, text string) error {
	return os.WriteFile(d.path(name), []byte(text), 0o600)
}

func (d *diskMachine) id(pid int) (platform.ProcessIdentity, error) {
	boot, err := d.get("boot")
	return platform.ProcessIdentity{BootID: boot, PID: pid, StartTime: "p" + strconv.Itoa(pid)}, err
}

func (d *diskMachine) Self(context.Context) (platform.ProcessIdentity, error) {
	return d.id(os.Getpid())
}

func (d *diskMachine) Alive(_ context.Context, id platform.ProcessIdentity) (bool, error) {
	boot, err := d.get("boot")
	if err != nil || boot != id.BootID {
		return false, err
	}
	err = syscall.Kill(id.PID, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	return err == nil, err
}

func (d *diskMachine) Signal(ctx context.Context, id platform.ProcessIdentity, sig syscall.Signal) error {
	if alive, err := d.Alive(ctx, id); err != nil || !alive {
		return err
	}
	return syscall.Kill(id.PID, sig)
}

func (d *diskMachine) session(n int) (Session, error) {
	id, err := d.id(n)
	return Session{Connection: id, Way: WayPrivateSSH}, err
}

func (d *diskMachine) Own(context.Context) (Session, error) { return d.session(d.connection) }

func (d *diskMachine) Open(context.Context) ([]Session, error) {
	s, err := d.session(1)
	return []Session{s}, err
}

func (d *diskMachine) clock() (time.Duration, error) {
	text, err := d.get("now")
	if err != nil {
		return 0, err
	}
	return time.ParseDuration(text)
}

func (d *diskMachine) Install(_ context.Context, g Guard) error {
	if now, err := d.get("job"); err != nil || (now != "" && now != string(g.Run)) {
		return errors.Join(errors.New("another job is there"), err)
	}
	if err := d.set("job-program", strconv.Itoa(g.Executor.PID)); err != nil {
		return err
	}
	return d.set("job", string(g.Run))
}

// EarlyChecks: the test makes each check itself, after the program was killed.
func (d *diskMachine) EarlyChecks() int { return 0 }

func (d *diskMachine) Installed(context.Context) (Guard, error) {
	run, err := d.get("job")
	if err != nil || run == "" {
		return Guard{}, err
	}
	number, err := d.get("job-program")
	if err != nil {
		return Guard{}, err
	}
	pid, err := strconv.Atoi(number)
	if err != nil {
		return Guard{}, err
	}
	id, err := d.id(pid)
	return Guard{Run: contract.RunID(run), Executor: id}, err
}

func (d *diskMachine) Remove(_ context.Context, run contract.RunID) error {
	if now, err := d.get("job"); err != nil || now != string(run) {
		return err
	}
	return d.set("job", "")
}

func (d *diskMachine) start(t *testing.T, at func(string)) *program {
	t.Helper()
	g := startProgram(t, d.dir, d, platformtest.NewContainment(platformtest.NewProcessTable("unused")), func(o *Options) {
		o.Job, o.Clock, o.at, o.StopWait = d, d.clock, at, 300*time.Millisecond
		// The made-up service reads its file.
		o.Settle = func(context.Context, contract.RunID, contract.UnitID) error {
			text, err := d.get("root" + fileGate)
			return errors.Join(err, d.set("service", text))
		}
	})
	g.part.at = at
	return g
}

// TestChildProcess is not a test. It is the kit as a process that another test
// kills.
func TestChildProcess(t *testing.T) {
	dir, stop := os.Getenv(envDir), os.Getenv(envStop)
	if dir == "" {
		t.Skip("only as a child of another test")
	}
	d := &diskMachine{dir: dir, connection: 1}
	var written atomic.Bool
	at := func(step string) {
		if step == stepConfirmed {
			written.Store(true)
		}
		switch stop {
		case inside + step:
			go func() {
				for !written.Load() {
					if names, _ := filepath.Glob(d.path(unfinishedAnswer)); len(names) > 0 {
						_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
					}
				}
			}()
			return
		case step:
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		case deaf + step:
			signal.Ignore(syscall.SIGTERM)
		case hang + step:
		default:
			return
		}
		if err := d.set("reached", step); err != nil {
			t.Error(err)
		}
		time.Sleep(killTimeout)
	}
	ctx := context.Background()
	var err error
	switch what := os.Getenv(envDo); what {
	case doChange:
		_, err = d.start(t, at).change(ctx)
	case doConfirm:
		d.connection = 2
		g := d.start(t, at)
		s, statusErr := g.Status(ctx)
		if statusErr != nil {
			t.Fatal(statusErr)
		}
		_, err = g.Confirm(ctx, s.Code)
	case doCheck:
		run, jobErr := d.get("job")
		if jobErr != nil {
			t.Fatal(jobErr)
		}
		_, err = d.start(t, at).Check(ctx, contract.RunID(run))
	default:
		t.Fatalf("unknown work %q", what)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// killed is one made-up machine whose processes a test kills.
type killed struct {
	*diskMachine
	m *machine // reads and writes the files of the part
	// env is added to the environment of a child. killAtPoint sets it.
	env []string
}

func newKilled(t *testing.T) *killed {
	t.Helper()
	t.Parallel()
	return makeKilled(t)
}

func makeKilled(t *testing.T) *killed {
	t.Helper()
	m := makeMachine(t)
	d := &diskMachine{dir: m.dir, connection: 3}
	k := &killed{diskMachine: d, m: m}
	k.put(t, "boot", "one")
	k.put(t, "now", "1h")
	return k
}

func (k *killed) put(t *testing.T, name, text string) {
	t.Helper()
	if err := k.set(name, text); err != nil {
		t.Fatal(err)
	}
}

// begin starts a child process. The returned function waits for its end.
func (k *killed) begin(t *testing.T, do, stop string) (wait func() (string, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), killTimeout)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestChildProcess$", "-test.count=1") //nolint:gosec // this test itself
	cmd.Env = append(os.Environ(), envDir+"="+k.dir, envDo+"="+do, envStop+"="+stop)
	cmd.Env = append(cmd.Env, k.env...)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return func() (string, error) {
		err := cmd.Wait()
		return out.String(), err
	}
}

// run runs a child process to its end. With stop, it must be killed there.
func (k *killed) run(t *testing.T, do, stop string) {
	t.Helper()
	out, err := k.begin(t, do, stop)()
	if stop == "" {
		if err != nil {
			t.Fatalf("%s: %v\n%s", do, err, out)
		}
		return
	}
	if !wasKilled(err) {
		t.Fatalf("%s was not killed at %s: %v\n%s", do, stop, err, out)
	}
}

func wasKilled(err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	ws, ok := exit.Sys().(syscall.WaitStatus)
	return ok && ws.Signal() == syscall.SIGKILL // -1 when no signal ended it
}

// checkNow is one call of the job in this process.
func (k *killed) checkNow(t *testing.T) *Result {
	t.Helper()
	run, err := k.get("job")
	if err != nil {
		t.Fatal(err)
	}
	if run == "" {
		return nil // the system has no job to call
	}
	r, err := k.start(t, nil).Check(context.Background(), contract.RunID(run))
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	return r
}

func (k *killed) wantEnd(t *testing.T, files map[string]string, outcomes ...Outcome) {
	t.Helper()
	k.m.want(t, files, "at the end")
	s, err := k.start(t, nil).Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if job, err := k.get("job"); err != nil || job != "" {
		t.Fatalf("the job is still there: %q, %v", job, err)
	}
	if s.Phase != PhaseIdle || s.Last == nil {
		t.Fatalf("state = %+v", s)
	}
	for _, o := range outcomes {
		if s.Last.Outcome == o {
			return
		}
	}
	t.Fatalf("outcome = %s, want one of %s", s.Last.Outcome, outcomes)
}

// TestKilledDuringTheChange: the program dies at every step of a change. The
// next check takes the change back at once, long before the deadline.
func TestKilledDuringTheChange(t *testing.T) {
	for _, step := range []string{stepInstalled, stepChanging, partBegin, partFirst, partSecond, partThird, partVerify} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", step, restart), func(t *testing.T) {
				k := newKilled(t)
				k.run(t, doChange, step)
				if restart {
					k.put(t, "boot", "two")
					k.put(t, "now", "1s")
				}
				if r := k.checkNow(t); r == nil {
					t.Fatal("the check had nothing to do")
				}
				k.wantEnd(t, before(), OutcomeTakenBack, OutcomeUnchanged)
				if step == partSecond { // once is enough: the end is always the same
					k.run(t, doChange, "")
					k.m.want(t, changed(), "after the next change")
				}
			})
		}
	}
}

// TestKilledBeforeTheJob: there is no job yet, and nothing was changed. The next
// change cleans up and works.
func TestKilledBeforeTheJob(t *testing.T) {
	k := newKilled(t)
	k.run(t, doChange, stepStarting)
	k.m.want(t, before(), "after the kill")
	k.run(t, doChange, "")
	k.m.want(t, changed(), "after the next change")
	k.put(t, "now", "2h")
	k.checkNow(t)
	k.wantEnd(t, before(), OutcomeTakenBack)
}

// TestKilledWhileItWaits: the change is finished, so it needs its program no
// more. It waits for a person until the deadline.
func TestKilledWhileItWaits(t *testing.T) {
	for _, confirm := range []bool{true, false} {
		t.Run(fmt.Sprintf("confirm=%t", confirm), func(t *testing.T) {
			k := newKilled(t)
			k.run(t, doChange, stepWaiting)
			if r := k.checkNow(t); r != nil {
				t.Fatalf("a check before the deadline did something: %+v", r)
			}
			if confirm {
				k.run(t, doConfirm, "")
				k.wantEnd(t, changed(), OutcomeConfirmed)
				return
			}
			k.put(t, "now", "2h")
			k.checkNow(t)
			k.wantEnd(t, before(), OutcomeTakenBack)
		})
	}
}

// TestKilledDuringTheConfirmation: once the answer is on disk, it counts, also
// after the deadline and after a restart.
func TestKilledDuringTheConfirmation(t *testing.T) {
	for _, step := range []string{stepConfirmed, stepDecided, stepJobRemoved, stepIdle} {
		t.Run(step, func(t *testing.T) {
			k := newKilled(t)
			k.run(t, doChange, "")
			k.run(t, doConfirm, step)
			k.put(t, "boot", "two")
			k.put(t, "now", "9h")
			k.checkNow(t)
			if step == stepJobRemoved {
				// Nobody calls a check any more. The next change finishes the end.
				k.run(t, doChange, "")
				k.m.want(t, changed(), "after the next change")
				return
			}
			k.wantEnd(t, changed(), OutcomeConfirmed)
		})
	}
}

// TestConfirmationOutlivesTheStateFile: a kill after the answer, and then the
// state file is lost as well. The answer still holds, also after a restart.
func TestConfirmationOutlivesTheStateFile(t *testing.T) {
	for _, step := range []string{stepConfirmed, stepDecided} {
		for name, text := range map[string]string{"gone": "", "damaged": `{"version": 1, "phase": "wai`} {
			t.Run(step+"/"+name, func(t *testing.T) {
				k := newKilled(t)
				k.run(t, doChange, "")
				k.run(t, doConfirm, step)
				if text != "" {
					k.put(t, "timer/"+stateName, text)
				} else if err := os.Remove(k.path("timer/" + stateName)); err != nil {
					t.Fatal(err)
				}
				k.put(t, "boot", "two")
				k.put(t, "now", "9h")
				if r := k.checkNow(t); r == nil || r.Outcome != OutcomeConfirmed {
					t.Fatalf("Check = %+v", r)
				}
				k.wantEnd(t, changed(), OutcomeConfirmed)
			})
		}
	}
}

// wantOneAnswer checks, after a kill of the confirmation, that the change is
// either confirmed or taken back: never both, and never neither. What was on disk
// directly after the kill already decides which one. It returns that.
func (k *killed) wantOneAnswer(t *testing.T, restart bool) (confirmed bool) {
	t.Helper()
	k.m.want(t, changed(), "directly after the kill")
	s, err := k.start(t, nil).Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case s.Phase == PhaseWaiting:
	case s.Last != nil && s.Last.Outcome == OutcomeConfirmed && (s.Phase == PhaseClosing || s.Phase == PhaseIdle):
		confirmed = true
	default:
		t.Fatalf("directly after the kill: %+v", s)
	}
	if restart {
		k.put(t, "boot", "two")
		k.put(t, "now", "1s")
	} else {
		k.put(t, "now", "9h")
	}
	job, err := k.get("job")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		k.checkNow(t)
	}
	switch {
	case !confirmed:
		k.wantEnd(t, before(), OutcomeTakenBack)
	case job == "": // nobody calls a check any more, and the next change ends it
		k.m.want(t, changed(), "at the end")
	default:
		k.wantEnd(t, changed(), OutcomeConfirmed)
	}
	return confirmed
}

// TestKilledAroundTheOneWriteOfTheConfirmation kills the confirmation directly
// before, inside and directly after the write that is the answer.
func TestKilledAroundTheOneWriteOfTheConfirmation(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("before/restart=%t", restart), func(t *testing.T) {
			k := newKilled(t)
			k.run(t, doChange, "")
			k.run(t, doConfirm, stepProven)
			if k.wantOneAnswer(t, restart) {
				t.Fatal("confirmed without the write")
			}
		})
		t.Run(fmt.Sprintf("inside/restart=%t", restart), func(t *testing.T) {
			t.Parallel()
			for range 5 {
				k := makeKilled(t)
				k.run(t, doChange, "")
				if out, err := k.begin(t, doConfirm, inside+stepProven)(); wasKilled(err) {
					t.Logf("confirmed: %t", k.wantOneAnswer(t, restart))
					return
				} else if err != nil {
					t.Fatalf("confirm: %v\n%s", err, out)
				}
			}
			t.Fatal("the write was never cut off")
		})
		t.Run(fmt.Sprintf("complete but not in place/restart=%t", restart), func(t *testing.T) {
			k := newKilled(t)
			k.run(t, doChange, "")
			k.run(t, doConfirm, stepConfirmed)
			// What a kill directly before the rename leaves.
			answer, err := filepath.Glob(k.path(writtenAnswer))
			if err != nil || len(answer) != 1 {
				t.Fatalf("the answer is not on disk: %v, %v", answer, err)
			}
			unfinished := filepath.Join(filepath.Dir(answer[0]), ".confirmed.json.wskit-tmp-0123456789abcdef")
			if err := os.Rename(answer[0], unfinished); err != nil {
				t.Fatal(err)
			}
			if k.wantOneAnswer(t, restart) {
				t.Fatal("an answer that is not in place counted")
			}
		})
		t.Run(fmt.Sprintf("after/restart=%t", restart), func(t *testing.T) {
			k := newKilled(t)
			k.run(t, doChange, "")
			k.run(t, doConfirm, stepConfirmed)
			if !k.wantOneAnswer(t, restart) {
				t.Fatal("the written answer does not count")
			}
		})
	}
	t.Run("a second answer in time", func(t *testing.T) {
		k := newKilled(t)
		k.run(t, doChange, "")
		k.run(t, doConfirm, stepProven)
		k.run(t, doConfirm, "")
		k.wantEnd(t, changed(), OutcomeConfirmed)
	})
}

// TestKilledDuringTheTakeBack: the job dies at every step of a take-back. The
// next check goes on, with and without a restart.
func TestKilledDuringTheTakeBack(t *testing.T) {
	for _, step := range []string{stepClaimed, stepStopped, stepFilesBack, stepWentBack, stepDecided, stepJobRemoved, stepIdle} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", step, restart), func(t *testing.T) {
				k := newKilled(t)
				k.run(t, doChange, "")
				k.put(t, "now", "2h")
				k.run(t, doCheck, step)
				if restart {
					k.put(t, "boot", "two")
					k.put(t, "now", "1s")
				}
				k.checkNow(t)
				if read, err := k.get("service"); err != nil || read != before()[fileGate] {
					t.Errorf("the service works with %q, %v", read, err)
				}
				if step == stepJobRemoved {
					k.m.want(t, before(), "at the end")
					k.run(t, doChange, "")
					k.m.want(t, changed(), "after the next change")
					return
				}
				k.wantEnd(t, before(), OutcomeTakenBack)
			})
		}
	}
}

// waitUntilReached waits until a child hangs at its step.
func (k *killed) waitUntilReached(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(killTimeout); ; time.Sleep(5 * time.Millisecond) {
		if reached, err := k.get("reached"); err != nil || reached != "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the program did not reach its step")
		}
	}
}

// TestProgramThatHangsWithoutAState: the state file is lost while the program
// still works. The job ends the program and only then takes the change back.
func TestProgramThatHangsWithoutAState(t *testing.T) {
	k := newKilled(t)
	wait := k.begin(t, doChange, deaf+partSecond)
	ended := make(chan error, 1)
	go func() {
		_, err := wait()
		ended <- err
	}()
	k.waitUntilReached(t)
	if err := os.Remove(k.path("timer/" + stateName)); err != nil {
		t.Fatal(err)
	}
	from := time.Now()
	if r := k.checkNow(t); r == nil || r.Reason != ReasonStateLost {
		t.Fatalf("result = %+v", r)
	}
	// Without the check, the test itself ends the program after killTimeout.
	if took := time.Since(from); took > killTimeout/2 {
		t.Fatalf("the check only waited for the program: %s", took)
	}
	if err := <-ended; !wasKilled(err) {
		t.Fatalf("the program ended with %v", err)
	}
	k.wantEnd(t, before(), OutcomeTakenBack)
}

// TestProgramThatHangs: the program still works on the change when its time is
// over. The check ends it, also when it ignores the request, and takes the
// change back.
func TestProgramThatHangs(t *testing.T) {
	for _, how := range []string{hang, deaf} {
		t.Run(strings.TrimSuffix(how, ":"), func(t *testing.T) {
			k := newKilled(t)
			wait := k.begin(t, doChange, how+partSecond)
			ended := make(chan error, 1)
			go func() {
				_, err := wait()
				ended <- err
			}()
			k.waitUntilReached(t)
			if r := k.checkNow(t); r != nil {
				t.Fatalf("a check in time did something: %+v", r)
			}
			k.put(t, "now", "2h")
			r := k.checkNow(t)
			if r == nil || r.Reason != ReasonTooSlow {
				t.Fatalf("result = %+v", r)
			}
			if err := <-ended; how == deaf && !wasKilled(err) || err == nil {
				t.Fatalf("the program ended with %v", err)
			}
			k.wantEnd(t, before(), OutcomeTakenBack)
		})
	}
}
