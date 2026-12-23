package engine

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

const logsDir = "logs"

func stepFile(run contract.RunID, step contract.StepID) string {
	return string(run) + "-" + step.String()
}

func (e *Engine) logPath(run contract.RunID, step contract.StepID) string {
	return filepath.Join(e.opts.JournalDir, logsDir, stepFile(run, step)+".log")
}

// openStepLog opens only engine-owned files under the journal. A step starts
// with an exclusive file. Failure reporting can append to that same log.
func (e *Engine) openStepLog(run contract.RunID, step contract.StepID, appendExisting bool) (*os.File, error) {
	if err := platform.ValidateRunID(run); err != nil {
		return nil, fmt.Errorf("open step log: %w", err)
	}
	if !step.Valid() {
		return nil, fmt.Errorf("invalid log step %q", step)
	}
	path := e.logPath(run, step)
	if err := e.mkdirDurable(filepath.Dir(path)); err != nil {
		return nil, err
	}
	p, err := openParent(path)
	if err != nil {
		return nil, err
	}
	defer p.close()
	flags := unix.O_WRONLY | unix.O_CREAT | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	if appendExisting {
		flags |= unix.O_APPEND
	} else {
		flags |= unix.O_EXCL
	}
	fd, err := unix.Openat(p.fd(), p.name, flags, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open step log: %w", err)
	}
	f := os.NewFile(uintptr(fd), path)
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil {
		err = fmt.Errorf("stat step log: %w", err)
	} else {
		switch {
		case st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || int(st.Uid) != os.Geteuid() || (st.Mode&0o7777)&^0o600 != 0:
			err = platform.ErrUnsafeDir
		case st.Mode&0o7777 != 0o600:
			// A restrictive umask can strip owner read/write bits on create;
			// restore exact 0600 only when no bits outside 0600 are present.
			if err = unix.Fchmod(fd, 0o600); err != nil {
				err = fmt.Errorf("chmod step log: %w", err)
			} else if err = unix.Fstat(fd, &st); err != nil {
				err = fmt.Errorf("stat step log: %w", err)
			} else if st.Mode&0o7777 != 0o600 {
				err = platform.ErrUnsafeDir
			}
		}
	}
	if err == nil {
		err = e.syncDir(p)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (e *Engine) withStepLog(run contract.RunID, step contract.StepID, fn func(io.Writer) error) error {
	return e.runWithStepLog(run, step, false, fn)
}

// withRetriedStepLog appends to the step's log: a resumed revert step keeps
// its run ID, so the log may already exist.
func (e *Engine) withRetriedStepLog(run contract.RunID, step contract.StepID, fn func(io.Writer) error) error {
	return e.runWithStepLog(run, step, true, fn)
}

func (e *Engine) runWithStepLog(run contract.RunID, step contract.StepID, appendExisting bool, fn func(io.Writer) error) (err error) {
	f, err := e.openStepLog(run, step, appendExisting)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrToolLog, err)
	}
	defer func() {
		if closeErr := errors.Join(f.Sync(), f.Close()); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("%w: %w", ErrToolLog, closeErr))
		}
	}()
	if e.opts.ToolLog != nil {
		return fn(io.MultiWriter(f, e.opts.ToolLog))
	}
	return fn(f)
}

// commandLog keeps the two output streams separate until each is redacted.
// Reads by state providers retain their raw in-process output for parsing.
type commandLog struct {
	mu  sync.Mutex
	dst io.Writer
	err error
}

func (l *commandLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return 0, l.err
	}
	n, err := l.dst.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	l.err = err
	return n, err
}

func (e *Engine) appendFailureLog(run contract.RunID, step contract.StepID, message string) error {
	f, err := e.openStepLog(run, step, true)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, "\n"+message+"\n")
	return errors.Join(err, f.Sync(), f.Close())
}

func redactEvent(ev contract.Event) contract.Event {
	ev.Text = redact.Line(ev.Text)
	if ev.Data != nil {
		data := make(map[contract.DataKey]string, len(ev.Data))
		for key, value := range ev.Data {
			data[key] = redact.Line(value)
		}
		ev.Data = data
	}
	return ev
}

// recoveryLog keeps restoration running if diagnostics fail. Its caller
// reports the write error after the host is restored.
type recoveryLog struct {
	dst io.Writer
	err error
}

func (l *recoveryLog) Write(p []byte) (int, error) {
	if l.err == nil {
		n, err := l.dst.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		l.err = err
	}
	return len(p), nil
}
