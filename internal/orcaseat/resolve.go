package orcaseat

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
)

// ErrNoTrustedCLI reports that no install path held a trusted Orca CLI. The
// wrapper exits 3 on it: a person must install or repair Orca.
var ErrNoTrustedCLI = errors.New("no trusted Orca CLI found")

// ErrUnsupportedOS reports an operating system without a known Orca layout.
var ErrUnsupportedOS = errors.New("unsupported operating system")

// The operating systems with a known Orca layout, as runtime.GOOS names them.
const (
	osLinux  = "linux"
	osDarwin = "darwin"
)

// Layout is where the Orca CLI may live on one account: the candidate paths,
// tried in order, and the folders a candidate must resolve into. All paths
// are absolute.
type Layout struct {
	Candidates  []string
	TrustedDirs []string
}

// macOS bundle path of the Orca CLI, relative to an Applications folder.
const macBundleBin = "Orca.app/Contents/Resources/bin"

// LayoutFor returns the Orca layout for goos and the account's home folder.
// home must come from the password database (AccountHome), never $HOME. The
// home folder is resolved once, so a trusted folder replaced by a link to
// somewhere else no longer matches.
//
// Linux: the CLI shim Orca puts in its terminals, then Orca's AppImage
// launcher link. macOS: the CLI inside the Orca app bundle in /Applications
// or ~/Applications, reached directly or through a link in a common bin
// folder.
func LayoutFor(goos, home string) (Layout, error) {
	if !filepath.IsAbs(home) {
		return Layout{}, fmt.Errorf("home folder %s is not absolute: %w", Show(home), fs.ErrInvalid)
	}
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve home folder: %w", err)
	}
	switch goos {
	case osLinux:
		return Layout{
			Candidates: []string{
				filepath.Join(home, ".config/orca/linux-orca-cli-shim/orca"),
				filepath.Join(home, ".local/bin/orca-ide"),
			},
			TrustedDirs: []string{
				filepath.Join(realHome, ".config/orca/linux-orca-cli-shim"),
				filepath.Join(realHome, ".cache/orca/appimage/launcher"),
			},
		}, nil
	case osDarwin:
		return Layout{
			Candidates: []string{
				filepath.Join("/Applications", macBundleBin, "orca"),
				filepath.Join(home, "Applications", macBundleBin, "orca"),
				filepath.Join(home, ".local/bin/orca"),
				"/opt/homebrew/bin/orca",
				"/usr/local/bin/orca",
			},
			TrustedDirs: []string{
				filepath.Join("/Applications", macBundleBin),
				filepath.Join(realHome, "Applications", macBundleBin),
			},
		}, nil
	default:
		return Layout{}, fmt.Errorf("%w: %s", ErrUnsupportedOS, Show(goos))
	}
}

// AccountHome returns the home folder of the account uid from the password
// database. It never reads $HOME.
func AccountHome(uid int) (string, error) {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return "", fmt.Errorf("look up account %d: %w", uid, err)
	}
	if u.HomeDir == "" || !filepath.IsAbs(u.HomeDir) {
		return "", fmt.Errorf("account %d has no absolute home folder: %w", uid, fs.ErrInvalid)
	}
	return u.HomeDir, nil
}

// Resolve returns the real path of the first candidate in layout that is a
// trusted Orca CLI for the account uid, or ErrNoTrustedCLI. Trusted means:
// the candidate resolves, links followed, to a regular file with the owner
// execute bit, directly inside one of the trusted folders, and both the file
// and that folder are owned by uid or root and not writable by group or
// others.
func Resolve(layout Layout, uid int) (string, error) {
	for _, candidate := range layout.Candidates {
		if real, ok := trustedTarget(candidate, layout.TrustedDirs, uid); ok {
			return real, nil
		}
	}
	return "", ErrNoTrustedCLI
}

func trustedTarget(candidate string, trusted []string, uid int) (string, bool) {
	real, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", false
	}
	dir := filepath.Dir(real)
	if !slices.Contains(trusted, dir) {
		return "", false
	}
	info, err := os.Lstat(real)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o100 == 0 {
		return "", false
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil || !dirInfo.IsDir() {
		return "", false
	}
	if !safeOwner(info, uid) || !safeOwner(dirInfo, uid) {
		return "", false
	}
	return real, true
}

// safeOwner reports whether info is owned by uid or root and is not writable
// by group or others.
func safeOwner(info fs.FileInfo, uid int) bool {
	owner, ok := ownerOf(info)
	if !ok || (owner != uid && owner != 0) {
		return false
	}
	return info.Mode().Perm()&0o022 == 0
}
