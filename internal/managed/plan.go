package managed

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/sathyassn/agent-workstation-kit/internal/block"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
)

const (
	planApply = "apply"
	planUndo  = "undo"
)

// fileStep brings one file to a state. now is what the step was made from.
type fileStep struct {
	path      string
	now, next live
}

func (s fileStep) change() contract.Change {
	ch := contract.Change{
		Target: string(contract.ProviderFiles) + ":" + s.path, Before: s.now.digest(), After: s.next.digest(), Risk: contract.RiskLow,
	}
	switch {
	case ch.Before == ch.After:
		ch.Action = contract.ActionNone
	case !s.next.exists:
		ch.Action = contract.ActionRemove
	case !s.now.exists:
		ch.Action = contract.ActionCreate
	default:
		ch.Action = contract.ActionReplace
	}
	return ch
}

// settingStep brings one setting to a value.
type settingStep struct {
	step

	label string
}

func (s settingStep) target() string { return string(s.store.Name()) + ":" + string(s.key) }

func (s settingStep) change() contract.Change {
	ch := contract.Change{
		Target: s.target(), Action: contract.ActionSet, Risk: contract.RiskMedium,
		Before: s.from.digest(), After: s.to.digest(),
	}
	if s.from == s.to {
		ch.Action = contract.ActionNone
	}
	return ch
}

func (s settingStep) note() string {
	return "  " + s.label + ": now " + s.from.String() + ", becomes " + s.to.String()
}

// prepared is a plan with everything that carries it out.
type prepared struct {
	plan    contract.Plan
	notes   []string
	blocked []string
	ways    []guard.Way

	copies, files []fileStep
	work          []Work
	settings      []settingStep
	// raw is the record now, first the one before the first change, and last the
	// one at the end. first and last differ when the part no longer wants
	// something that it wrote earlier.
	raw, first, last live
	// dropped removes the copies of files that went back.
	dropped []fileStep
}

func (p prepared) changes() bool {
	return len(p.files)+len(p.settings)+len(p.work) > 0 || p.raw.digest() != p.last.digest()
}

// comparison is the work of one prepare.
type comparison struct {
	prepared
	// rec is the record now. next is the one at the end, and union the one before
	// the first change: it also has what goes back in this run.
	rec, next, union record
	changed          []contract.Change
}

func (u *Unit) prepare(ctx context.Context, in contract.Inputs) (prepared, error) {
	if err := ctx.Err(); err != nil {
		return prepared{}, fmt.Errorf("prepare: %w", err)
	}
	w, err := u.o.Want(ctx, in)
	if err != nil {
		return prepared{}, err
	}
	c := comparison{prepared: prepared{notes: slices.Clone(w.Notes), blocked: slices.Clone(w.Blocked)}}
	if w.Skip != "" {
		skipped := contract.OutcomeSkipped
		c.plan = u.finish(planApply, nil, []string{w.Skip}, nil, c.notes)
		c.plan.Outcome = &skipped
		return c.prepared, nil
	}
	if c.rec, c.raw, err = u.readRecord(); err != nil {
		return prepared{}, err
	}
	c.next, c.union = c.rec.clone(), c.rec.clone()
	c.next.Inputs, c.union.Inputs = in, in
	if err := u.planFiles(ctx, &c, w.Files); err != nil {
		return prepared{}, err
	}
	if err := planWork(&c, w.Work); err != nil {
		return prepared{}, err
	}
	if err := u.planSettings(ctx, &c, w.Settings); err != nil {
		return prepared{}, err
	}
	planWays(&c, w)
	// A part that wants nothing at all keeps no record.
	if len(w.Files)+len(w.Settings)+len(c.next.Files)+len(c.next.Settings)+len(c.next.Work) > 0 {
		if c.last, err = u.encode(c.next); err != nil {
			return prepared{}, err
		}
	}
	if c.last.exists || c.raw.exists {
		if c.first, err = u.encode(c.union); err != nil {
			return prepared{}, err
		}
	}
	c.changed = append(c.changed, fileStep{path: u.RecordPath(), now: c.raw, next: c.last}.change())
	c.plan = u.finish(planApply, c.changed, c.blocked, c.next.stays(), c.notes)
	return c.prepared, nil
}

// planWays runs when it is known what goes back in this run.
func planWays(c *comparison, w Want) {
	for _, way := range slices.Concat(c.rec.Ways, w.Ways) {
		if !slices.Contains(c.ways, way) {
			c.ways = append(c.ways, way)
		}
	}
	c.union.Ways = c.ways
	switch {
	case len(c.rec.Ways) == 0:
		c.union.UndoWays = w.UndoWays
	// The undo asks for those of the first apply with ways, because only that one saw
	// the state before the kit. Without UndoWays they are its Ways, and more ways come
	// in now.
	case len(c.rec.UndoWays) == 0 && len(c.ways) > len(c.rec.Ways):
		c.union.UndoWays = c.rec.Ways
	}
	// As long as an undo has something of an earlier apply to take back, its ways stay,
	// also when this apply blocks none.
	if len(c.rec.Ways) > 0 && c.next.hasSomeOf(c.rec) {
		c.next.Ways, c.next.UndoWays = c.union.Ways, c.union.UndoWays
	} else {
		c.next.Ways, c.next.UndoWays = w.Ways, w.UndoWays
	}
}

// planFiles compares the wanted files with the machine. A file of an earlier apply that the
// part no longer wants goes back, unless Options.FileStays keeps it: then the apply leaves it as
// it is, and the record keeps it, so that the undo names it too.
func (u *Unit) planFiles(ctx context.Context, c *comparison, want []File) error {
	wanted := map[string]bool{}
	for _, f := range want {
		if !slices.Contains(u.o.Paths, f.Path) || wanted[f.Path] {
			return fmt.Errorf("%w: %s wants %s, which it does not declare once in Paths", ErrPart, u.ID(), f.Path)
		}
		if !utf8.Valid(f.Data) {
			return fmt.Errorf("%w: %s is not text", ErrPart, f.Path)
		}
		wanted[f.Path] = true
		if err := u.planFile(c, f); err != nil {
			return err
		}
	}
	for _, kept := range c.rec.Files {
		if wanted[kept.Path] {
			continue
		}
		if u.o.FileStays != nil {
			why, err := u.o.FileStays(ctx, kept.Path)
			if err != nil {
				return err
			}
			if why != "" {
				c.notes = append(c.notes, "  "+why)
				continue
			}
		}
		step, done, reason, err := u.fileBack(kept)
		if err != nil {
			return err
		}
		if reason != "" {
			c.blocked = append(c.blocked, reason)
			continue
		}
		if !done {
			c.files = append(c.files, step)
			c.changed = append(c.changed, step.change())
			c.notes = append(c.notes, backNote(kept, step))
		}
		i := c.next.file(kept.Path)
		c.next.Files = slices.Delete(c.next.Files, i, i+1)
		if !kept.Existed {
			continue
		}
		there, err := u.files.look(u.copyPath(kept.Path))
		if err != nil {
			return err
		}
		if there.exists {
			c.dropped = append(c.dropped, fileStep{path: u.copyPath(kept.Path), now: there})
		}
	}
	return nil
}

func (u *Unit) planFile(c *comparison, f File) error {
	now, err := u.files.look(f.Path)
	if err != nil {
		return err
	}
	if now.problem != "" {
		c.blocked = append(c.blocked, f.Path+" "+now.problem+", so wskit leaves it alone")
		return nil
	}
	i := c.rec.file(f.Path)
	next, reason, err := fileWanted(f, now, c.rec, i)
	if err != nil {
		return err
	}
	if reason != "" {
		c.blocked = append(c.blocked, reason)
		return nil
	}
	step := fileStep{path: f.Path, now: now, next: next}
	c.changed = append(c.changed, step.change())
	if now.digest() == next.digest() {
		return nil
	}
	if now.loses != "" {
		c.blocked = append(c.blocked, losesReason(f.Path, now))
		return nil
	}
	c.files = append(c.files, step)
	kept := keptFile{Path: f.Path, Set: next.digest(), Block: f.Block}
	if i >= 0 {
		old := c.rec.Files[i]
		kept.Existed, kept.Before, kept.Mode, kept.Owner = old.Existed, old.Before, old.Mode, old.Owner
		kept.Changed = old.Changed || now.digest() != old.Set
		c.next.Files[c.next.file(f.Path)] = kept
		c.union.Files[c.union.file(f.Path)] = kept
		c.notes = append(c.notes, "  "+f.Path+" is written again")
		return nil
	}
	note := "  " + f.Path + " is a new file"
	if now.exists {
		kept.Existed, kept.Before, kept.Mode, kept.Owner = true, now.digest(), now.mode, now.owner
		if err := u.keepCopy(c, f.Path, now); err != nil {
			return err
		}
		note = "  " + f.Path + " is changed; the file from before is kept as " + u.copyPath(f.Path)
	}
	c.notes = append(c.notes, note)
	c.next.Files, c.union.Files = append(c.next.Files, kept), append(c.union.Files, kept)
	return nil
}

func losesReason(path string, now live) string {
	return path + " has " + now.loses + ", which a new file in its place would lose. Take that away first, or keep the file as it is"
}

// keepCopy keeps the file from before the kit. An interrupted apply can have left
// the same copy.
func (u *Unit) keepCopy(c *comparison, path string, now live) error {
	there, err := u.files.look(u.copyPath(path))
	if err != nil {
		return err
	}
	if there.problem != "" || (there.exists && !bytes.Equal(there.data, now.data)) {
		return fmt.Errorf("%w: %s is in the way of a copy", ErrRecord, u.copyPath(path))
	}
	if !there.exists {
		c.copies = append(c.copies, fileStep{path: u.copyPath(path), next: private(now.data)})
	}
	return nil
}

// fileWanted returns the file as f wants it, or the reason why the kit leaves it
// alone. i is the entry of the file in rec, or -1.
func fileWanted(f File, now live, rec record, i int) (next live, reason string, err error) {
	next = live{exists: true, data: f.Data, mode: defaultFileMode, owner: processOwner()}
	if f.Shared && now.exists {
		next.mode, next.owner = now.mode, now.owner
	}
	if f.Mode != 0 {
		next.mode = f.Mode
	}
	if f.Owner != nil {
		next.owner = *f.Owner
	}
	if f.Block == nil {
		switch {
		case !now.exists:
		case bytes.Equal(now.data, f.Data):
			if i < 0 && next.rights() != now.rights() {
				reason = f.Path + " has the wanted content with " + now.rights() + ", and wskit did not write it, so wskit does not change that. The part needs " +
					next.rights() + ". Set this first"
			}
		case i < 0 && !f.Shared:
			reason = f.Path + " exists and wskit did not write it, so wskit does not replace it. Move it away first, and keep what you need from it"
		case i >= 0 && now.digest() != rec.Files[i].Set && now.digest() != rec.Files[i].Before:
			reason = f.Path + " was changed after wskit wrote it, so wskit does not replace it. Keep what you need from it in another place, and put back what wskit wrote"
		}
		return next, reason, nil
	}
	if now.exists {
		next.mode, next.owner = now.mode, now.owner
	}
	found, err := block.Find(string(now.data), f.Block.ID)
	if err != nil {
		return next, f.Path + ": " + err.Error(), nil //nolint:nilerr // a person settles it in the file
	}
	known := found == "" || sameBlock(found, *f.Block)
	if !known && i >= 0 && rec.Files[i].Block != nil {
		known = sameBlock(found, *rec.Files[i].Block)
	}
	if !known {
		return next, f.Path + " has a block " + string(f.Block.ID) + " that is not as wskit wrote it, so wskit leaves it alone. Take it out first", nil
	}
	text, err := block.Ensure(string(now.data), *f.Block)
	if err != nil {
		return next, "", fmt.Errorf("block for %s: %w", f.Path, err)
	}
	next.data = []byte(text)
	return next, "", nil
}

func sameBlock(found string, b contract.ManagedBlock) bool {
	return strings.TrimSuffix(found, "\n") == strings.TrimSuffix(block.Text(b), "\n")
}

// planWork puts the commands of the work into the plan. Their digest is in it, so
// an approval does not fit when they differ at the apply.
func planWork(c *comparison, want []Work) error {
	c.next.Work = []keptWork{}
	for _, work := range want {
		if err := work.check(); err != nil {
			return err
		}
		ch := contract.Change{Target: work.Target, Action: contract.ActionNone, Risk: contract.RiskMedium}
		kept := keptWork{Target: work.Target, ByKit: work.Needed, Stays: work.Stays}
		if work.Needed {
			data, err := json.Marshal(work.commands())
			if err != nil {
				return fmt.Errorf("commands of %s: %w", work.Target, err)
			}
			ch.Action, ch.After = contract.ActionSet, digest(data)
			c.work = append(c.work, work)
			for _, command := range work.Commands {
				c.notes = append(c.notes, "  "+work.Target+" runs: "+strings.Join(command.Argv, " "))
			}
		}
		c.changed = append(c.changed, ch)
		if slices.ContainsFunc(c.rec.Work, func(k keptWork) bool { return k.Target == work.Target && k.ByKit }) {
			kept.ByKit = true
		}
		c.next.Work = append(c.next.Work, kept)
	}
	// What an earlier apply installed is still there.
	for _, kept := range c.rec.Work {
		if kept.ByKit && !slices.ContainsFunc(c.next.Work, func(k keptWork) bool { return k.Target == kept.Target }) {
			c.next.Work = append(c.next.Work, kept)
		}
	}
	c.union.Work = c.next.Work
	return nil
}

// planSettings compares the wanted settings with the machine. A setting that
// somebody changed is set again, because the preview shows its present value.
func (u *Unit) planSettings(ctx context.Context, c *comparison, want []Setting) error {
	wanted := map[string]bool{}
	for _, s := range want {
		if s.Provider == nil || !u.owns(s.Key) {
			return fmt.Errorf("%w: %s wants the setting %s, which it does not declare in Keys", ErrPart, u.ID(), s.Key)
		}
		st, err := u.provider(s.Provider.Name())
		if err != nil {
			return err
		}
		step := settingStep{step: step{store: st, key: s.Key, to: s.value()}, label: s.Label}
		if step.label == "" {
			step.label = string(s.Key)
		}
		target := step.target()
		if wanted[target] {
			return fmt.Errorf("%w: %s wants the setting %s twice", ErrPart, u.ID(), s.Key)
		}
		wanted[target] = true
		if step.from, err = st.now(ctx, s.Key); err != nil {
			return err
		}
		if (!step.from.set || !step.to.set) && !st.canUnset() {
			return fmt.Errorf("%w: %s can be without a value, and %s cannot take one away", ErrPart, s.Key, st.Name())
		}
		c.changed = append(c.changed, step.change())
		if step.from == step.to {
			continue
		}
		c.settings = append(c.settings, step)
		c.notes = append(c.notes, step.note())
		kept := keptSetting{Provider: s.Provider.Name(), Key: s.Key, Label: step.label, Earlier: step.from, Set: step.to}
		if i := c.rec.setting(target); i >= 0 {
			kept.Earlier = c.rec.Settings[i].Earlier
			c.next.Settings[c.next.setting(target)] = kept
			c.union.Settings[c.union.setting(target)] = kept
			continue
		}
		c.next.Settings, c.union.Settings = append(c.next.Settings, kept), append(c.union.Settings, kept)
	}
	// What the part no longer wants goes back, from the last to the first.
	var back []settingStep
	for _, kept := range slices.Backward(c.rec.Settings) {
		if wanted[kept.target()] {
			continue
		}
		step, done, reason, err := u.settingBack(ctx, kept)
		if err != nil {
			return err
		}
		if reason != "" {
			c.blocked = append(c.blocked, reason)
			continue
		}
		if !done {
			back = append(back, step)
		}
		i := c.next.setting(kept.target())
		c.next.Settings = slices.Delete(c.next.Settings, i, i+1)
	}
	left, err := canGo(ctx, back)
	if err != nil {
		return err
	}
	c.blocked = append(c.blocked, left.first...)
	for _, text := range left.stays {
		c.notes = append(c.notes, "  "+text)
	}
	for _, step := range left.steps {
		c.settings = append(c.settings, step)
		c.changed = append(c.changed, step.change())
		c.notes = append(c.notes, step.note())
	}
	return nil
}

// finish gives a plan its ID. The engine makes the digest for an approval. The
// notes belong to the ID, so an approval is for exactly the text that the person
// read.
func (u *Unit) finish(kind string, changes []contract.Change, blocked, stays, notes []string) contract.Plan {
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	for _, ch := range changes {
		_, _ = h.Write([]byte("\x00" + ch.Target + "\x00" + string(ch.Action) + "\x00" + string(ch.Before) + "\x00" + string(ch.After)))
	}
	for _, text := range blocked {
		_, _ = h.Write([]byte("\x01" + text))
	}
	for _, text := range notes {
		_, _ = h.Write([]byte("\x02" + text))
	}
	id := u.ID().String() + "-" + kind + "-" + hex.EncodeToString(h.Sum(nil))[:16]
	return contract.Plan{
		ID: contract.PlanID(id), Unit: u.ID(), Digest: digest([]byte(id)), Changes: orEmpty(changes),
		NonDefaults: []contract.ConfigKey{}, BlockedBy: orEmpty(blocked), CannotUndo: orEmpty(stays),
	}
}
