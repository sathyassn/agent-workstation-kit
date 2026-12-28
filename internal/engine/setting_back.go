package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// exactWriter is a provider that writes a value only over the one that the caller
// names. It compares the two directly before the write.
type exactWriter interface {
	WriteFrom(ctx context.Context, key contract.StateKey, was, next contract.State) error
}

// unfinishedRemover is a provider that can leave something behind when its program
// ends in the middle of a write. RemoveUnfinished removes only what the run of the
// snapshot left.
type unfinishedRemover interface {
	RemoveUnfinished(from contract.Snapshot) error
}

// writeBack gives key the value next, if it still has the value was. Without a
// value, both are "".
func (e *Engine) writeBack(ctx context.Context, p contract.StateProvider, key contract.StateKey, was, next string) error {
	exact, ok := p.(exactWriter)
	if !ok {
		return p.Write(ctx, key, contract.State{Value: next}) //nolint:wrapcheck // the callers say what they wrote
	}
	err := exact.WriteFrom(ctx, key, contract.State{Value: was}, contract.State{Value: next})
	if err == nil {
		return nil
	}
	if live, readErr := e.readSetting(ctx, p, key); readErr == nil && live != was && live != next {
		return errors.Join(errEditedMeanwhile, err)
	}
	return err //nolint:wrapcheck // the callers say what they wrote
}

// removeUnfinished removes what the providers of a run left behind when it was cut
// off. A snapshot that goes back as a whole does this by itself.
func (e *Engine) removeUnfinished(run contract.RunID, guarded bool) error {
	m, err := e.readManifest(run)
	if err != nil {
		return err
	}
	var errs []error
	for _, st := range m.States {
		p, _ := e.lookupProvider(st.Provider)
		r, ok := p.(unfinishedRemover)
		if !ok || !e.byKey(p, guarded) {
			continue
		}
		data, err := readFileAt(filepath.Join(e.backupDir(run), st.Data))
		if err == nil && digest(data) != st.Digest {
			err = ErrBackupMismatch
		}
		if err == nil {
			err = r.RemoveUnfinished(contract.Snapshot{Provider: st.Provider, Data: data})
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("remove what a cut write of %s left behind: %w", st.Provider, err))
		}
	}
	return errors.Join(errs...)
}
