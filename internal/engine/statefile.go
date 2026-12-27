package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// StateFile is one small private JSON file with a lock of its own, for state
// that must be on disk before something else happens. It is written, read and
// locked like the files of the journal.
type StateFile struct {
	path, lock, work string
	e                *Engine
}

// OpenStateFile prepares the file name in dir. It creates dir when it is
// missing, and refuses one that somebody else can write to.
func OpenStateFile(dir, name string) (*StateFile, error) {
	if !filepath.IsAbs(dir) || name == "" || filepath.Base(name) != name {
		return nil, fmt.Errorf("%w: a state file needs an absolute folder and a plain name", ErrInvalidOptions)
	}
	if err := checkExistingAncestors(dir); err != nil {
		return nil, fmt.Errorf("state folder: %w", err)
	}
	e := &Engine{}
	configureFault(&e.opts)
	if err := e.mkdirAllDurable(dir); err != nil {
		return nil, fmt.Errorf("create state folder: %w", err)
	}
	if err := platform.CheckPrivateDir(dir); err != nil {
		return nil, fmt.Errorf("state folder: %w", err)
	}
	dir, err := canonical(dir)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name)
	return &StateFile{path: path, lock: path + ".lock", work: path + ".work", e: e}, nil
}

// Path is where the file is.
func (s *StateFile) Path() string { return s.path }

// WithLock runs fn while it holds the lock of the file. The system releases the
// lock when the process dies.
func (s *StateFile) WithLock(ctx context.Context, fn func() error) error {
	l, err := acquireLock(ctx, s.lock, DefaultLockPoll)
	if err != nil {
		return err
	}
	defer l.release()
	return fn()
}

// TryWork takes a second lock, for long work that only one may do at a time. It
// does not wait: ok is false while another process, or another part of this one,
// holds it. The system releases it too when the process dies.
func (s *StateFile) TryWork() (release func(), ok bool, err error) {
	now, cancel := context.WithCancel(context.Background())
	cancel()
	l, err := acquireLock(now, s.work, DefaultLockPoll)
	switch {
	case errors.Is(err, context.Canceled):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return l.release, true, nil
}

// Read decodes the file into v. A missing file is false. A file that does not
// decode is ErrCorruptRecord, and every other error means that it could not be
// read. Call it under the lock.
func (s *StateFile) Read(v any) (bool, error) { return readJSON(s.path, v) }

// Write replaces the file for a run. When it returns nil, the new content
// survives a power cut. After an error, either content can be there. It also
// removes the unfinished files of writes that were cut off, but only those for
// run or for one of earlier. Call it under the lock.
func (s *StateFile) Write(v any, run contract.RunID, earlier ...contract.RunID) error {
	p, err := openParent(s.path)
	if err != nil {
		return err
	}
	defer p.close()
	for _, id := range append(earlier, run) {
		if err := s.e.removeTemps(p, id); err != nil {
			return err
		}
	}
	return s.e.writeJSONOf(run, s.path, v)
}
