package orca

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

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// ticket says that Prepare checked one unpacked app. It names the app by its
// file number, which a rename keeps, so a later run recognises the app also
// after it was moved into place.
type ticket struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Inode   uint64 `json:"inode"`
}

func (u *Unit) stagedApp() string { return filepath.Join(u.unpacked(), appName) }

// NeedsDownload reports whether Prepare would fetch the app for plan p.
func (u *Unit) NeedsDownload(ctx context.Context, p contract.Plan) bool {
	return installs(u, p) && !u.ticketFits(ctx, u.stagedApp()) && !u.archiveFits()
}

func installs(u *Unit, p contract.Plan) bool {
	for _, ch := range p.Changes {
		if ch.Target == u.userApp() {
			return ch.Action == contract.ActionCreate
		}
	}
	return false
}

// Prepare downloads the named version into the kit's private state folder,
// compares its SHA-256, unpacks it, and checks the maker's signature, Apple's
// notarization and the version. It changes nothing outside that folder, so
// an interrupted run can be repeated. It does nothing when p installs no app.
func (u *Unit) Prepare(ctx context.Context, p contract.Plan) error {
	if !installs(u, p) || u.ticketFits(ctx, u.stagedApp()) {
		return contextError(ctx)
	}
	if err := os.MkdirAll(u.stage(), 0o700); err != nil {
		return fmt.Errorf("create the download folder: %w", err)
	}
	if !u.archiveFits() {
		if err := u.fetch(ctx); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(u.unpacked()); err != nil {
		return fmt.Errorf("remove an earlier unpacked app: %w", err)
	}
	if err := os.Mkdir(u.unpacked(), 0o700); err != nil {
		return fmt.Errorf("create the unpack folder: %w", err)
	}
	if err := u.tools.Unpack(ctx, u.archive(), u.unpacked()); err != nil {
		return fmt.Errorf("unpack Orca: %w", err)
	}
	info, err := os.Lstat(u.stagedApp())
	if err != nil || !info.IsDir() {
		return fmt.Errorf("%w: the file holds no %s", ErrDownload, appName)
	}
	if err := u.tools.CheckApp(ctx, u.stagedApp(), BundleID, TeamID); err != nil {
		return fmt.Errorf("%w: %w", ErrDownload, err)
	}
	version, err := u.tools.AppVersion(ctx, u.stagedApp())
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDownload, err)
	}
	if version != u.version {
		return fmt.Errorf("%w: the file holds version %q, the profile names %q", ErrDownload, version, u.version)
	}
	return u.writeTicket()
}

func (u *Unit) fetch(ctx context.Context) error {
	if err := os.RemoveAll(u.archive()); err != nil {
		return fmt.Errorf("remove an earlier download: %w", err)
	}
	if err := u.tools.Download(ctx, u.DownloadAddress(), u.archive(), maxArchiveBytes); err != nil {
		return fmt.Errorf("download %s: %w", u.DownloadAddress(), err)
	}
	if u.archiveFits() {
		return nil
	}
	got, err := fileDigest(u.archive())
	if err != nil {
		return err
	}
	if err := os.Remove(u.archive()); err != nil {
		return fmt.Errorf("remove the refused download: %w", err)
	}
	return fmt.Errorf("%w: its SHA-256 is %s, the profile names %s; the file was deleted", ErrDownload, got, u.sha256)
}

func (u *Unit) archiveFits() bool {
	got, err := fileDigest(u.archive())
	return err == nil && got == u.sha256
}

// fileDigest hashes a file without following a link at its name.
func fileDigest(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) //nolint:gosec // the unit's private download folder
	if err != nil {
		return "", fmt.Errorf("open the download: %w", err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("read the download: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (u *Unit) writeTicket() error {
	inode, ok := inodeOf(u.stagedApp())
	if !ok {
		return ErrNotPrepared
	}
	// The struct holds only strings and a number, so it always encodes.
	data, _ := json.Marshal(ticket{Version: u.version, SHA256: u.sha256, Inode: inode})
	if err := os.WriteFile(u.ticketPath(), data, 0o600); err != nil {
		return fmt.Errorf("record the checked download: %w", err)
	}
	if err := os.Remove(u.archive()); err != nil {
		return fmt.Errorf("remove the unpacked download: %w", err)
	}
	return nil
}

// ticketFits reports whether app is the one Prepare checked for this request
// and still passes signature and version verification.
func (u *Unit) ticketFits(ctx context.Context, app string) bool {
	data, err := readFile(ctx, u.ticketPath())
	if err != nil || data == nil {
		return false
	}
	var t ticket
	if json.Unmarshal(data, &t) != nil || t.Version != u.version || t.SHA256 != u.sha256 {
		return false
	}
	inode, ok := inodeOf(app)
	if !ok || inode != t.Inode {
		return false
	}
	return u.verifyBundle(ctx, app)
}

func (u *Unit) verifyBundle(ctx context.Context, app string) bool {
	if err := u.tools.CheckApp(ctx, app, BundleID, TeamID); err != nil {
		return false
	}
	version, err := u.tools.AppVersion(ctx, app)
	return err == nil && version == u.version
}

func inodeOf(dir string) (uint64, bool) {
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return 0, false
	}
	return st.Ino, true
}

// Clean removes the download folder and an app that Revert moved aside. It
// touches only the unit's own state folder and may run at any time.
func (u *Unit) Clean() error {
	for _, dir := range []string{u.stage(), u.removedPath()} {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove %s: %w", dir, err)
		}
	}
	// Remove the state folder itself only when nothing is left in it.
	if err := os.Remove(u.unitState()); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, unix.ENOTEMPTY) {
		return fmt.Errorf("remove %s: %w", u.unitState(), err)
	}
	return nil
}
