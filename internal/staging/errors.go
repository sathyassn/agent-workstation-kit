package staging

import "errors"

// Sentinel errors returned by the staging package.
var (
	// ErrInvalidVersion is returned when a release version is not an exact safe version token.
	ErrInvalidVersion = errors.New("invalid release version")
	// ErrInvalidPath is returned when a staged relative path escapes the release directory.
	ErrInvalidPath = errors.New("invalid staged file path")
	// ErrChecksumMismatch is returned when a source file's SHA-256 does not match its pin.
	ErrChecksumMismatch = errors.New("staged file checksum mismatch")
	// ErrOwnershipInvalid is returned when a staged path or parent is not root-owned or is writable by group/other.
	ErrOwnershipInvalid = errors.New("staged path ownership or permissions invalid")
	// ErrUntrustedCurrent is returned when the current symlink does not resolve under releases/.
	ErrUntrustedCurrent = errors.New("current symlink does not resolve under releases")
	// ErrReleaseConflict is returned when a release version already exists with different file contents.
	ErrReleaseConflict = errors.New("release version already exists with different contents")
	// ErrPruneBlocked is returned when pruning is refused because a release is protected.
	ErrPruneBlocked = errors.New("release prune blocked")
)
