package engine

// Point names a boundary in the executor. The fault-injection harness kills
// the process at a chosen point, or at the Nth point reached; tests also use
// points to pause a run.
type Point string

// The executor's boundaries, in the order an apply reaches them.
const (
	// PointAtomicTemp: a temporary file is written and fsynced, not yet
	// renamed into place.
	PointAtomicTemp Point = "atomic.temp"
	// PointAtomicRenamed: the rename is done, the folder not yet fsynced.
	PointAtomicRenamed Point = "atomic.renamed"
	// PointBackupEntry: one declared path is backed up.
	PointBackupEntry Point = "backup.entry"
	// PointManifest: the complete backup and its manifest are durable.
	PointManifest Point = "backup.manifest"
	// PointIntent: the apply record is durable; nothing is changed yet.
	PointIntent Point = "intent.written"
	// PointMutation: one target change is durable.
	PointMutation Point = "tx.mutation"
	// PointStateBackup: SetState has written the pre-Write state snapshot to
	// disk and updated the manifest, before calling Write.
	PointStateBackup Point = "tx.state-backup"
	// PointStateWrite: SetState's Write returned cleanly, before recording the
	// receipt row.
	PointStateWrite Point = "tx.state-write"
	// PointLaunch: the containment name is durable; the tool is not started.
	PointLaunch Point = "tx.launch"
	// PointLaunchAck: the supervisor's identity is durable and its gate is held.
	PointLaunchAck Point = "tx.launch-ack"
	// PointCommandDone: a tool has ended.
	PointCommandDone Point = "tx.command-done"
	// PointCommandEmptied: a tool's containment is proven empty and the
	// command is durably finished.
	PointCommandEmptied Point = "tx.command-emptied"
	// PointApplied: the unit's Apply has returned.
	PointApplied Point = "apply.returned"
	// PointVerified: Verify has returned; no receipt yet.
	PointVerified Point = "verify.returned"
	// PointReceipt: the receipt is durable; the record still says applying.
	PointReceipt Point = "receipt.written"
	// PointIdle: the record says idle.
	PointIdle Point = "record.idle"
	// PointRestoreStart: the record says restoring.
	PointRestoreStart Point = "restore.start"
	// PointStateRestore: one state provider's Restore has completed during
	// recovery, before post-restore verification.
	PointStateRestore Point = "restore.state"
	// PointRestoreEntry: one manifest entry is restored.
	PointRestoreEntry Point = "restore.entry"
	// PointRestored: the restore and its failed receipt are durable.
	PointRestored Point = "restore.done"
	// PointClaimed: a recovery claim is durable.
	PointClaimed Point = "recover.claimed"
	// PointEmptied: the interrupted run's containment is empty.
	PointEmptied Point = "recover.emptied"
	// PointRecoverLocked: the recoverer holds the execution locks and has
	// re-read the record.
	PointRecoverLocked Point = "recover.locked"
	// PointRevertIntent: the revert record is durable; no undo step has run.
	PointRevertIntent Point = "revert.intent"
	// PointRevertStepStart: the pre-undo backup for one revert step is
	// durable, before the undo runs.
	PointRevertStepStart Point = "revert.step.start"
	// PointRevertStepUndo: one revert step's unit Undo and manifest replay
	// have finished, before its UndoReceipt is written.
	PointRevertStepUndo Point = "revert.step.undo"
	// PointRevertStepReceipt: one revert step's UndoReceipt is durable,
	// before Completed and unit-index are updated.
	PointRevertStepReceipt Point = "revert.step.receipt"
	// PointRevertStepDone: one revert step is recorded in Completed and
	// dependants are marked stale.
	PointRevertStepDone Point = "revert.step.done"
	// PointRevertReceipt: the RevertReceipt is durable; the revert record
	// still says reverting.
	PointRevertReceipt Point = "revert.receipt"
)

// FaultFunc is called at every Point. The release build passes nil.
type FaultFunc func(Point)
