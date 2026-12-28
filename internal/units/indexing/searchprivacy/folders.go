package searchprivacy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	usersFolder   = "/Users"
	listSeparator = ","
)

// parseFolders returns the named folders in order, each once. A name is taken as
// it is, because a folder can begin or end with a blank.
func parseFolders(raw string) ([]string, error) {
	var names []string
	for name := range strings.SplitSeq(raw, listSeparator) {
		if name == "" {
			continue
		}
		if err := checkFolder(name); err != nil {
			return nil, err
		}
		names = append(names, startupPath(name))
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// outermost returns the folders in order, without a folder that is inside
// another one on the same volume. A folder on another volume mounted inside
// the first keeps its own entry, because each volume has its own Search
// Privacy list.
func (u *Unit) outermost(folders []string) ([]string, error) {
	sorted := slices.Compact(slices.Sorted(slices.Values(folders)))
	volumes := make(map[string]string, len(sorted))
	for _, folder := range sorted {
		vol, err := u.volumeOf(folder)
		if err != nil {
			return nil, err
		}
		volumes[folder] = vol
	}
	var out []string
	for i, folder := range sorted {
		twice := slices.ContainsFunc(sorted[:i], func(o string) bool { return u.same(o, folder) })
		covered := slices.ContainsFunc(sorted, func(o string) bool {
			return u.same(volumes[folder], volumes[o]) && u.inside(folder, o)
		})
		if !twice && !covered {
			out = append(out, folder)
		}
	}
	return out, nil
}

// coveredBy reports whether folder is inside above on the same volume.
func (u *Unit) coveredBy(folder, above string) (bool, error) {
	if !u.inside(folder, above) {
		return false, nil
	}
	vFolder, err := u.volumeOf(folder)
	if err != nil {
		return false, err
	}
	vAbove, err := u.volumeOf(above)
	if err != nil {
		return false, err
	}
	return u.same(vFolder, vAbove), nil
}

// inside reports whether folder is somewhere below above.
func (u *Unit) inside(folder, above string) bool {
	for p := path.Dir(folder); p != "/"; p = path.Dir(p) {
		if u.same(p, above) {
			return true
		}
	}
	return false
}

// checkFolder refuses a folder that holds more than projects. Without it a
// typing mistake could take a whole home folder out of the search.
func checkFolder(name string) error {
	clean := startupPath(name)
	switch {
	case strings.ContainsFunc(name, unicode.IsControl):
		return fmt.Errorf("%w: %q has a line break or another control character", ErrInvalidConfig, name)
	case !path.IsAbs(name):
		return fmt.Errorf("%w: %q is not a full path", ErrInvalidConfig, name)
	case path.Dir(clean) == "/", path.Dir(clean) == usersFolder:
		return fmt.Errorf("%w: %s holds more than projects; name the folder with the projects", ErrInvalidConfig, clean)
	}
	return nil
}

func (u *Unit) hostPath(name string) string { return filepath.Join(u.opts.Root, name) }

// resolve returns the real path of a folder. The answer is false when there is
// no such folder.
func (u *Unit) resolve(name string) (string, bool, error) {
	host, err := filepath.EvalSymlinks(u.hostPath(name))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if errors.Is(err, fs.ErrPermission) {
		return "", false, fmt.Errorf("%w: %s", ErrNeedsAdministrator, name)
	}
	if err != nil {
		return "", false, fmt.Errorf("find %s: %w", name, err)
	}
	info, err := os.Stat(host)
	if err != nil {
		return "", false, fmt.Errorf("find %s: %w", name, err)
	}
	if !info.IsDir() {
		return "", false, fmt.Errorf("%w: %s is not a folder", ErrInvalidConfig, name)
	}
	rel, err := filepath.Rel(filepath.Join("/", u.opts.Root), host)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false, fmt.Errorf("%w: %s leads out of the checked folder", ErrInvalidConfig, name)
	}
	folder := startupPath("/" + rel)
	return folder, true, checkFolder(folder)
}

// startupPath turns the long name of a folder on the startup disk into the
// name that people see.
func startupPath(name string) string {
	name = path.Clean(name)
	if name == darwin.DataVolume {
		return "/"
	}
	if rest, ok := strings.CutPrefix(name, darwin.DataVolume+"/"); ok {
		return "/" + rest
	}
	return name
}

// volumeOf returns where the volume of a folder is mounted, also when the
// folder is gone.
func (u *Unit) volumeOf(folder string) (string, error) {
	for name := folder; ; name = path.Dir(name) {
		if _, err := os.Lstat(u.hostPath(name)); err == nil || name == "/" {
			volume, err := u.mountPoint(u.hostPath(name))
			if err != nil {
				return "", fmt.Errorf("find the volume of %s: %w", folder, err)
			}
			if volume == "/" {
				// "/" is the sealed system volume. Its list is not the one
				// for the folders of people.
				volume = darwin.DataVolume
			}
			return volume, nil
		}
	}
}

// volumeState is what macOS says about the search on one volume.
type volumeState struct {
	off     bool
	entries []string
	// listErr says why the list could not be read.
	listErr error
}

// look reads each volume once, so all folders are judged by one reading.
type look struct {
	unit    *Unit
	volumes map[string]volumeState
}

func (u *Unit) newLook() *look { return &look{unit: u, volumes: map[string]volumeState{}} }

func (l *look) volume(ctx context.Context, volume string) (volumeState, error) {
	if st, ok := l.volumes[volume]; ok {
		return st, nil
	}
	var st volumeState
	var err error
	if st.off, err = l.unit.search.Off(ctx, volume); err != nil {
		return volumeState{}, fmt.Errorf("ask whether the search is on: %w", err)
	}
	st.entries, st.listErr = l.unit.search.Excluded(ctx, volume)
	if err := ctx.Err(); err != nil {
		return volumeState{}, fmt.Errorf("read the list Search Privacy: %w", err)
	}
	l.volumes[volume] = st
	return st, nil
}

// folderView is one folder as macOS treats it now.
type folderView struct {
	path   string
	volume string
	state  volumeState
	// by is the entry that leaves the folder out; empty when there is none.
	by string
	// named is true when an entry names the folder itself, and not only a
	// folder above it.
	named bool
}

func (l *look) folder(ctx context.Context, name string) (folderView, error) {
	volume, err := l.unit.volumeOf(name)
	if err != nil {
		return folderView{}, err
	}
	st, err := l.volume(ctx, volume)
	if err != nil {
		return folderView{}, err
	}
	v := folderView{path: name, volume: volume, state: st}
	above := []string{volume}
	if !l.unit.same(name, volume) {
		for p := path.Dir(name); !l.unit.same(p, volume); p = path.Dir(p) {
			above = append(above, p)
			if p == "/" {
				break
			}
		}
	}
	for _, entry := range st.entries {
		meant := entryPath(entry, volume)
		if l.unit.same(meant, name) {
			v.by, v.named = entry, true
			return v, nil
		}
		if v.by == "" && slices.ContainsFunc(above, func(a string) bool { return l.unit.same(meant, a) }) {
			v.by = entry
		}
	}
	return v, nil
}

// entryPath returns the folder that an entry means. macOS can write it with the
// path of its volume in front or from the root of its volume. An entry never
// means a folder of another volume: "/Volumes" in the list of a second disk is a
// folder on that disk.
func entryPath(entry, volume string) string {
	if entry == volume || strings.HasPrefix(entry, volume+"/") {
		return startupPath(entry)
	}
	return startupPath(path.Join(volume, entry))
}

// same reports whether two names are one folder. It asks the file system,
// because one folder can be written with other capital letters.
func (u *Unit) same(a, b string) bool {
	if startupPath(a) == startupPath(b) {
		return true
	}
	infoA, errA := os.Lstat(u.hostPath(a))
	infoB, errB := os.Lstat(u.hostPath(b))
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}
