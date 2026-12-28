package orca

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Removes returns the app a revert would remove, or empty when the kit
// installed none or it is gone already.
func (u *Unit) Removes(ctx context.Context) (string, error) {
	rec, err := u.readRecord(ctx)
	if err != nil || rec == nil {
		return "", err
	}
	if _, err := os.Lstat(rec.Path); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", fmt.Errorf("look for Orca: %w", err)
	}
	return rec.Path, nil
}

// Revert undoes one run.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	return u.RevertReceipts(ctx, tx, []contract.Receipt{r})
}

// RevertReceipts restores the start entry and the record to their state
// before the first of the runs, then moves the app the kit installed into the
// unit's state folder, from where Clean deletes it. It never touches an Orca
// the kit did not install, and never Orca's own data.
func (u *Unit) RevertReceipts(ctx context.Context, tx contract.Tx, receipts []contract.Receipt) error {
	files, ok := tx.(contract.FileTx)
	if !ok {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, ErrTx)
	}
	rec, err := u.readRecord(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	app, err := u.Removes(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if app != "" {
		if err := u.CheckRemoval(ctx, app); err != nil {
			return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
		}
	}
	edits, err := u.revertEdits(ctx, files, receipts)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if err := applyFiles(ctx, tx, edits); err != nil {
		return err
	}
	if app == "" {
		return nil
	}
	if err := os.MkdirAll(u.unitState(), 0o700); err != nil {
		return fmt.Errorf("create the unit's state folder: %w", err)
	}
	if err := rename(app, u.removedPath()); err != nil {
		return err
	}
	if rec.MadeFolder {
		// Best effort: the folder stays when it holds anything else.
		if err := os.Remove(u.userFolder()); err != nil && !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove the applications folder: %w", err)
		}
	}
	return nil
}

// CheckRemoval refuses to remove an app that runs or that is no longer Orca.
func (u *Unit) CheckRemoval(ctx context.Context, app string) error {
	procs, err := u.tools.SessionProcesses(ctx)
	if err != nil {
		return fmt.Errorf("list processes: %w", err)
	}
	for _, p := range procs {
		if strings.HasPrefix(p.Path, app+"/") {
			return fmt.Errorf("%w: quit it first (process %s)", ErrRunning, strconv.Itoa(p.PID))
		}
	}
	if err := u.tools.CheckApp(ctx, app, BundleID, TeamID); err != nil {
		return fmt.Errorf("%w: macOS does not confirm that %s is Orca, so the kit does not delete it: %w", ErrDrift, app, err)
	}
	return nil
}

func (u *Unit) revertEdits(ctx context.Context, files contract.FileTx, receipts []contract.Receipt) ([]fileEdit, error) {
	if len(receipts) == 0 {
		return nil, fmt.Errorf("%w: revert requires a verified orca receipt", ErrConfig)
	}
	type span struct {
		run           contract.RunID
		before, after contract.Digest
	}
	var order []string
	spans := map[string]*span{}
	for _, r := range receipts {
		if r.Unit != u.ID() || r.Outcome != contract.OutcomeVerified || r.RunID == "" {
			return nil, fmt.Errorf("%w: revert requires a verified orca receipt", ErrConfig)
		}
		for _, ch := range r.Changes {
			path, _, attribute := strings.Cut(ch.Target, "#xattr:")
			if !u.known(path) {
				return nil, fmt.Errorf("%w: receipt has an unknown file %q", ErrConfig, ch.Target)
			}
			if attribute {
				continue
			}
			if s, ok := spans[path]; ok {
				s.after = ch.After
				continue
			}
			spans[path] = &span{run: r.RunID, before: ch.Before, after: ch.After}
			order = append(order, path)
		}
	}
	var edits []fileEdit
	for _, path := range slices.Backward(order) {
		s := spans[path]
		backup, err := files.ReadBackup(ctx, s.run, path)
		if err != nil {
			return nil, fmt.Errorf("revert %q: %w", path, err)
		}
		cur, err := readFile(ctx, path)
		if err != nil {
			return nil, err
		}
		if digest(backup) != s.before {
			return nil, fmt.Errorf("%w: the saved copy of %s differs from the receipt", ErrDrift, path)
		}
		if digest(cur) == s.before {
			continue // already as before, such as a start entry that a person removed
		}
		if digest(cur) != s.after {
			return nil, fmt.Errorf("%w: %s differs from the receipt", ErrDrift, path)
		}
		edits = append(edits, newEdit(path, cur, backup))
	}
	return edits, nil
}
