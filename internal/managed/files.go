package managed

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	// maxFileSize is far above the size of a real configuration file.
	maxFileSize = 8 << 20
	modeMask    = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

	defaultFileMode fs.FileMode = 0o644
	privateMode     fs.FileMode = 0o600
	folderMode      fs.FileMode = 0o755

	// newFileMark and the token of the run stand at the end of a new file until it
	// has its name. With a dot in front, no program that reads a whole folder takes
	// it for configuration.
	newFileMark = ".wskit-"
	tokenLength = 16

	notPlain = "is not a plain file"

	openFlags = unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC
)

// live is a file as it is now, or as it shall be.
type live struct {
	exists bool
	// problem says why the kit cannot work with what is there.
	problem string
	// loses names what the file has and a new file in its place would not have.
	loses string
	data  []byte
	mode  fs.FileMode
	owner contract.Owner
}

// value is the file as text: a line with the mode and the owner, then the
// content. A file that is not there has no value.
func (l live) value() value {
	if !l.exists {
		return value{}
	}
	return value{set: true, text: fmt.Sprintf("%o %d:%d\n%s", uint32(l.mode), l.owner.UID, l.owner.GID, l.data)}
}

func (l live) digest() contract.Digest { return l.value().digest() }

// rights are the mode and the owner for a person.
func (l live) rights() string {
	return fmt.Sprintf("mode %s and owner %d:%d", l.mode, l.owner.UID, l.owner.GID)
}

func parseLive(v value) (live, error) {
	if !v.set {
		return live{}, nil
	}
	head, content, _ := strings.Cut(v.text, "\n")
	mode, owner, _ := strings.Cut(head, " ")
	uid, gid, _ := strings.Cut(owner, ":")
	m, modeErr := strconv.ParseUint(mode, 8, 32)
	u, uidErr := strconv.Atoi(uid)
	g, gidErr := strconv.Atoi(gid)
	if err := errors.Join(modeErr, uidErr, gidErr); err != nil {
		return live{}, fmt.Errorf("%w: a file starts with its mode and owner", platform.ErrInvalidStateValue)
	}
	return live{exists: true, data: []byte(content), mode: fs.FileMode(m), owner: contract.Owner{UID: u, GID: g}}, nil
}

// fileStore reads and writes the files of one part as settings, with the path as
// the key. The undo of the engine for administrators takes only files back that
// the part created. A setting goes back to any earlier value, so this way a file
// of the system or of a person comes back too.
//
// It opens each folder on the way to a file one after the other and follows no
// link, so nobody can lead a read, a write or a removal to another place.
type fileStore struct {
	host  platform.HostReader
	paths []string
	// token belongs to one run. It is in the names of its unfinished new files, so
	// after a cut the kit removes these and no others.
	token string
}

var _ comparer = (*fileStore)(nil)

func newFileStore(host platform.HostReader, paths []string) *fileStore {
	random := make([]byte, tokenLength/2)
	_, _ = rand.Read(random) // it never fails: the program would end instead
	return &fileStore{host: host, paths: paths, token: hex.EncodeToString(random)}
}

// Name returns contract.ProviderFiles.
func (*fileStore) Name() contract.StateProviderName { return contract.ProviderFiles }

func (s *fileStore) known(key contract.StateKey) error {
	if !slices.Contains(s.paths, string(key)) {
		return fmt.Errorf("%w: %s", platform.ErrStateKeyNotFound, key)
	}
	return nil
}

// Read returns the file at key. A file that is not there has no value.
func (s *fileStore) Read(_ context.Context, key contract.StateKey) (contract.State, error) {
	if err := s.known(key); err != nil {
		return contract.State{}, err
	}
	now, err := s.look(string(key))
	switch {
	case err != nil:
		return contract.State{}, err
	case now.problem != "":
		return contract.State{}, fmt.Errorf("%w: %s %s", platform.ErrInvalidStateValue, key, now.problem)
	case !now.exists:
		return contract.State{}, fmt.Errorf("%s: %w", key, platform.ErrStateNotSet)
	}
	return contract.State{Value: now.value().text}, nil
}

// writeIf replaces the file in one step, if it is still the file with the digest
// was directly before that step. No value removes it.
func (s *fileStore) writeIf(_ context.Context, key contract.StateKey, next value, was contract.Digest) error {
	if err := s.known(key); err != nil {
		return err
	}
	file, err := parseLive(next)
	if err != nil {
		return err
	}
	if file.exists {
		err = s.replace(key, file, was)
	} else {
		err = s.remove(key, was)
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	return nil
}

// place opens the folder of a file and returns the name of the file in it.
func (s *fileStore) place(path string) (dir *os.File, base string, err error) {
	name := s.hostPath(path)
	dir, err = platform.OpenDirNoFollow(filepath.Dir(name))
	return dir, filepath.Base(name), err //nolint:wrapcheck // the callers add the path
}

// hostPath is where path is on this machine. On a Mac, /etc, /var and /tmp are
// links that the system brings, so they are written as what they are.
func (s *fileStore) hostPath(path string) string {
	if s.host.Root == "" && runtime.GOOS == platform.Darwin {
		return macPath(path)
	}
	return s.host.Path(path)
}

func macPath(path string) string {
	top, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if slices.Contains([]string{"etc", "var", "tmp"}, top) {
		return "/private" + path
	}
	return path
}

// look reads a file.
func (s *fileStore) look(path string) (live, error) {
	dir, base, err := s.place(path)
	switch {
	case errors.Is(err, platform.ErrPathLink):
		return live{exists: true, problem: "is behind a link or in something that is not a folder, and wskit does not follow it"}, nil
	case err != nil:
		return seen(path, live{}, err)
	}
	defer func() { _ = dir.Close() }()
	now, err := lookIn(dir, base)
	return seen(path, now, err)
}

// seen gives the errors of a read their meaning.
func seen(path string, now live, err error) (live, error) {
	switch {
	case err == nil:
		return now, nil
	case errors.Is(err, fs.ErrNotExist):
		return live{}, nil
	case errors.Is(err, fs.ErrPermission):
		return live{}, fmt.Errorf("%w: %s", ErrNeedsAdministrator, path)
	default:
		return live{}, fmt.Errorf("read %s: %w", path, err)
	}
}

// lookIn reads base in the open folder dir. Everything it says comes from the one
// file that it opened.
func lookIn(dir *os.File, base string) (now live, err error) {
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return live{}, err //nolint:wrapcheck // look adds the path
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return live{exists: true, problem: notPlain}, nil
	}
	fd, err := unix.Openat(int(dir.Fd()), base, unix.O_RDONLY|openFlags, 0)
	if err != nil {
		return live{}, err //nolint:wrapcheck // look adds the path
	}
	f := os.NewFile(uintptr(fd), base)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return live{}, err //nolint:wrapcheck // look adds the path
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !ok:
		return live{}, errors.New("the system gives no owner")
	case !info.Mode().IsRegular():
		return live{exists: true, problem: notPlain}, nil
	case info.Size() > maxFileSize:
		return live{exists: true, problem: "is larger than expected"}, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return live{}, err //nolint:wrapcheck // look adds the path
	}
	now = live{exists: true, data: data, mode: info.Mode() & modeMask, owner: contract.Owner{UID: int(owner.Uid), GID: int(owner.Gid)}}
	switch {
	case !utf8.Valid(data):
		return live{exists: true, problem: "is not text"}, nil
	case owner.Nlink > 1:
		now.problem = "has a second name (a hard link)"
		return now, nil
	}
	lost, err := engine.LostByReplacing(f)
	if errors.Is(err, engine.ErrProtectedMetadata) {
		now.loses = "a protection of the system"
		return now, nil
	}
	now.loses = strings.Join(lost, ", ")
	return now, err //nolint:wrapcheck // look adds the path
}

// same reports whether base in dir is still the file with the digest was.
func same(key contract.StateKey, dir *os.File, base string, was contract.Digest) error {
	now, err := lookIn(dir, base)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if now.problem != "" || now.loses != "" || now.digest() != was {
		return changedMeanwhile(key)
	}
	return nil
}

func (s *fileStore) remove(key contract.StateKey, was contract.Digest) error {
	dir, base, err := s.place(string(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := same(key, dir, base, was); err != nil {
		return err
	}
	if err := unix.Unlinkat(int(dir.Fd()), base, 0); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err //nolint:wrapcheck // writeIf adds the path
	}
	return dir.Sync() //nolint:wrapcheck // writeIf adds the path
}

// replace writes next beside the file and renames it, so there is never half a
// file.
func (s *fileStore) replace(key contract.StateKey, next live, was contract.Digest) error {
	name := s.hostPath(string(key))
	base, folder := filepath.Base(name), filepath.Dir(name)
	dir, err := makeFolders(folder)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := platform.CheckTrustedAncestors(folder); err != nil {
		return err //nolint:wrapcheck // writeIf adds the path
	}
	fresh := s.fresh(base)
	err = writeNew(dir, fresh, next)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s is in the way: %w", filepath.Join(folder, fresh), err)
	}
	if err == nil {
		err = same(key, dir, base, was)
	}
	if err == nil {
		err = unix.Renameat(int(dir.Fd()), fresh, int(dir.Fd()), base)
	}
	if err != nil {
		_ = unix.Unlinkat(int(dir.Fd()), fresh, 0)
		return err //nolint:wrapcheck // writeIf adds the path
	}
	return dir.Sync() //nolint:wrapcheck // writeIf adds the path
}

// fresh is the name of a new file before it gets its own.
func (s *fileStore) fresh(base string) string { return "." + base + newFileMark + s.token }

// clean removes what a run with this token left unfinished beside the files keys.
// Names without the token belong to somebody else and stay.
func (s *fileStore) clean(keys []contract.StateKey) error {
	var errs []error
	for _, key := range keys {
		dir, base, err := s.place(string(key))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, platform.ErrPathLink) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := unix.Unlinkat(int(dir.Fd()), s.fresh(base), 0); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove %s: %w", s.fresh(base), err))
		}
		_ = dir.Close()
	}
	return errors.Join(errs...)
}

// writeNew makes a file that must not exist yet.
func writeNew(dir *os.File, base string, next live) error {
	fd, err := unix.Openat(int(dir.Fd()), base, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|openFlags, uint32(privateMode))
	if err != nil {
		return err //nolint:wrapcheck // writeIf adds the path
	}
	f := os.NewFile(uintptr(fd), base)
	_, err = f.Write(next.data)
	// Always, because a new file on a Mac gets the group of its folder. Before the
	// mode, because a change of owner clears some modes.
	if err == nil {
		err = f.Chown(next.owner.UID, next.owner.GID)
	}
	if err == nil {
		err = f.Chmod(next.mode)
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// makeFolders opens the folder path and makes what is missing of it. New folders
// stay after an undo, because others may have put files there.
func makeFolders(path string) (*os.File, error) {
	dir, err := platform.OpenDirNoFollow(path)
	if err == nil || !errors.Is(err, fs.ErrNotExist) || path == "/" {
		return dir, err //nolint:wrapcheck // writeIf adds the path
	}
	parent, err := makeFolders(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	if err := platform.CheckTrustedAncestors(filepath.Dir(path)); err != nil {
		return nil, err //nolint:wrapcheck // writeIf adds the path
	}
	made := unix.Mkdirat(int(parent.Fd()), filepath.Base(path), uint32(folderMode))
	if made != nil && !errors.Is(made, fs.ErrExist) {
		return nil, made //nolint:wrapcheck // writeIf adds the path
	}
	if dir, err = platform.OpenDirNoFollow(path); err != nil {
		return nil, err //nolint:wrapcheck // writeIf adds the path
	}
	err = parent.Sync()
	if made == nil {
		err = errors.Join(dir.Chmod(folderMode), err) // the file mask of the process can take rights away
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

func processOwner() contract.Owner { return contract.Owner{UID: os.Geteuid(), GID: os.Getegid()} }
