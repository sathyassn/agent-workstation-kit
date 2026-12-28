package engine

import (
	"path/filepath"
	"slices"
)

// AnswerFile is the file in which a unit stores an answer that its other files
// follow, such as who uses a login.
type AnswerFile struct {
	// Name is the name of the file, without its folder.
	Name string
	// Against reports whether content, in the file at path, must not stand beside
	// this answer. before is the other version of that file: what both have was
	// not written for the answer. A file that is not there is nil.
	Against func(answer []byte, path string, before, content []byte) bool
	// Needed reports whether a run with this answer wrote what must not stand
	// without it into the file at path. The answer then stays as long as that file.
	Needed func(answer []byte, path string) bool
	// HeldReason optionally returns a specific explanation for why saved at path
	// is not restored without an allowing answer.
	HeldReason func(path string, saved []byte) string
	// HeldAnswerReason optionally explains why both a saved answer file and a
	// held program file are withheld, printing settle (for the saved answer)
	// above the two earlier values and noting that the person must choose the mode.
	HeldAnswerReason func(settle string, answerSaved []byte, heldPath string, heldSaved []byte) string
	// Settle says what a person can do when a put-back leaves the file.
	Settle string
	// SettleFor optionally returns the settle instruction for the answer saved
	// before an interrupted run. When nil or empty, Settle is used.
	SettleFor func(savedAnswer []byte) string
}

func (e *Engine) isAnswer(path string) bool {
	return e.opts.Answer != nil && filepath.Base(path) == e.opts.Answer.Name
}

// answerFirst moves the answer to the start of targets. An undo goes through them
// backward, so it takes the answer away after everything that follows it.
func (e *Engine) answerFirst(targets []string) []string {
	out := slices.Clone(targets)
	slices.SortStableFunc(out, func(a, b string) int {
		switch first := e.isAnswer(a); {
		case first == e.isAnswer(b):
			return 0
		case first:
			return -1
		default:
			return 1
		}
	})
	return out
}

// heldBack says why a put-back must not return en: the answer and a file that
// follows it would then stand against each other, because one of them is in left,
// the targets that stay. It is empty when nothing is in the way. A version that
// cannot be read holds en back too. A run that has no file with the answer counts
// as one without an answer: then no version comes back that needs one.
func (e *Engine) heldBack(m *Manifest, en ManifestEntry, left []string) string {
	if e.opts.Answer == nil {
		return ""
	}
	ansIdx := slices.IndexFunc(m.Entries, func(o ManifestEntry) bool { return e.isAnswer(o.Path) })
	if !e.isAnswer(en.Path) && en.Kind != KindCreated {
		var ans []byte
		ansKnown := true
		switch {
		case ansIdx < 0:
			// No answer entry in this run: counts as no answer (nil).
		case slices.Contains(left, m.Entries[ansIdx].Path):
			// Handled below against the live content of the staying answer file.
			ansKnown = false
		default:
			ansEntry := m.Entries[ansIdx]
			if ansEntry.Kind != KindCreated {
				var ansErr error
				ans, ansErr = e.readBackup(m.RunID, ansEntry)
				if ansErr != nil {
					return "it stays, because the stored answer could not be read. " + e.opts.Answer.Settle
				}
			}
		}
		if ansKnown {
			saved, err := e.readBackup(m.RunID, en)
			now, live, liveErr := e.readTarget(en.Path)
			if liveErr == nil && matchesTarget(en, now) {
				return "" // it is as before already
			}
			if err != nil || liveErr != nil || !readable(now) || e.opts.Answer.Against(ans, en.Path, live, saved) {
				return e.heldMessage(en.Path, saved, "it stays, because no stored answer allows its earlier version.")
			}
		}
	}
	if ansIdx < 0 {
		return ""
	}
	for _, path := range left {
		if _, ok := m.entry(path); !ok || en.Kind == KindCreated || e.isAnswer(path) == e.isAnswer(en.Path) {
			continue
		}
		saved, err := e.readBackup(m.RunID, en)
		now, live, liveErr := e.readTarget(en.Path)
		if liveErr == nil && matchesTarget(en, now) {
			continue // it is as before already
		}
		stays, content, staysErr := e.readTarget(path)
		held := err != nil || liveErr != nil || staysErr != nil || !readable(now) || !readable(stays)
		if e.isAnswer(en.Path) {
			// The file at path does not count: a program can drop the mode and keep it.
			held = held || (e.opts.Answer.Needed(live, path) && !e.opts.Answer.Needed(saved, path))
		} else {
			held = held || e.opts.Answer.Against(content, en.Path, live, saved)
		}
		if held {
			if !e.isAnswer(en.Path) {
				return e.heldMessage(en.Path, saved, "it stays, because "+path+" stays and the two could contradict each other.")
			}
			return "it stays, because " + path + " stays and the two could contradict each other. " + e.opts.Answer.Settle
		}
	}
	return ""
}

func (e *Engine) heldMessage(path string, saved []byte, fallback string) string {
	if e.opts.Answer.HeldReason != nil {
		if detail := e.opts.Answer.HeldReason(path, saved); detail != "" {
			return detail + ". " + e.opts.Answer.Settle
		}
	}
	return fallback + " " + e.opts.Answer.Settle
}

func (e *Engine) settleFor(savedAnswer []byte) string {
	if e.opts.Answer.SettleFor != nil && len(savedAnswer) > 0 {
		if s := e.opts.Answer.SettleFor(savedAnswer); s != "" {
			return s
		}
	}
	return e.opts.Answer.Settle
}

// heldBackLive checks both the backed-up answer (via heldBack) and the live
// answer file on disk so manual recovery never prints a restore command for a
// saved file that conflicts with the current answer. A saved answer that allows
// the saved file brings both back together. When any program file is withheld,
// the saved answer file is withheld too so manual recovery never offers to
// restore an agents-only answer while withholding the modes it authorized.
func (e *Engine) heldBackLive(m *Manifest, en ManifestEntry) string {
	if e.opts.Answer == nil {
		return ""
	}
	if why := e.heldBack(m, en, nil); why != "" {
		return why
	}
	if en.Kind == KindCreated {
		return ""
	}
	if e.isAnswer(en.Path) {
		ansSaved, ansErr := e.readBackup(m.RunID, en)
		settle := e.settleFor(ansSaved)
		var fallbackPath string
		for _, other := range m.Entries {
			if e.isAnswer(other.Path) || other.Kind == KindCreated {
				continue
			}
			otherLive, err := e.look(other.Path)
			if err == nil && matchesTarget(other, otherLive) {
				continue
			}
			why := e.heldBackLive(m, other)
			if why == "" {
				continue
			}
			if fallbackPath == "" {
				fallbackPath = other.Path
			}
			if ansErr == nil && e.opts.Answer.HeldAnswerReason != nil {
				if otherSaved, oErr := e.readBackup(m.RunID, other); oErr == nil {
					if detail := e.opts.Answer.HeldAnswerReason(settle, ansSaved, other.Path, otherSaved); detail != "" {
						return detail
					}
				}
			}
		}
		if fallbackPath != "" {
			return "nothing was restored: it stays because " + fallbackPath + " is withheld. " + settle
		}
		return ""
	}
	ansIdx := slices.IndexFunc(m.Entries, func(o ManifestEntry) bool { return e.isAnswer(o.Path) })
	if ansIdx < 0 {
		return ""
	}
	saved, err := e.readBackup(m.RunID, en)
	now, live, liveErr := e.readTarget(en.Path)
	// The saved answer allowed the saved version: both come back together, which is
	// exactly the state that the person had chosen. Only a saved answer that is missing
	// or does not allow it holds the file back against the live answer.
	if ans := m.Entries[ansIdx]; ans.Kind != KindCreated && err == nil && liveErr == nil && readable(now) {
		if ansSaved, aErr := e.readBackup(m.RunID, ans); aErr == nil && e.opts.Answer.Needed(ansSaved, en.Path) && !e.opts.Answer.Against(ansSaved, en.Path, live, saved) {
			return ""
		}
	}
	ansNow, ansLive, ansErr := e.readTarget(m.Entries[ansIdx].Path)
	if err != nil || liveErr != nil || ansErr != nil || !readable(now) || !readable(ansNow) || e.opts.Answer.Against(ansLive, en.Path, live, saved) {
		if m.Entries[ansIdx].Kind != KindCreated && e.opts.Answer.HeldAnswerReason != nil {
			if ansSaved, aErr := e.readBackup(m.RunID, m.Entries[ansIdx]); aErr == nil && len(ansSaved) > 0 {
				if detail := e.opts.Answer.HeldAnswerReason(e.settleFor(ansSaved), ansSaved, en.Path, saved); detail != "" {
					return detail
				}
			}
		}
		return e.heldMessage(en.Path, saved, "it stays, because no stored answer allows its earlier version.")
	}
	return ""
}

func readable(en ManifestEntry) bool { return en.Kind == KindFile || en.Kind == KindAbsent }

// stepOrder is the order of the steps by hand for the entries of m. A file whose
// earlier version takes rights away comes before the saved answer, so that no
// answer "a person" stands beside a mode for agents. A file whose earlier version
// needs the saved answer comes after it, so that no mode for agents comes back
// before the answer that allows it. The automatic way back keeps the same rule by
// going through the writes of the run backward.
func (e *Engine) stepOrder(m *Manifest) []ManifestEntry {
	rank := func(en ManifestEntry) int {
		switch {
		case e.isAnswer(en.Path):
			return 1
		case e.needsSavedAnswer(m, en):
			return 2
		default:
			return 0
		}
	}
	ranks := make(map[string]int, len(m.Entries))
	for _, en := range m.Entries {
		ranks[en.Path] = rank(en)
	}
	out := slices.Clone(m.Entries)
	slices.SortStableFunc(out, func(a, b ManifestEntry) int { return ranks[a.Path] - ranks[b.Path] })
	return out
}

// needsSavedAnswer reports whether the earlier version of en comes back only
// together with the saved answer of the run.
func (e *Engine) needsSavedAnswer(m *Manifest, en ManifestEntry) bool {
	if e.opts.Answer == nil || e.isAnswer(en.Path) || en.Kind == KindCreated {
		return false
	}
	i := slices.IndexFunc(m.Entries, func(o ManifestEntry) bool { return e.isAnswer(o.Path) })
	if i < 0 || m.Entries[i].Kind == KindCreated {
		return false
	}
	saved, err := e.readBackup(m.RunID, m.Entries[i])
	return err == nil && e.opts.Answer.Needed(saved, en.Path)
}

// answerStays is the reason for a file that stays because the saved answer ans has
// no way back.
func (e *Engine) answerStays(m *Manifest, ans ManifestEntry) string {
	saved, _ := e.readBackup(m.RunID, ans)
	return "it stays, because its earlier version needs the saved answer in " + ans.Path + ", and that cannot be put back. " + e.settleFor(saved)
}

// staying are the targets that a put-back leaves.
func staying(targets []RecoveryTarget) []string {
	var out []string
	for _, t := range targets {
		if t.Effect == EffectLeave {
			out = append(out, t.Target)
		}
	}
	return out
}

// hold turns t into a target that stays because of another one. No command puts
// it back, because that would make the contradiction.
func hold(t RecoveryTarget, why string) RecoveryTarget {
	t.Saved, t.Command, t.ByHand = "", "", ""
	return leave(t, why)
}

func (r *RecoveryResult) hold(target, why string) {
	for i := range r.Targets {
		if r.Targets[i].Target == target {
			r.Targets[i] = hold(r.Targets[i], why)
		}
	}
}
