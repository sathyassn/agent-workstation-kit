package accounts

import (
	"archive/tar"
	"compress/gzip"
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
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"golang.org/x/sys/unix"
)

const maxSymlinkTargetLen = 64 * 1024

// ArchiveRecord describes a verified .tar.gz archive of an account's home
// directory required before account removal on revert (EPC-014 AC-2, AC-5).
type ArchiveRecord struct {
	Account        string          `json:"account"`
	HomeDir        string          `json:"home_dir"`
	ArchivePath    string          `json:"archive_path"`
	SHA256         string          `json:"sha256"`
	CreatedAt      time.Time       `json:"created_at"`
	ManifestDigest contract.Digest `json:"manifest_digest,omitempty"`
}

// ArchiveMetaPath returns the metadata sidecar path for archivePath.
func ArchiveMetaPath(archivePath string) string {
	return archivePath + ".meta.json"
}

// ArchiveHome opens homeDir once with O_DIRECTORY|O_NOFOLLOW and traverses
// strictly via directory-relative *at syscalls (openat O_NOFOLLOW, fstatat,
// readlinkat) to prevent symlink-swap TOCTOU (EPC-014 AC-2, AC-5), writes
// archivePath atomically, and writes its .meta.json sidecar.
func ArchiveHome(ctx context.Context, account, homeDir, archivePath string) (ArchiveRecord, error) {
	return ArchiveHomeForManifest(ctx, account, homeDir, archivePath, "")
}

// ArchiveHomeForManifest creates a verified home archive bound to account,
// homeDir, creation timestamp, and optional manifestDigest.
func ArchiveHomeForManifest(ctx context.Context, account, homeDir, archivePath string, manifestDigest contract.Digest) (ArchiveRecord, error) {
	if err := ctx.Err(); err != nil {
		return ArchiveRecord{}, fmt.Errorf("archive %s: %w", account, err)
	}
	cleanHome := filepath.Clean(homeDir)

	archiveDir := filepath.Dir(archivePath)
	if err := os.MkdirAll(archiveDir, 0o700); err != nil {
		return ArchiveRecord{}, fmt.Errorf("mkdir archive dir %s: %w", archiveDir, err)
	}

	tmpFile, err := os.CreateTemp(archiveDir, ".home-archive-*.tar.gz.tmp")
	if err != nil {
		return ArchiveRecord{}, fmt.Errorf("create temp archive: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	mw := io.MultiWriter(tmpFile, hasher)
	if err := streamHomeTar(ctx, cleanHome, mw); err != nil {
		_ = tmpFile.Close()
		return ArchiveRecord{}, err
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return ArchiveRecord{}, fmt.Errorf("chmod archive: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return ArchiveRecord{}, fmt.Errorf("sync archive: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return ArchiveRecord{}, fmt.Errorf("close archive: %w", err)
	}
	if err := os.Rename(tmpPath, archivePath); err != nil {
		return ArchiveRecord{}, fmt.Errorf("rename archive to %s: %w", archivePath, err)
	}
	cleanup = false

	rec := ArchiveRecord{
		Account:        account,
		HomeDir:        cleanHome,
		ArchivePath:    filepath.Clean(archivePath),
		SHA256:         hex.EncodeToString(hasher.Sum(nil)),
		CreatedAt:      time.Now().UTC(),
		ManifestDigest: manifestDigest,
	}
	metaBytes, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return ArchiveRecord{}, fmt.Errorf("marshal archive metadata: %w", err)
	}
	metaBytes = append(metaBytes, '\n')
	if err := os.WriteFile(ArchiveMetaPath(archivePath), metaBytes, 0o600); err != nil {
		return ArchiveRecord{}, fmt.Errorf("write archive metadata: %w", err)
	}
	return rec, nil
}

// HashHomeArchive re-streams the live homeDir through archiveDirFD into a
// deterministic tar.gz SHA-256 hash without writing to disk, so Revert can
// prove the live home has not changed since ArchiveHome ran (EPC-014 AC-2).
func HashHomeArchive(ctx context.Context, homeDir string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("hash live home %s: %w", homeDir, err)
	}
	hasher := sha256.New()
	if err := streamHomeTar(ctx, filepath.Clean(homeDir), hasher); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func streamHomeTar(ctx context.Context, cleanHome string, w io.Writer) error {
	rootFD, err := unix.Open(cleanHome, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("%w: open home %s nofollow: %w", ErrInvalidConfig, cleanHome, err)
	}
	defer func() { _ = unix.Close(rootFD) }()

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	if err := archiveDirFD(ctx, rootFD, "", tw); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return fmt.Errorf("archive %s: %w", cleanHome, err)
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return fmt.Errorf("close tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("close gzip: %w", err)
	}
	return nil
}

func archiveDirFD(ctx context.Context, dirFD int, relPrefix string, tw *tar.Writer) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("archive walk cancelled: %w", err)
	}
	dupFD, err := unix.Dup(dirFD)
	if err != nil {
		return fmt.Errorf("dup dir fd: %w", err)
	}
	dirFile := os.NewFile(uintptr(dupFD), relPrefix)
	entries, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if err != nil {
		return fmt.Errorf("readdir %q: %w", relPrefix, err)
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		if a.Name() < b.Name() {
			return -1
		}
		if a.Name() > b.Name() {
			return 1
		}
		return 0
	})

	for _, entry := range entries {
		name := entry.Name()
		rel := name
		if relPrefix != "" {
			rel = relPrefix + "/" + name
		}
		var st unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("fstatat %s: %w", rel, err)
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			target, err := readlinkAt(dirFD, name)
			if err != nil {
				return fmt.Errorf("readlinkat %s: %w", rel, err)
			}
			hdr := &tar.Header{
				Name:     rel,
				Typeflag: tar.TypeSymlink,
				Linkname: target,
				Mode:     0o777,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return fmt.Errorf("write symlink header %s: %w", rel, err)
			}
		case unix.S_IFDIR:
			subFD, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
			if err != nil {
				return fmt.Errorf("openat dir %s: %w", rel, err)
			}
			hdr := &tar.Header{
				Name:     rel + "/",
				Typeflag: tar.TypeDir,
				Mode:     int64(st.Mode & 0o777),
			}
			if err := tw.WriteHeader(hdr); err != nil {
				_ = unix.Close(subFD)
				return fmt.Errorf("write dir header %s: %w", rel, err)
			}
			subErr := archiveDirFD(ctx, subFD, rel, tw)
			_ = unix.Close(subFD)
			if subErr != nil {
				return subErr
			}
		case unix.S_IFREG:
			if err := archiveRegularAt(dirFD, name, rel, st, tw); err != nil {
				return err
			}
		}
	}
	return nil
}

func archiveRegularAt(dirFD int, name, rel string, lstatSt unix.Stat_t, tw *tar.Writer) error {
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("openat file %s: %w", rel, err)
	}
	f := os.NewFile(uintptr(fd), rel)
	defer func() { _ = f.Close() }()

	var fst unix.Stat_t
	if err := unix.Fstat(fd, &fst); err != nil {
		return fmt.Errorf("fstat %s: %w", rel, err)
	}
	if fst.Mode&unix.S_IFMT != unix.S_IFREG || fst.Dev != lstatSt.Dev || fst.Ino != lstatSt.Ino {
		return fmt.Errorf("%w: %s changed during archive", ErrInvalidConfig, rel)
	}
	if fst.Nlink > 1 {
		return fmt.Errorf("%w: refusing hard-link file %s (nlink=%d)", ErrInvalidConfig, rel, fst.Nlink)
	}
	hdr := &tar.Header{
		Name:     rel,
		Typeflag: tar.TypeReg,
		Mode:     int64(fst.Mode & 0o777),
		Size:     fst.Size,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("write file header %s: %w", rel, err)
	}
	if _, err := io.CopyN(tw, f, fst.Size); err != nil {
		return fmt.Errorf("copy %s: %w", rel, err)
	}
	return nil
}

func readlinkAt(dirFD int, name string) (string, error) {
	for size := 1024; size <= maxSymlinkTargetLen; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(dirFD, name, buf)
		if err != nil {
			return "", fmt.Errorf("readlinkat: %w", err)
		}
		if n < size {
			return string(buf[:n]), nil
		}
	}
	return "", fmt.Errorf("%w: symlink target exceeds %d bytes", ErrInvalidConfig, maxSymlinkTargetLen)
}

// LoadArchiveRecord reads the archive metadata sidecar for archivePath inside
// trustedArchiveDir using O_DIRECTORY|O_NOFOLLOW + openat O_NOFOLLOW.
func LoadArchiveRecord(trustedArchiveDir, account string) (ArchiveRecord, error) {
	dirFD, err := unix.Open(filepath.Clean(trustedArchiveDir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ArchiveRecord{}, fmt.Errorf("%w: open archive dir %s: %w", ErrArchiveRequired, trustedArchiveDir, err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	metaName := account + ".tar.gz.meta.json"
	fd, err := unix.Openat(dirFD, metaName, unix.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ArchiveRecord{}, fmt.Errorf("%w: open archive metadata %s: %w", ErrArchiveRequired, metaName, err)
	}
	f := os.NewFile(uintptr(fd), metaName)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ArchiveRecord{}, fmt.Errorf("%w: archive metadata %s is not a regular file", ErrArchiveRequired, metaName)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return ArchiveRecord{}, fmt.Errorf("%w: read %s: %w", ErrArchiveRequired, metaName, err)
	}
	var rec ArchiveRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return ArchiveRecord{}, fmt.Errorf("%w: parse %s: %w", ErrArchiveRequired, metaName, err)
	}
	return rec, nil
}

// VerifyArchive confirms that rec binds to expectedAccount, non-empty
// expectedHomeDir, a non-zero CreatedAt timestamp, and the exact expected
// filename inside trustedArchiveDir, opens the archive via
// O_DIRECTORY|O_NOFOLLOW + openat O_NOFOLLOW + fstat, and checks SHA-256.
func VerifyArchive(rec ArchiveRecord, trustedArchiveDir, expectedAccount, expectedHomeDir string) error {
	return VerifyArchiveForManifest(rec, trustedArchiveDir, expectedAccount, expectedHomeDir, "")
}

// VerifyArchiveForManifest performs all VerifyArchive checks and, when
// expectedManifestDigest is non-empty, requires rec.ManifestDigest to match.
func VerifyArchiveForManifest(rec ArchiveRecord, trustedArchiveDir, expectedAccount, expectedHomeDir string, expectedManifestDigest contract.Digest) error {
	if expectedAccount == "" || rec.Account != expectedAccount {
		return fmt.Errorf("%w: archive bound to account %q, want %q", ErrArchiveRequired, rec.Account, expectedAccount)
	}
	if expectedHomeDir == "" {
		return fmt.Errorf("%w: live home directory for %s is empty; refusing unverified removal", ErrArchiveRequired, expectedAccount)
	}
	if rec.HomeDir == "" || filepath.Clean(rec.HomeDir) != filepath.Clean(expectedHomeDir) {
		return fmt.Errorf("%w: archive bound to home %q, want %q", ErrArchiveRequired, rec.HomeDir, expectedHomeDir)
	}
	if rec.CreatedAt.IsZero() {
		return fmt.Errorf("%w: archive metadata for %s is missing created_at timestamp", ErrArchiveRequired, expectedAccount)
	}
	if expectedManifestDigest != "" && rec.ManifestDigest != expectedManifestDigest {
		return fmt.Errorf("%w: archive manifest digest %q does not match receipt manifest %q", ErrArchiveRequired, rec.ManifestDigest, expectedManifestDigest)
	}
	cleanDir := filepath.Clean(trustedArchiveDir)
	archiveName := expectedAccount + ".tar.gz"
	expectedPath := filepath.Join(cleanDir, archiveName)
	if filepath.Clean(rec.ArchivePath) != expectedPath {
		return fmt.Errorf("%w: archive path %q is outside trusted archive path %q", ErrArchiveRequired, rec.ArchivePath, expectedPath)
	}
	if len(rec.SHA256) != 64 {
		return fmt.Errorf("%w: incomplete archive sha256 for %s", ErrArchiveRequired, expectedAccount)
	}

	dirFD, err := unix.Open(cleanDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("%w: archive dir %s does not exist", ErrArchiveRequired, cleanDir)
		}
		return fmt.Errorf("%w: open archive dir %s: %w", ErrArchiveRequired, cleanDir, err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	fd, err := unix.Openat(dirFD, archiveName, unix.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("%w: open archive %s: %w", ErrArchiveRequired, expectedPath, err)
	}
	f := os.NewFile(uintptr(fd), expectedPath)
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("%w: fstat %s: %w", ErrArchiveRequired, expectedPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: archive %s is not a regular file", ErrArchiveRequired, expectedPath)
	}
	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return fmt.Errorf("%w: read %s: %w", ErrArchiveRequired, expectedPath, err)
	}
	got := hex.EncodeToString(hasher.Sum(nil))
	if got != rec.SHA256 {
		return fmt.Errorf("%w: archive %s sha256 mismatch (got %s, want %s)", ErrArchiveRequired, expectedPath, got, rec.SHA256)
	}
	return nil
}
