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
	// Settle says what a person can do when a put-back leaves the file.
	Settle string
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
	if !slices.ContainsFunc(m.Entries, func(o ManifestEntry) bool { return e.isAnswer(o.Path) }) {
		saved, err := e.readBackup(m.RunID, en)
		_, live, liveErr := e.readTarget(en.Path)
		if err == nil && liveErr == nil && e.opts.Answer.Against(nil, en.Path, live, saved) {
			return "it stays, because no stored answer allows its earlier version. " + e.opts.Answer.Settle
		}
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
			return "it stays, because " + path + " stays and the two could contradict each other. " + e.opts.Answer.Settle
		}
	}
	return ""
}

func readable(en ManifestEntry) bool { return en.Kind == KindFile || en.Kind == KindAbsent }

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
	t.Saved, t.Command = "", ""
	return leave(t, why)
}

func (r *RecoveryResult) hold(target, why string) {
	for i := range r.Targets {
		if r.Targets[i].Target == target {
			r.Targets[i] = hold(r.Targets[i], why)
		}
	}
}
