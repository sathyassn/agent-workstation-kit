package engine

import (
	"context"
	"errors"
	"io/fs"
	"slices"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// FileStep is what one finished run did to one file.
type FileStep struct {
	// Run counts the runs of the journal, oldest first.
	Run int
	// Existed says that there was a file, and Found is what it held.
	Existed bool
	Found   []byte
	// Left is the digest of what the run left. It is empty when the run removed
	// the file.
	Left contract.Digest
	// Behind says that the run was put back, and that this file stayed. What it
	// holds then can still be what the run wrote, also where somebody edited it.
	Behind bool
}

// notedStep is a step with what the journal notes about its run.
type notedStep struct {
	FileStep
	id     contract.RunID
	undone bool // an undo noted the file as finished for this run
}

// History is what the finished runs of a journal changed. It is empty once
// everything is back as it was before the first run. An undo counts only while
// it holds: when a person puts back by hand what the kit had written, the steps
// are there again. For a setting only the journal counts, not its live value.
type History struct {
	// Changed says that something is not as it was before the first run.
	Changed bool
	// Files are the steps of each file. A file that a run of the kit returned to
	// its original keeps its steps, also after an undo of the others. Of a run that
	// was put back, only the files that stayed have a step.
	Files map[string][]FileStep
}

// ReadHistory reads what a journal records. It changes nothing. A journal that
// does not exist has an empty history. A run that is not finished is an error,
// as it is for an undo.
func ReadHistory(ctx context.Context, journalDir string, a JournalAccess) (History, error) {
	e, err := journalReader(journalDir, a)
	if errors.Is(err, fs.ErrNotExist) {
		return History{}, nil
	}
	if err != nil {
		return History{}, err
	}
	rec, err := e.readRecord()
	if err != nil {
		return History{}, unusable(err)
	}
	if rec.unfinished() {
		return History{}, e.blockedBy(ctx, rec)
	}
	h, err := e.readHistory(rec)
	if err != nil {
		return History{}, err
	}
	there := map[string]*chain{} // the targets that still hold something of the kit
	for _, target := range h.order {
		if c := h.chains[target]; c.setting != nil {
			// The live value of a setting needs its provider, and a desktop that can
			// be missing. What the journal notes is enough here.
			if !c.undone {
				there[target] = c
			}
			continue
		}
		gone, err := e.gone(ctx, target, h.chains[target])
		if err != nil {
			return History{}, err
		}
		if !gone {
			there[target] = h.chains[target]
		}
	}
	if len(there) == 0 {
		return History{}, nil
	}
	out := History{Changed: true, Files: map[string][]FileStep{}}
	for path, steps := range h.steps {
		c := there[path]
		for _, s := range steps {
			if !s.undone || c != nil && slices.Contains(c.runs, s.id) {
				out.Files[path] = append(out.Files[path], s.FileStep)
			}
		}
	}
	return out, nil
}
