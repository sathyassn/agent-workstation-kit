package platform

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
)

// CheckPrivateDir checks that path is a real folder (not a link), owned by
// this process's effective user, and not writable by group or others.
func CheckPrivateDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w: %q: %w", ErrUnsafeDir, path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %q is not a folder", ErrUnsafeDir, path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: %q has mode %v", ErrUnsafeDir, path, info.Mode().Perm())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: %q: owner unknown", ErrUnsafeDir, path)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%w: %q is owned by uid %d", ErrUnsafeDir, path, st.Uid)
	}
	return nil
}

// ErrUntrustedBinary reports a supervisor binary that is not an absolute
// path, or that root does not own, or that group or others could replace.
// It is a sentinel for errors.Is and is never reassigned.
var ErrUntrustedBinary = errors.New("binary is not trusted")

// CheckTrustedBinary checks that path is absolute and that every component
// along the full symlink path, up to and including the resolved executable
// file, is owned by root and not writable by group or others, so nobody but
// root can replace what runs.
func CheckTrustedBinary(path string) error {
	return (HostReader{}).CheckTrustedBinary(path)
}

// LooseFolder is a folder of this account that others can write in.
type LooseFolder struct {
	Path string
	// Everybody is false when only the group of the folder can write in it.
	Everybody bool
}

// LooseFolders lists the folders at and above dir that belong to this account and
// that others can write in, the highest first. Ubuntu makes every folder of plain
// mkdir writable for the group. The account can close them itself. Folders that
// are missing are left out.
func LooseFolders(dir string) []LooseFolder {
	var loose []LooseFolder
	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		if info, err := os.Lstat(p); err == nil && info.IsDir() && info.Mode().Perm()&0o022 != 0 {
			st, ok := info.Sys().(*syscall.Stat_t)
			shared := ok && st.Uid == 0 && info.Mode()&os.ModeSticky != 0 // such as /tmp, which CheckTrustedAncestors accepts
			if ok && int(st.Uid) == os.Geteuid() && !shared {
				loose = slices.Insert(loose, 0, LooseFolder{Path: p, Everybody: info.Mode().Perm()&0o002 != 0})
			}
		}
		if p == "/" || p == "." {
			return loose
		}
	}
}

// CheckTrustedAncestors checks dir and every folder above it, up to "/". As
// root, each must be owned by root; as another account, by root or that
// account. None may be writable by group or others, except a root-owned
// folder with the sticky bit, such as /tmp: the sticky bit keeps others
// from renaming or replacing entries they do not own. Anyone who could
// write such a folder could swap the path below it.
func CheckTrustedAncestors(dir string) error {
	euid := os.Geteuid()
	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("%w: %q: %w", ErrUnsafeDir, p, err)
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.IsDir() {
			return fmt.Errorf("%w: %q is not a folder", ErrUnsafeDir, p)
		}
		uid := int(st.Uid)
		if uid != 0 && (euid == 0 || uid != euid) {
			return fmt.Errorf("%w: %q is owned by uid %d", ErrUnsafeDir, p, uid)
		}
		if info.Mode().Perm()&0o022 != 0 && (uid != 0 || info.Mode()&os.ModeSticky == 0) {
			return fmt.Errorf("%w: %q has mode %v; others could replace what is below it", ErrUnsafeDir, p, info.Mode())
		}
		if p == "/" {
			return nil
		}
	}
}
