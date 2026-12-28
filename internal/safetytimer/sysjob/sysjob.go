// Package sysjob is the job of the operating system that calls the check of the
// safety timer: every 30 seconds, and at each start of the machine. It is a timer
// of systemd on Linux and a daemon of launchd on macOS.
//
// On macOS the daemon stays and counts the 30 seconds itself, so its second check shows
// before a change that it goes on. launchd starts it again when it ends.
//
// The job runs a copy of wskit that is made for it, so an update of wskit cannot
// change the program that takes the change back. Before each check the system
// compares the copy with its checksum. When the copy is damaged, the installed
// wskit does the check, because a change that nobody confirms must go back.
//
// The definition of the job also holds the run and the program that makes the
// change. The check can take the change back with that alone.
package sysjob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/safetytimer"
)

const (
	// CheckCommand is the command of wskit that the job calls.
	CheckCommand = "safety-timer-check"
	// FlagRun names the run of the job in that call.
	FlagRun = "--run"

	// interval is the time between two checks.
	interval = 30 * time.Second
	// earlyInterval is the time between the first two checks of a job that repeats
	// them itself. They show that it goes on, before anything is changed.
	earlyInterval = 2 * time.Second

	// errorsName gets what the job writes when it cannot check at all. systemd keeps
	// that itself.
	errorsName = "job-errors.log"

	guardMark  = "wskit-guard:"
	copyPrefix = "wskit-"

	definitionMode fs.FileMode = 0o644
	programMode    fs.FileMode = 0o700
)

var (
	// ErrBusy reports a job that is there for another run.
	ErrBusy = errors.New("the job of the safety timer is there for another run")
	// ErrNotStarted reports a job that the system does not run.
	ErrNotStarted = errors.New("the system did not start the job of the safety timer")
)

// Options describe the job.
type Options struct {
	// Dir is the private folder for the copy of the program.
	Dir string
	// Program is wskit as it runs now, and Installed the one that is used when the
	// copy is damaged.
	Program, Installed string
	// Host is the machine. Its zero value is this one.
	Host platform.HostReader
}

// definitions are what systemd and launchd do differently.
type definitions interface {
	// folder holds the definitions. main is the name of the one with the guard, and
	// run is the run that a name belongs to, or empty.
	folder() string
	main(run contract.RunID) string
	run(name string) contract.RunID
	// texts returns the definitions by name. Each has guardLine in a comment and
	// runs argv.
	texts(run contract.RunID, guardLine string, argv []string) (map[string]string, error)
	// checksum is the command of the system that checks a file, for the shell. It
	// reads "digest  path".
	checksum() string
	// repeats says that the job stays and repeats the check itself. Otherwise the
	// system starts it for each check.
	repeats() bool
	// early is how many checks the job makes in its first seconds.
	early() int
	// start makes the system run the job now and at each start, and confirms it.
	start(ctx context.Context, run contract.RunID) error
	// remove takes the job out of the system, and drop removes one of its files. It
	// may end this process.
	remove(ctx context.Context, run contract.RunID, drop func(name string) error) error
}

// Job implements safetytimer.Job.
type Job struct {
	o    Options
	defs definitions
}

var _ safetytimer.Job = (*Job)(nil)

func newJob(o Options, d definitions) (*Job, error) {
	for _, path := range []string{o.Dir, o.Program, o.Installed} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "'\n") {
			return nil, fmt.Errorf("the job of the safety timer: path %q", path)
		}
	}
	return &Job{o: o, defs: d}, nil
}

func (j *Job) definition(name string) string { return filepath.Join(j.defs.folder(), name) }

func (j *Job) program(run contract.RunID) string {
	return filepath.Join(j.o.Dir, copyPrefix+string(run))
}

// Install makes the copy, writes the definitions and starts the job.
func (j *Job) Install(ctx context.Context, g safetytimer.Guard) error {
	if err := platform.ValidateRunID(g.Run); err != nil {
		return fmt.Errorf("the job of the safety timer: %w", err)
	}
	now, err := j.Installed(ctx)
	if err != nil {
		return err
	}
	if now.Run != "" && now.Run != g.Run {
		return fmt.Errorf("%w: %s", ErrBusy, now.Run)
	}
	// What an earlier job wrote says nothing about this one.
	if err := drop(j.o.Host.Path(filepath.Join(j.o.Dir, errorsName))); err != nil {
		return err
	}
	digest, err := j.copyProgram(g.Run)
	if err != nil {
		return fmt.Errorf("copy the program for the safety timer: %w", err)
	}
	mark, err := encodeGuard(g)
	if err != nil {
		return err
	}
	texts, err := j.defs.texts(g.Run, mark, j.command(g.Run, digest))
	if err != nil {
		return err
	}
	// The one with the guard is first here and last in Remove. While it is there,
	// the job can be there too.
	main := j.defs.main(g.Run)
	if err := j.write(main, texts[main]); err != nil {
		return err
	}
	for name, text := range texts {
		if name != main {
			if err := j.write(name, text); err != nil {
				return err
			}
		}
	}
	if err := j.defs.start(ctx, g.Run); err != nil {
		return fmt.Errorf("%w: %w", ErrNotStarted, err)
	}
	return nil
}

// checkScript checks the copy and runs it. Status 126 and 127 mean that the system
// could not run the copy at all.
//
// The checksum tool writes nothing to the output or to the log of the job. A copy that
// is gone or damaged is no error there: the installed program then runs.
//
// It stays one line, so the way back does not depend on how a line break is written:
// launchd of macOS 26 cut an earlier script at one, and what was left did nothing and
// ended with 0.
const checkScript = `d=$1 c=$2 s=$3; shift 3; ` +
	`if printf '%s  %s\n' "$d" "$c" | CHECKSUM >/dev/null 2>&1; then "$c" "$@"; r=$?; case $r in 126|127) ;; *) exit $r;; esac; fi; ` +
	`exec "$s" "$@"`

// repeatScript makes the check of checkScript again and again, first after $1 seconds and
// then every $2. The next check does not wait for the last one, so a check that hangs
// stops no other. Only one of them takes a change back at a time.
const repeatScript = `first=$1 next=$2; shift 2; check() { ` + checkScript + `; }; ` +
	`while :; do check "$@" & /bin/sleep "$first" || exit 1; first=$next; done`

func (j *Job) command(run contract.RunID, digest string) []string {
	return j.commandEvery(run, digest, strconv.Itoa(int(earlyInterval.Seconds())), strconv.Itoa(int(interval.Seconds())))
}

func (j *Job) commandEvery(run contract.RunID, digest, first, next string) []string {
	script, times := checkScript, []string(nil)
	if j.defs.repeats() {
		script, times = repeatScript, []string{first, next}
	}
	return slices.Concat(
		[]string{"/bin/sh", "-c", strings.Replace(script, "CHECKSUM", j.defs.checksum(), 1), "sh"}, times,
		[]string{digest, j.o.Host.Path(j.program(run)), j.o.Installed, CheckCommand, FlagRun, string(run)},
	)
}

// EarlyChecks is how many checks the job makes in its first seconds.
func (j *Job) EarlyChecks() int { return j.defs.early() }

// Installed reads the guard from the definition. It also reports a job whose
// definition is damaged, by the run in its name.
func (j *Job) Installed(ctx context.Context) (safetytimer.Guard, error) {
	if err := ctx.Err(); err != nil {
		return safetytimer.Guard{}, fmt.Errorf("look for the job of the safety timer: %w", err)
	}
	names, err := j.o.Host.Names(j.defs.folder())
	if err != nil {
		return safetytimer.Guard{}, fmt.Errorf("look for the job of the safety timer: %w", err)
	}
	var found safetytimer.Guard
	for _, name := range names {
		run := j.defs.run(name)
		if run == "" {
			continue
		}
		if found.Run != "" {
			return safetytimer.Guard{}, fmt.Errorf("%w: both %s and %s are there", ErrBusy, found.Run, run)
		}
		text, err := j.o.Host.Text(j.definition(name))
		if err != nil {
			return safetytimer.Guard{}, fmt.Errorf("read the job of the safety timer: %w", err)
		}
		found = decodeGuard(text)
		if found.Run != run {
			found = safetytimer.Guard{Run: run}
		}
	}
	return found, nil
}

// Remove removes the job of run, and nothing of any other run. It also ends a job
// whose files are gone already.
func (j *Job) Remove(ctx context.Context, run contract.RunID) error {
	if err := platform.ValidateRunID(run); err != nil {
		return fmt.Errorf("the job of the safety timer: %w", err)
	}
	// The copy goes first. The program that runs from it goes on.
	if err := drop(j.o.Host.Path(j.program(run))); err != nil {
		return err
	}
	if err := j.defs.remove(ctx, run, func(name string) error {
		return drop(j.o.Host.Path(j.definition(name)))
	}); err != nil {
		return fmt.Errorf("remove the job of the safety timer: %w", err)
	}
	return nil
}

func drop(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove a file of the safety timer: %w", err)
	}
	return syncFolder(filepath.Dir(path))
}

func (j *Job) write(name, text string) error {
	path := j.o.Host.Path(j.definition(name))
	if err := place(path, definitionMode, func(w io.Writer) error {
		_, err := io.WriteString(w, text)
		return err //nolint:wrapcheck // place says what was written
	}); err != nil {
		return fmt.Errorf("write the job of the safety timer: %w", err)
	}
	return nil
}

func (j *Job) copyProgram(run contract.RunID) (digest string, err error) {
	from, err := os.Open(j.o.Program)
	if err != nil {
		return "", fmt.Errorf("open: %w", err)
	}
	defer func() { _ = from.Close() }()
	h := sha256.New()
	if err := place(j.o.Host.Path(j.program(run)), programMode, func(w io.Writer) error {
		_, err := io.Copy(io.MultiWriter(w, h), from)
		return err //nolint:wrapcheck // place says what was written
	}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// place writes a file under another name and then gives it its own, so a cut
// leaves the old one or the new one. The other name begins with a dot, which
// neither systemd nor launchd reads.
func place(path string, mode fs.FileMode, fill func(io.Writer) error) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if err := errors.Join(fill(f), f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return syncFolder(filepath.Dir(path))
}

func syncFolder(dir string) error {
	f, err := os.Open(dir) //nolint:gosec // a fixed folder of the system or of the kit
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("write %s to the disk: %w", dir, err)
	}
	return nil
}

func encodeGuard(g safetytimer.Guard) (string, error) {
	data, err := json.Marshal(g)
	if err != nil {
		return "", fmt.Errorf("encode the run of the safety timer: %w", err)
	}
	return guardMark + " " + hex.EncodeToString(data), nil
}

// decodeGuard returns an empty guard for a text that does not hold one.
func decodeGuard(text string) (g safetytimer.Guard) {
	_, rest, _ := strings.Cut(text, guardMark)
	word, _, _ := strings.Cut(strings.TrimSpace(rest), "\n")
	word, _, _ = strings.Cut(word, " ")
	data, err := hex.DecodeString(word)
	if err != nil || json.Unmarshal(data, &g) != nil {
		return safetytimer.Guard{}
	}
	return g
}
