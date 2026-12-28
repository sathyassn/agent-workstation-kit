package heavyjob

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	entrySchemaVersion = 1

	gateFile     = "gate.lock"
	lastStopFile = "last-stop"
	stopLogFile  = "stopped-jobs.log"
	entryPrefix  = "job-"
	entrySuffix  = ".json"
	// arrivalDigits is how many digits the number in a file name has.
	arrivalDigits = 20

	dirMode  fs.FileMode = 0o700
	fileMode fs.FileMode = 0o600

	// maxEntryBytes bounds how much of another runner's file is read.
	maxEntryBytes = 16 << 10
	// maxLogBytes bounds how much of the end of the log is read.
	maxLogBytes = 1 << 20
	gatePoll    = 10 * time.Millisecond
)

// ErrStore reports a state folder that cannot be used.
var ErrStore = errors.New("heavy-job state folder")

// State says what a runner is doing.
type State string

// Runner states.
const (
	StateWaiting  State = "waiting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
)

// Entry is what one runner records about its job. It holds the job's name
// but never its arguments, which can contain private values.
type Entry struct {
	SchemaVersion int    `json:"schema_version"`
	Name          string `json:"name"`
	State         State  `json:"state"`
	// Arrival orders the waiting jobs; Start orders the running ones.
	Arrival uint64 `json:"arrival"`
	Start   uint64 `json:"start,omitempty"`
	// ReadsPressure is false when this runner cannot read the memory
	// pressure and so cannot stop its job at the critical level.
	ReadsPressure bool      `json:"reads_pressure"`
	RunnerPID     int       `json:"runner_pid"`
	Since         time.Time `json:"since"`
}

// liveEntry is an entry whose runner is alive.
type liveEntry struct {
	Entry
	own bool
	// fresh is false for a runner that is alive but has not reported for a
	// while, for example because it is suspended.
	fresh bool
}

// Store is the state folder shared by the runners of one account.
type Store struct {
	dir string
	// staleAfter is how long a living runner may stay silent before the
	// others stop waiting for it to act.
	staleAfter time.Duration
}

// ticket is this runner's own file in the folder. The open file holds the
// lock that marks the runner as alive.
type ticket struct {
	file  *os.File
	path  string
	entry Entry
}

// openStore prepares the state folder. The folder and everything above it
// must be safe from other accounts, because its content decides which job is
// stopped.
func openStore(dir string, staleAfter time.Duration) (*Store, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("%w: %q is not an absolute path", ErrStore, dir)
	}
	if err := os.MkdirAll(dir, dirMode); err != nil { // #nosec G703 -- the account's own state folder; existingStore checks it before use
		return nil, fmt.Errorf("%w: %w", ErrStore, err)
	}
	return existingStore(dir, staleAfter)
}

// existingStore checks a folder that is already there.
func existingStore(dir string, staleAfter time.Duration) (*Store, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStore, err)
	}
	if err := platform.CheckTrustedAncestors(filepath.Dir(resolved)); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStore, err)
	}
	if err := platform.CheckPrivateDir(resolved); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStore, err)
	}
	return &Store{dir: resolved, staleAfter: staleAfter}, nil
}

func (s *Store) logPath() string { return filepath.Join(s.dir, stopLogFile) }

// openLocked opens path and tries to lock it. locked is false when another
// open file holds the lock.
func openLocked(path string, flags int) (f *os.File, locked bool, err error) {
	f, err = os.OpenFile(path, flags|unix.O_NOFOLLOW, fileMode) // #nosec G304 G703 -- a fixed name in the checked state folder
	if err != nil {
		return nil, false, fmt.Errorf("open %s: %w", path, err)
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case err == nil:
			return f, true, nil
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EWOULDBLOCK):
			return f, false, nil
		default:
			_ = f.Close()
			return nil, false, fmt.Errorf("lock %s: %w", path, err)
		}
	}
}

// unlock drops the lock before it closes the file, so a process that is just
// being started cannot keep it for a moment longer.
func unlock(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

// withGate runs fn while no other runner reads or changes the folder. The
// kernel opens the gate again when its holder dies.
func (s *Store) withGate(ctx context.Context, fn func() error) error {
	path := filepath.Join(s.dir, gateFile)
	for {
		gate, locked, err := openLocked(path, os.O_RDWR|os.O_CREATE)
		// macOS can answer "no such file" to a create that races another one.
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %w", ErrStore, err)
		}
		if locked {
			defer unlock(gate)
			return fn()
		}
		if gate != nil {
			_ = gate.Close()
		}
		timer := time.NewTimer(gatePoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: wait for %s: %w", ErrStore, path, ctx.Err())
		case <-timer.C:
		}
	}
}

// isEntryName reports whether join gives a file this name. Anything else in the
// folder belongs to somebody else and is never removed.
func isEntryName(name string) bool {
	rest, ok := strings.CutPrefix(name, entryPrefix)
	if !ok {
		return false
	}
	if rest, ok = strings.CutSuffix(rest, entrySuffix); !ok {
		return false
	}
	arrival, pid, hasPID := strings.Cut(rest, "-")
	digits := func(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }
	return len(arrival) == arrivalDigits && digits(arrival) && (!hasPID || digits(pid))
}

// scan returns the entry of every live runner, own included, and removes the
// files of dead ones. The caller holds the gate.
func (s *Store) scan(own *ticket) ([]liveEntry, error) {
	files, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStore, err)
	}
	var live []liveEntry
	if own != nil {
		live = append(live, liveEntry{Entry: own.entry, own: true, fresh: true})
	}
	for _, file := range files {
		name := file.Name()
		if !file.Type().IsRegular() || !isEntryName(name) {
			continue
		}
		path := filepath.Join(s.dir, name)
		if own != nil && path == own.path {
			continue
		}
		entry, alive, err := s.readOther(path)
		if err != nil {
			return nil, err
		}
		if alive {
			live = append(live, entry)
		}
	}
	return live, nil
}

// readOther reads another runner's file. When nobody holds its lock, that
// runner is dead: its file is removed and it does not count.
func (s *Store) readOther(path string) (liveEntry, bool, error) {
	f, unowned, err := openLocked(path, os.O_RDONLY)
	if errors.Is(err, fs.ErrNotExist) {
		return liveEntry{}, false, nil
	}
	if err != nil {
		return liveEntry{}, false, fmt.Errorf("%w: %w", ErrStore, err)
	}
	defer func() { _ = f.Close() }()
	if unowned {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) { // #nosec G703 -- an entry of the checked state folder
			return liveEntry{}, false, fmt.Errorf("%w: remove the file of a dead runner: %w", ErrStore, err)
		}
		return liveEntry{}, false, nil
	}
	info, err := f.Stat()
	if err != nil {
		return liveEntry{}, false, fmt.Errorf("%w: %w", ErrStore, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxEntryBytes))
	if err != nil {
		return liveEntry{}, false, fmt.Errorf("%w: read %s: %w", ErrStore, path, err)
	}
	entry := liveEntry{fresh: time.Since(info.ModTime()) < s.staleAfter}
	if err := json.Unmarshal(data, &entry.Entry); err != nil || entry.SchemaVersion != entrySchemaVersion {
		// Its runner lives, so it counts as a running job. It is never the
		// newest one, so it does not keep another runner from acting.
		entry.Entry = Entry{Name: "unknown job", State: StateRunning}
	}
	return entry, true, nil
}

// join adds a waiting job to the folder.
func (s *Store) join(ctx context.Context, name string, readsPressure bool) (*ticket, error) {
	var t *ticket
	err := s.withGate(ctx, func() error {
		live, err := s.scan(nil)
		if err != nil {
			return err
		}
		var last uint64
		for _, e := range live {
			last = max(last, e.Arrival)
		}
		arrival := last + 1
		path := filepath.Join(s.dir, fmt.Sprintf("%s%0*d%s", entryPrefix, arrivalDigits, arrival, entrySuffix))
		if _, err := os.Lstat(path); err == nil { // #nosec G703 -- an entry of the checked state folder
			// Only an unreadable entry can hold this number already.
			path = filepath.Join(s.dir, fmt.Sprintf("%s%0*d-%d%s", entryPrefix, arrivalDigits, arrival, os.Getpid(), entrySuffix))
		}
		f, locked, err := openLocked(path, os.O_RDWR|os.O_CREATE|os.O_EXCL)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrStore, err)
		}
		if !locked {
			_ = f.Close()
			return fmt.Errorf("%w: %s is locked by another process", ErrStore, path)
		}
		joined := &ticket{file: f, path: path, entry: Entry{
			SchemaVersion: entrySchemaVersion,
			Name:          name,
			State:         StateWaiting,
			Arrival:       arrival,
			ReadsPressure: readsPressure,
			RunnerPID:     os.Getpid(),
			Since:         time.Now(),
		}}
		if err := joined.write(); err != nil {
			_ = os.Remove(path) // #nosec G703 -- the entry just made in the checked state folder
			_ = f.Close()
			return err
		}
		t = joined
		return nil
	})
	return t, err
}

// write replaces the content of the runner's own file. It keeps the file
// itself, because the lock belongs to it. The caller holds the gate.
func (t *ticket) write() error {
	data, err := json.Marshal(t.entry)
	if err != nil {
		return fmt.Errorf("%w: encode entry: %w", ErrStore, err)
	}
	if err := t.file.Truncate(0); err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	if _, err := t.file.WriteAt(append(data, '\n'), 0); err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	return nil
}

// touch shows the others that this runner is alive and not suspended.
func (s *Store) touch(t *ticket) {
	now := time.Now()
	_ = os.Chtimes(t.path, now, now)
}

// blocker is why a job cannot start yet.
type blocker string

const (
	blockedNot      blocker = ""
	blockedPressure blocker = "pressure"
	blockedFull     blocker = "full"
	blockedQueue    blocker = "queue"
)

// tryStart marks the job as running when there is room for it. Otherwise it
// returns why not, with the names of the jobs that are running.
func (s *Store) tryStart(ctx context.Context, t *ticket, limit int, level Level) (blocker, []string, error) {
	blocked := blockedNot
	var running []string
	err := s.withGate(ctx, func() error {
		live, err := s.scan(t)
		if err != nil {
			return err
		}
		var lastStart uint64
		ahead := false
		for _, e := range live {
			lastStart = max(lastStart, e.Start)
			switch {
			case e.State != StateWaiting:
				running = append(running, e.Name)
			case !e.own && e.fresh && e.Arrival < t.entry.Arrival:
				ahead = true
			}
		}
		switch {
		case level == LevelWarn || level == LevelCritical:
			blocked = blockedPressure
		case len(running) >= limit:
			blocked = blockedFull
		case ahead:
			blocked = blockedQueue
		default:
			waiting := t.entry
			t.entry.State, t.entry.Start, t.entry.Since = StateRunning, lastStart+1, time.Now()
			if err := t.write(); err != nil {
				t.entry = waiting
				return err
			}
		}
		return nil
	})
	return blocked, running, err
}

// claimStop decides, at the critical level, whether this runner is the one
// that must stop its job now. That is the runner of the newest running job
// that can read the pressure, and only when no other job is being stopped
// and the last stop is long enough ago for its memory to have been freed.
func (s *Store) claimStop(ctx context.Context, t *ticket, settle time.Duration) (bool, error) {
	claimed := false
	err := s.withGate(ctx, func() error {
		if info, err := os.Lstat(filepath.Join(s.dir, lastStopFile)); err == nil {
			if since := time.Since(info.ModTime()); since >= 0 && since < settle {
				return nil
			}
		}
		live, err := s.scan(t)
		if err != nil {
			return err
		}
		var newest *liveEntry
		for i := range live {
			e := &live[i]
			if !e.fresh || !e.ReadsPressure {
				continue
			}
			if e.State == StateStopping {
				return nil
			}
			if e.State == StateRunning && (newest == nil || e.Start > newest.Start) {
				newest = e
			}
		}
		if newest == nil || !newest.own {
			return nil
		}
		t.entry.State = StateStopping
		if err := t.write(); err != nil {
			t.entry.State = StateRunning
			return err
		}
		claimed = true
		return nil
	})
	return claimed, err
}

// setReadsPressure records whether this runner can still read the pressure.
func (s *Store) setReadsPressure(ctx context.Context, t *ticket, reads bool) error {
	return s.withGate(ctx, func() error {
		t.entry.ReadsPressure = reads
		return t.write()
	})
}

// leave removes the job from the folder. When the folder cannot be locked in
// time, only the lock is dropped, and the next runner removes the file.
func (s *Store) leave(ctx context.Context, t *ticket, stopped bool) error {
	err := s.withGate(ctx, func() error {
		if stopped {
			if err := s.recordStopTime(); err != nil {
				return err
			}
		}
		if err := os.Remove(t.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %w", ErrStore, err)
		}
		return nil
	})
	unlock(t.file)
	return err
}

func (s *Store) recordStopTime() error {
	path := filepath.Join(s.dir, lastStopFile)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|unix.O_NOFOLLOW, fileMode) // #nosec G304 -- a fixed name in the checked state folder
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	return nil
}

// stopRecord is one line of the log of stopped jobs.
type stopRecord struct {
	Time      time.Time `json:"time"`
	Event     string    `json:"event"`
	Name      string    `json:"name"`
	Reason    string    `json:"reason"`
	RunnerPID int       `json:"runner_pid"`
	RanFor    string    `json:"ran_for"`
	Error     string    `json:"error,omitempty"`
}

// appendLog adds one line to the log of stopped jobs.
func (s *Store) appendLog(rec stopRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("%w: encode log line: %w", ErrStore, err)
	}
	f, err := os.OpenFile(s.logPath(), os.O_WRONLY|os.O_CREATE|os.O_APPEND|unix.O_NOFOLLOW, fileMode)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	_, werr := f.Write(append(data, '\n'))
	if err := errors.Join(werr, f.Close()); err != nil {
		return fmt.Errorf("%w: write the log of stopped jobs: %w", ErrStore, err)
	}
	return nil
}

// MemoryStop says, in words, whether one of the runners with these process
// numbers stopped its job for lack of memory since that time. dir is the state
// folder. It returns "" when none did, and it only reads.
func MemoryStop(dir string, runners []int, since time.Time) (string, error) {
	f, err := os.OpenFile(filepath.Join(dir, stopLogFile), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) // #nosec G304 -- a fixed name in the state folder
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("%w: read the log of stopped jobs: %w", ErrStore, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("%w: read the log of stopped jobs: %w", ErrStore, err)
	}
	// A stop is among the last lines. A first line that is cut is not JSON.
	data, err := io.ReadAll(io.NewSectionReader(f, max(0, info.Size()-maxLogBytes), maxLogBytes))
	if err != nil {
		return "", fmt.Errorf("%w: read the log of stopped jobs: %w", ErrStore, err)
	}
	for line := range strings.Lines(string(data)) {
		var rec stopRecord
		if json.Unmarshal([]byte(line), &rec) == nil && !rec.Time.Before(since) && slices.Contains(runners, rec.RunnerPID) {
			return "the heavy-job runner stopped " + rec.Name + ", because memory was critically short", nil
		}
	}
	return "", nil
}

// Snapshot is what the state folder holds at one moment.
type Snapshot struct {
	Running []Entry
	Waiting []Entry
	LogPath string
}

// ReadSnapshot returns the live jobs in the state folder dir. It creates
// nothing: a folder that does not exist holds no jobs.
func ReadSnapshot(ctx context.Context, dir string) (Snapshot, error) {
	snap := Snapshot{LogPath: filepath.Join(dir, stopLogFile)}
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return snap, nil
	}
	s, err := existingStore(dir, defaultStaleAfter)
	if err != nil {
		return Snapshot{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, gateTimeout)
	defer cancel()
	err = s.withGate(ctx, func() error {
		live, err := s.scan(nil)
		if err != nil {
			return err
		}
		for _, e := range live {
			if e.State == StateWaiting {
				snap.Waiting = append(snap.Waiting, e.Entry)
			} else {
				snap.Running = append(snap.Running, e.Entry)
			}
		}
		return nil
	})
	if err != nil {
		return Snapshot{}, err
	}
	slices.SortFunc(snap.Running, func(a, b Entry) int { return cmp.Compare(a.Start, b.Start) })
	slices.SortFunc(snap.Waiting, func(a, b Entry) int { return cmp.Compare(a.Arrival, b.Arrival) })
	return snap, nil
}
