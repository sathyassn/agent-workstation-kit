package searchprivacy

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// entryState says whether the list still names a recorded folder.
type entryState int

const (
	entryGone entryState = iota
	entryNamed
	entryNotKnown
)

// lookAtRecorded asks whether the list has an entry for the folder itself. An
// entry for a folder above it belongs to somebody else and does not count.
func (u *Unit) lookAtRecorded(ctx context.Context, seen *look, f recordedFolder) (entryState, error) {
	v, err := seen.folder(ctx, f.Path)
	switch {
	case err != nil:
		return entryNotKnown, err
	case v.volume != f.Volume:
		// The disk with the folder is not connected.
		return entryNotKnown, nil
	case v.state.listErr != nil:
		// The disk is there, so its list must be readable. Without it nobody can
		// say which entries came with the kit, and the record must not go.
		return entryNotKnown, fmt.Errorf("%w. Nothing was changed, and the record of the kit stays", listError(v.state.listErr))
	case v.named:
		return entryNamed, nil
	}
	return entryGone, nil
}

// Undo is what the undo asks a person. Whose entry it is, the kit cannot know
// for certain, so the undo waits for none of them.
type Undo struct {
	// Remove are the folders in the list that the search did not leave out before
	// the first apply.
	Remove []string `json:"remove"`
	// LeftOutBefore are the folders in the list that the search left out already
	// before the first apply, by their own entry or by one for a folder above.
	LeftOutBefore []string `json:"left_out_before"`
	// NotKnown are folders on a disk that is not connected.
	NotKnown []string `json:"not_known"`
}

// Questions returns one line for each entry that a person decides about.
func (o Undo) Questions() []string {
	lines := []string{}
	for _, folder := range o.Remove {
		lines = append(lines, Shown(folder)+" is in the list. Remove it there. If you want to keep it out of the search for another reason, leave it in the list.")
	}
	for _, folder := range o.LeftOutBefore {
		lines = append(lines, Shown(folder)+" is in the list, and the search left it out before the first apply already. Leave it in the list, unless you added it because the kit asked for it.")
	}
	for _, folder := range o.NotKnown {
		lines = append(lines, "The disk of "+Shown(folder)+" is not connected, so its list cannot be read. Look at the list when it is. If you want to keep the folder out of the search for another reason, leave it in the list.")
	}
	return lines
}

// shellQuote formats s as one literal POSIX shell argument.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// lookAgain are the commands that show the lists of the recorded folders. After
// the undo the kit has no command for that, because its record is gone.
func lookAgain(r record) string {
	var commands []string
	for _, f := range r.Folders {
		if c := "sudo /usr/bin/mdutil -P " + shellQuote(f.Volume); !slices.Contains(commands, c) {
			commands = append(commands, c)
		}
	}
	return strings.Join(commands, " and ")
}

// PreviewUndo returns what the undo would do. It changes nothing.
func (u *Unit) PreviewUndo(ctx context.Context) (Undo, error) {
	r, raw, err := u.readRecord()
	if err != nil {
		return Undo{}, err
	}
	if raw == nil {
		return Undo{}, ErrNothingToUndo
	}
	return u.undo(ctx, r)
}

func (u *Unit) undo(ctx context.Context, r record) (Undo, error) {
	out := Undo{Remove: []string{}, LeftOutBefore: []string{}, NotKnown: []string{}}
	seen := u.newLook()
	for _, f := range r.Folders {
		found, err := u.lookAtRecorded(ctx, seen, f)
		if err != nil {
			return Undo{}, err
		}
		switch {
		case found == entryNamed && f.LeftOutBefore:
			out.LeftOutBefore = append(out.LeftOutBefore, f.Path)
		case found == entryNamed:
			out.Remove = append(out.Remove, f.Path)
		case found == entryNotKnown:
			out.NotKnown = append(out.NotKnown, f.Path)
		}
	}
	return out, nil
}

// undoPlan returns the undo as a plan. The approval covers the questions to the
// person, because the kit cannot take an entry out of the list.
func (u *Unit) undoPlan(ctx context.Context, r record, raw []byte) (contract.Plan, error) {
	undo, err := u.undo(ctx, r)
	if err != nil {
		return contract.Plan{}, err
	}
	notes := undo.Questions()
	changes := []contract.Change{{
		Target: u.RecordPath(), Action: contract.ActionRemove, Before: digestBytes(raw), Risk: contract.RiskLow,
	}}
	id := planID("undo", changes, notes)
	return contract.Plan{
		ID: id, Unit: u.ID(), Digest: digestBytes([]byte(id)), Changes: changes,
		NonDefaults: []contract.ConfigKey{}, BlockedBy: []string{}, CannotUndo: notes,
	}, nil
}

// PlanRevert returns the undo as a plan, bound to the bytes of the record.
func (u *Unit) PlanRevert(ctx context.Context, r contract.Receipt) (contract.Plan, map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, nil, fmt.Errorf("plan undo %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return contract.Plan{}, nil, fmt.Errorf("plan undo %s: %w: the receipt is for %q", u.ID(), ErrInvalidConfig, r.Unit)
	}
	rec, raw, err := u.readRecord()
	if err != nil {
		return contract.Plan{}, nil, fmt.Errorf("plan undo %s: %w", u.ID(), err)
	}
	if raw == nil {
		return contract.Plan{}, nil, fmt.Errorf("plan undo %s: %w", u.ID(), ErrNothingToUndo)
	}
	plan, err := u.undoPlan(ctx, rec, raw)
	if err != nil {
		return contract.Plan{}, nil, fmt.Errorf("plan undo %s: %w", u.ID(), err)
	}
	return plan, map[string][]byte{u.RecordPath(): raw}, nil
}

// CheckRevertPreconditions reads the Mac again under the engine's locks.
func (u *Unit) CheckRevertPreconditions(ctx context.Context, p contract.Plan, r contract.Receipt, resuming bool, _ []string) error {
	if p.Unit != u.ID() || r.Unit != u.ID() || p.StagedInputs == nil {
		return fmt.Errorf("undo %s: %w", u.ID(), ErrPlanDrifted)
	}
	staged, ok := p.StagedInputs.Files[u.RecordPath()]
	if !ok {
		return fmt.Errorf("undo %s: %w: the plan has no record of the project folders", u.ID(), ErrPlanDrifted)
	}
	rec, raw, err := u.readRecord()
	if err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	if raw == nil && resuming {
		// Removing the record is the only change of the undo.
		return nil
	}
	if !bytes.Equal(raw, staged) {
		return fmt.Errorf("undo %s: %w: the record of the project folders is different", u.ID(), ErrPlanDrifted)
	}
	now, err := u.undoPlan(ctx, rec, raw)
	if err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	// A person can have removed folders since the preview. Another entry than the
	// preview named needs another preview.
	isNew := func(question string) bool { return !slices.Contains(p.CannotUndo, question) }
	if !resuming && !slices.Equal(now.Changes, p.Changes) {
		return fmt.Errorf("undo %s: %w", u.ID(), ErrPlanDrifted)
	}
	if !resuming && slices.ContainsFunc(now.CannotUndo, isNew) {
		return fmt.Errorf("undo %s: %w: the list has an entry that the preview did not name. Look again with the preview: wskit indexing revert", u.ID(), ErrPlanDrifted)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.approved = slices.Clone(p.CannotUndo)
	return nil
}

// Revert removes the record and hands the entries that are still in the list over
// to a person. It asks only what the approved preview asked. An entry that came
// after it is no reason to stop here, because the undo has begun.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return fmt.Errorf("undo %s: %w: the receipt is for %q", u.ID(), ErrInvalidConfig, r.Unit)
	}
	rec, raw, err := u.readRecord()
	if err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	if raw == nil {
		return nil
	}
	undo, err := u.undo(ctx, rec)
	if err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	u.mu.Lock()
	approved := u.approved
	u.mu.Unlock()
	now := undo.Questions()
	named := slices.DeleteFunc(slices.Clone(now), func(q string) bool { return !slices.Contains(approved, q) })
	say := func(kind contract.EventKind, text string) {
		tx.Emit(contract.Event{Unit: u.ID(), Step: contract.StepRevert, Kind: kind, Text: text})
	}
	// Before the record goes: after a cut the step must have been shown.
	if len(named) > 0 {
		say(contract.EventHandover, "Open "+SettingsPlace+". To remove a folder, select it and click -. "+strings.Join(named, " ")+" Leave every other entry.")
	}
	if len(named) < len(now) {
		say(contract.EventWarning, "The list changed after the preview, so not every entry is named here. Remove nothing that the preview did not name. Look at the list with: "+lookAgain(rec))
	}
	if err := u.replaceRecord(ctx, tx, raw, nil); err != nil {
		return fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	return nil
}
