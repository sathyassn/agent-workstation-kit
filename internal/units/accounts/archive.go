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

	"golang.org/x/sys/unix"
)

// ArchiveRecord describes a verified .tar.gz archive of an account's home
// directory required before account removal on revert (EPC-014 AC-2, AC-5).
type ArchiveRecord struct {
	Account     string `json:"account"`
	HomeDir     string `json:"home_dir"`
	ArchivePath string `json:"archive_path"`
	SHA256      string `json:"sha256"`
}

// ArchiveMetaPath returns the metadata sidecar path for archivePath.
func ArchiveMetaPath(archivePath string) string {
	return archivePath + ".meta.json"
}

// ArchiveHome writes a deterministic .tar.gz archive of homeDir to archivePath
// using os.OpenRoot + O_NOFOLLOW + fstat verification on every regular file
// to prevent symlink-swap TOCTOU (EPC-014 AC-2, AC-5), writes its metadata
// sidecar atomically, and returns the ArchiveRecord with SHA-256 digest.
func ArchiveHome(ctx context.Context, account, homeDir, archivePath string) (ArchiveRecord, error) {
	if err := ctx.Err(); err != nil {
		return ArchiveRecord{}, fmt.Errorf("archive %s: %w", account, err)
	}
	cleanHome := filepath.Clean(homeDir)
	homeInfo, err := os.Lstat(cleanHome)
	if err != nil {
		return ArchiveRecord{}, fmt.Errorf("lstat home %s: %w", cleanHome, err)
	}
	if homeInfo.Mode()&os.ModeSymlink != 0 || !homeInfo.IsDir() {
		return ArchiveRecord{}, fmt.Errorf("%w: home %s is not a real directory", ErrInvalidConfig, cleanHome)
	}
	root, err := os.OpenRoot(cleanHome)
	if err != nil {
		return ArchiveRecord{}, fmt.Errorf("open root %s: %w", cleanHome, err)
	}
	defer func() { _ = root.Close() }()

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
	gz := gzip.NewWriter(mw)
	tw := tar.NewWriter(gz)

	walkErr := filepath.WalkDir(cleanHome, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("archive walk cancelled: %w", ctxErr)
		}
		rel, err := filepath.Rel(cleanHome, path)
		if err != nil {
			return fmt.Errorf("rel %s: %w", path, err)
		}
		if rel == "." {
			return nil
		}
		info, err := root.Lstat(rel)
		if err != nil {
			return fmt.Errorf("lstat %s: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", rel, err)
			}
			hdr, err := tar.FileInfoHeader(info, linkTarget)
			if err != nil {
				return fmt.Errorf("tar header %s: %w", rel, err)
			}
			hdr.Name = filepath.ToSlash(rel)
			if err := tw.WriteHeader(hdr); err != nil {
				return fmt.Errorf("write tar header %s: %w", rel, err)
			}
			return nil
		}
		if info.IsDir() {
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return fmt.Errorf("tar header %s: %w", rel, err)
			}
			hdr.Name = filepath.ToSlash(rel)
			if err := tw.WriteHeader(hdr); err != nil {
				return fmt.Errorf("write tar header %s: %w", rel, err)
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}

		// Open directory-relative with O_NOFOLLOW and fstat the opened fd
		// before copying to eliminate symlink-swap TOCTOU.
		f, err := root.OpenFile(rel, os.O_RDONLY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return fmt.Errorf("open nofollow %s: %w", rel, err)
		}
		fInfo, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return fmt.Errorf("fstat %s: %w", rel, statErr)
		}
		if !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
			_ = f.Close()
			return fmt.Errorf("%w: %s changed or ceased to be a regular file during archive", ErrInvalidConfig, rel)
		}
		hdr, err := tar.FileInfoHeader(fInfo, "")
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("tar header %s: %w", rel, err)
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			_ = f.Close()
			return fmt.Errorf("write tar header %s: %w", rel, err)
		}
		_, copyErr := io.CopyN(tw, f, fInfo.Size())
		closeErr := f.Close()
		if copyErr != nil {
			return fmt.Errorf("copy %s: %w", rel, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close %s: %w", rel, closeErr)
		}
		return nil
	})
	if walkErr != nil {
		_ = tw.Close()
		_ = gz.Close()
		_ = tmpFile.Close()
		return ArchiveRecord{}, fmt.Errorf("archive %s: %w", cleanHome, walkErr)
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = tmpFile.Close()
		return ArchiveRecord{}, fmt.Errorf("close tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		_ = tmpFile.Close()
		return ArchiveRecord{}, fmt.Errorf("close gzip: %w", err)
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
		Account:     account,
		HomeDir:     cleanHome,
		ArchivePath: filepath.Clean(archivePath),
		SHA256:      hex.EncodeToString(hasher.Sum(nil)),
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

// LoadArchiveRecord reads the archive metadata sidecar for archivePath.
func LoadArchiveRecord(archivePath string) (ArchiveRecord, error) {
	metaPath := ArchiveMetaPath(archivePath)
	info, err := os.Lstat(metaPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ArchiveRecord{}, fmt.Errorf("%w: archive metadata %s does not exist", ErrArchiveRequired, metaPath)
		}
		return ArchiveRecord{}, fmt.Errorf("%w: lstat %s: %w", ErrArchiveRequired, metaPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return ArchiveRecord{}, fmt.Errorf("%w: archive metadata %s is not a regular file", ErrArchiveRequired, metaPath)
	}
	raw, err := os.ReadFile(metaPath) //nolint:gosec // verified regular metadata file
	if err != nil {
		return ArchiveRecord{}, fmt.Errorf("%w: read %s: %w", ErrArchiveRequired, metaPath, err)
	}
	var rec ArchiveRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return ArchiveRecord{}, fmt.Errorf("%w: parse %s: %w", ErrArchiveRequired, metaPath, err)
	}
	return rec, nil
}

// VerifyArchive confirms that rec binds to expectedAccount and expectedHomeDir,
// that rec.ArchivePath is a regular non-symlink file opened with O_NOFOLLOW,
// and that its SHA-256 matches rec.SHA256.
func VerifyArchive(rec ArchiveRecord, expectedAccount, expectedHomeDir string) error {
	if expectedAccount == "" || rec.Account != expectedAccount {
		return fmt.Errorf("%w: archive bound to account %q, want %q", ErrArchiveRequired, rec.Account, expectedAccount)
	}
	if expectedHomeDir != "" && filepath.Clean(rec.HomeDir) != filepath.Clean(expectedHomeDir) {
		return fmt.Errorf("%w: archive bound to home %q, want %q", ErrArchiveRequired, rec.HomeDir, expectedHomeDir)
	}
	if rec.ArchivePath == "" || len(rec.SHA256) != 64 {
		return fmt.Errorf("%w: incomplete archive record for %s", ErrArchiveRequired, expectedAccount)
	}
	f, err := os.OpenFile(rec.ArchivePath, os.O_RDONLY|unix.O_NOFOLLOW, 0) //nolint:gosec // O_NOFOLLOW verified archive file
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: archive %s does not exist", ErrArchiveRequired, rec.ArchivePath)
		}
		return fmt.Errorf("%w: open %s: %w", ErrArchiveRequired, rec.ArchivePath, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("%w: fstat %s: %w", ErrArchiveRequired, rec.ArchivePath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: archive %s is not a regular file", ErrArchiveRequired, rec.ArchivePath)
	}
	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return fmt.Errorf("%w: read %s: %w", ErrArchiveRequired, rec.ArchivePath, err)
	}
	got := hex.EncodeToString(hasher.Sum(nil))
	if got != rec.SHA256 {
		return fmt.Errorf("%w: archive %s sha256 mismatch (got %s, want %s)", ErrArchiveRequired, rec.ArchivePath, got, rec.SHA256)
	}
	return nil
}
