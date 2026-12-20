package agentplacement

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Revert restores every file to its state before the receipt's run: it
// removes the hook block (keeping the person's own startup lines, including
// lines added after apply), the wrapper and the launcher files the run
// created, and restores files the run changed or removed.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if r.Unit != u.ID() || r.Outcome != contract.OutcomeVerified || r.RunID == "" {
		return fmt.Errorf("%w: revert requires a verified agent-placement receipt", ErrConfig)
	}
	files, ok := tx.(contract.FileTx)
	if !ok {
		return ErrTx
	}
	startup := u.startupKinds()
	// One target can be recorded twice in a run (the wrapper is written, then
	// given its mode). Fold each target to its first before and last after.
	type fold struct {
		before, after contract.Digest
	}
	var order []string
	folded := map[string]*fold{}
	for _, ch := range r.Changes {
		if path, attr, ok := strings.Cut(ch.Target, "#xattr:"); ok && attr != "" && !strings.ContainsRune(attr, '/') && u.known(path, startup) {
			continue
		}
		if !u.known(ch.Target, startup) {
			return fmt.Errorf("%w: receipt has an unknown file %q", ErrConfig, ch.Target)
		}
		if f, ok := folded[ch.Target]; ok {
			f.after = ch.After
			continue
		}
		folded[ch.Target] = &fold{before: ch.Before, after: ch.After}
		order = append(order, ch.Target)
	}
	var edits []fileEdit
	for _, path := range slices.Backward(order) {
		f := folded[path]
		backup, err := files.ReadBackup(ctx, r.RunID, path)
		if err != nil {
			return fmt.Errorf("revert %q: %w", path, err)
		}
		if digest(backup) != f.before {
			return fmt.Errorf("%w: backup for %q differs from the receipt", ErrDrift, path)
		}
		kind, isStartup := startup[path]
		edit, err := planEdit(ctx, path, func(cur []byte) ([]byte, error) {
			if isStartup {
				return revertBlock(cur, backup, hookBody(kind, u.wrapper()), f.after)
			}
			if digest(cur) != f.after {
				return nil, fmt.Errorf("%w: %s differs from the receipt", ErrDrift, path)
			}
			return backup, nil
		})
		if err != nil {
			return err
		}
		edits = append(edits, edit)
	}
	return u.applyEdits(ctx, tx, edits)
}

// DescribeRevert declares the files a revert of r touches: the unit's
// current files plus every file the receipt changed, such as a launcher the
// current request no longer names and that is no longer on disk.
func (u *Unit) DescribeRevert(ctx context.Context, r contract.Receipt) (contract.Description, error) {
	d, err := u.Describe(ctx)
	if err != nil {
		return d, err
	}
	startup := u.startupKinds()
	for _, ch := range r.Changes {
		if u.known(ch.Target, startup) && !slices.Contains(d.OwnedPaths, ch.Target) {
			d.OwnedPaths = append(d.OwnedPaths, ch.Target)
		}
	}
	return d, nil
}

// startupKinds maps every shell startup file the hook can be in to its shell.
// The bash login file is chosen by which files exist, which can change
// between apply and revert, so all three candidates are included.
func (u *Unit) startupKinds() map[string]shellKind {
	startup := map[string]shellKind{}
	for _, f := range u.startupFiles() {
		startup[f.path] = f.kind
	}
	for _, name := range bashLogins {
		startup[filepath.Join(u.home, name)] = shellBash
	}
	return startup
}

// known reports whether path is a file this unit can manage. Launcher files
// are recognised by location and name, since the request may have changed
// since the receipt's run.
func (u *Unit) known(path string, startup map[string]shellKind) bool {
	if _, ok := startup[path]; ok || path == u.wrapper() {
		return true
	}
	if u.os == darwinOS {
		return strings.HasPrefix(path, u.launchAgents()+"/wskit.agent-placement.") && strings.HasSuffix(path, ".plist") &&
			!strings.Contains(strings.TrimPrefix(path, u.launchAgents()+"/"), "/")
	}
	if rest, ok := strings.CutPrefix(path, u.userUnits()+"/"); ok {
		unit, file, found := strings.Cut(rest, "/")
		return found && file == dropInName && validLinuxLauncher.MatchString(strings.TrimSuffix(unit, ".d"))
	}
	if rest, ok := strings.CutPrefix(path, u.applications()+"/"); ok {
		return validLinuxLauncher.MatchString(rest) && strings.HasSuffix(rest, ".desktop")
	}
	return false
}
