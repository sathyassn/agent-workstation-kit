package lock

import (
	"bytes"
	"fmt"
	"path/filepath"

	"golang.org/x/mod/semver"
)

// LockFileName is the kit pin's file name in the fleet root.
const LockFileName = "kit.lock"

// Read returns the kit version pinned in fleetRoot's kit.lock. The file must
// be a regular file, not a link, holding exactly one line with a version such
// as 1.0.0-alpha.1; a final newline is optional.
func Read(fleetRoot string) (string, error) {
	version, _, err := readLock(filepath.Join(fleetRoot, LockFileName))
	return version, err
}

// readLock reads and parses kit.lock, and returns its raw bytes for the
// plan's change check.
func readLock(path string) (string, []byte, error) {
	data, _, err := readRegular(path, maxLockBytes)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrLockInvalid, err)
	}
	version, err := parseLock(data)
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", path, err)
	}
	return version, data, nil
}

func parseLock(data []byte) (string, error) {
	line := bytes.TrimSuffix(data, []byte("\n"))
	if len(line) == 0 {
		return "", fmt.Errorf("%w: the file is empty", ErrLockInvalid)
	}
	if bytes.IndexByte(line, '\n') >= 0 {
		return "", fmt.Errorf("%w: more than one line", ErrLockInvalid)
	}
	version := string(line)
	if err := validVersion(version); err != nil {
		return "", fmt.Errorf("%w: %w", ErrLockInvalid, err)
	}
	return version, nil
}

// validVersion accepts a canonical semantic version without the v prefix,
// such as 1.0.0 or 1.0.0-rc.2. Short forms and build metadata are refused.
func validVersion(version string) error {
	tagged := "v" + version
	if version == "" || !semver.IsValid(tagged) || semver.Canonical(tagged) != tagged {
		return fmt.Errorf("%w: %q", ErrInvalidVersion, version)
	}
	return nil
}

// CheckMove reports whether kit.lock may move from one version to another.
// It refuses an invalid version, the same version, a pre-release to an older
// final release, and any other move backwards, each with its reason.
func CheckMove(from, to string) error {
	if err := validVersion(from); err != nil {
		return fmt.Errorf("pinned version: %w", err)
	}
	if err := validVersion(to); err != nil {
		return fmt.Errorf("target version: %w", err)
	}
	fromTag, toTag := "v"+from, "v"+to
	switch cmp := semver.Compare(toTag, fromTag); {
	case cmp == 0:
		return fmt.Errorf("%w: %s", ErrSameVersion, from)
	case cmp > 0:
		return nil
	case semver.Prerelease(fromTag) != "" && semver.Prerelease(toTag) == "":
		return fmt.Errorf("%w: %s to %s", ErrPrereleaseToOlderFinal, from, to)
	default:
		return fmt.Errorf("%w: %s to %s", ErrDowngrade, from, to)
	}
}

// lockLine returns the kit.lock content for version: the version and a
// newline. Plan and Apply both build the line here, so a line Plan accepts is
// the line Apply writes, and Read can read it back.
func lockLine(version string) (string, error) {
	line := version + "\n"
	if len(line) > maxLockBytes {
		return "", fmt.Errorf("%w: the line for %q is %d bytes, over the %d-byte limit",
			ErrVersionTooLong, version, len(line), maxLockBytes)
	}
	return line, nil
}
