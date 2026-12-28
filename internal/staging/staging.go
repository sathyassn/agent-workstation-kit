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
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

// Staging layout constants (ADR 0005 section 9).
const (
	DefaultBaseDir  = "/opt/agent-workstation-kit"
	ReleasesDirName = "releases"
	CurrentLinkName = "current"
	BinaryRelPath   = "bin/wskit"
	stagingLockName = ".staging.lock"
)

// stagedDirMode is the mode of every folder staging creates, so that accounts
// other than root can reach the staged files.
const stagedDirMode fs.FileMode = 0o755

var (
	sha256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	strictSemverNoLZ = regexp.MustCompile(`^v?(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?$`)
)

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
	// VerifyChain verifies that every path component from "/" down to path
	// is root-owned (UID 0), not group/world-writable, and contains no symlinks.
	VerifyChain(ctx context.Context, path string) error
}

// OSOwnerPolicy enforces real POSIX UID 0 ownership, no symlinks, and mode & 0o022 == 0.
type OSOwnerPolicy struct{}

// EnsureRootOwned checks that path is not a symlink, is owned by UID 0, and
// has no group/other write bits.
func (OSOwnerPolicy) EnsureRootOwned(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ensure root ownership %s: %w", path, err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return fmt.Errorf("lstat %s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return fmt.Errorf("%w: %s must not be a symlink", ErrOwnershipInvalid, path)
	}
	if st.Uid != 0 {
		return fmt.Errorf("%w: %s is owned by uid %d, want 0", ErrOwnershipInvalid, path, st.Uid)
	}
	if st.Mode&0o022 != 0 {
		return fmt.Errorf("%w: %s has mode %#o (group/other write forbidden)", ErrOwnershipInvalid, path, st.Mode&0o777)
	}
	return nil
}

// VerifyChain walks every ancestor from "/" down to path and checks UID 0,
// no symlinks, and no group/other write bits.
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

// ValidateReleaseVersion checks that version is an exact SemVer 2.0.0 pin
// (no leading zeros in numeric identifiers such as 01.2.3) with no path
// separators or traversal segments.
func ValidateReleaseVersion(version string) error {
	if err := registry.ValidateExactPin(version); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidVersion, err)
	}
	if !strictSemverNoLZ.MatchString(version) {
		return fmt.Errorf("%w: %q has leading zeros or invalid semver", ErrInvalidVersion, version)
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

type verifiedFile struct {
	rel  string
	data []byte
	sum  string
	mode fs.FileMode
}

// Stage verifies every file checksum in bundle, validates staging ancestors
// BEFORE writing, stages the release into <baseDir>/releases/<version>/ under
// the staging lock, verifies the candidate ownership chain BEFORE swapping
// <baseDir>/current, and swaps current atomically.
func Stage(ctx context.Context, baseDir string, bundle Bundle, owner OwnerPolicy) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("stage: %w", err)
	}
	baseDir, err := validateBaseDir(baseDir)
	if err != nil {
		return "", err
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

	// 1. Verify every source file's SHA-256 BEFORE touching the staging tree.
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
		got := sha256Hex(data)
		if got != f.SHA256 {
			return "", fmt.Errorf("%w: %s got %s, want %s", ErrChecksumMismatch, rel, got, f.SHA256)
		}
		mode := f.Mode.Perm()
		if mode == 0 {
			mode = 0o644
		}
		mode &^= 0o022
		verified = append(verified, verifiedFile{rel: rel, data: data, sum: got, mode: mode})
	}

	// 2. Validate existing ancestors of baseDir (no symlinks, valid ownership)
	// BEFORE creating folders or writing anything.
	if err := verifyExistingAncestors(ctx, baseDir, owner); err != nil {
		return "", err
	}
	if err := ensureRealDirOrCreate(baseDir); err != nil {
		return "", err
	}
	if err := owner.VerifyChain(ctx, baseDir); err != nil {
		return "", fmt.Errorf("verify baseDir chain %s: %w", baseDir, err)
	}

	// 3. Serialise Stage with Prune via advisory lockfile under baseDir.
	unlock, err := acquireStagingLock(baseDir)
	if err != nil {
		return "", err
	}
	defer unlock()

	releasesDir := filepath.Join(baseDir, ReleasesDirName)
	if err := ensureRealDirOrCreate(releasesDir); err != nil {
		return "", err
	}
	if err := owner.VerifyChain(ctx, releasesDir); err != nil {
		return "", fmt.Errorf("verify releases chain %s: %w", releasesDir, err)
	}

	releaseDir := filepath.Join(releasesDir, bundle.Version)

	// 4. Reuse an existing release only if it is root-owned and matches the
	// manifest exactly. If the release is absent, stage it in a fresh temp dir.
	if info, err := os.Lstat(releaseDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("%w: %s is not a real directory", ErrReleaseConflict, releaseDir)
		}
		if err := verifyExactReleaseManifest(ctx, releaseDir, verified, owner); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("lstat %s: %w", releaseDir, err)
	} else {
		if err := stageNewReleaseDir(ctx, releasesDir, releaseDir, bundle.Version, verified, owner); err != nil {
			return "", err
		}
	}

	// 5. Verify candidate release chain BEFORE swapping current symlink.
	if err := owner.VerifyChain(ctx, releaseDir); err != nil {
		return "", fmt.Errorf("verify candidate release chain %s: %w", releaseDir, err)
	}

	// 6. Atomically swap <baseDir>/current -> releases/<version>.
	if err := swapCurrentSymlink(baseDir, filepath.Join(ReleasesDirName, bundle.Version)); err != nil {
		return "", err
	}
	if err := VerifyCurrentChain(ctx, baseDir, owner); err != nil {
		return "", err
	}
	return releaseDir, nil
}

func stageNewReleaseDir(ctx context.Context, releasesDir, releaseDir, version string, verified []verifiedFile, owner OwnerPolicy) error {
	nonce, err := randomHex(8)
	if err != nil {
		return err
	}
	tmpDir := filepath.Join(releasesDir, "."+version+".tmp-"+nonce)
	if err := os.Mkdir(tmpDir, stagedDirMode); err != nil {
		return fmt.Errorf("mkdir temp release dir: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	// Mkdir applies the process umask. The folder still has its temporary name
	// here, so an interruption cannot leave the wrong mode on a release.
	if err := os.Chmod(tmpDir, stagedDirMode); err != nil {
		return fmt.Errorf("chmod temp release dir: %w", err)
	}

	for _, vf := range verified {
		dst := filepath.Join(tmpDir, vf.rel)
		if err := makeMissingStagedDirs(filepath.Dir(dst)); err != nil {
			return fmt.Errorf("create parent for %s: %w", vf.rel, err)
		}
		// O_CREATE|O_EXCL rejects case-insensitive destination collisions on APFS/HFS+.
		if err := writeFileExclusiveSynced(dst, vf.data, vf.mode); err != nil {
			return err
		}
		if err := owner.EnsureRootOwned(ctx, dst); err != nil {
			return fmt.Errorf("ensure root ownership on %s: %w", vf.rel, err)
		}
	}
	if err := owner.EnsureRootOwned(ctx, tmpDir); err != nil {
		return fmt.Errorf("ensure root ownership on release dir %s: %w", version, err)
	}
	if err := syncDir(tmpDir); err != nil {
		return err
	}
	if err := os.Rename(tmpDir, releaseDir); err != nil {
		return fmt.Errorf("commit staged release %s: %w", version, err)
	}
	cleanup = false
	return syncDir(releasesDir)
}

// verifyExactReleaseManifest walks releaseDir without following symlinks and
// proves the on-disk tree matches verified exactly: no symlinks, no extra
// files, UID 0 ownership, no group/other write bits, exact file modes, and
// exact SHA-256 sums.
func verifyExactReleaseManifest(ctx context.Context, releaseDir string, verified []verifiedFile, owner OwnerPolicy) error {
	wantByRel := make(map[string]verifiedFile, len(verified))
	for _, vf := range verified {
		wantByRel[vf.rel] = vf
	}
	seen := make(map[string]bool, len(verified))

	const specialModeBits = fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

	err := filepath.WalkDir(releaseDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("lstat %s: %w", path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %s inside staged release", ErrReleaseConflict, path)
		}
		if info.Mode()&specialModeBits != 0 {
			return fmt.Errorf("%w: %s has disallowed special mode bits %v", ErrReleaseConflict, path, info.Mode()&specialModeBits)
		}
		if info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%w: %s has group/other write mode %#o", ErrReleaseConflict, path, info.Mode().Perm())
		}
		if err := owner.EnsureRootOwned(ctx, path); err != nil {
			return fmt.Errorf("check root ownership of %s: %w", path, err)
		}
		if path == releaseDir {
			return nil
		}
		rel, err := filepath.Rel(releaseDir, path)
		if err != nil {
			return fmt.Errorf("rel %s: %w", path, err)
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: non-regular entry %s inside staged release", ErrReleaseConflict, rel)
		}
		want, ok := wantByRel[rel]
		if !ok {
			return fmt.Errorf("%w: unexpected extra file %s in reused release", ErrReleaseConflict, rel)
		}
		if info.Mode()&(fs.ModePerm|specialModeBits) != want.mode {
			return fmt.Errorf("%w: mode mismatch on %s (%#o != %#o)", ErrReleaseConflict, rel, info.Mode()&(fs.ModePerm|specialModeBits), want.mode)
		}
		data, err := readRegularFile(path)
		if err != nil {
			return err
		}
		if sha256Hex(data) != want.sum {
			return fmt.Errorf("%w: content mismatch on %s", ErrReleaseConflict, rel)
		}
		seen[rel] = true
		return nil
	})
	if err != nil {
		return fmt.Errorf("verify reused release manifest: %w", err)
	}
	for rel := range wantByRel {
		if !seen[rel] {
			return fmt.Errorf("%w: missing expected file %s in reused release", ErrReleaseConflict, rel)
		}
	}
	return nil
}

// VerifyCurrentChain verifies that <baseDir>/current is a symlink resolving
// directly under <baseDir>/releases/<version> and that neither baseDir,
// releases/, nor the resolved release chain contains symlinks or non-root owners.
func VerifyCurrentChain(ctx context.Context, baseDir string, owner OwnerPolicy) error {
	if owner == nil {
		owner = OSOwnerPolicy{}
	}
	if err := ensureNotSymlinkDir(baseDir); err != nil {
		return fmt.Errorf("%w: %w", ErrUntrustedCurrent, err)
	}
	releasesPath := filepath.Join(baseDir, ReleasesDirName)
	if err := ensureNotSymlinkDir(releasesPath); err != nil {
		return fmt.Errorf("%w: %w", ErrUntrustedCurrent, err)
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
	releasesRoot, err := filepath.EvalSymlinks(releasesPath)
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

func acquireStagingLock(baseDir string) (func(), error) {
	lockPath := filepath.Join(baseDir, stagingLockName)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // lockfile inside verified baseDir
	if err != nil {
		return nil, fmt.Errorf("open staging lock: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("acquire staging lock: %w", err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}

// validateBaseDir rejects empty paths and any raw ".." path segment so
// ancestor checks and folder creation always operate on the exact same path without
// symlink/parent-traversal divergence.
func validateBaseDir(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: baseDir must not be empty", ErrInvalidPath)
	}
	if slices.Contains(strings.Split(raw, string(filepath.Separator)), "..") ||
		(filepath.Separator != '/' && slices.Contains(strings.Split(raw, "/"), "..")) {
		return "", fmt.Errorf("%w: baseDir %q must not contain '..' segments", ErrInvalidPath, raw)
	}
	return filepath.Clean(raw), nil
}

// verifyExistingAncestors walks up from target to the deepest existing
// ancestor, refusing any symlink along the existing ancestor chain and
// verifying ownership via owner.VerifyChain BEFORE any folder is created.
func verifyExistingAncestors(ctx context.Context, target string, owner OwnerPolicy) error {
	clean, err := validateBaseDir(target)
	if err != nil {
		return err
	}
	cur := clean
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("%w: ancestor %s is a symlink or not a directory", ErrUntrustedCurrent, cur)
			}
			// Check every existing ancestor above cur is also not a symlink.
			anc := filepath.Dir(cur)
			for anc != cur && anc != "/" && anc != "." {
				if aInfo, aErr := os.Lstat(anc); aErr == nil && aInfo.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("%w: ancestor %s is a symlink", ErrUntrustedCurrent, anc)
				}
				next := filepath.Dir(anc)
				if next == anc {
					break
				}
				anc = next
			}
			if err := owner.VerifyChain(ctx, cur); err != nil {
				return fmt.Errorf("verify existing ancestor %s: %w", cur, err)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("lstat ancestor %s: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

func ensureRealDirOrCreate(dir string) error {
	info, err := os.Lstat(dir)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("%w: %s is a symlink or not a directory", ErrUntrustedCurrent, dir)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("lstat %s: %w", dir, err)
	}
	return makeMissingStagedDirs(dir)
}

// makeMissingStagedDirs creates dir and its missing parents with
// stagedDirMode. A folder that already exists keeps its mode: an operator may
// have narrowed it on purpose. Stage's OwnerPolicy checks still refuse an
// existing folder that group or others can write to.
func makeMissingStagedDirs(dir string) error {
	parentPath := filepath.Dir(dir)
	parent, err := platform.OpenDirNoFollow(parentPath)
	if errors.Is(err, os.ErrNotExist) {
		if err := makeMissingStagedDirs(parentPath); err != nil {
			return err
		}
		parent, err = platform.OpenDirNoFollow(parentPath)
	}
	if err != nil {
		return fmt.Errorf("open parent of %s: %w", dir, err)
	}
	defer func() { _ = parent.Close() }()
	if err := platform.CreateDir(parent, filepath.Base(dir), stagedDirMode); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	return nil
}

func ensureNotSymlinkDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("lstat %s: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s is a symlink or not a real directory", dir)
	}
	return nil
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

func writeFileExclusiveSynced(path string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode) //nolint:gosec // O_EXCL inside private staging temp dir
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: destination collision at %s", ErrInvalidPath, path)
		}
		return fmt.Errorf("open %s: %w", path, err)
	}
	// OpenFile applies the process umask; the staged file must have exactly
	// the manifest's mode, which verifyExactReleaseManifest checks on reuse.
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod %s: %w", path, err)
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
