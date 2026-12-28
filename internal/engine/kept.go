package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// keptPrefix begins the name of a copy that watch saves in the backup folder of
// a run.
const keptPrefix = "kept-"

// keptName names the copy of the content with this digest. Equal content needs
// one copy only.
func keptName(d contract.Digest) string {
	if len(d) < 16 {
		return keptPrefix
	}
	return keptPrefix + string(d[:16])
}

// KeptCopy is what a file held when a command of a run ended, and does not hold
// now. The kit cannot tell whether the command or a person wrote it.
type KeptCopy struct {
	Path string `json:"path"`
	Copy string `json:"copy"`
}

// Note says in one line what the copy is and what a person can do with it.
func (k KeptCopy) Note() string {
	return k.Path + " changed while a command of wskit ran. " + keptNote([]string{k.Copy})
}

// keptNote names the copies of what a file held after a command.
func keptNote(copies []string) string {
	return "If you edited it at that time, your edit is in " + strings.Join(copies, " and ")
}

// kept lists the copies that the run made of path and that still exist, oldest
// first.
func (e *Engine) kept(r *runAfter, path string) []string {
	var out []string
	for _, f := range r.Files {
		if f.Path != path {
			continue
		}
		for _, st := range f.States {
			if st.Kept == "" {
				continue
			}
			copied := filepath.Join(e.backupDir(r.RunID), st.Kept)
			if data, err := readFileAt(copied); err != nil || digest(data) != st.Digest || slices.Contains(out, copied) {
				continue // a person can remove a copy that they no longer need
			}
			out = append(out, copied)
		}
	}
	return out
}

// replacedCopies lists the copies of the run whose content is not in the file
// any more. A file that cannot be read counts as different.
func (e *Engine) replacedCopies(r *runAfter) []KeptCopy {
	var out []KeptCopy
	for _, f := range r.Files {
		copies := e.kept(r, f.Path)
		if len(copies) == 0 {
			continue
		}
		live, err := e.look(f.Path)
		for _, copied := range copies {
			if err != nil || live.Kind != KindFile || filepath.Base(copied) != keptName(live.Digest) {
				out = append(out, KeptCopy{Path: f.Path, Copy: copied})
			}
		}
	}
	return out
}

// KeptCopies reads a journal folder and lists the copies of all its runs whose
// content is not in the file any more. A copy that a person removed is not
// listed.
func KeptCopies(journalDir string) ([]KeptCopy, error) {
	if !filepath.IsAbs(journalDir) {
		return nil, fmt.Errorf("%w: the journal folder must be absolute", ErrInvalidOptions)
	}
	resolved, err := canonical(journalDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e := &Engine{opts: Options{JournalDir: resolved, Scope: contract.ScopeUser}}
	dir, err := openDir(filepath.Join(resolved, backupsDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	names, err := listDir(dir)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var out []KeptCopy
	for _, n := range names {
		id := contract.RunID(n)
		if platform.ValidateRunID(id) != nil {
			continue
		}
		a, err := e.loadAfter(id)
		if err != nil {
			return nil, unusable(err)
		}
		if a != nil {
			out = append(out, e.replacedCopies(a)...)
		}
	}
	return out, nil
}

// keptCopiesError adds the copies of a run to the error of the run. It carries
// no exit status of its own.
type keptCopiesError struct{ copies []KeptCopy }

func (k *keptCopiesError) Error() string {
	lines := make([]string, len(k.copies))
	for i, c := range k.copies {
		lines[i] = c.Note()
	}
	return strings.Join(lines, "\n")
}

// keptAfterRestore names what a restore replaced and a command had left. after
// is the open record of the run.
func (e *Engine) keptAfterRestore(after *afterLog) error {
	if after == nil {
		return nil
	}
	after.mu.Lock()
	rec := after.rec
	after.mu.Unlock()
	copies := e.replacedCopies(&rec)
	if len(copies) == 0 {
		return nil
	}
	return &keptCopiesError{copies: copies}
}
