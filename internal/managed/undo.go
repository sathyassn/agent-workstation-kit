package managed

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/block"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// state is how one entry of the record stands now.
type state struct {
	target string
	// differs says how it differs from what the kit left. Empty is not at all.
	differs string
}

// compare looks at everything that the kit wrote.
func (u *Unit) compare(ctx context.Context, rec record) ([]state, error) {
	states := make([]state, 0, len(rec.Files)+len(rec.Settings))
	for _, kept := range rec.Files {
		now, err := u.files.look(kept.Path)
		if err != nil {
			return nil, err
		}
		states = append(states, state{target: kept.Path, differs: fileDiffers(kept, now)})
		if !kept.Existed {
			continue
		}
		_, ok, err := u.earlier(kept)
		if err != nil {
			return nil, err
		}
		if !ok {
			states = append(states, state{target: u.copyPath(kept.Path), differs: "the copy for the undo is missing or was changed"})
		}
	}
	for _, kept := range rec.Settings {
		p, err := u.provider(kept.Provider)
		if err != nil {
			return nil, err
		}
		now, err := p.now(ctx, kept.Key)
		if err != nil {
			return nil, err
		}
		s := state{target: kept.target()}
		if now != kept.Set {
			s.differs = "is " + now.String() + ", the kit set " + kept.Set.String()
		}
		states = append(states, s)
	}
	return states, nil
}

func fileDiffers(kept keptFile, now live) string {
	switch {
	case now.problem != "":
		return now.problem
	case !now.exists:
		return "is missing"
	case now.digest() == kept.Set:
		return ""
	case kept.Block == nil:
		return "was changed"
	}
	found, err := block.Find(string(now.data), kept.Block.ID)
	switch {
	case err != nil:
		return err.Error()
	case found == "":
		return "the block of wskit is missing"
	case !sameBlock(found, *kept.Block):
		return "the block of wskit was changed"
	}
	return ""
}

// earlier is the file from before the kit, out of its copy.
func (u *Unit) earlier(kept keptFile) (file live, ok bool, err error) {
	there, err := u.files.look(u.copyPath(kept.Path))
	if err != nil {
		return live{}, false, err
	}
	file = live{exists: there.exists, data: there.data, mode: kept.Mode, owner: kept.Owner}
	return file, there.problem == "" && file.digest() == kept.Before, nil
}

// fileBack returns the step that brings a file back to how it was before the
// kit. done means that it is already. reason names what a person must settle.
func (u *Unit) fileBack(kept keptFile) (step fileStep, done bool, reason string, err error) {
	now, err := u.files.look(kept.Path)
	if err != nil {
		return step, false, "", err
	}
	step = fileStep{path: kept.Path, now: now}
	switch {
	case now.problem != "":
		return step, false, kept.Path + " " + now.problem, nil
	case now.digest() == kept.Before: // both are empty for a file that did not exist
		return step, true, "", nil
	case now.loses != "":
		return step, false, losesReason(kept.Path, now), nil
	// A file with a block that somebody changed between two applies is no longer the
	// copy plus the block: only the block goes out, below.
	case !now.exists || (now.digest() == kept.Set && (!kept.Changed || kept.Block == nil)):
		if !kept.Existed {
			return step, false, "", nil // removes it
		}
		before, ok, err := u.earlier(kept)
		if err != nil {
			return step, false, "", err
		}
		if !ok {
			return step, false, "", fmt.Errorf("%w: the copy %s is missing or was changed", ErrRecord, u.copyPath(kept.Path))
		}
		step.next = before
		return step, false, "", nil
	case kept.Block == nil:
		return step, false, kept.Path + " was changed after wskit wrote it", nil
	}
	// Somebody edited the file around the block, so only the block goes out.
	found, err := block.Find(string(now.data), kept.Block.ID)
	switch {
	case err != nil:
		return step, false, kept.Path + ": " + err.Error(), nil //nolint:nilerr // a person settles it in the file
	case found == "":
		return step, true, "", nil
	case !sameBlock(found, *kept.Block):
		return step, false, "the block of wskit in " + kept.Path + " was changed", nil
	}
	text, err := block.Remove(string(now.data), kept.Block.ID)
	if err != nil {
		return step, false, "", fmt.Errorf("take the block out of %s: %w", kept.Path, err)
	}
	if kept.Existed || strings.TrimSpace(text) != "" {
		step.next = live{exists: true, data: []byte(text), mode: now.mode, owner: now.owner}
	}
	return step, false, "", nil
}

func (u *Unit) settingBack(ctx context.Context, kept keptSetting) (back settingStep, done bool, reason string, err error) {
	p, err := u.provider(kept.Provider)
	if err != nil {
		return back, false, "", err
	}
	now, err := p.now(ctx, kept.Key)
	if err != nil {
		return back, false, "", err
	}
	back = settingStep{step: step{store: p, key: kept.Key, from: now, to: kept.Earlier}, label: kept.Label}
	switch now {
	case kept.Earlier:
		return back, true, "", nil
	case kept.Set:
		return back, false, "", nil
	}
	return back, false, fmt.Sprintf("%s is %s, the kit set %s and it was %s before", kept.Label, now, kept.Set, kept.Earlier), nil
}

// going is what canGo finds: the steps that can be made, why others are not, and
// what a person must do first. kept are the steps that are not made.
type going struct {
	steps, kept  []settingStep
	stays, first []string
}

// canGo asks the providers about every value that steps take away. Such as an
// account with the files of somebody, a value can stay. That can hold others, so
// it asks until nothing changes. A platform.Releaser is also asked about a value that
// a step sets back, such as the rights of a home folder.
func canGo(ctx context.Context, steps []settingStep) (going, error) {
	out := going{steps: slices.Clone(steps)}
	for again := true; again; {
		again, out.first = false, nil
		var keys []contract.StateKey
		for _, s := range out.steps {
			if !s.to.set {
				keys = append(keys, s.key)
			}
		}
		for i := 0; i < len(out.steps); i++ {
			s := out.steps[i]
			r, ok := s.store.inner.(platform.Remover)
			_, releaser := s.store.inner.(platform.Releaser)
			if !ok || (s.to.set && !releaser) {
				continue
			}
			stays, first, err := r.CanGo(ctx, s.key, keys)
			if err != nil {
				return going{}, fmt.Errorf("ask about %s: %w", s.key, err)
			}
			if first != "" {
				out.first = append(out.first, first)
			}
			if stays != "" {
				out.stays, out.kept = append(out.stays, stays), append(out.kept, s)
				out.steps = slices.Delete(out.steps, i, i+1)
				again = true
				break
			}
		}
	}
	return out, nil
}

// backNote says what an undo does with a file. "Gets back" is only said of a
// file that existed before.
func backNote(kept keptFile, s fileStep) string {
	switch {
	case !s.next.exists:
		return "  " + kept.Path + " is removed; it did not exist before"
	case s.next.digest() != kept.Before:
		return "  " + kept.Path + ": only the block of wskit is taken out, because the file was edited since"
	default:
		return "  " + kept.Path + " gets back the content from before"
	}
}

// undo is what an undo would do now.
type undo struct {
	settings []settingStep
	files    []fileStep
	copies   []fileStep
	notes    []string
	// first is what a person must do before it.
	first []string
	// kept are the settings that stay, and stays says why.
	kept  []settingStep
	stays []string
	// fileStays says why files of the part stay, as Options.FileStays answers.
	fileStays []string
}

// ready reports an error when a person must do something first.
func (o undo) ready() error {
	if len(o.first) > 0 {
		return fmt.Errorf("%w: %s", ErrPersonFirst, strings.Join(o.first, " "))
	}
	return nil
}

// undoNow goes through the record from the last change to the first. It refuses
// as a whole when somebody changed something that it would have to replace.
func (u *Unit) undoNow(ctx context.Context, rec record) (undo, error) {
	var out undo
	var reasons []string
	for _, kept := range slices.Backward(rec.Settings) {
		step, done, reason, err := u.settingBack(ctx, kept)
		if err != nil {
			return undo{}, err
		}
		_, keepsAll := step.store.inner.(platform.Releaser)
		switch {
		// canGo asks the provider first whether it stays. A change by others then stops nothing.
		case reason != "" && !keepsAll:
			reasons = append(reasons, reason)
		case !done:
			out.settings = append(out.settings, step)
		}
	}
	left, err := canGo(ctx, out.settings)
	if err != nil {
		return undo{}, err
	}
	out.settings, out.first, out.kept, out.stays = left.steps, left.first, left.kept, left.stays
	for _, step := range left.steps {
		out.notes = append(out.notes, step.note())
	}
	for _, text := range left.stays {
		out.notes = append(out.notes, "  "+text)
	}
	for _, kept := range slices.Backward(rec.Files) {
		if u.o.FileStays != nil {
			why, err := u.o.FileStays(ctx, kept.Path)
			if err != nil {
				return undo{}, err
			}
			if why != "" {
				// The file and its copy from before stay as they are.
				out.fileStays, out.notes = append(out.fileStays, why), append(out.notes, "  "+why)
				continue
			}
		}
		step, done, reason, err := u.fileBack(kept)
		switch {
		case err != nil:
			return undo{}, err
		case reason != "":
			reasons = append(reasons, reason)
		case !done:
			out.files = append(out.files, step)
			out.notes = append(out.notes, backNote(kept, step))
		}
		if !kept.Existed {
			continue
		}
		there, err := u.files.look(u.copyPath(kept.Path))
		if err != nil {
			return undo{}, err
		}
		if there.exists {
			out.copies = append(out.copies, fileStep{path: u.copyPath(kept.Path), now: there})
		}
	}
	if len(reasons) > 0 {
		return undo{}, fmt.Errorf("%w: %s", ErrChangedByOthers, strings.Join(reasons, "; "))
	}
	return out, nil
}

func (u *Unit) undoPlan(rec record, o undo, raw live) contract.Plan {
	var changes []contract.Change
	for _, s := range o.settings {
		changes = append(changes, s.change())
	}
	for _, s := range slices.Concat(o.files, o.copies) {
		changes = append(changes, s.change())
	}
	changes = append(changes, u.recordRemoved(raw))
	return u.finish(planUndo, changes, nil, nil, undoLines(rec, o))
}

func (u *Unit) recordRemoved(raw live) contract.Change {
	return fileStep{path: u.RecordPath(), now: raw}.change()
}

// UndoNotes returns lines for a person about a new plan of the undo. After
// PlanRevert, use UndoPlanNotes.
func (u *Unit) UndoNotes(ctx context.Context) ([]string, error) {
	fail := func(err error) error { return fmt.Errorf("preview the undo of %s: %w", u.ID(), err) }
	rec, raw, err := u.readRecord()
	if err != nil {
		return nil, fail(err)
	}
	if !raw.exists {
		return nil, fail(ErrNothingToUndo)
	}
	o, err := u.undoNow(ctx, rec)
	if err != nil {
		return nil, fail(err)
	}
	return undoLines(rec, o), nil
}

func undoLines(rec record, o undo) []string {
	notes := append([]string{"The undo goes back to the state before the first apply:"}, o.notes...)
	for _, text := range rec.stays() {
		notes = append(notes, "  "+text)
	}
	return notes
}

// PlanRevert returns the undo as a plan. Each change names what is there now and
// what comes, so an approval does not fit when one of them changes. It also plans an
// undo that waits for a step of a person (UndoStep), so a preview can show it. Such an
// undo changes nothing before the step is done.
func (u *Unit) PlanRevert(ctx context.Context, r contract.Receipt) (contract.Plan, map[string][]byte, error) {
	fail := func(err error) (contract.Plan, map[string][]byte, error) {
		return contract.Plan{}, nil, fmt.Errorf("plan the undo of %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return fail(fmt.Errorf("%w: the receipt is for %q", ErrPart, r.Unit))
	}
	rec, raw, err := u.readRecord()
	if err != nil {
		return fail(err)
	}
	if !raw.exists {
		return fail(ErrNothingToUndo)
	}
	o, err := u.undoNow(ctx, rec)
	if err != nil {
		return fail(err)
	}
	p := u.undoPlan(rec, o, raw)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.notes[p.ID] = undoLines(rec, o)
	return p, nil, nil
}

// UndoStep is what a person must do before the undo, in whole sentences, or "".
func (u *Unit) UndoStep(ctx context.Context) (string, error) {
	rec, _, err := u.readRecord()
	if err != nil {
		return "", fmt.Errorf("the step before the undo of %s: %w", u.ID(), err)
	}
	o, err := u.undoNow(ctx, rec)
	if err != nil {
		return "", fmt.Errorf("the step before the undo of %s: %w", u.ID(), err)
	}
	return strings.Join(o.first, " "), nil
}

// UndoLeft are whole sentences for a person about what the undo could not take away.
func (u *Unit) UndoLeft() []string {
	u.mu.Lock()
	out := slices.Clone(u.left)
	u.mu.Unlock()
	for _, p := range u.o.Providers {
		if l, ok := p.(platform.Leftover); ok {
			out = append(out, l.Left()...)
		}
	}
	return out
}

// release tells each provider that is a platform.Releaser which of its keys the undo o
// leaves as they are. UndoLeft names them afterwards. A list that cannot be written does not
// keep the undo open: a line of its own says so.
func (u *Unit) release(ctx context.Context, o undo) {
	var left []string
	for _, s := range u.settings {
		if _, ok := s.inner.(platform.Releaser); !ok {
			continue
		}
		for i, k := range o.kept {
			if k.store == s {
				left = append(left, o.stays[i])
			}
		}
	}
	left = append(left, o.fileStays...)
	// Each Releaser keeps the whole list, so that an undo that goes on after the record went
	// names it too.
	var warnings []string
	for _, s := range u.settings {
		r, ok := s.inner.(platform.Releaser)
		if !ok {
			continue
		}
		var keys []contract.StateKey
		for _, k := range o.kept {
			if k.store == s {
				keys = append(keys, k.key)
			}
		}
		if err := r.Released(ctx, platform.LeftByUndo, keys, left); err != nil {
			warnings = append(warnings, "The list for the status is not written: "+err.Error()+".")
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.left = append(left, warnings...)
}

// Remaining are whole sentences about what earlier undos left and is still there. The
// status names them also when the part is not applied.
func (u *Unit) Remaining(ctx context.Context) ([]string, error) {
	var out []string
	for _, p := range u.o.Providers {
		r, ok := p.(platform.Releaser)
		if !ok {
			continue
		}
		more, err := r.Remaining(ctx)
		if err != nil {
			return nil, fmt.Errorf("what earlier undos of %s left: %w", u.ID(), err)
		}
		out = append(out, more...)
	}
	return out, nil
}

// CheckRevertPreconditions compares the machine with the approved undo. An undo
// that goes on after an interruption accepts what its first attempt did.
func (u *Unit) CheckRevertPreconditions(ctx context.Context, p contract.Plan, r contract.Receipt, resuming bool, _ []string) error {
	fail := func(err error) error { return fmt.Errorf("undo %s: %w", u.ID(), err) }
	if p.Unit != u.ID() || r.Unit != u.ID() {
		return fail(ErrPlanChanged)
	}
	rec, raw, err := u.readRecord()
	if err != nil {
		return fail(err)
	}
	if !raw.exists && resuming {
		// The record goes last. That it is gone does not prove that the undo removed
		// it, so what the plan had to change is looked at.
		if err := u.isBack(ctx, p); err != nil {
			return fail(err)
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		u.finished = r.RunID
		return nil
	}
	if !raw.exists || !slices.Contains(p.Changes, u.recordRemoved(raw)) {
		return fail(fmt.Errorf("%w: the record of the earlier state is different", ErrPlanChanged))
	}
	o, err := u.undoNow(ctx, rec)
	if err != nil {
		return fail(err)
	}
	if err := o.ready(); err != nil {
		return fail(err)
	}
	if now := u.undoPlan(rec, o, raw); !resuming && (now.ID != p.ID || !slices.Equal(now.Changes, p.Changes)) {
		return fail(ErrPlanChanged)
	}
	// Here, because the engine takes its first snapshot after this.
	back, closing := u.undoSteps(o, raw)
	u.begin(slices.Concat(back, closing))
	return nil
}

// isBack reports an error when something that the undo p changes is still as it
// was before the undo. Another value is a later change of a person.
func (u *Unit) isBack(ctx context.Context, p contract.Plan) error {
	for _, ch := range p.Changes {
		name, key, _ := strings.Cut(ch.Target, ":")
		s := u.filed
		if name != string(contract.ProviderFiles) {
			var err error
			if s, err = u.provider(contract.StateProviderName(name)); err != nil {
				return err
			}
		}
		now, err := s.now(ctx, contract.StateKey(key))
		if err != nil {
			return err
		}
		if ch.Before != ch.After && now.digest() == ch.Before {
			return fmt.Errorf("%w: it is missing, and %s is not back yet", ErrRecord, key)
		}
	}
	return nil
}

// Revert puts back the state before the first apply. It looks at everything
// before the first change, and the record goes last, so it can go on after an
// interruption at any point.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	fail := func(err error) error { return fmt.Errorf("undo %s: %w", u.ID(), err) }
	if r.Unit != u.ID() {
		return fail(fmt.Errorf("%w: the receipt is for %q", ErrPart, r.Unit))
	}
	rec, raw, err := u.readRecord()
	if err != nil {
		return fail(err)
	}
	if !raw.exists {
		u.mu.Lock()
		finished := u.finished == r.RunID && r.RunID != ""
		u.mu.Unlock()
		if !finished {
			return fail(fmt.Errorf("%w: it is missing", ErrRecord))
		}
		// The first attempt ended after the record went. Its list of what stays is with the
		// providers, so the undo that goes on names it too.
		// A list that cannot be read does not keep the undo open: a line of its own says so.
		var left []string
		for _, p := range u.o.Providers {
			if r, ok := p.(platform.Releaser); ok {
				said, err := r.LastUndo(ctx)
				if err != nil {
					said = []string{"wskit could not read the list of what stays: " + err.Error() + "."}
				}
				left = append(left, said...)
			}
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		u.left = left
		return nil
	}
	if err := guard.Require(ctx, u.o.Guard, rec.undoWays(), tx); err != nil {
		return fail(err)
	}
	o, err := u.undoNow(ctx, rec)
	if err != nil {
		return fail(err)
	}
	if err := o.ready(); err != nil {
		return fail(err)
	}
	back, closing := u.undoSteps(o, raw)
	u.begin(slices.Concat(back, closing))
	// The record is the same until the end, so an undo that goes on after a cut has
	// the names of the new files that the first attempt left.
	u.files.token = string(raw.digest()[:tokenLength])
	if err := u.files.clean(keysOf(rec)); err != nil {
		return fail(err)
	}
	if err := writeAll(ctx, tx, back); err != nil {
		return fail(err)
	}
	// Always, because an earlier attempt can have ended before the reload.
	if len(rec.Files)+len(rec.Settings) > 0 {
		if err := runAll(ctx, tx, asCommands(u.settling())); err != nil {
			return fail(err)
		}
	}
	// Before the record goes, so that an undo that goes on after a cut does it again.
	u.release(ctx, o)
	if err := writeAll(ctx, tx, closing); err != nil {
		return fail(err)
	}
	return nil
}

func keysOf(rec record) []contract.StateKey {
	keys := make([]contract.StateKey, 0, len(rec.Files))
	for _, f := range rec.Files {
		keys = append(keys, contract.StateKey(f.Path))
	}
	return keys
}

// undoSteps are all writes of an undo, in their order: the settings and the files,
// and at the end the copies and the record.
func (u *Unit) undoSteps(o undo, raw live) (back, closing []step) {
	for _, s := range o.settings {
		back = append(back, s.step)
	}
	for _, s := range o.files {
		back = append(back, u.fileStep(s))
	}
	for _, s := range append(slices.Clone(o.copies), fileStep{path: u.RecordPath(), now: raw}) {
		closing = append(closing, u.fileStep(s))
	}
	return back, closing
}
