package engine

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// InterruptedRun describes a run that was cut off, for a person who puts its
// files and settings back by hand. The list comes from the backup of the run and
// the live state alone, because the record of changes can lack the last change
// before the interruption.
type InterruptedRun struct {
	RunID contract.RunID
	Unit  contract.UnitID
	// Record is the file that keeps new changes out while its status is Status.
	Record string
	Status Status
	// Backups is the folder with the saved copies.
	Backups string
	// Finished: the run had done its work, and only its end is not recorded.
	Finished bool
	// Targets are the files and settings that are not as they were before the
	// run, and the unfinished copies that the run left.
	Targets []RecoveryTarget
}

// What an interrupted run left at a target. reasonDifferent is another content,
// mode or value. reasonUnreadable is a setting that nobody can read at the moment.
const (
	reasonDifferent  = "it is different"
	reasonNotBefore  = "it was not there before the run"
	reasonGone       = "it is gone"
	reasonUnreadable = "it cannot be read now"
)

// savedSettings is a provider that can read its own snapshot. An empty value is a
// setting that was not there.
type savedSettings interface {
	settingCommander
	SavedValues(snapshot []byte) (map[contract.StateKey]string, error)
}

// settingLeftovers is an optional provider interface that reports temporary
// files left next to its settings files (for example after a cut before a swap).
type settingLeftovers interface {
	Leftovers(ctx context.Context, keys []contract.StateKey) (map[string]string, error)
}

// ReadSavedCopy returns what path held before the verified run of unit, for a preview.
// It is nil when there was no file. A change reads the same through its Tx.
func ReadSavedCopy(journalDir string, unit contract.UnitID, run contract.RunID, path string) ([]byte, error) {
	return (&Engine{opts: Options{JournalDir: journalDir}}).readVerifiedBackup(unit, run, path)
}

// ReadInterruptedRun looks for an interrupted run in a journal folder. It only
// reads. found is false when no run is open. A run that is still at work, and a
// journal that cannot be relied on, are errors.
func ReadInterruptedRun(ctx context.Context, journalDir string, a JournalAccess) (run InterruptedRun, found bool, err error) {
	e, err := journalReader(journalDir, a)
	if err != nil {
		return run, false, err
	}
	rec, err := e.readRecord()
	if err != nil {
		return run, false, unusable(err)
	}
	if !rec.unfinished() {
		return run, false, nil
	}
	if err := e.checkInterrupted(ctx, rec); err != nil {
		return run, false, err
	}
	m, _, err := e.readRun(rec.RunID, rec.Unit)
	if err != nil {
		return run, false, unusable(err)
	}
	receipt, err := e.readRunReceipt(rec.RunID, rec.Unit)
	if err != nil {
		return run, false, unusable(err)
	}
	run = InterruptedRun{
		RunID: rec.RunID, Unit: rec.Unit, Record: e.recordPath(), Status: rec.Status, Backups: e.backupDir(rec.RunID),
		Finished: receipt != nil && receipt.Outcome != contract.OutcomeFailed && !rec.TakeBack,
	}
	if run.Finished {
		return run, true, nil
	}
	if run.Targets, err = e.notAsBefore(ctx, rec, m); err != nil {
		return run, false, err
	}
	return run, true, nil
}

// notAsBefore compares every target of the run with its backup.
func (e *Engine) notAsBefore(ctx context.Context, rec *Record, m *Manifest) ([]RecoveryTarget, error) {
	// The record of changes serves for two things only. A backup list that lacks
	// a file of the run is damaged. And it names the copies of what a command
	// left.
	a, err := e.loadAfter(rec.RunID)
	if err != nil || a == nil {
		a = &runAfter{RunID: rec.RunID}
	} else {
		for _, f := range a.Files {
			if _, ok := m.entry(f.Path); !ok {
				return nil, unusablef("run %s has no backup of %s", rec.RunID, f.Path)
			}
		}
	}
	r := &recovery{rec: rec}
	// At every step by hand the account has at most the rights of the stricter of
	// the two states, before and after the run (stepOrder). When the saved answer
	// has no way back, the files that need it stay too: they would stand beside the
	// wrong answer.
	entries := e.stepOrder(m)
	answerStays := ""
	for _, en := range entries {
		beforeLeftovers := len(r.plan.Targets)
		if err := e.planLeftovers(r, en.Path); err != nil {
			return nil, err
		}
		if rec.Unit == contract.UnitMCP {
			for i := beforeLeftovers; i < len(r.plan.Targets); i++ {
				if r.plan.Targets[i].NoFolder == "" {
					r.plan.Targets[i].Command = ""
					r.plan.Targets[i].ByHand = "remove the unfinished copy " + r.plan.Targets[i].Target + "."
				}
			}
		}
		live, err := e.look(en.Path)
		if err != nil {
			return nil, fmt.Errorf("inspect %s: %w", en.Path, err)
		}
		// The words for every file, the MCP receipt included, come from byHandBack.
		t := e.fileTarget(rec.RunID, live, en)
		switch {
		case t.Effect == EffectKeep:
			continue
		case t.NoFolder != "":
			t.Reason = "its folder is not the one from before"
		case en.Kind == KindAbsent:
			t.Reason = reasonNotBefore
		case live.Kind == KindAbsent:
			t.Reason = reasonGone
		default:
			t.Reason = reasonDifferent
		}
		why := e.heldBackLive(m, en)
		if why == "" && answerStays != "" && e.needsSavedAnswer(m, en) {
			why = answerStays
		}
		if why != "" {
			t = hold(t, why)
		}
		// Anything at the answer that is not an ordinary file, such as a link or a
		// folder, takes no copy: the answer has no way back.
		if e.isAnswer(en.Path) && (why != "" || t.NoFolder != "" || (live.Kind != KindFile && live.Kind != KindAbsent)) {
			answerStays = e.answerStays(m, en)
		}
		t.Kept = e.kept(a, en.Path)
		r.plan.Targets = append(r.plan.Targets, t)
	}
	if a.Guarded && e.opts.Scope == contract.ScopeRoot {
		settings, err := e.notedNotAsBefore(ctx, a, m)
		return append(r.plan.Targets, settings...), err
	}
	for _, st := range m.States {
		settings, err := e.settingsNotAsBefore(ctx, rec.RunID, st)
		if err != nil {
			return nil, err
		}
		r.plan.Targets = append(r.plan.Targets, settings...)
	}
	return r.plan.Targets, nil
}

// notedNotAsBefore compares the settings that a run of an administrator part with
// a safety timer noted. It looks only at those: the snapshot of a provider can
// hold more, and not every provider can read its own.
func (e *Engine) notedNotAsBefore(ctx context.Context, a *runAfter, m *Manifest) ([]RecoveryTarget, error) {
	var out []RecoveryTarget
	for _, s := range a.Settings {
		p, ok := e.lookupProvider(s.Provider)
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnregisteredProvider, s.Provider)
		}
		t := RecoveryTarget{Target: s.label(), Reason: reasonDifferent}
		if i := slices.IndexFunc(m.States, func(st ManifestState) bool { return st.Provider == s.Provider }); i >= 0 {
			t.Saved = filepath.Join(e.backupDir(m.RunID), m.States[i].Data)
		}
		t.Command, t.ByHand = settingBack(p, s.Key, s.Values[0])
		if live, err := e.readSetting(ctx, p, s.Key); err != nil {
			t.Reason = reasonUnreadable
		} else if live == s.Values[0] {
			continue
		}
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b RecoveryTarget) int { return cmp.Compare(a.Target, b.Target) })
	return out, nil
}

// settingFile is a provider whose setting lives in a file or folder, such as the MCP
// settings. FileOf names it, or is empty.
type settingFile interface {
	FileOf(key contract.StateKey) string
}

// linkedSetting gives the words of linkWords when the file or folder of key is a link
// now, so that no step copies or edits through it. It is empty otherwise.
func (e *Engine) linkedSetting(p contract.StateProvider, key contract.StateKey) string {
	f, ok := p.(settingFile)
	if !ok {
		return ""
	}
	path := f.FileOf(key)
	if path == "" {
		return ""
	}
	if target, err := os.Readlink(e.real(path)); err == nil {
		return linkWords(path, target)
	}
	return ""
}

func (e *Engine) settingsNotAsBefore(ctx context.Context, run contract.RunID, st ManifestState) ([]RecoveryTarget, error) {
	saved := filepath.Join(e.backupDir(run), st.Data)
	registered, _ := e.lookupProvider(st.Provider)
	p, ok := registered.(savedSettings)
	if !ok {
		return nil, unusablef("run %s saved settings of %q in %s, and this version cannot read them", run, st.Provider, saved)
	}
	data, err := readFileAt(saved)
	if err != nil {
		return nil, unusable(err)
	}
	values, err := p.SavedValues(data)
	if err != nil {
		return nil, unusable(err)
	}
	var out []RecoveryTarget
	for key, want := range values {
		t := RecoveryTarget{
			Target: settingAfter{Provider: st.Provider, Key: key}.label(), Reason: reasonDifferent, Saved: saved,
		}
		t.Command, t.ByHand = settingBack(registered, key, want)
		if words := e.linkedSetting(registered, key); words != "" {
			t.Command, t.ByHand = "", words
		}
		// Without a desktop session nobody can read the present value. The
		// saved one is still worth naming.
		live, err := registered.Read(ctx, key)
		switch {
		case err != nil:
			t.Reason = reasonUnreadable
		case live.Value == want:
			continue
		case want == "":
			t.Reason, t.Saved = reasonNotBefore, ""
		case live.Value == "":
			t.Reason = reasonGone
		}
		out = append(out, t)
	}
	if lp, ok := registered.(settingLeftovers); ok {
		leftovers, err := lp.Leftovers(ctx, slices.Sorted(maps.Keys(values)))
		if err != nil {
			return nil, fmt.Errorf("look for unfinished copies of %s: %w", st.Provider, err)
		}
		for _, tmp := range slices.Sorted(maps.Keys(leftovers)) {
			out = append(out, RecoveryTarget{
				Target: tmp,
				Effect: EffectLeave,
				Reason: leftovers[tmp],
			})
		}
	}
	// Backwards, so that a person who follows the list removes what is in a folder
	// before the folder.
	slices.SortFunc(out, func(a, b RecoveryTarget) int { return cmp.Compare(b.Target, a.Target) })
	return out, nil
}
