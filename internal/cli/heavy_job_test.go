package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits/heavyjob"
)

// heavyHost is a made-up Mac with 24 GiB and 10 cores: room for one heavy job.
type heavyHost struct {
	hooks HeavyJobHooks
	env   map[string]string
	// reads counts how often the pressure was read.
	reads    atomic.Int32
	replaced []string
}

// unreadableTable makes the runner use the job's process group, which works
// on every OS.
type unreadableTable struct{}

func (unreadableTable) Processes(context.Context) ([]platform.ProcessEntry, error) {
	return nil, errors.New("not readable")
}

func (unreadableTable) Signal(context.Context, platform.ProcessIdentity, syscall.Signal) error {
	return errors.New("not readable")
}

// newHeavyHost reports the given levels one after another and then keeps the
// last one.
func newHeavyHost(t *testing.T, levels ...heavyjob.Level) *heavyHost {
	t.Helper()
	h := &heavyHost{env: map[string]string{"HOME": t.TempDir()}}
	h.hooks = HeavyJobHooks{
		OS:        macOSName,
		MemoryKiB: 24 << 20,
		Cores:     10,
		Poll:      10 * time.Millisecond,
		Grace:     10 * time.Second,
		Processes: unreadableTable{},
		Pressure: heavyjob.PressureFunc(func(context.Context) (heavyjob.Level, error) {
			return levels[min(int(h.reads.Add(1)), len(levels))-1], nil
		}),
		Replace: func(path string, argv, _ []string) error {
			h.replaced = append([]string{path}, argv...)
			return nil
		},
	}
	return h
}

// lockedBuffer is a bytes.Buffer safe for concurrent writes and reads in tests
// where a subprocess output copier and the CLI share a stream.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (h *heavyHost) execute(t *testing.T, args ...string) result {
	t.Helper()
	var out, errOut lockedBuffer
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	err := Execute(ctx, append([]string{contract.UnitResourceLimits.String()}, args...), Options{
		Stdin: strings.NewReader("in\n"), Stdout: &out, Stderr: &errOut,
		Getenv:      func(k string) string { return h.env[k] },
		accountHome: h.env["HOME"],
		Version:     testVersion, HeavyJob: &h.hooks,
	})
	return result{err: err, stdout: out.String(), stderr: errOut.String()}
}

func (h *heavyHost) stateDir() string {
	return filepath.Join(h.env["HOME"], ".local", "state", "agent-workstation-kit", heavyJobStateDir)
}

func TestHeavyRunIsTransparent(t *testing.T) {
	t.Parallel()
	for script, want := range map[string]int{
		`cat; echo problem >&2`:          0,
		`cat; echo problem >&2; exit 42`: 42,
	} {
		r := newHeavyHost(t, heavyjob.LevelNormal).execute(t, "run", "--", "/bin/sh", "-c", script)
		if got := int(ExitCodeFor(r.err)); got != want {
			t.Errorf("%s: exit %d (%v), want %d", script, got, r.err, want)
		}
		if r.stdout != "in\n" || r.stderr != "problem\n" {
			t.Errorf("%s: stdout %q, stderr %q; want only the job's own output", script, r.stdout, r.stderr)
		}
	}
}

// The options of the job stay with the job, also those that wskit knows.
func TestHeavyRunLeavesTheJobsOptionsAlone(t *testing.T) {
	t.Parallel()
	r := newHeavyHost(t, heavyjob.LevelNormal).execute(t, "run", "--name", "x", "--",
		"/bin/sh", "-c", `echo "$@"`, "job", "--json", "--apply", "--name", "y", "--", "z")
	if r.err != nil || r.stdout != "--json --apply --name y -- z\n" {
		t.Fatalf("stdout %q, stderr %q (%v)", r.stdout, r.stderr, r.err)
	}
}

func TestHeavyRunRefusesUnclearCommands(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"no job":           {"run"},
		"nothing after --": {"run", "--"},
		"no --":            {"run", "/bin/sh"},
		"word before --":   {"run", "x", "--", "/bin/sh"},
		"negative wait":    {"run", "--wait", "-1s", "--", "/bin/sh"},
		"JSON":             {"run", "--json", "--", "/bin/sh"},
	} {
		h := newHeavyHost(t, heavyjob.LevelNormal)
		r := h.execute(t, args...)
		if ExitCodeFor(r.err) != contract.ExitRefused {
			t.Errorf("%s: exit %d (%v), want %d", name, ExitCodeFor(r.err), r.err, contract.ExitRefused)
		}
		if _, err := os.Lstat(h.stateDir()); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: the state folder was created (%v)", name, err)
		}
	}
}

func TestHeavyRunWaitsAndSaysSo(t *testing.T) {
	t.Parallel()
	h := newHeavyHost(t, heavyjob.LevelWarn, heavyjob.LevelWarn, heavyjob.LevelNormal)
	r := h.execute(t, "run", "--name", "full-test", "--", "/bin/sh", "-c", "echo ran")
	if r.err != nil || r.stdout != "ran\n" {
		t.Fatalf("stdout %q, stderr %q (%v)", r.stdout, r.stderr, r.err)
	}
	for _, want := range []string{"wskit: full-test waits: memory is short (pressure level warn", "wskit: starting full-test after"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr does not say %q:\n%s", want, r.stderr)
		}
	}

	quiet := newHeavyHost(t, heavyjob.LevelWarn, heavyjob.LevelNormal).execute(t, "run", "--quiet", "--", "/bin/sh", "-c", "echo ran")
	if quiet.err != nil || quiet.stderr != "" {
		t.Errorf("with --quiet: stderr %q (%v), want nothing", quiet.stderr, quiet.err)
	}
}

func TestHeavyRunHasItsOwnExitCodes(t *testing.T) {
	t.Parallel()
	late := newHeavyHost(t, heavyjob.LevelWarn).execute(t, "run", "--quiet", "--wait", "30ms", "--", "/bin/sh", "-c", "echo ran")
	if got := int(ExitCodeFor(late.err)); got != heavyjob.ExitNotStarted || late.stdout != "" || !strings.Contains(late.stderr, "did not start") {
		t.Errorf("no room: exit %d, stdout %q, stderr %q", got, late.stdout, late.stderr)
	}
	h := newHeavyHost(t, heavyjob.LevelNormal, heavyjob.LevelNormal, heavyjob.LevelCritical)
	stopped := h.execute(t, "run", "--quiet", "--", "/bin/sh", "-c", "while :; do sleep 0.02; done")
	if got := int(ExitCodeFor(stopped.err)); got != heavyjob.ExitStopped || !strings.Contains(stopped.stderr, "stopped because memory was critically short") {
		t.Errorf("critical: exit %d, stderr %q", got, stopped.stderr)
	}
	missing := newHeavyHost(t, heavyjob.LevelNormal).execute(t, "run", "--", "no-such-program-for-this-test")
	if got := int(ExitCodeFor(missing.err)); got != heavyjob.ExitNotFound {
		t.Errorf("missing program: exit %d, stderr %q", got, missing.stderr)
	}
}

// On Linux, and inside another heavy job, this process becomes the job:
// nothing is counted, read or written.
func TestHeavyRunBecomesTheJobWhereNothingIsCounted(t *testing.T) {
	t.Parallel()
	linux := newHeavyHost(t, heavyjob.LevelCritical)
	linux.hooks.OS = "linux"
	inside := newHeavyHost(t, heavyjob.LevelCritical)
	inside.env[heavyjob.EnvInside] = "1"
	for name, h := range map[string]*heavyHost{"linux": linux, "inside": inside} {
		r := h.execute(t, "run", "--", "/bin/sh", "-c", "exit 3")
		if want := []string{"/bin/sh", "/bin/sh", "-c", "exit 3"}; r.err != nil || !slices.Equal(h.replaced, want) {
			t.Errorf("%s: became %q (%v), want %q", name, h.replaced, r.err, want)
		}
		if _, err := os.Lstat(h.stateDir()); h.reads.Load() != 0 || !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %d pressure reads, state folder %v", name, h.reads.Load(), err)
		}
	}
}

func TestHeavyJobsShowsTheLimitAndItsReason(t *testing.T) {
	t.Parallel()
	h := newHeavyHost(t, heavyjob.LevelWarn)
	r := h.execute(t, "jobs")
	if r.err != nil {
		t.Fatalf("jobs: %v", r.err)
	}
	for _, want := range []string{
		"Memory pressure: warn", "Limit: 1 at the same time (formula)", "24.0 GiB", "10 minus 2 reserved", "Running: 0", "Waiting: 0",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output does not say %q:\n%s", want, r.stdout)
		}
	}
	if _, err := os.Lstat(h.stateDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("looking at the jobs created the state folder (%v)", err)
	}

	var doc heavyJobsDocument
	if r = h.execute(t, "jobs", "--json"); r.err != nil {
		t.Fatalf("jobs --json: %v", r.err)
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || doc.SchemaVersion != 1 || !doc.Counted || doc.Limit != 1 || doc.Pressure != heavyjob.LevelWarn {
		t.Errorf("JSON = %+v (%v)", doc, err)
	}

	h.hooks.OS = "linux"
	if r = h.execute(t, "jobs"); r.err != nil || !strings.Contains(r.stdout, "agent-work memory group") {
		t.Errorf("Linux: %q (%v)", r.stdout, r.err)
	}
}

func TestHeavyJobLimitComesFromTheProfile(t *testing.T) {
	t.Parallel()
	fixture := filepath.Join("..", "..", "testdata", "profiles", "valid", "ready", "work-macos-ready.toml")
	h := newHeavyHost(t, heavyjob.LevelNormal)
	r := h.execute(t, "jobs", "--config", fixture)
	if r.err != nil || !strings.Contains(r.stdout, "Limit: 2 at the same time (override)") || !strings.Contains(r.stdout, "the default here is 1") {
		t.Errorf("from the profile: %q (%v)", r.stdout, r.err)
	}

	h.env["WSKIT_RESOURCES_HEAVY_JOBS"] = "3"
	if r = h.execute(t, "jobs", "--config", fixture); r.err != nil || !strings.Contains(r.stdout, "Limit: 3 ") {
		t.Errorf("from the environment: %q (%v)", r.stdout, r.err)
	}

	h.env["WSKIT_RESOURCES_HEAVY_JOBS"] = "0"
	r = h.execute(t, "run", "--", "/bin/sh", "-c", "echo ran")
	if ExitCodeFor(r.err) != contract.ExitRefused || r.stdout != "" || !strings.Contains(r.stderr, "resources.heavy_jobs") {
		t.Errorf("an invalid number: exit %d, stdout %q, stderr %q", ExitCodeFor(r.err), r.stdout, r.stderr)
	}
}
