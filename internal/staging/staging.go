package staging

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

// Staging layout constants (ADR 0005 section 9).
const (
	DefaultBaseDir  = "/opt/agent-workstation-kit"
	ReleasesDirName = "releases"
	CurrentLinkName = "current"
	BinaryRelPath   = "bin/wskit"
)

var sha256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// FileSpec describes one file to stage into releases/<version>/<RelPath>.
type FileSpec struct {
	RelPath    string
	SourcePath string
	SHA256     string
	Mode       fs.FileMode
}

// Bundle is one release to stage atomically.
type Bundle struct {
	Version string
	Files   []FileSpec
}

// OwnerPolicy checks and applies root ownership on staged directories and files.
type OwnerPolicy interface {
	// EnsureRootOwned sets or verifies root ownership on path.
	EnsureRootOwned(ctx context.Context, path string) error
	// VerifyChain verifies that every path from baseDir through relPath is
	// owned by root (UID 0) and not group/world-writable.
	VerifyChain(ctx context.Context, path string) error
}

// OSOwnerPolicy enforces real POSIX UID 0 ownership and mode & 0o022 == 0.
type OSOwnerPolicy struct{}

// EnsureRootOwned checks that path is owned by UID 0 and strips group/other write bits.
func (OSOwnerPolicy) EnsureRootOwned(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ensure root ownership %s: %w", path, err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return fmt.Errorf("lstat %s: %w", path, err)
	}
	if st.Uid != 0 {
		return fmt.Errorf("%w: %s is owned by uid %d, want 0", ErrOwnershipInvalid, path, st.Uid)
	}
	if st.Mode&0o022 != 0 && st.Mode&unix.S_IFMT != unix.S_IFLNK {
		return fmt.Errorf("%w: %s has mode %#o (group/other write forbidden)", ErrOwnershipInvalid, path, st.Mode&0o777)
	}
	return nil
}

// VerifyChain walks every ancestor from "/" down to path and checks UID 0 and no group/other write.
func (OSOwnerPolicy) VerifyChain(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("verify ownership chain %s: %w", path, err)
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("%w: %q must be absolute", ErrInvalidPath, path)
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	cur := "/"
	for _, part := range parts {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		if err := (OSOwnerPolicy{}).EnsureRootOwned(ctx, cur); err != nil {
			return err
		}
	}
	return nil
}

// ValidateReleaseVersion checks that version is an exact semver pin with no
// path separators or traversal segments.
func ValidateReleaseVersion(version string) error {
	if err := registry.ValidateExactPin(version); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidVersion, err)
	}
	if strings.ContainsAny(version, `/\`) || strings.Contains(version, "..") || strings.HasPrefix(version, ".") {
		return fmt.Errorf("%w: %q contains disallowed path characters", ErrInvalidVersion, version)
	}
	return nil
}

// ValidateRelPath ensures rel is a clean, relative path inside a release directory.
func ValidateRelPath(rel string) (string, error) {
	if strings.TrimSpace(rel) == "" || filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: %q must be a non-empty relative path", ErrInvalidPath, rel)
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q escapes release directory", ErrInvalidPath, rel)
	}
	return clean, nil
}

// Stage verifies every file checksum in bundle, stages the release into
// <baseDir>/releases/<version>/, verifies ownership through owner, and swaps
// <baseDir>/current atomically.
func Stage(ctx context.Context, baseDir string, bundle Bundle, owner OwnerPolicy) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("stage: %w", err)
	}
	if owner == nil {
		owner = OSOwnerPolicy{}
	}
	if err := ValidateReleaseVersion(bundle.Version); err != nil {
		return "", err
	}
	if len(bundle.Files) == 0 {
		return "", fmt.Errorf("%w: bundle has no files", ErrInvalidPath)
	}

	// Verify every source file's SHA-256 BEFORE creating or mutating any release directory.
	type verifiedFile struct {
		rel  string
		data []byte
		mode fs.FileMode
	}
	verified := make([]verifiedFile, 0, len(bundle.Files))
	seenRel := map[string]bool{}
	for _, f := range bundle.Files {
		rel, err := ValidateRelPath(f.RelPath)
		if err != nil {
			return "", err
		}
		if seenRel[rel] {
			return "", fmt.Errorf("%w: duplicate staged file %q", ErrInvalidPath, rel)
		}
		seenRel[rel] = true
		if !sha256HexPattern.MatchString(f.SHA256) {
			return "", fmt.Errorf("%w: invalid sha256 pin for %s", ErrChecksumMismatch, rel)
		}
		data, err := readRegularFile(f.SourcePath)
		if err != nil {
			return "", fmt.Errorf("read source %s: %w", rel, err)
		}
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		if got != f.SHA256 {
			return "", fmt.Errorf("%w: %s got %s, want %s", ErrChecksumMismatch, rel, got, f.SHA256)
		}
		mode := f.Mode.Perm()
		if mode == 0 {
			mode = 0o644
		}
		// Strip any group/other write bits.
		mode &^= 0o022
		verified = append(verified, verifiedFile{rel: rel, data: data, mode: mode})
	}

	releasesDir := filepath.Join(baseDir, ReleasesDirName)
	if err := os.MkdirAll(releasesDir, 0o755); err != nil { //nolint:gosec // 0755 required for non-root traversal of staged tree
		return "", fmt.Errorf("create releases dir: %w", err)
	}
	releaseDir := filepath.Join(releasesDir, bundle.Version)

	// If releaseDir already exists, verify it matches byte-for-byte (idempotent) or fail closed.
	if info, err := os.Lstat(releaseDir); err == nil {
		if !info.IsDir() {
			return "", fmt.Errorf("%w: %s is not a directory", ErrReleaseConflict, releaseDir)
		}
		for _, vf := range verified {
			existing, rerr := readRegularFile(filepath.Join(releaseDir, vf.rel))
			if rerr != nil || sha256Hex(existing) != sha256Hex(vf.data) {
				return "", fmt.Errorf("%w: %s differs on %s", ErrReleaseConflict, bundle.Version, vf.rel)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("lstat %s: %w", releaseDir, err)
	} else {
		nonce, err := randomHex(8)
		if err != nil {
			return "", err
		}
		tmpDir := filepath.Join(releasesDir, "."+bundle.Version+".tmp-"+nonce)
		if err := os.Mkdir(tmpDir, 0o755); err != nil { //nolint:gosec // 0755 staged release dir
			return "", fmt.Errorf("mkdir temp release dir: %w", err)
		}
		cleanup := true
		defer func() {
			if cleanup {
				_ = os.RemoveAll(tmpDir)
			}
		}()

		for _, vf := range verified {
			dst := filepath.Join(tmpDir, vf.rel)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil { //nolint:gosec // 0755 subdir inside staged release
				return "", fmt.Errorf("mkdir parent for %s: %w", vf.rel, err)
			}
			if err := writeFileSynced(dst, vf.data, vf.mode); err != nil {
				return "", err
			}
			if err := owner.EnsureRootOwned(ctx, dst); err != nil {
				return "", fmt.Errorf("ensure root ownership on %s: %w", vf.rel, err)
			}
		}
		if err := owner.EnsureRootOwned(ctx, tmpDir); err != nil {
			return "", fmt.Errorf("ensure root ownership on release dir %s: %w", bundle.Version, err)
		}
		if err := syncDir(tmpDir); err != nil {
			return "", err
		}
		if err := os.Rename(tmpDir, releaseDir); err != nil {
			return "", fmt.Errorf("commit staged release %s: %w", bundle.Version, err)
		}
		cleanup = false
		if err := syncDir(releasesDir); err != nil {
			return "", err
		}
	}

	// Atomically swap <baseDir>/current -> releases/<version>.
	if err := swapCurrentSymlink(baseDir, filepath.Join(ReleasesDirName, bundle.Version)); err != nil {
		return "", err
	}
	if err := VerifyCurrentChain(ctx, baseDir, owner); err != nil {
		return "", err
	}
	return releaseDir, nil
}

// VerifyCurrentChain verifies that <baseDir>/current resolves under
// <baseDir>/releases/<version> and that the ownership policy holds for the chain.
func VerifyCurrentChain(ctx context.Context, baseDir string, owner OwnerPolicy) error {
	if owner == nil {
		owner = OSOwnerPolicy{}
	}
	currentLink := filepath.Join(baseDir, CurrentLinkName)
	info, err := os.Lstat(currentLink)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUntrustedCurrent, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("%w: %s is not a symlink", ErrUntrustedCurrent, currentLink)
	}
	resolved, err := filepath.EvalSymlinks(currentLink)
	if err != nil {
		return fmt.Errorf("%w: resolve %s: %w", ErrUntrustedCurrent, currentLink, err)
	}
	releasesRoot, err := filepath.EvalSymlinks(filepath.Join(baseDir, ReleasesDirName))
	if err != nil {
		return fmt.Errorf("%w: resolve releases root: %w", ErrUntrustedCurrent, err)
	}
	rel, err := filepath.Rel(releasesRoot, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.Contains(rel, string(filepath.Separator)) {
		return fmt.Errorf("%w: %s resolves outside releases/", ErrUntrustedCurrent, currentLink)
	}
	if err := ValidateReleaseVersion(rel); err != nil {
		return fmt.Errorf("%w: %w", ErrUntrustedCurrent, err)
	}
	if err := owner.VerifyChain(ctx, resolved); err != nil {
		return fmt.Errorf("verify ownership chain %s: %w", resolved, err)
	}
	return nil
}

// CurrentRelease returns the version currently targeted by <baseDir>/current,
// or "" if current does not exist.
func CurrentRelease(baseDir string) (string, error) {
	currentLink := filepath.Join(baseDir, CurrentLinkName)
	target, err := os.Readlink(currentLink)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("readlink %s: %w", currentLink, err)
	}
	clean := filepath.Clean(target)
	prefix := ReleasesDirName + string(filepath.Separator)
	if !strings.HasPrefix(clean, prefix) {
		return "", fmt.Errorf("%w: target %q does not start with %s", ErrUntrustedCurrent, target, prefix)
	}
	ver := strings.TrimPrefix(clean, prefix)
	if err := ValidateReleaseVersion(ver); err != nil {
		return "", fmt.Errorf("%w: %w", ErrUntrustedCurrent, err)
	}
	return ver, nil
}

func swapCurrentSymlink(baseDir, target string) error {
	nonce, err := randomHex(8)
	if err != nil {
		return err
	}
	tmpLink := filepath.Join(baseDir, "."+CurrentLinkName+".tmp-"+nonce)
	if err := os.Symlink(target, tmpLink); err != nil {
		return fmt.Errorf("create temp symlink: %w", err)
	}
	if err := os.Rename(tmpLink, filepath.Join(baseDir, CurrentLinkName)); err != nil {
		_ = os.Remove(tmpLink)
		return fmt.Errorf("swap current symlink: %w", err)
	}
	return syncDir(baseDir)
}

func readRegularFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("lstat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidPath, path)
	}
	data, err := os.ReadFile(path) //nolint:gosec // verified regular file under caller-supplied staging source
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

func writeFileSynced(path string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) //nolint:gosec // path is inside private staging temp dir
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", path, err)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // dir is staging directory
	if err != nil {
		return fmt.Errorf("open dir %s: %w", dir, err)
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return fmt.Errorf("sync dir %s: %w", dir, syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close dir %s: %w", dir, closeErr)
	}
	return nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("random nonce: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
