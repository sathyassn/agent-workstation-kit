package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

const (
	failuresDir          = "failures"
	failureSchemaVersion = 1
)

type failureClass string
type failureAction string

const (
	failurePrecondition  failureClass = "precondition"
	failurePackage       failureClass = "package-manager"
	failurePermission    failureClass = "permission"
	failureConflict      failureClass = "conflict"
	failureInterrupted   failureClass = "interrupted"
	failurePostcondition failureClass = "postcondition"
	failureValidation    failureClass = "validation"

	failureRetry    failureAction = "retry"
	failureRepair   failureAction = "repair"
	failureRestore  failureAction = "restore"
	failureHandover failureAction = "hand-over"
)

func failureAdvice(step contract.StepID, err error) (failureClass, failureAction) {
	switch {
	case errors.Is(err, ErrEmptinessUnknown), errors.Is(err, ErrCancelled), errors.Is(err, errRunInterrupted),
		errors.Is(err, context.Canceled):
		return failureInterrupted, failureRestore
	case errors.Is(err, ErrRestoreFailed):
		return failurePostcondition, failureRepair
	case errors.Is(err, ErrFilesLeft):
		return failureConflict, failureRepair
	case errors.Is(err, ErrEventLog), errors.Is(err, ErrToolLog):
		return failurePrecondition, failureRepair
	case errors.Is(err, fs.ErrPermission):
		return failurePermission, failureHandover
	case errors.Is(err, ErrPlanChanged), errors.Is(err, ErrTargetChanged):
		return failureConflict, failureRepair
	case errors.Is(err, contract.ErrUndeclaredTarget), errors.Is(err, ErrBlockMarkers):
		return failureValidation, failureRepair
	case errors.Is(err, errPackageCommand):
		return failurePackage, failureRepair
	case step == contract.StepVerify:
		return failurePostcondition, failureRepair
	case step == contract.StepApply:
		return failurePrecondition, failureRetry
	default:
		return failurePrecondition, failureRepair
	}
}

var (
	errRunInterrupted = errors.New("executor exited before completing the step")
	errPackageCommand = errors.New("package-manager command failed")
)

func (e *Engine) failurePath(run contract.RunID, step contract.StepID) string {
	return filepath.Join(e.opts.JournalDir, failuresDir, stepFile(run, step)+jsonExt)
}

// recordFailure writes the record even when the tool log is unavailable.
// Only engine errors feed this record. Child output is treated as log text.
func (e *Engine) recordFailure(rec *Record, step contract.StepID, cause error, hasBackup bool) (logErr, recordErr error) {
	if err := platform.ValidateRunID(rec.RunID); err != nil {
		return nil, fmt.Errorf("record step failure: %w", err)
	}
	if !step.Valid() || !rec.Unit.Valid() {
		return nil, fmt.Errorf("invalid failure unit or step")
	}
	message := redact.String(cause.Error())
	if message == "" {
		message = "step failed"
	}
	class, action := failureAdvice(step, cause)
	failure := contract.Failure{
		SchemaVersion: failureSchemaVersion, Unit: rec.Unit, Step: step,
		ErrorClass: string(class), Message: message, Suggested: string(action),
		Log: e.logPath(rec.RunID, step),
	}
	if hasBackup {
		ref := contract.BackupRef(filepath.Join(e.backupDir(rec.RunID), manifestFile))
		failure.Backup = &ref
	}
	if err := e.appendFailureLog(rec.RunID, step, message); err != nil {
		logErr = fmt.Errorf("%w: %w", ErrToolLog, err)
	}
	if err := e.mkdirDurable(filepath.Join(e.opts.JournalDir, failuresDir)); err != nil {
		return logErr, fmt.Errorf("prepare failure records: %w", err)
	}
	if err := e.writeJSON(e.failurePath(rec.RunID, step), failure); err != nil {
		return logErr, fmt.Errorf("write failure record: %w", err)
	}
	return logErr, nil
}

func (e *Engine) failStep(rec *Record, step contract.StepID, cause error, hasBackup bool) error {
	logErr, recordErr := e.recordFailure(rec, step, cause, hasBackup)
	return errors.Join(cause, logErr, recordErr)
}

// recordInterrupted fills the gap left by an executor that died. Preserve a
// more specific failure record when the executor had time to write one.
func (e *Engine) recordInterrupted(rec *Record) error {
	step := rec.Step
	if step == "" {
		step = contract.StepApply
	}
	var existing contract.Failure
	found, _ := readJSON(e.failurePath(rec.RunID, step), &existing)
	if found {
		return nil
	}
	logErr, recordErr := e.recordFailure(rec, step, errRunInterrupted, true)
	return errors.Join(logErr, recordErr)
}
