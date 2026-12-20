package engine

import (
	"context"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// EnableRootForTest configures o.isRoot for package engine_test integration
// tests without exposing isRoot in production binaries.
func EnableRootForTest(o *Options) {
	o.isRoot = func() bool { return true }
}

// RunUnitRevertForTest executes u.Revert inside a real engine transaction so
// package engine_test can exercise engine.tx's ReadBackup and ReadBackupMeta
// against verified receipts and on-disk backup manifests.
func RunUnitRevertForTest(ctx context.Context, e *Engine, u contract.Unit, r contract.Receipt) error {
	desc, err := u.Describe(ctx)
	if err != nil {
		return err
	}
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return err
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return err
	}
	defer l.releaseHost()
	runID, err := newRunID()
	if err != nil {
		return err
	}
	m, err := e.backup(ctx, runID, desc)
	if err != nil {
		return err
	}
	rec := &Record{
		Status:   StatusApplying,
		RunID:    runID,
		Unit:     desc.Unit,
		Scope:    e.opts.Scope,
		Executor: self,
	}
	t := newTx(e, l, rec, desc, m)
	return u.Revert(ctx, t, r)
}
