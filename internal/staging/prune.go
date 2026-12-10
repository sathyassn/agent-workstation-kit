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
	// When ArmedTimerActive is true and ArmedTimerRelease is empty or invalid,
	// Prune fails closed and removes nothing.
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

type protectedEntry struct {
	version      string
	reason       string
	lstatInfo    os.FileInfo
	resolvedInfo os.FileInfo
}

// validatePrunePolicy fails closed on any malformed protection metadata so a
// typo or corrupt timer record can never cause a needed release to be pruned.
func validatePrunePolicy(policy PrunePolicy) error {
	if policy.KeepRecent < 0 {
		return fmt.Errorf("%w: keep_recent must be >= 0", ErrPruneBlocked)
	}
	for _, v := range policy.PointReleases {
		if err := ValidateReleaseVersion(v); err != nil {
			return fmt.Errorf("%w: invalid rollback point release %q: %w", ErrPruneBlocked, v, err)
		}
	}
	if policy.ArmedTimerActive {
		if strings.TrimSpace(policy.ArmedTimerRelease) == "" {
			return fmt.Errorf("%w: dead-man timer is armed with an unknown release", ErrPruneBlocked)
		}
		if err := ValidateReleaseVersion(policy.ArmedTimerRelease); err != nil {
			return fmt.Errorf("%w: invalid armed-timer release %q: %w", ErrPruneBlocked, policy.ArmedTimerRelease, err)
		}
	}
	return nil
}

func buildProtectedEntries(releasesDir, current string, policy PrunePolicy) []protectedEntry {
	var out []protectedEntry
	add := func(ver, reason string) {
		if ver == "" {
			return
		}
		p := filepath.Join(releasesDir, ver)
		lInfo, _ := os.Lstat(p)
		rInfo, _ := os.Stat(p)
		out = append(out, protectedEntry{
			version:      ver,
			reason:       reason,
			lstatInfo:    lInfo,
			resolvedInfo: rInfo,
		})
	}
	add(current, "active current release")
	if policy.ArmedTimerActive {
		add(policy.ArmedTimerRelease, "referenced by armed dead-man timer")
	}
	for _, pv := range policy.PointReleases {
		add(pv, "referenced by advertised rollback point")
	}
	return out
}

// matchProtected compares exact version name AND os.SameFile against both
// lstat and resolved (os.Stat) protected directories so case-insensitive
// filesystems and symlinked protected release aliases protect their real target.
func matchProtected(releasesDir, version string, protected []protectedEntry) (string, bool) {
	candPath := filepath.Join(releasesDir, version)
	candLstat, _ := os.Lstat(candPath)
	candStat, _ := os.Stat(candPath)
	for _, p := range protected {
		if version == p.version {
			return p.reason, true
		}
		if candLstat != nil && p.lstatInfo != nil && os.SameFile(candLstat, p.lstatInfo) {
			return p.reason, true
		}
		if candStat != nil && p.resolvedInfo != nil && os.SameFile(candStat, p.resolvedInfo) {
			return p.reason, true
		}
	}
	return "", false
}

// PruneRelease removes one specific staged release version under baseDir,
// serialised with Stage via the staging lock, verifying releases/ is not a
// symlink, and failing closed with ErrPruneBlocked if version is referenced by
// current, an advertised rollback point, or an armed dead-man timer (EPC-026 AC-2).
func PruneRelease(ctx context.Context, baseDir, version string, policy PrunePolicy) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("prune %s: %w", version, err)
	}
	if err := ValidateReleaseVersion(version); err != nil {
		return err
	}
	if err := validatePrunePolicy(policy); err != nil {
		return err
	}
	if err := ensureNotSymlinkDir(baseDir); err != nil {
		return fmt.Errorf("%w: %w", ErrPruneBlocked, err)
	}
	releasesDir := filepath.Join(baseDir, ReleasesDirName)
	if err := ensureNotSymlinkDir(releasesDir); err != nil {
		return fmt.Errorf("%w: %w", ErrPruneBlocked, err)
	}

	unlock, err := acquireStagingLock(baseDir)
	if err != nil {
		return err
	}
	defer unlock()

	cur, err := CurrentRelease(baseDir)
	if err != nil {
		return fmt.Errorf("prune %s: %w", version, err)
	}
	protected := buildProtectedEntries(releasesDir, cur, policy)
	if reason, isProt := matchProtected(releasesDir, version, protected); isProt {
		return fmt.Errorf("%w: %s is protected (%s)", ErrPruneBlocked, version, reason)
	}

	target := filepath.Join(releasesDir, version)
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is a symlink, refusing to prune", ErrPruneBlocked, target)
	}
	if err := os.RemoveAll(target); err != nil {
		return fmt.Errorf("remove staged release %s: %w", version, err)
	}
	return syncDir(releasesDir)
}

// Prune removes every unprotected valid-version staged release under
// <baseDir>/releases/, serialised with Stage via the staging lock, verifying
// releases/ is not a symlink, and preserving current, every advertised rollback
// point release, any release named by an armed dead-man timer, and up to
// KeepRecent newest releases.
func Prune(ctx context.Context, baseDir string, policy PrunePolicy) (PruneReport, error) {
	if err := ctx.Err(); err != nil {
		return PruneReport{}, fmt.Errorf("prune: %w", err)
	}
	if err := validatePrunePolicy(policy); err != nil {
		return PruneReport{}, err
	}
	if err := ensureNotSymlinkDir(baseDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PruneReport{Kept: map[string]string{}}, nil
		}
		return PruneReport{}, fmt.Errorf("%w: %w", ErrPruneBlocked, err)
	}

	unlock, err := acquireStagingLock(baseDir)
	if err != nil {
		return PruneReport{}, err
	}
	defer unlock()

	releasesDir := filepath.Join(baseDir, ReleasesDirName)
	if err := ensureNotSymlinkDir(releasesDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PruneReport{Kept: map[string]string{}}, nil
		}
		return PruneReport{}, fmt.Errorf("%w: %w", ErrPruneBlocked, err)
	}

	cur, err := CurrentRelease(baseDir)
	if err != nil {
		return PruneReport{}, fmt.Errorf("prune: %w", err)
	}
	protected := buildProtectedEntries(releasesDir, cur, policy)

	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		return PruneReport{}, fmt.Errorf("readdir %s: %w", releasesDir, err)
	}

	var versions []string
	for _, e := range entries {
		// Restrict bulk prune strictly to real directories with valid release versions.
		if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			continue
		}
		if err := ValidateReleaseVersion(e.Name()); err != nil {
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
		if reason, isProt := matchProtected(releasesDir, v, protected); isProt {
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
