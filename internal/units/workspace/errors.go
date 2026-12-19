package workspace

import "errors"

// Sentinel errors returned by the workspace unit.
var (
	// ErrInvalidConfig reports an invalid workspace root, subdir, or repo spec.
	ErrInvalidConfig = errors.New("workspace: invalid configuration")

	// ErrUnsafeURL reports a disallowed or unsafe repository URL.
	ErrUnsafeURL = errors.New("workspace: unsafe repository URL")

	// ErrRepoMismatch reports an existing repository whose origin URL differs from config.
	ErrRepoMismatch = errors.New("workspace: existing repository origin does not match config")

	// ErrRepoDirty reports uncommitted or untracked changes that block safe revert.
	ErrRepoDirty = errors.New("workspace: repository has uncommitted or untracked changes")

	// ErrSymlinkRefused reports a symlink encountered along a managed workspace path.
	ErrSymlinkRefused = errors.New("workspace: symlink path refused")

	// ErrPlanUnknown reports an unknown or evicted plan ID.
	ErrPlanUnknown = errors.New("workspace: unknown plan ID")

	// ErrPlanDrifted reports that live workspace state changed since Plan or Apply.
	ErrPlanDrifted = errors.New("workspace: state drifted since plan")

	// ErrPlanBlocked reports an Apply attempt against a blocked plan.
	ErrPlanBlocked = errors.New("workspace: plan is blocked")

	// ErrBackupMissing reports a missing backup needed for Revert.
	ErrBackupMissing = errors.New("workspace: backup missing for revert")

	// ErrChecksumMismatch reports a backup whose digest does not match the receipt.
	ErrChecksumMismatch = errors.New("workspace: backup digest mismatch")
)
