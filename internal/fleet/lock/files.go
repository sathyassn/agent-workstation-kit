package lock

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// Size limits for the small files the package reads whole.
const (
	maxLockBytes      = 256
	maxSignerBytes    = 16 << 10
	maxSignatureBytes = 16 << 10
	maxSumsBytes      = 4 << 10
)

// errTooLarge marks a file over its size limit; callers wrap it in their own
// sentinel.
var errTooLarge = errors.New("file is too large")

// openRegular opens path only if it is a regular file and not a link, and
// checks that the file opened is the one inspected.
func openRegular(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("inspect %s: %w", path, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("%w: %s is a link", ErrNotRegular, path)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s", ErrNotRegular, path)
	}
	f, err := os.Open(path) // #nosec G304 -- path is a fixed name under a folder the caller chose
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	opened, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("inspect %s: %w", path, err)
	}
	if !os.SameFile(info, opened) {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s was replaced while it was opened", ErrNotRegular, path)
	}
	return f, opened, nil
}

// readRegular reads a regular, unlinked file of at most limit bytes.
func readRegular(path string, limit int64) ([]byte, os.FileInfo, error) {
	f, info, err := openRegular(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	if int64(len(data)) > limit {
		return nil, nil, fmt.Errorf("%w: %s is over %d bytes", errTooLarge, path, limit)
	}
	return data, info, nil
}

// hashRegular returns the sha256 of a regular, unlinked file, and the details
// of the file it opened.
func hashRegular(path string) ([sha256.Size]byte, os.FileInfo, error) {
	var sum [sha256.Size]byte
	f, info, err := openRegular(path)
	if err != nil {
		return sum, nil, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, nil, fmt.Errorf("read %s: %w", path, err)
	}
	copy(sum[:], h.Sum(nil))
	return sum, info, nil
}
