package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Rules that config set names when it refuses a settings file.
const (
	ruleConfigLinkedFolder = "config-linked-folder"
	ruleConfigNotPlain     = "config-not-plain-file"
	ruleConfigChanged      = "config-changed-meanwhile"

	// configKeptInfix sits between the name of the settings file and the time
	// in the name of the copy that config set keeps.
	configKeptInfix = ".before-set-"
	// configKeptTries is how many names config set tries for the copy when
	// copies of the same second exist already.
	configKeptTries = 100
)

// Errors of config set. They are sentinels for errors.Is and are never
// reassigned.
var (
	errConfigLinkedFolder = errors.New("config set follows no linked folder")
	errConfigChanged      = errors.New("the settings file changed while config set ran")
)

// configRewriteNote is the sentence that the preview of config set shows for a
// file that exists.
const configRewriteNote = "NOTE config set writes the whole file again from its values. " +
	"Comments, blank lines and the order of the keys are lost. " +
	"With --apply, a copy of the old file is kept beside it."

// configTarget is the settings file that config set changes. given is the path
// as the person wrote it; real is the same file with the links of root
// resolved, and config set reads and writes only real.
type configTarget struct {
	given, real string
	// afterLastCheck runs after the last check of the snapshot, right before
	// the rename. A test sets it to put a file there in that instant; it is nil
	// in the program.
	afterLastCheck func()
	// beforeKeptName runs when the copy of the old file is complete, right
	// before it gets its name. A test sets it to look at the folder in that
	// instant; it is nil in the program.
	beforeKeptName func() error
	// statCtime overrides engine.StatCtime in tests (for example to simulate a
	// system that gives no ctime); nil uses engine.StatCtime.
	statCtime func(unix.Stat_t) (int64, int64, bool)
}

// resolveConfigTarget refuses a path whose folder, or a folder above it, is a
// link, so that config set never writes where a link leads. Links that belong
// to root, such as /var and /tmp on a Mac, are part of the system and stay
// allowed: only root can make or change them.
func resolveConfigTarget(path string) (configTarget, error) {
	// Abs drops such an end and would name the file of the same name instead.
	if _, name := filepath.Split(path); name == "" || name == "." || name == ".." {
		return configTarget{}, configTarget{given: path}.notPlainErr(nil)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return configTarget{}, NewError(ClassFailed, fmt.Errorf("resolve %s: %w", path, err))
	}
	dir := filepath.Dir(abs)
	for p := dir; ; p = filepath.Dir(p) {
		var st unix.Stat_t
		switch err := unix.Lstat(p, &st); {
		case errors.Is(err, unix.ENOENT):
		case err != nil:
			return configTarget{}, NewError(ClassFailed, fmt.Errorf("look at %s: %w", p, err))
		case st.Mode&unix.S_IFMT == unix.S_IFLNK && st.Uid != 0:
			return configTarget{}, NewRefusal(ruleConfigLinkedFolder, fmt.Errorf(
				"%w: %s is a link. Give the path of the real folder", errConfigLinkedFolder, p))
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	// A missing folder holds no file yet; the write reports it.
	realDir, err := resolveExisting(dir)
	if err != nil {
		return configTarget{}, NewError(ClassFailed, err)
	}
	return configTarget{given: path, real: filepath.Join(realDir, filepath.Base(abs))}, nil
}

// configSnapshot records the exact content, inode identity, owner, mode,
// status-change time (ctime), and extended metadata (xattrs and ACL) of the
// settings file when config set read it, so publication can verify nothing
// changed before replacing it (and use no-clobber creation when absent).
type configSnapshot struct {
	existed   bool
	dev       uint64
	ino       uint64
	uid       uint32
	gid       uint32
	mode      fs.FileMode
	hasCtime  bool
	ctimeSec  int64
	ctimeNsec int64
	meta      engine.FileMetadata
	data      []byte
}

func (t configTarget) ctime(st unix.Stat_t) (int64, int64, bool) {
	if t.statCtime != nil {
		return t.statCtime(st)
	}
	return engine.StatCtime(st)
}

func (t configTarget) notPlainErr(err error) error {
	if err != nil {
		return NewRefusal(ruleConfigNotPlain, fmt.Errorf(
			"config set changes only a plain file with one name: %s: %w", t.given, err))
	}
	return NewRefusal(ruleConfigNotPlain, fmt.Errorf(
		"config set changes only a plain file with one name: %s", t.given))
}

func (t configTarget) changedErr() error {
	return NewRefusal(ruleConfigChanged, fmt.Errorf(
		"%w: %s. Nothing was written. Run the command again", errConfigChanged, t.given))
}

// readSnapshot returns the content, inode identity, owner, mode, ctime, and
// extended metadata of the settings file from a single no-follow open. A file
// that does not exist returns existed=false. A link, a file with a second name,
// or anything other than a plain file is refused.
func (t configTarget) readSnapshot() (configSnapshot, error) {
	dir, err := platform.OpenDirNoFollow(filepath.Dir(t.real))
	if errors.Is(err, fs.ErrNotExist) {
		return configSnapshot{existed: false}, nil
	}
	if err != nil {
		if errors.Is(err, platform.ErrPathLink) || errors.Is(err, unix.ELOOP) {
			return configSnapshot{}, t.notPlainErr(err)
		}
		return configSnapshot{}, NewError(ClassFailed, fmt.Errorf("open folder of %s: %w", t.given, err))
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(
		int(dir.Fd()),
		filepath.Base(t.real),
		unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC,
		0,
	)
	if errors.Is(err, fs.ErrNotExist) {
		return configSnapshot{existed: false}, nil
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return configSnapshot{}, t.notPlainErr(err)
		}
		return configSnapshot{}, NewError(ClassFailed, fmt.Errorf("open %s: %w", t.given, err))
	}
	f := os.NewFile(uintptr(fd), t.real)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return configSnapshot{}, NewError(ClassFailed, fmt.Errorf("stat %s: %w", t.given, err))
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return configSnapshot{}, t.notPlainErr(nil)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return configSnapshot{}, NewError(ClassFailed, fmt.Errorf("read %s: %w", t.given, err))
	}
	if int64(len(data)) != st.Size {
		return configSnapshot{}, t.changedErr()
	}
	meta, err := engine.ReadFileMetadata(f)
	if err != nil {
		return configSnapshot{}, NewError(ClassFailed, fmt.Errorf("read metadata of %s: %w", t.given, err))
	}
	ctimeSec, ctimeNsec, hasCtime := t.ctime(st)
	return configSnapshot{
		existed:   true,
		dev:       platform.FileIDFromStat(st).Dev,
		ino:       uint64(st.Ino),
		uid:       st.Uid,
		gid:       st.Gid,
		mode:      fs.FileMode(st.Mode & 0o7777).Perm(),
		hasCtime:  hasCtime,
		ctimeSec:  ctimeSec,
		ctimeNsec: ctimeNsec,
		meta:      meta,
		data:      data,
	}, nil
}

// checkUnchangedSnapshot refuses when the file's existence, content, inode
// identity, owner, permission bits, ctime, or extended metadata (xattrs/ACL)
// differ from snap.
func (t configTarget) checkUnchangedSnapshot(snap configSnapshot) error {
	now, err := t.readSnapshot()
	if err != nil {
		return err
	}
	if now.existed != snap.existed {
		return t.changedErr()
	}
	if !snap.existed {
		return nil
	}
	if now.dev != snap.dev || now.ino != snap.ino ||
		now.uid != snap.uid || now.gid != snap.gid ||
		now.mode != snap.mode ||
		now.hasCtime != snap.hasCtime ||
		(snap.hasCtime && (now.ctimeSec != snap.ctimeSec || now.ctimeNsec != snap.ctimeNsec)) ||
		!bytes.Equal(now.data, snap.data) ||
		!engine.EqualFileMetadata(now.meta, snap.meta) {
		return t.changedErr()
	}
	return nil
}

// publishSnapshot publishes rendered through the metadata-preserving atomic
// writer (preserving owner, mode, ACLs and extended attributes on existing
// files), verifying snap right before publication and using atomic no-clobber
// creation when the target was absent.
func (t configTarget) publishSnapshot(snap configSnapshot, rendered []byte, perm fs.FileMode) error {
	if err := engine.CreateFoldersNoFollow(filepath.Dir(t.real)); err != nil {
		if errors.Is(err, engine.ErrPathLink) {
			return t.notPlainErr(err)
		}
		return fmt.Errorf("create folder for %s: %w", t.given, err)
	}
	err := engine.ReplaceFilePreservingMetadataChecked(
		t.real,
		rendered,
		perm,
		!snap.existed,
		func() error {
			if err := t.checkUnchangedSnapshot(snap); err != nil {
				return err
			}
			if t.afterLastCheck != nil {
				t.afterLastCheck()
			}
			return nil
		},
	)
	if err == nil {
		return nil
	}
	var cliErr *Error
	if errors.As(err, &cliErr) {
		return err //nolint:wrapcheck // our own *Error from the callback, already worded for a person
	}
	if errors.Is(err, engine.ErrTargetChanged) {
		if !snap.existed {
			return NewRefusal(ruleConfigChanged, fmt.Errorf(
				"%w: %s appeared before publication. Nothing was written. Run the command again",
				errConfigChanged, t.given))
		}
		return t.changedErr()
	}
	return fmt.Errorf("publish %s: %w", t.given, err)
}

// keepCopy writes old beside the settings file, with owner-only permissions
// (0600), under a name that ends in the time of the change. It never replaces a
// file: when the name is taken, it adds a number. It returns the path of the
// copy, in the folder that the person named.
func (t configTarget) keepCopy(old []byte, now time.Time) (string, error) {
	const keptPerm = fs.FileMode(0o600)
	dir, err := platform.OpenDirNoFollow(filepath.Dir(t.real))
	if err != nil {
		return "", NewError(ClassFailed, fmt.Errorf("open the folder of %s: %w", t.given, err))
	}
	defer func() { _ = dir.Close() }()
	base := filepath.Base(t.real) + configKeptInfix + now.UTC().Format("20060102T150405Z")
	// The copy gets its name only when it is complete, so that a stop on the
	// way leaves no cut file that looks like a copy. Until then its name is
	// short, so that it fits wherever the name of the copy fits.
	unnamed := configKeptInfix + rand.Text()
	fd, err := unix.Openat(int(dir.Fd()), unnamed,
		unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(keptPerm))
	if err != nil {
		return "", NewError(ClassFailed, fmt.Errorf("keep a copy of %s: %w", t.given, err))
	}
	err = writeKeptCopy(os.NewFile(uintptr(fd), unnamed), old, keptPerm)
	if err == nil && t.beforeKeptName != nil {
		err = t.beforeKeptName()
	}
	name := ""
	if err == nil {
		name, err = nameKeptCopy(int(dir.Fd()), unnamed, base)
	}
	if unlinkErr := unix.Unlinkat(int(dir.Fd()), unnamed, 0); err == nil {
		err = unlinkErr
	}
	if err != nil {
		return "", NewError(ClassFailed, fmt.Errorf("keep a copy of %s: %w", t.given, err))
	}
	if err := dir.Sync(); err != nil {
		return "", NewError(ClassFailed, fmt.Errorf("keep a copy of %s: sync folder: %w", t.given, err))
	}
	return filepath.Join(filepath.Dir(t.given), name), nil
}

// nameKeptCopy links the complete copy unnamed to base, or to base with a
// number when that name is taken, and returns the name. It replaces no file.
func nameKeptCopy(dirFD int, unnamed, base string) (string, error) {
	for i := 1; i <= configKeptTries; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		err := unix.Linkat(dirFD, unnamed, dirFD, name, 0)
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, unix.EEXIST) {
			return "", fmt.Errorf("name the copy %s: %w", name, err)
		}
	}
	return "", fmt.Errorf("%d copies of this second exist", configKeptTries)
}

// writeKeptCopy sets mode exactly on the new file f, whatever the umask and
// the access list of the folder, before it writes data into f, and makes the
// content durable before it closes f.
func writeKeptCopy(f *os.File, data []byte, mode fs.FileMode) error {
	err := engine.ClearFileACL(f)
	if err == nil {
		err = f.Chmod(mode.Perm())
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// holdConfigLock takes the lock of the account that the other commands of this
// account take, so that config set never writes at the same time as one of
// them or as a second config set. It returns the function that releases it.
func holdConfigLock(ctx context.Context, opts Options, stderr io.Writer) (func(), error) {
	home, err := systemAccountHome(opts)
	if err != nil {
		return nil, err
	}
	_, hostLock, _, err := ensureAgentPlacementStatePaths(opts, home)
	if err != nil {
		return nil, NewError(ClassFailed, err)
	}
	release, err := engine.HoldLock(ctx, hostLock, func() {
		_, _ = io.WriteString(stderr, "Another "+programName+" command is changing this account now. "+
			"config set waits for it.\n")
	})
	if err != nil {
		return nil, NewError(ClassFailed, fmt.Errorf("take the lock of the account: %w", err))
	}
	return release, nil
}
