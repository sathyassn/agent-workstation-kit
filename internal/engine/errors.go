package engine

import (
	"errors"

	"github.com/sathyassn/agent-workstation-kit/internal/block"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

// Sentinel errors. They are for errors.Is and are never reassigned.
var (
	// ErrRootApprovalRequired reports a root step waiting for the operator.
	ErrRootApprovalRequired = errors.New("root approval required")
	// ErrHandoverPending reports a deferred unit step whose kit-side work
	// completed and whose human hand-over awaits operator action and
	// verification (exit 3, without rolling back kit-side changes).
	ErrHandoverPending = errors.New("human hand-over pending verification")
	errRootUserScope   = errors.New("root cannot run user-scope units. Run as the target user")
	// ErrRootInputsChanged reports a staged input or precondition that no longer matches.
	ErrRootInputsChanged = errors.New("root plan inputs or preconditions changed")
	// ErrActiveExecutor reports that the journal's record belongs to an
	// executor that is still running, told by its boot ID, PID and start
	// time. Exit 4.
	ErrActiveExecutor = errors.New("another executor is running this journal")
	// ErrRecoveryClaimed reports a live recovery claim by another starter.
	// Exit 4.
	ErrRecoveryClaimed = errors.New("another starter is recovering this journal")
	// ErrRecoveryPending reports an interrupted run that resume must handle
	// first. Exit 4.
	ErrRecoveryPending = errors.New("an interrupted run must be resumed first")
	// ErrRecordUnusable reports a journal that a put-back or undo cannot rely
	// on: damaged, contradictory, incomplete, or from an unknown version.
	// Nothing was changed. Exit 4.
	ErrRecordUnusable = errors.New("the journal cannot be used safely, so nothing was changed")
	// ErrApprovalChanged reports an approval that does not name the present
	// plan. Nothing was changed. Exit 3.
	ErrApprovalChanged = errors.New("the approval does not name what would happen now, so nothing was changed")
	// ErrJournalWrite reports that a put-back or an undo could not write the
	// journal. Exit 4.
	ErrJournalWrite = errors.New("the journal could not be written")
	// ErrSettingsUnknown reports an interrupted run of 1.0.0-alpha.1 that may
	// have changed settings. That version does not record which. Exit 2.
	ErrSettingsUnknown = errors.New("this version cannot put back settings that 1.0.0-alpha.1 changed")
	// ErrUndoNotAvailable reports a journal whose runs this version cannot
	// undo. Exit 2.
	ErrUndoNotAvailable = errors.New("undo is not available for this journal")
	// ErrNotForRoot reports a root journal. Exit 2.
	ErrNotForRoot = errors.New("not available as root in this version")
	// ErrCancelled reports a step stopped by a cancel request at the end of
	// its grace period. The intent record is left for the next start.
	// Exit 130.
	ErrCancelled = errors.New("cancelled")
	// ErrEmptinessUnknown reports a containment that could not be proven
	// empty. Nothing is restored over processes that may still run: the
	// record stays unfinished for the next start. Exit 4.
	ErrEmptinessUnknown = errors.New("containment not proven empty")
	// ErrApplyFailed reports an apply that failed and was restored; a
	// failed receipt records it. Exit 1.
	ErrApplyFailed = errors.New("apply failed and was restored")
	// ErrFilesLeft reports a run whose restore left files alone because they
	// are neither as before the run nor proven to be the run's own. The other
	// files are restored and a failed receipt closes the run. Exit 1.
	ErrFilesLeft = errors.New("the run was not fully put back: the journal does not prove that these are the kit's own finished work, so they stay as they are")
	// ErrVerifyFailed reports a Verify that did not return verified.
	ErrVerifyFailed = errors.New("verify did not pass")
	// ErrEventLog reports that an event could not be written, so the step
	// fails closed (SPC-001 "Events").
	ErrEventLog = errors.New("event log write failed")
	// ErrToolLog reports failure to write a private step log.
	ErrToolLog = errors.New("step log write failed")
	// ErrUnsupported reports a Tx operation this engine does not provide
	// yet. Declared-target checks still run first.
	ErrUnsupported = errors.New("operation not supported by this engine")
	// ErrUnsupportedTarget reports a declared path that is neither a regular
	// file nor absent, so it cannot be backed up.
	ErrUnsupportedTarget = errors.New("target cannot be backed up")
	// ErrCorruptRecord reports a journal file that does not decode into a
	// known record. The engine refuses to guess.
	ErrCorruptRecord = errors.New("journal record is corrupt")
	// ErrBackupMismatch reports a backup whose digest no longer matches its
	// manifest entry. Exit 4, intent left unfinished.
	ErrBackupMismatch = errors.New("backup does not match its manifest")
	// ErrRestoreMismatch reports restored content, metadata or state that
	// failed verification against the manifest. Exit 4, intent left
	// unfinished.
	ErrRestoreMismatch = errors.New("restored target does not match its manifest")
	// ErrRestoreValidation reports a post-restore validator that failed.
	// Exit 4, intent left unfinished.
	ErrRestoreValidation = errors.New("post-restore validation failed")
	// ErrRestoreFailed wraps any failure during the restore phase so every
	// restore error maps to exit 4 with the intent left unfinished.
	ErrRestoreFailed = errors.New("restore failed; intent left unfinished")
	// ErrUnregisteredProvider reports SetState called with a StateProvider
	// not registered in Options.Providers (so recovery could not replay it).
	ErrUnregisteredProvider = errors.New("state provider is not registered on this engine")
	// ErrPackageDBPath reports a declared or manifest path inside a
	// package-manager database; packages are changed and reverted only
	// through the package manager.
	ErrPackageDBPath = errors.New("package-database path cannot be backed up or restored as a file")
	// ErrPackageDBScan reports that the startup package-database directory
	// walk could not complete (for example due to hitting the directory cap or
	// an unexpected OS read/fd error), failing closed rather than silently
	// leaving package-database paths unguarded.
	ErrPackageDBScan = errors.New("package-database directory scan incomplete")
	// ErrTargetChanged reports a target whose device, inode, file type or size
	// changed between stat and open/read.
	ErrTargetChanged = errors.New("target changed between stat and open")
	// ErrHardLinkTarget reports a regular-file target with multiple hard links
	// (Nlink > 1), which is unsafe to back up, replace or remove as a single
	// path.
	ErrHardLinkTarget = errors.New("target has multiple hard links")
	// ErrProtectedMetadata reports a target carrying OS-protected metadata
	// (such as macOS SIP com.apple.rootless) that cannot be preserved across
	// replacement or restore.
	ErrProtectedMetadata = errors.New("target carries OS-protected metadata that cannot be preserved")
	// ErrNilStateProvider reports SetState called with a nil StateProvider.
	ErrNilStateProvider = errors.New("state provider is nil")
	// ErrStateRestoreFailed reports that SetState could not restore the
	// provider's snapshot after a failed Write, so the provider may hold a
	// partial write.
	ErrStateRestoreFailed = errors.New("restore after failed state write")
	// ErrPlanChanged reports that the plan resolved for a reapply has a
	// different digest from the interrupted run's plan.
	ErrPlanChanged = errors.New("plan changed since the interrupted run")
	// ErrBlockMarkers reports managed-block markers that are missing,
	// repeated or out of order.
	ErrBlockMarkers = block.ErrMarkers
	// ErrOwnerChange reports a requested owner this process cannot set.
	ErrOwnerChange = errors.New("cannot set the requested owner")
	// ErrLockOrder reports an attempt to take the host lock while holding
	// the journal lock (SPC-001 "Locks").
	ErrLockOrder = errors.New("host lock requested while holding the journal lock")
	// ErrInvalidOptions reports engine options that cannot work.
	ErrInvalidOptions = errors.New("invalid engine options")
	// ErrClientScope reports an operation outside the client account's file scope.
	ErrClientScope = errors.New("operation outside client scope")
	// ErrUnitMismatch reports a plan or description for another unit.
	ErrUnitMismatch = errors.New("plan or description names another unit")
	// ErrBaselineRequired reports a machine-changing unit or scope (root scopes
	// other than baseline and doctor, plus macOS packages-user) attempted before
	// the root baseline receipt is present in the public export (ADR 0005 s.5).
	ErrBaselineRequired = errors.New("root baseline receipt required in public export before changing machine state")
	// ErrBaselineExists reports an attempt to overwrite an existing baseline.
	ErrBaselineExists = errors.New("baseline already exists and cannot be overwritten")
	// ErrBaselineImmutable reports an attempt to revert or delete the baseline
	// outside the documented uninstall.
	ErrBaselineImmutable = errors.New("baseline is immutable and cannot be reverted")
	// ErrBaselineInUse reports an undo of the root baseline while another
	// administrator part is applied. Exit 2.
	ErrBaselineInUse = errors.New("the baseline stays while other administrator parts are applied; undo them first")
	// ErrInvalidStateView reports a malformed or inconsistent StateView.
	ErrInvalidStateView = errors.New("invalid state view")
	// ErrInvalidClosure reports a malformed protected-access closure.
	ErrInvalidClosure = errors.New("invalid protected-access closure")
	// ErrMatchFailed reports a match-digest verification with unexplained
	// differences.
	ErrMatchFailed = errors.New("match digest check failed")
	// ErrInvalidPoint reports a malformed restore point ID or record.
	ErrInvalidPoint = errors.New("invalid restore point")
	// ErrPointNotFound reports a requested restore point or alias that does
	// not exist.
	ErrPointNotFound = errors.New("restore point not found")
	// ErrPointUnreachable reports a target restore point that cannot be reached
	// by reverting (for example a point newer than current state or whose
	// recorded receipts are no longer applied).
	ErrPointUnreachable = errors.New("restore point cannot be reached by revert")
	// ErrPointExists reports an attempt to record a restore point whose ID
	// already exists.
	ErrPointExists = errors.New("restore point already exists")
	// ErrPointInUse reports an attempt to retire a restore point that is
	// currently targeted by an unfinished revert.
	ErrPointInUse = errors.New("restore point is referenced by an unfinished revert")
	// ErrStaleDependant reports an applied unit or dependency marked stale
	// that must be re-verified before apply or resume continues.
	ErrStaleDependant = errors.New("stale dependant must be re-verified before apply")
	// ErrHasDependants reports a single-unit revert refused because other
	// applied units depend on it; use revert --to POINT instead.
	ErrHasDependants = errors.New("other applied units depend on this unit; use revert --to")
	// ErrSafeguardRequired reports a revert step refused because its required
	// safeguard (dead-man timer for SSH/firewall, or home archive for account
	// removal) is not ready yet.
	ErrSafeguardRequired = errors.New("revert refused without required safeguard")
	// ErrProtectedAccessBroken reports an undo step that attempted to remove
	// or alter an item in the protected-access closure.
	ErrProtectedAccessBroken = errors.New("revert would break protected-access closure")
	// ErrDebNotFound reports a kept .deb package required for a downgrade
	// that is missing from the cache.
	ErrDebNotFound = errors.New("kept deb package not found")
	// ErrDebMismatch reports a kept .deb package whose content digest does
	// not match its recorded digest.
	ErrDebMismatch = errors.New("kept deb package digest mismatch")
	// ErrRevertFailed reports a revert step that failed.
	ErrRevertFailed = errors.New("revert failed")
	// ErrUnitNotManaged reports an unmanage request for a unit that is not
	// currently actively managed in this journal.
	ErrUnitNotManaged = errors.New("unit is not actively managed in this journal")
	// ErrUnitAlreadyUnmanaged reports an unmanage request for a unit that
	// already has an active tombstone in this journal.
	ErrUnitAlreadyUnmanaged = errors.New("unit is already unmanaged")
	// ErrUnitUnmanaged reports an apply request for a unit that is unmanaged
	// (tombstoned); the operator must run `wskit adopt` to bring it back under
	// active management first.
	ErrUnitUnmanaged = errors.New("unit is unmanaged; run adopt before apply")
	// ErrAdoptDrafted reports that adopt for a root unit or fleet config
	// drafted the proposed change and stopped for operator approval or fleet
	// review (ADR 0005 section 2e, TSK-025 AC-3). Exit 3.
	ErrAdoptDrafted = errors.New("adopt drafted change and stopped for approval")
	// ErrDraftNotFound reports an adopt approval attempt whose matching draft
	// does not exist or no longer matches the plan digest.
	ErrDraftNotFound = errors.New("adopt draft not found or digest mismatch")
)

// ExitCode maps an engine error to the process exit code (SPC-001 "Exit
// codes"). Only cmd/ calls os.Exit with it.
func ExitCode(err error) contract.ExitCode {
	switch {
	case err == nil:
		return contract.ExitDone
	case errors.Is(err, ErrDriftFound):
		return contract.ExitDriftFound
	case errors.Is(err, ErrCancelled):
		return contract.ExitCancelled
	case errors.Is(err, ErrUndoNotAvailable), errors.Is(err, ErrNotForRoot), errors.Is(err, ErrSettingsUnknown):
		return contract.ExitRefused
	case errors.Is(err, ErrRecordUnusable), errors.Is(err, ErrJournalWrite):
		return contract.ExitRecoveryBlocks
	case errors.Is(err, ErrRootApprovalRequired),
		errors.Is(err, ErrApprovalChanged),
		errors.Is(err, ErrAdoptDrafted),
		errors.Is(err, ErrHandoverPending):
		return contract.ExitPersonMustAct
	case errors.Is(err, ErrActiveExecutor),
		errors.Is(err, ErrRecoveryClaimed),
		errors.Is(err, ErrRecoveryPending),
		errors.Is(err, ErrEmptinessUnknown),
		errors.Is(err, ErrRestoreFailed),
		errors.Is(err, ErrBackupMismatch),
		errors.Is(err, ErrRestoreMismatch),
		errors.Is(err, ErrRestoreValidation),
		errors.Is(err, ErrPointInUse),
		errors.Is(err, ErrStaleDependant),
		errors.Is(err, ErrProtectedAccessBroken),
		errors.Is(err, ErrDebMismatch),
		errors.Is(err, platform.ErrContainmentNotEmpty),
		errors.Is(err, platform.ErrSupervisorState):
		return contract.ExitRecoveryBlocks
	case errors.Is(err, ErrFilesLeft):
		return contract.ExitFailed
	case errors.Is(err, ErrDriftChoice),
		errors.Is(err, contract.ErrUndeclaredTarget),
		errors.Is(err, ErrClientScope),
		errors.Is(err, errRootUserScope),
		errors.Is(err, ErrRootInputsChanged),
		errors.Is(err, ErrPackageDBPath),
		errors.Is(err, ErrPackageDBScan),
		errors.Is(err, ErrTargetChanged),
		errors.Is(err, ErrHardLinkTarget),
		errors.Is(err, ErrProtectedMetadata),
		errors.Is(err, ErrUnregisteredProvider),
		errors.Is(err, ErrBaselineRequired),
		errors.Is(err, ErrBaselineExists),
		errors.Is(err, ErrBaselineImmutable),
		errors.Is(err, ErrBaselineInUse),
		errors.Is(err, ErrInvalidStateView),
		errors.Is(err, ErrInvalidClosure),
		errors.Is(err, ErrInvalidPoint),
		errors.Is(err, ErrPointNotFound),
		errors.Is(err, ErrPointUnreachable),
		errors.Is(err, ErrPointExists),
		errors.Is(err, ErrHasDependants),
		errors.Is(err, ErrSafeguardRequired),
		errors.Is(err, ErrDebNotFound),
		errors.Is(err, ErrUnitNotManaged),
		errors.Is(err, ErrUnitAlreadyUnmanaged),
		errors.Is(err, ErrUnitUnmanaged),
		errors.Is(err, ErrDraftNotFound),
		errors.Is(err, platform.ErrForbiddenEnv):
		return contract.ExitRefused
	default:
		return contract.ExitFailed
	}
}

// Keep typed errors available to callers while masking the default display.
type redactedError struct{ cause error }

func (e redactedError) Error() string { return redact.String(e.cause.Error()) }
func (e redactedError) Unwrap() error { return e.cause }

func redactReturnedError(err *error) {
	if *err != nil {
		*err = redactedError{cause: *err}
	}
}
