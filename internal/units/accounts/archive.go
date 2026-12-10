package accounts

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// ArchiveRecord describes a verified .tar.gz archive of an account's home
// directory required before account removal on revert (EPC-014 AC-2, AC-5).
type ArchiveRecord struct {
	Account     string `json:"account"`
	HomeDir     string `json:"home_dir"`
	ArchivePath string `json:"archive_path"`
	SHA256      string `json:"sha256"`
}

// ArchiveHome writes a deterministic .tar.gz archive of homeDir to archivePath
// (creating archivePath atomically via temp file + rename, without following
// symlinks outside homeDir) and returns its ArchiveRecord with SHA-256 digest.
func ArchiveHome(ctx context.Context, account, homeDir, archivePath string) (ArchiveRecord, error) {
	if err := ctx.Err(); err != nil {
		return ArchiveRecord{}, fmt.Errorf("archive %s: %w", account, err)
	}
	homeInfo, err := os.Lstat(homeDir)
	if err != nil {
		return ArchiveRecord{}, fmt.Errorf("lstat home %s: %w", homeDir, err)
	}
	if homeInfo.Mode()&os.ModeSymlink != 0 || !homeInfo.IsDir() {
		return ArchiveRecord{}, fmt.Errorf("%w: home %s is not a real directory", ErrInvalidConfig, homeDir)
	}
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

	walkErr := filepath.WalkDir(homeDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("archive walk cancelled: %w", ctxErr)
		}
		rel, err := filepath.Rel(homeDir, path)
		if err != nil {
			return fmt.Errorf("rel %s: %w", path, err)
		}
		if rel == "." {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("lstat %s: %w", path, err)
		}
		var linkTarget string
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err = os.Readlink(path)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", path, err)
			}
		}
		hdr, err := tar.FileInfoHeader(info, linkTarget)
		if err != nil {
			return fmt.Errorf("tar header %s: %w", rel, err)
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("write tar header %s: %w", rel, err)
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(path) //nolint:gosec // walking validated homeDir
			if err != nil {
				return fmt.Errorf("open %s: %w", path, err)
			}
			_, copyErr := io.Copy(tw, f)
			closeErr := f.Close()
			if copyErr != nil {
				return fmt.Errorf("copy %s: %w", rel, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close %s: %w", rel, closeErr)
			}
		}
		return nil
	})
	if walkErr != nil {
		_ = tw.Close()
		_ = gz.Close()
		_ = tmpFile.Close()
		return ArchiveRecord{}, fmt.Errorf("archive %s: %w", homeDir, walkErr)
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

	return ArchiveRecord{
		Account:     account,
		HomeDir:     homeDir,
		ArchivePath: archivePath,
		SHA256:      hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

// VerifyArchive confirms that rec.ArchivePath exists as a regular non-symlink
// file and its SHA-256 matches rec.SHA256.
func VerifyArchive(rec ArchiveRecord) error {
	if rec.ArchivePath == "" || len(rec.SHA256) != 64 {
		return fmt.Errorf("%w: incomplete archive record for %s", ErrArchiveRequired, rec.Account)
	}
	info, err := os.Lstat(rec.ArchivePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: archive %s does not exist", ErrArchiveRequired, rec.ArchivePath)
		}
		return fmt.Errorf("%w: lstat %s: %w", ErrArchiveRequired, rec.ArchivePath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: archive %s is not a regular file", ErrArchiveRequired, rec.ArchivePath)
	}
	data, err := os.ReadFile(rec.ArchivePath) //nolint:gosec // verified regular archive file
	if err != nil {
		return fmt.Errorf("%w: read %s: %w", ErrArchiveRequired, rec.ArchivePath, err)
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if got != rec.SHA256 {
		return fmt.Errorf("%w: archive %s sha256 mismatch (got %s, want %s)", ErrArchiveRequired, rec.ArchivePath, got, rec.SHA256)
	}
	return nil
}
