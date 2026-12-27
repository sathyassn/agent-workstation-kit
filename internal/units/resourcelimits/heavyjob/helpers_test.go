package heavyjob

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	testTimeout = 20 * time.Second
	testPoll    = 10 * time.Millisecond
	testGrace   = 300 * time.Millisecond

	envHelper    = "HEAVYJOB_TEST_HELPER"
	envHelperDir = "HEAVYJOB_TEST_DIR"
	helperRuns   = "runs-a-job"
	helperGate   = "holds-the-gate"
)

// TestMain lets the test binary stand in for another runner, so a test can
// kill a real process that holds a place or the gate.
func TestMain(m *testing.M) {
	if role := os.Getenv(envHelper); role != "" {
		helperProcess(role, os.Getenv(envHelperDir))
		return
	}
	m.Run()
}

func helperProcess(role, dir string) {
	ctx := context.Background()
	hold := func() error {
		_, _ = os.Stdout.WriteString("ready\n")
		time.Sleep(time.Minute)
		return nil
	}
	s, err := openStore(dir, time.Minute)
	if err != nil {
		panic(err)
	}
	switch role {
	case helperRuns:
		t, err := s.join(ctx, "other-runner", true)
		if err != nil {
			panic(err)
		}
		if blocked, _, err := s.tryStart(ctx, t, 1, LevelNormal); err != nil || blocked != blockedNot {
			panic("helper could not start: " + string(blocked))
		}
		_ = hold()
	case helperGate:
		_ = s.withGate(ctx, hold)
	}
}

// startHelper starts another runner as a real process and returns once it
// holds what its role says. kill ends it the way a crash does.
func startHelper(t *testing.T, role, dir string) (kill func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0]) //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), envHelper+"="+role, envHelperDir+"="+dir)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	kill = func() {
		once.Do(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
	}
	t.Cleanup(kill)
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("helper said %q (%v), want ready", line, err)
	}
	return kill
}

// fakePressure is a made-up pressure source.
type fakePressure struct {
	mu    sync.Mutex
	level Level
	err   error
}

func pressure(level Level) *fakePressure { return &fakePressure{level: level} }

func (p *fakePressure) Level(context.Context) (Level, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.level, p.err
}

func (p *fakePressure) set(level Level) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.level = level
}

// noTable is a process table that cannot be read, as inside an agent
// sandbox. The runner then reaches the job through its process group, which
// works the same on every OS.
type noTable struct{}

var errNoTable = errors.New("process table not readable")

func (noTable) Processes(context.Context) ([]platform.ProcessEntry, error) { return nil, errNoTable }

func (noTable) Signal(context.Context, platform.ProcessIdentity, syscall.Signal) error {
	return errNoTable
}

// notices collects what the runner tells its caller.
type notices struct {
	mu   sync.Mutex
	said []string
}

func (n *notices) add(notice Notice) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.said = append(n.said, notice.Text)
}

func (n *notices) all() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.said, "\n")
}

func (n *notices) waitFor(t *testing.T, parts ...string) {
	t.Helper()
	eventually(t, "a notice with "+strings.Join(parts, " and "), func() bool {
		all := n.all()
		for _, part := range parts {
			if !strings.Contains(all, part) {
				return false
			}
		}
		return true
	})
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(testTimeout); !ok(); time.Sleep(testPoll) {
		if time.Now().After(deadline) {
			t.Fatalf("no %s within %s", what, testTimeout)
		}
	}
}

// caller is one runner and what its caller sees.
type caller struct {
	notices notices
	signals chan os.Signal
	stdout  string // path of the job's output
	result  chan Result
}

func stateDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "state", "heavy-jobs")
}

func testRunner(dir string, source PressureSource) Runner {
	return Runner{
		StateDir: dir, Pressure: source, Processes: noTable{},
		Poll: testPoll, Grace: testGrace, Settle: time.Hour, StaleAfter: time.Minute,
	}
}

// start runs a shell script as a heavy job in the background.
func start(t *testing.T, r Runner, req Request, script string, args ...string) *caller {
	t.Helper()
	c := &caller{signals: make(chan os.Signal, 1), result: make(chan Result, 1), stdout: filepath.Join(t.TempDir(), "stdout")}
	out, err := os.Create(c.stdout)
	if err != nil {
		t.Fatal(err)
	}
	r.Notify = c.notices.add
	req.Argv = append([]string{"/bin/sh", "-c", script, "job"}, args...)
	req.Env = os.Environ()
	req.Stdout, req.Stderr = out, io.Discard
	if req.Limit == 0 {
		req.Limit = 1
	}
	if req.Wait == 0 {
		req.Wait = testTimeout
	}
	go func() {
		defer func() { _ = out.Close() }()
		res, err := r.Run(context.Background(), req, c.signals)
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		c.result <- res
	}()
	return c
}

func (c *caller) wait(t *testing.T) Result {
	t.Helper()
	select {
	case res := <-c.result:
		return res
	case <-time.After(testTimeout):
		t.Fatalf("the runner did not end within %s; it said:\n%s", testTimeout, c.notices.all())
		return Result{}
	}
}

func (c *caller) output(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(c.stdout)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// waitOutput returns once the job has written want.
func (c *caller) waitOutput(t *testing.T, want string) {
	t.Helper()
	eventually(t, "job output "+want, func() bool { return strings.Contains(c.output(t), want) })
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func jobFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, entryPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}
