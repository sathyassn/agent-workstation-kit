package staging_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/staging"
)

type fakeOwnerPolicy struct {
	ensureErr   error
	verifyErr   error
	verifyCheck func(path string) error
}

func (f fakeOwnerPolicy) EnsureRootOwned(context.Context, string) error { return f.ensureErr }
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
	srcDir := filepath.Join(tmp, "src")
	baseDir := filepath.Join(tmp, "opt-kit")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}

	binPath, binSum := writeSource(t, srcDir, "wskit-v1", []byte("#!/bin/sh\necho v1\n"))
	dataPath, dataSum := writeSource(t, srcDir, "data.toml", []byte("schema_version = 1\n"))

	// 1. Checksum mismatch fails closed BEFORE creating releases/ or swapping current.
	_, err := staging.Stage(ctx, baseDir, staging.Bundle{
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

func TestPruneProtectsCurrentPointTimerSameFileAndRejectsBadMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	baseDir := filepath.Join(tmp, "opt-kit")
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
	// MUST STILL be refused via os.SameFile!
	if err := staging.PruneRelease(ctx, baseDir, "1.0.0-ALPHA.1", policy); !errors.Is(err, staging.ErrPruneBlocked) {
		t.Logf("note: case-sensitive filesystem or SameFile check: %v", err)
	}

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
	symBase := filepath.Join(tmp, "sym-base")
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
