package staging_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/staging"
)

type fakeOwnerPolicy struct {
	ensureErr error
	verifyErr error
}

func (f fakeOwnerPolicy) EnsureRootOwned(context.Context, string) error { return f.ensureErr }
func (f fakeOwnerPolicy) VerifyChain(context.Context, string) error     { return f.verifyErr }

func writeSource(t *testing.T, dir, name string, data []byte) (path, sum string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write source %s: %v", name, err)
	}
	h := sha256.Sum256(data)
	return p, hex.EncodeToString(h[:])
}

func TestStageChecksumSwapAndIdempotency(t *testing.T) {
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
			{RelPath: staging.BinaryRelPath, SourcePath: binPath, SHA256: stringsRepeat("0", 64), Mode: 0o755},
		},
	}, fakeOwnerPolicy{})
	if !errors.Is(err, staging.ErrChecksumMismatch) {
		t.Fatalf("checksum mismatch err = %v, want ErrChecksumMismatch", err)
	}
	if _, statErr := os.Lstat(filepath.Join(baseDir, staging.CurrentLinkName)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("current symlink should not exist after failed checksum, got err=%v", statErr)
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
	if relDir != filepath.Join(baseDir, staging.ReleasesDirName, "1.0.0-alpha.1") {
		t.Fatalf("unexpected releaseDir %s", relDir)
	}
	cur, err := staging.CurrentRelease(baseDir)
	if err != nil || cur != "1.0.0-alpha.1" {
		t.Fatalf("CurrentRelease = %q err=%v, want 1.0.0-alpha.1", cur, err)
	}

	// 3. Re-staging the exact same bundle is idempotent; conflicting contents fail closed.
	if _, err := staging.Stage(ctx, baseDir, bundle1, fakeOwnerPolicy{}); err != nil {
		t.Fatalf("idempotent re-Stage failed: %v", err)
	}
	altPath, altSum := writeSource(t, srcDir, "wskit-alt", []byte("#!/bin/sh\necho tampered\n"))
	_, err = staging.Stage(ctx, baseDir, staging.Bundle{
		Version: "1.0.0-alpha.1",
		Files: []staging.FileSpec{
			{RelPath: staging.BinaryRelPath, SourcePath: altPath, SHA256: altSum, Mode: 0o755},
		},
	}, fakeOwnerPolicy{})
	if !errors.Is(err, staging.ErrReleaseConflict) {
		t.Fatalf("conflicting re-Stage err = %v, want ErrReleaseConflict", err)
	}

	// 4. Ownership failure refuses Stage.
	bin2Path, bin2Sum := writeSource(t, srcDir, "wskit-v2", []byte("#!/bin/sh\necho v2\n"))
	_, err = staging.Stage(ctx, baseDir, staging.Bundle{
		Version: "1.0.0-alpha.2",
		Files:   []staging.FileSpec{{RelPath: staging.BinaryRelPath, SourcePath: bin2Path, SHA256: bin2Sum, Mode: 0o755}},
	}, fakeOwnerPolicy{ensureErr: staging.ErrOwnershipInvalid})
	if !errors.Is(err, staging.ErrOwnershipInvalid) {
		t.Fatalf("ownership fail err = %v, want ErrOwnershipInvalid", err)
	}
	// Current must still point to v1 after failed v2 stage.
	cur, _ = staging.CurrentRelease(baseDir)
	if cur != "1.0.0-alpha.1" {
		t.Fatalf("current changed to %q after failed v2 stage", cur)
	}
}

func TestPruneRefusesCurrentPointAndArmedTimerReleases(t *testing.T) {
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
	// Now current is 1.0.0-alpha.4.
	// Protect 1.0.0-alpha.1 as an advertised rollback point, and 1.0.0-alpha.2
	// as the release named by an armed dead-man timer. Only 1.0.0-alpha.3 is eligible!
	policy := staging.PrunePolicy{
		PointReleases:     []string{"1.0.0-alpha.1"},
		ArmedTimerActive:  true,
		ArmedTimerRelease: "1.0.0-alpha.2",
	}

	// Direct PruneRelease MUST refuse current, point, and armed-timer releases.
	for _, protected := range []string{"1.0.0-alpha.1", "1.0.0-alpha.2", "1.0.0-alpha.4"} {
		if err := staging.PruneRelease(ctx, baseDir, protected, policy); !errors.Is(err, staging.ErrPruneBlocked) {
			t.Fatalf("PruneRelease(%s) = %v, want ErrPruneBlocked", protected, err)
		}
	}

	// Armed timer with unknown release MUST fail closed and prune NOTHING.
	if _, err := staging.Prune(ctx, baseDir, staging.PrunePolicy{ArmedTimerActive: true}); !errors.Is(err, staging.ErrPruneBlocked) {
		t.Fatalf("Prune with armed timer and unknown release = %v, want ErrPruneBlocked", err)
	}

	// Bulk Prune removes ONLY 1.0.0-alpha.3 and keeps .1 (point), .2 (armed timer), and .4 (current).
	rep, err := staging.Prune(ctx, baseDir, policy)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if !slices.Equal(rep.Removed, []string{"1.0.0-alpha.3"}) {
		t.Fatalf("Removed = %v, want [1.0.0-alpha.3]", rep.Removed)
	}
	for _, kept := range []string{"1.0.0-alpha.1", "1.0.0-alpha.2", "1.0.0-alpha.4"} {
		if _, ok := rep.Kept[kept]; !ok {
			t.Errorf("expected %s in Kept, got %+v", kept, rep.Kept)
		}
		if _, err := os.Stat(filepath.Join(baseDir, staging.ReleasesDirName, kept)); err != nil {
			t.Errorf("protected release %s missing on disk: %v", kept, err)
		}
	}
}

func stringsRepeat(s string, n int) string {
	out := make([]byte, 0, len(s)*n)
	for range n {
		out = append(out, s...)
	}
	return string(out)
}
