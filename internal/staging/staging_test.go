package staging_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/staging"
)

type fakeOwnerPolicy struct {
	ensureCheck func(path string) error
	verifyErr   error
	verifyCheck func(path string) error
}

func (f fakeOwnerPolicy) EnsureRootOwned(_ context.Context, path string) error {
	if f.ensureCheck != nil {
		return f.ensureCheck(path)
	}
	return nil
}

func (f fakeOwnerPolicy) VerifyChain(_ context.Context, path string) error {
	if f.verifyCheck != nil {
		return f.verifyCheck(path)
	}
	return f.verifyErr
}

func writeSource(t *testing.T, dir, name string, data []byte) (path, sum string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write source %s: %v", name, err)
	}
	h := sha256.Sum256(data)
	return p, hex.EncodeToString(h[:])
}

func TestValidateReleaseVersionRejectsLeadingZeros(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"01.2.3", "1.02.3", "1.2.03", "v01.0.0", "latest", "../1.0.0"} {
		if err := staging.ValidateReleaseVersion(bad); !errors.Is(err, staging.ErrInvalidVersion) {
			t.Errorf("ValidateReleaseVersion(%q) = %v, want ErrInvalidVersion", bad, err)
		}
	}
	for _, ok := range []string{"0.1.0", "1.0.0", "1.0.0-alpha.1", "v1.2.3"} {
		if err := staging.ValidateReleaseVersion(ok); err != nil {
			t.Errorf("ValidateReleaseVersion(%q) unexpected error: %v", ok, err)
		}
	}
}

func TestStageCandidateChainBeforeSwapAndExactManifestReuse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	srcDir := filepath.Join(realTmp, "src")
	baseDir := filepath.Join(realTmp, "opt-kit")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}

	binPath, binSum := writeSource(t, srcDir, "wskit-v1", []byte("#!/bin/sh\necho v1\n"))
	dataPath, dataSum := writeSource(t, srcDir, "data.toml", []byte("schema_version = 1\n"))

	// 0. Symlinked ancestor of baseDir MUST fail closed BEFORE MkdirAll creates anything.
	realParent := filepath.Join(realTmp, "real-parent")
	symParent := filepath.Join(realTmp, "sym-parent")
	if err := os.MkdirAll(realParent, 0o700); err != nil {
		t.Fatalf("mkdir realParent: %v", err)
	}
	if err := os.Symlink(realParent, symParent); err != nil {
		t.Fatalf("symlink parent: %v", err)
	}
	symBase := filepath.Join(symParent, "nested", "opt-kit")
	_, err = staging.Stage(ctx, symBase, staging.Bundle{
		Version: "1.0.0-alpha.1",
		Files:   []staging.FileSpec{{RelPath: staging.BinaryRelPath, SourcePath: binPath, SHA256: binSum, Mode: 0o755}},
	}, fakeOwnerPolicy{})
	if !errors.Is(err, staging.ErrUntrustedCurrent) {
		t.Fatalf("symlinked ancestor Stage = %v, want ErrUntrustedCurrent", err)
	}
	if _, statErr := os.Lstat(filepath.Join(realParent, "nested")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Stage created nested dir through symlinked ancestor: statErr=%v", statErr)
	}

	// 1. Checksum mismatch fails closed BEFORE creating releases/ or swapping current.
	_, err = staging.Stage(ctx, baseDir, staging.Bundle{
		Version: "1.0.0-alpha.1",
		Files: []staging.FileSpec{
			{RelPath: staging.BinaryRelPath, SourcePath: binPath, SHA256: strings.Repeat("0", 64), Mode: 0o755},
		},
	}, fakeOwnerPolicy{})
	if !errors.Is(err, staging.ErrChecksumMismatch) {
		t.Fatalf("checksum mismatch err = %v, want ErrChecksumMismatch", err)
	}

	// 2. Valid bundle stages cleanly and points current -> releases/1.0.0-alpha.1.
	bundle1 := staging.Bundle{
		Version: "1.0.0-alpha.1",
		Files: []staging.FileSpec{
			{RelPath: staging.BinaryRelPath, SourcePath: binPath, SHA256: binSum, Mode: 0o755},
			{RelPath: "share/data.toml", SourcePath: dataPath, SHA256: dataSum, Mode: 0o644},
		},
	}
	relDir, err := staging.Stage(ctx, baseDir, bundle1, fakeOwnerPolicy{})
	if err != nil {
		t.Fatalf("Stage v1: %v", err)
	}
	cur, err := staging.CurrentRelease(baseDir)
	if err != nil || cur != "1.0.0-alpha.1" {
		t.Fatalf("CurrentRelease = %q err=%v, want 1.0.0-alpha.1", cur, err)
	}

	// 3. Re-staging exact same bundle is idempotent; planting an EXTRA file in
	// the reused release directory MUST fail closed with ErrReleaseConflict!
	if _, err := staging.Stage(ctx, baseDir, bundle1, fakeOwnerPolicy{}); err != nil {
		t.Fatalf("idempotent re-Stage failed: %v", err)
	}
	extraFile := filepath.Join(relDir, "share", "rogue.txt")
	if err := os.WriteFile(extraFile, []byte("extra"), 0o600); err != nil {
		t.Fatalf("plant extra file: %v", err)
	}
	if _, err := staging.Stage(ctx, baseDir, bundle1, fakeOwnerPolicy{}); !errors.Is(err, staging.ErrReleaseConflict) {
		t.Fatalf("re-Stage with extra file = %v, want ErrReleaseConflict", err)
	}
	_ = os.Remove(extraFile)

	// 4. Candidate chain failure on v2 MUST fail BEFORE swapping current so
	// previous current (1.0.0-alpha.1) stays completely untouched!
	bin2Path, bin2Sum := writeSource(t, srcDir, "wskit-v2", []byte("#!/bin/sh\necho v2\n"))
	failOnV2Chain := fakeOwnerPolicy{
		verifyCheck: func(p string) error {
			if strings.HasSuffix(p, "1.0.0-alpha.2") {
				return staging.ErrOwnershipInvalid
			}
			return nil
		},
	}
	_, err = staging.Stage(ctx, baseDir, staging.Bundle{
		Version: "1.0.0-alpha.2",
		Files:   []staging.FileSpec{{RelPath: staging.BinaryRelPath, SourcePath: bin2Path, SHA256: bin2Sum, Mode: 0o755}},
	}, failOnV2Chain)
	if !errors.Is(err, staging.ErrOwnershipInvalid) {
		t.Fatalf("v2 candidate chain fail = %v, want ErrOwnershipInvalid", err)
	}
	cur, _ = staging.CurrentRelease(baseDir)
	if cur != "1.0.0-alpha.1" {
		t.Fatalf("current was mutated to %q despite failed candidate chain check; want 1.0.0-alpha.1", cur)
	}
}

func TestStageRejectsReusedReleaseWithNonRootOwnedEntry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "file", path: staging.BinaryRelPath},
		{name: "subdirectory", path: filepath.Dir(staging.BinaryRelPath)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("eval symlinks: %v", err)
			}
			baseDir := filepath.Join(tmp, "opt-kit")
			source, sum := writeSource(t, tmp, "wskit", []byte("staged binary"))
			bundle := staging.Bundle{
				Version: "1.0.0",
				Files:   []staging.FileSpec{{RelPath: staging.BinaryRelPath, SourcePath: source, SHA256: sum, Mode: 0o755}},
			}
			releaseDir, err := staging.Stage(ctx, baseDir, bundle, fakeOwnerPolicy{})
			if err != nil {
				t.Fatalf("stage reusable release: %v", err)
			}
			current := bundle
			current.Version = "1.0.1"
			if _, err := staging.Stage(ctx, baseDir, current, fakeOwnerPolicy{}); err != nil {
				t.Fatalf("stage current release: %v", err)
			}
			rejectedPath := filepath.Join(releaseDir, tc.path)
			owner := fakeOwnerPolicy{ensureCheck: func(path string) error {
				if path == rejectedPath {
					return staging.ErrOwnershipInvalid
				}
				return nil
			}}
			if _, err := staging.Stage(ctx, baseDir, bundle, owner); !errors.Is(err, staging.ErrOwnershipInvalid) {
				t.Errorf("reuse with non-root-owned %s = %v, want ErrOwnershipInvalid", tc.name, err)
			}
			if got, err := staging.CurrentRelease(baseDir); err != nil || got != current.Version {
				t.Errorf("current release = %q, err = %v, want %q", got, err, current.Version)
			}
		})
	}
}

func TestPruneProtectsCurrentPointTimerSameFileAndRejectsBadMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	srcDir := filepath.Join(realTmp, "src")
	baseDir := filepath.Join(realTmp, "opt-kit")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}

	versions := []string{"1.0.0-alpha.1", "1.0.0-alpha.2", "1.0.0-alpha.3", "1.0.0-alpha.4"}
	for _, v := range versions {
		p, s := writeSource(t, srcDir, "wskit-"+v, []byte("#!/bin/sh\necho "+v+"\n"))
		if _, err := staging.Stage(ctx, baseDir, staging.Bundle{
			Version: v,
			Files:   []staging.FileSpec{{RelPath: staging.BinaryRelPath, SourcePath: p, SHA256: s, Mode: 0o755}},
		}, fakeOwnerPolicy{}); err != nil {
			t.Fatalf("Stage %s: %v", v, err)
		}
	}
	// Create a non-version folder inside releases/ — bulk Prune MUST leave it untouched.
	nonVersionDir := filepath.Join(baseDir, staging.ReleasesDirName, "notes")
	if err := os.MkdirAll(nonVersionDir, 0o700); err != nil {
		t.Fatalf("mkdir non-version dir: %v", err)
	}

	policy := staging.PrunePolicy{
		PointReleases:     []string{"1.0.0-alpha.1"},
		ArmedTimerActive:  true,
		ArmedTimerRelease: "1.0.0-alpha.2",
	}

	// Malformed armed-timer release MUST fail closed.
	if _, err := staging.Prune(ctx, baseDir, staging.PrunePolicy{
		ArmedTimerActive:  true,
		ArmedTimerRelease: "01.2.3",
	}); !errors.Is(err, staging.ErrPruneBlocked) {
		t.Fatalf("Prune with malformed armed-timer release = %v, want ErrPruneBlocked", err)
	}

	// Direct PruneRelease refuses current, point, and armed-timer releases.
	for _, protected := range []string{"1.0.0-alpha.1", "1.0.0-alpha.2", "1.0.0-alpha.4"} {
		if err := staging.PruneRelease(ctx, baseDir, protected, policy); !errors.Is(err, staging.ErrPruneBlocked) {
			t.Fatalf("PruneRelease(%s) = %v, want ErrPruneBlocked", protected, err)
		}
	}

	// On case-insensitive volumes (macOS APFS), alternate-cased PruneRelease("1.0.0-ALPHA.1")
	// MUST fail with ErrPruneBlocked via os.SameFile.
	lowerInfo, lErr := os.Lstat(filepath.Join(baseDir, staging.ReleasesDirName, "1.0.0-alpha.1"))
	upperInfo, uErr := os.Lstat(filepath.Join(baseDir, staging.ReleasesDirName, "1.0.0-ALPHA.1"))
	if lErr == nil && uErr == nil && os.SameFile(lowerInfo, upperInfo) {
		if err := staging.PruneRelease(ctx, baseDir, "1.0.0-ALPHA.1", policy); !errors.Is(err, staging.ErrPruneBlocked) {
			t.Fatalf("case-alias PruneRelease(1.0.0-ALPHA.1) = %v, want ErrPruneBlocked", err)
		}
	}

	// Symlinked protected release alias protects its real target directory on all OSes.
	aliasLink := filepath.Join(baseDir, staging.ReleasesDirName, "1.0.0-alpha.9")
	if err := os.Symlink("1.0.0-alpha.3", aliasLink); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}
	aliasPolicy := staging.PrunePolicy{PointReleases: []string{"1.0.0-alpha.9"}}
	if err := staging.PruneRelease(ctx, baseDir, "1.0.0-alpha.3", aliasPolicy); !errors.Is(err, staging.ErrPruneBlocked) {
		t.Fatalf("PruneRelease of symlink-protected target 1.0.0-alpha.3 = %v, want ErrPruneBlocked", err)
	}
	_ = os.Remove(aliasLink)

	// Bulk Prune removes ONLY 1.0.0-alpha.3 and leaves protected releases + non-version dir intact.
	rep, err := staging.Prune(ctx, baseDir, policy)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if !slices.Equal(rep.Removed, []string{"1.0.0-alpha.3"}) {
		t.Fatalf("Removed = %v, want [1.0.0-alpha.3]", rep.Removed)
	}
	if _, err := os.Stat(nonVersionDir); err != nil {
		t.Fatalf("non-version directory was deleted by bulk Prune: %v", err)
	}

	// Symlinked releases/ root MUST fail closed before deletion.
	symBase := filepath.Join(realTmp, "sym-base")
	if err := os.MkdirAll(symBase, 0o700); err != nil {
		t.Fatalf("mkdir symBase: %v", err)
	}
	if err := os.Symlink(filepath.Join(baseDir, staging.ReleasesDirName), filepath.Join(symBase, staging.ReleasesDirName)); err != nil {
		t.Fatalf("symlink releases: %v", err)
	}
	if _, err := staging.Prune(ctx, symBase, staging.PrunePolicy{}); !errors.Is(err, staging.ErrPruneBlocked) {
		t.Fatalf("Prune on symlinked releases/ = %v, want ErrPruneBlocked", err)
	}
}

func TestStageRejectsRawDotDotAfterSymlinkInBaseDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	realTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	// Create a symlink pointing into nested/target so raw "<realTmp>/link/../escaped"
	// would diverge between filepath.Clean ("<realTmp>/escaped") and kernel traversal
	// ("<realTmp>/nested/escaped").
	nested := filepath.Join(realTmp, "nested")
	target := filepath.Join(nested, "target")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	link := filepath.Join(realTmp, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink link: %v", err)
	}

	srcDir := filepath.Join(realTmp, "src")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	binPath, binSum := writeSource(t, srcDir, "wskit", []byte("bin"))
	bundle := staging.Bundle{
		Version: "1.0.0-alpha.1",
		Files:   []staging.FileSpec{{RelPath: "bin/wskit", SourcePath: binPath, SHA256: binSum, Mode: 0o755}},
	}

	rawBase := link + string(filepath.Separator) + ".." + string(filepath.Separator) + "escaped"
	if _, err := staging.Stage(ctx, rawBase, bundle, fakeOwnerPolicy{}); !errors.Is(err, staging.ErrInvalidPath) {
		t.Fatalf("Stage with raw '..' after symlink = %v, want ErrInvalidPath", err)
	}
	if _, err := os.Lstat(filepath.Join(nested, "escaped")); !os.IsNotExist(err) {
		t.Fatalf("escaped dir was created inside symlink target parent: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(realTmp, "escaped")); !os.IsNotExist(err) {
		t.Fatalf("escaped dir was created in realTmp: %v", err)
	}
}

// TestStageFileModesDoNotDependOnUmask stages under the default umask and
// the umasks a hardened root uses. Every staged file must have exactly its
// manifest mode, so a re-stage of the same release matches it. The umask is
// process-wide, so this test is not parallel: Go starts the package's
// parallel tests only after the sequential ones return, and every other test
// here is parallel.
func TestStageFileModesDoNotDependOnUmask(t *testing.T) {
	for _, mask := range []int{0o002, 0o022, 0o027, 0o077} {
		t.Run(strconv.FormatInt(int64(mask), 8), func(t *testing.T) {
			ctx := context.Background()
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("eval symlinks: %v", err)
			}
			binPath, binSum := writeSource(t, tmp, "wskit", []byte("#!/bin/sh\necho staged\n"))
			dataPath, dataSum := writeSource(t, tmp, "data.toml", []byte("schema_version = 1\n"))
			baseDir := filepath.Join(tmp, "opt-kit")
			bundle := staging.Bundle{
				Version: "1.0.0",
				Files: []staging.FileSpec{
					{RelPath: staging.BinaryRelPath, SourcePath: binPath, SHA256: binSum, Mode: 0o755},
					{RelPath: "share/data.toml", SourcePath: dataPath, SHA256: dataSum, Mode: 0o644},
				},
			}

			old := unix.Umask(mask)
			releaseDir, stageErr := staging.Stage(ctx, baseDir, bundle, fakeOwnerPolicy{})
			var restageErr error
			if stageErr == nil {
				_, restageErr = staging.Stage(ctx, baseDir, bundle, fakeOwnerPolicy{})
			}
			unix.Umask(old)
			if stageErr != nil {
				t.Fatalf("Stage under umask %#o: %v", mask, stageErr)
			}
			if restageErr != nil {
				t.Fatalf("re-Stage of the same release under umask %#o: %v", mask, restageErr)
			}
			for rel, want := range map[string]os.FileMode{staging.BinaryRelPath: 0o755, "share/data.toml": 0o644} {
				info, err := os.Lstat(filepath.Join(releaseDir, rel))
				if err != nil {
					t.Fatalf("lstat %s: %v", rel, err)
				}
				if got := info.Mode().Perm(); got != want {
					t.Errorf("%s has mode %#o under umask %#o, want %#o", rel, got, mask, want)
				}
			}
		})
	}
}

// TestStageFolderModesDoNotDependOnUmask stages into a base folder whose
// parent is also missing. Every folder staging creates must have mode 0755,
// or accounts other than root cannot reach the staged files. It changes the
// process umask, so it is not parallel, for the reason given above.
func TestStageFolderModesDoNotDependOnUmask(t *testing.T) {
	for _, mask := range []int{0o002, 0o022, 0o027, 0o077} {
		t.Run(strconv.FormatInt(int64(mask), 8), func(t *testing.T) {
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("eval symlinks: %v", err)
			}
			binPath, binSum := writeSource(t, tmp, "wskit", []byte("#!/bin/sh\necho staged\n"))
			dataPath, dataSum := writeSource(t, tmp, "data.toml", []byte("schema_version = 1\n"))
			bundle := staging.Bundle{
				Version: "1.0.0",
				Files: []staging.FileSpec{
					{RelPath: staging.BinaryRelPath, SourcePath: binPath, SHA256: binSum, Mode: 0o755},
					{RelPath: "share/nested/data.toml", SourcePath: dataPath, SHA256: dataSum, Mode: 0o644},
				},
			}

			old := unix.Umask(mask)
			_, stageErr := staging.Stage(context.Background(), filepath.Join(tmp, "opt", "kit"), bundle, fakeOwnerPolicy{})
			unix.Umask(old)
			if stageErr != nil {
				t.Fatalf("Stage under umask %#o: %v", mask, stageErr)
			}
			for _, rel := range []string{
				"opt",
				"opt/kit",
				"opt/kit/releases",
				"opt/kit/releases/1.0.0",
				"opt/kit/releases/1.0.0/bin",
				"opt/kit/releases/1.0.0/share",
				"opt/kit/releases/1.0.0/share/nested",
			} {
				info, err := os.Lstat(filepath.Join(tmp, rel))
				if err != nil {
					t.Fatalf("lstat %s: %v", rel, err)
				}
				if got := info.Mode().Perm(); got != 0o755 {
					t.Errorf("folder %s has mode %#o under umask %#o, want 0755", rel, got, mask)
				}
			}
		})
	}
}

// TestStageRefusesFileWhereFolderBelongs stages a bundle that names one path
// both as a file and as a folder. Staging must say that a file is in the
// folder's place, and must not publish the release.
func TestStageRefusesFileWhereFolderBelongs(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	dataPath, dataSum := writeSource(t, tmp, "data.toml", []byte("schema_version = 1\n"))
	baseDir := filepath.Join(tmp, "opt-kit")
	_, err = staging.Stage(context.Background(), baseDir, staging.Bundle{
		Version: "1.0.0",
		Files: []staging.FileSpec{
			{RelPath: "share", SourcePath: dataPath, SHA256: dataSum, Mode: 0o644},
			{RelPath: "share/data.toml", SourcePath: dataPath, SHA256: dataSum, Mode: 0o644},
		},
	}, fakeOwnerPolicy{})
	if !errors.Is(err, platform.ErrPathLink) {
		t.Errorf("Stage = %v, want ErrPathLink", err)
	}
	entries, err := os.ReadDir(filepath.Join(baseDir, staging.ReleasesDirName))
	if err != nil {
		t.Fatalf("read releases: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("releases holds %v, want nothing", entries)
	}
}

// TestStageKeepsModeOfExistingFolders proves staging sets the mode only of
// folders it creates: a base folder that was already there stays as it was.
func TestStageKeepsModeOfExistingFolders(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval symlinks: %v", err)
	}
	binPath, binSum := writeSource(t, tmp, "wskit", []byte("#!/bin/sh\necho staged\n"))
	baseDir := filepath.Join(tmp, "opt-kit")
	releasesDir := filepath.Join(baseDir, staging.ReleasesDirName)
	for _, dir := range []string{baseDir, releasesDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	releaseDir, err := staging.Stage(context.Background(), baseDir, staging.Bundle{
		Version: "1.0.0",
		Files:   []staging.FileSpec{{RelPath: staging.BinaryRelPath, SourcePath: binPath, SHA256: binSum, Mode: 0o755}},
	}, fakeOwnerPolicy{})
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	for dir, want := range map[string]os.FileMode{baseDir: 0o700, releasesDir: 0o700, releaseDir: 0o755} {
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("lstat %s: %v", dir, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("folder %s has mode %#o, want %#o", dir, got, want)
		}
	}
}
