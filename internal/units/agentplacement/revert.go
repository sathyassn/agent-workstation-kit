package agentplacement

import (
	"bytes"
	"context"
	"errors"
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
	return u.RevertReceipts(ctx, tx, []contract.Receipt{r})
}

// RevertReceipts restores every file touched by a chronological sequence of
// verified agent-placement apply receipts back to its state before the
// earliest receipt in the sequence that modified each file, while validating
// the live file against the latest receipt's resulting digest.
func (u *Unit) RevertReceipts(ctx context.Context, tx contract.Tx, receipts []contract.Receipt) error {
	if len(receipts) == 0 {
		return fmt.Errorf("%w: revert requires at least one verified agent-placement receipt", ErrConfig)
	}
	files, ok := tx.(contract.FileTx)
	if !ok {
		return ErrTx
	}
	startup := u.startupKinds()
	order, folded, err := u.fold(receipts, startup)
	if err != nil {
		return err
	}
	var edits []fileEdit
	for _, path := range slices.Backward(order) {
		f := folded[path]
		backup, err := files.ReadBackup(ctx, f.runID, path)
		if err != nil {
			return fmt.Errorf("revert %q: %w", path, err)
		}
		if digest(backup) != f.before {
			return fmt.Errorf("%w: backup for %q differs from the receipt", ErrDrift, path)
		}
		kind, isStartup := startup[path]
		edit, err := planEdit(ctx, path, func(cur []byte) ([]byte, error) {
			if isStartup {
				return revertBlock(cur, backup, hookBodies(kind, u.wrapper()), f.after, f.whole)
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

// fold is one target over all receipts of a revert.
type fold struct {
	runID         contract.RunID
	before, after contract.Digest
	// whole says that every run found the file exactly as the run before it had
	// left it. Only then is the copy from before the first run the file without
	// the changes of the kit.
	whole bool
}

// fold brings the receipts down to one entry for each file, in the order of the
// first change. One target can be recorded multiple times across a run or across
// incremental applies (for example, wrapper create + mode set, or an apply
// followed by a repair or config update). Each keeps its earliest runID/before
// and latest after, and notes when somebody changed the file between two runs.
func (u *Unit) fold(receipts []contract.Receipt, startup map[string]shellKind) ([]string, map[string]*fold, error) {
	var order []string
	folded := map[string]*fold{}
	for _, r := range receipts {
		if r.Unit != u.ID() || r.Outcome != contract.OutcomeVerified || r.RunID == "" {
			return nil, nil, fmt.Errorf("%w: revert requires a verified agent-placement receipt", ErrConfig)
		}
		for _, ch := range r.Changes {
			if path, attr, ok := strings.Cut(ch.Target, "#xattr:"); ok && attr != "" && !strings.ContainsRune(attr, '/') && u.known(path, startup) {
				continue
			}
			if !u.known(ch.Target, startup) {
				return nil, nil, fmt.Errorf("%w: receipt has an unknown file %q", ErrConfig, ch.Target)
			}
			if f, ok := folded[ch.Target]; ok {
				f.whole = f.whole && ch.Before == f.after
				f.after = ch.After
				continue
			}
			folded[ch.Target] = &fold{runID: r.RunID, before: ch.Before, after: ch.After, whole: true}
			order = append(order, ch.Target)
		}
	}
	return order, folded, nil
}

// RevertEffect is what a revert does with a file.
type RevertEffect string

// Effects of a revert.
const (
	// RevertRemove: the file did not exist before the first apply.
	RevertRemove RevertEffect = "remove"
	// RevertRestore: the file gets back what it held before the first apply.
	RevertRestore RevertEffect = "put back"
	// RevertTakeOut: somebody edited the startup file since. Only the block of
	// the kit goes out, and every other line stays.
	RevertTakeOut RevertEffect = "take out"
	// RevertRefuse: somebody changed a file that belongs to the kit as a whole.
	// The revert then stops before it changes anything.
	RevertRefuse RevertEffect = "changed"
	// RevertRefuseBlock is the same for the block of the kit in a startup file.
	RevertRefuseBlock RevertEffect = "changed block"
)

// RevertStep is what a revert does with one file that is not as before. Block says
// that the file is a startup file, where the kit owns only its block.
type RevertStep struct {
	Path   string          `json:"path"`
	Effect RevertEffect    `json:"effect"`
	Now    contract.Digest `json:"now"`
	Block  bool            `json:"block,omitempty"`
}

// PlanRevert says what RevertReceipts would do with each file. It only reads. saved
// returns what a file held before a run.
func (u *Unit) PlanRevert(ctx context.Context, receipts []contract.Receipt, saved func(contract.RunID, string) ([]byte, error)) ([]RevertStep, error) {
	startup := u.startupKinds()
	order, folded, err := u.fold(receipts, startup)
	if err != nil {
		return nil, err
	}
	var steps []RevertStep
	for _, path := range order {
		f := folded[path]
		if f.before == f.after {
			continue
		}
		data, err := readFile(ctx, path)
		if err != nil {
			return nil, err
		}
		kind, isStartup := startup[path]
		step := RevertStep{Path: path, Effect: RevertRestore, Now: digest(data), Block: isStartup}
		switch {
		case isStartup && (step.Now != f.after || !f.whole):
			backup, err := saved(f.runID, path)
			if err != nil {
				return nil, fmt.Errorf("the saved copy of %s: %w", path, err)
			}
			after, err := revertBlock(data, backup, hookBodies(kind, u.wrapper()), f.after, f.whole)
			switch {
			case errors.Is(err, ErrDrift) || errors.Is(err, ErrConfig):
				step.Effect = RevertRefuseBlock
			case err != nil:
				return nil, err
			case bytes.Equal(after, data):
				continue // somebody took the block out already
			case after == nil:
				step.Effect = RevertRemove // the kit made it, and only its block is in it
			default:
				step.Effect = RevertTakeOut
			}
		case step.Now != f.after:
			step.Effect = RevertRefuse
		case f.before == "":
			step.Effect = RevertRemove
		}
		steps = append(steps, step)
	}
	return steps, nil
}

// DescribeRevert declares the files a revert of r touches: the unit's
// current files plus every file the receipt changed, such as a launcher the
// current request no longer names and that is no longer on disk.
func (u *Unit) DescribeRevert(ctx context.Context, r contract.Receipt) (contract.Description, error) {
	return u.DescribeRevertReceipts(ctx, []contract.Receipt{r})
}

// DescribeRevertReceipts declares the files touched when reverting a sequence
// of agent-placement receipts.
func (u *Unit) DescribeRevertReceipts(ctx context.Context, receipts []contract.Receipt) (contract.Description, error) {
	d, err := u.Describe(ctx)
	if err != nil {
		return d, err
	}
	startup := u.startupKinds()
	for _, r := range receipts {
		for _, ch := range r.Changes {
			target := ch.Target
			if path, attr, ok := strings.Cut(target, "#xattr:"); ok && attr != "" && !strings.ContainsRune(attr, '/') {
				target = path
			}
			if u.known(target, startup) && !slices.Contains(d.OwnedPaths, target) {
				d.OwnedPaths = append(d.OwnedPaths, target)
			}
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
