package lock

import "errors"

// Sentinel errors returned by the lock package. They are never reassigned.
var (
	// ErrLockInvalid marks a kit.lock that is not exactly one version line.
	ErrLockInvalid = errors.New("kit.lock is invalid")
	// ErrInvalidVersion marks a value that is not a canonical semantic
	// version without a v prefix or build metadata.
	ErrInvalidVersion = errors.New("not a valid version")
	// ErrVersionTooLong marks a target version whose kit.lock line would be
	// longer than Read accepts.
	ErrVersionTooLong = errors.New("version is too long for kit.lock")
	// ErrNotRegular marks a file that is a link or not a regular file.
	ErrNotRegular = errors.New("not a regular file")
	// ErrSignerFile marks a fleet signer file that is missing or does not
	// hold exactly one wskit-release principal line.
	ErrSignerFile = errors.New("fleet signer file refused")
	// ErrSignature marks a release signature that did not verify.
	ErrSignature = errors.New("release signature did not verify")
	// ErrChecksums marks a SHA256SUMS that is malformed, names a file twice,
	// names an unknown file, or does not list the binary.
	ErrChecksums = errors.New("SHA256SUMS refused")
	// ErrChecksumMismatch marks a binary whose sha256 differs from its line.
	ErrChecksumMismatch = errors.New("binary checksum does not match SHA256SUMS")
	// ErrSameVersion marks a move to the version already pinned.
	ErrSameVersion = errors.New("version is already pinned")
	// ErrDowngrade marks a move to an older version.
	ErrDowngrade = errors.New("version would move backwards")
	// ErrPrereleaseToOlderFinal marks a move from a pre-release to an older
	// final release.
	ErrPrereleaseToOlderFinal = errors.New("pre-release would move to an older final release")
	// ErrUnsupported marks a version the platform-support check refused.
	ErrUnsupported = errors.New("version is not supported on this platform")
	// ErrChangedSincePlan marks kit.lock, the signer file or a release file
	// that changed between Plan and Apply, including a change to kit.lock's
	// permissions alone.
	ErrChangedSincePlan = errors.New("input changed since the plan")
	// ErrMoveInProgress marks an Apply refused because another kit pin move
	// on this machine holds the fleet root's move lock. Nothing was written;
	// rerun after the other move ends.
	ErrMoveInProgress = errors.New("another kit pin move is running")
	// ErrNotDurable marks an Apply whose rename succeeded but whose folder
	// sync failed: the rename has already happened, so kit.lock already holds
	// the new version, and the change may not survive a crash. No failure
	// before the rename matches it.
	ErrNotDurable = errors.New("kit.lock now holds the new version, but the change may not survive a crash")
	// ErrInvalidRequest marks a request or plan the package cannot act on.
	ErrInvalidRequest = errors.New("invalid lock request")
	// ErrVerifierUnavailable marks an ssh-keygen that cannot be resolved to
	// an absolute path.
	ErrVerifierUnavailable = errors.New("ssh-keygen verifier unavailable")
)
