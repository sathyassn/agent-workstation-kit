package staging

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// PrunePolicy tells Prune which releases are protected from removal (EPC-026 AC-2).
type PrunePolicy struct {
	// PointReleases lists every release version named by an advertised rollback point.
	PointReleases []string
	// ArmedTimerActive reports whether a dead-man timer is currently armed.
	ArmedTimerActive bool
	// ArmedTimerRelease is the release version named by the armed dead-man timer.
	// When ArmedTimerActive is true and ArmedTimerRelease is empty, Prune fails
	// closed and removes nothing.
	ArmedTimerRelease string
	// KeepRecent optionally retains the N lexicographically newest releases in
	// addition to protected releases.
	KeepRecent int
}

// PruneReport records which releases were removed and why each remaining
// release was kept.
type PruneReport struct {
	Removed []string
	Kept    map[string]string
}

// PruneRelease removes one specific staged release version under baseDir,
// failing closed with ErrPruneBlocked if version is referenced by current, an
// advertised rollback point, or an armed dead-man timer (EPC-026 AC-2).
func PruneRelease(ctx context.Context, baseDir, version string, policy PrunePolicy) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("prune %s: %w", version, err)
	}
	if err := ValidateReleaseVersion(version); err != nil {
		return err
	}
	if policy.ArmedTimerActive && strings.TrimSpace(policy.ArmedTimerRelease) == "" {
		return fmt.Errorf("%w: dead-man timer is armed with an unknown release", ErrPruneBlocked)
	}
	cur, err := CurrentRelease(baseDir)
	if err != nil {
		return fmt.Errorf("prune %s: %w", version, err)
	}
	if reason, protected := protectedReason(version, cur, policy); protected {
		return fmt.Errorf("%w: %s is protected (%s)", ErrPruneBlocked, version, reason)
	}
	target := filepath.Join(baseDir, ReleasesDirName, version)
	if err := os.RemoveAll(target); err != nil {
		return fmt.Errorf("remove staged release %s: %w", version, err)
	}
	return syncDir(filepath.Join(baseDir, ReleasesDirName))
}

// Prune removes every unprotected staged release under <baseDir>/releases/,
// preserving current, every advertised rollback point release, any release
// named by an armed dead-man timer, and up to KeepRecent newest releases.
func Prune(ctx context.Context, baseDir string, policy PrunePolicy) (PruneReport, error) {
	if err := ctx.Err(); err != nil {
		return PruneReport{}, fmt.Errorf("prune: %w", err)
	}
	if policy.ArmedTimerActive && strings.TrimSpace(policy.ArmedTimerRelease) == "" {
		return PruneReport{}, fmt.Errorf("%w: dead-man timer is armed with an unknown release; refusing to prune", ErrPruneBlocked)
	}
	cur, err := CurrentRelease(baseDir)
	if err != nil {
		return PruneReport{}, fmt.Errorf("prune: %w", err)
	}

	releasesDir := filepath.Join(baseDir, ReleasesDirName)
	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PruneReport{Kept: map[string]string{}}, nil
		}
		return PruneReport{}, fmt.Errorf("readdir %s: %w", releasesDir, err)
	}

	var versions []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		versions = append(versions, e.Name())
	}
	slices.Sort(versions)

	keepRecentSet := map[string]bool{}
	if policy.KeepRecent > 0 {
		start := len(versions) - policy.KeepRecent
		if start < 0 {
			start = 0
		}
		for _, v := range versions[start:] {
			keepRecentSet[v] = true
		}
	}

	rep := PruneReport{Kept: map[string]string{}}
	for _, v := range versions {
		if reason, protected := protectedReason(v, cur, policy); protected {
			rep.Kept[v] = reason
			continue
		}
		if keepRecentSet[v] {
			rep.Kept[v] = "within retention window"
			continue
		}
		if err := os.RemoveAll(filepath.Join(releasesDir, v)); err != nil {
			return rep, fmt.Errorf("remove staged release %s: %w", v, err)
		}
		rep.Removed = append(rep.Removed, v)
	}
	if len(rep.Removed) > 0 {
		if err := syncDir(releasesDir); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func protectedReason(version, current string, policy PrunePolicy) (string, bool) {
	if current != "" && version == current {
		return "active current release", true
	}
	if policy.ArmedTimerActive && version == policy.ArmedTimerRelease {
		return "referenced by armed dead-man timer", true
	}
	if slices.Contains(policy.PointReleases, version) {
		return "referenced by advertised rollback point", true
	}
	return "", false
}
