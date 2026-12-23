package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	// afterFile, in a run's backup folder, lists every state the run was about
	// to leave at a declared path. The state of each write or removal by the
	// engine itself is durable before the rename or removal, so a restore can
	// tell the run's own files from a person's edit, also after a crash. What a
	// command changed is recorded after the command (see watch). The backup
	// writes the file with an empty list, so a missing file never means that
	// nothing was written yet.
	afterFile    = "after.json"
	afterVersion = 1
	// kindOther is a live target that is neither absent, a regular file nor a
	// link. It matches no saved or recorded state.
	kindOther EntryKind = "other"

	// macOS sets this attribute when a person opens a file.
	xattrLastUsedDate = "com.apple.lastuseddate#PS"
	// Linux security modules set the attributes in this namespace.
	xattrSecurityPrefix = "security."
)

var (
	// errTargetForeign stops a restore of a target that is neither in its state
	// before the run nor in one the run recorded.
	errTargetForeign = errors.New("target is in a state this run did not record")
	// errTargetBefore stops a restore of a target that is already as it was.
	errTargetBefore = errors.New("target is already in its state before the run")
)

// runAfter is the content of afterFile.
type runAfter struct {
	Version int             `json:"version"`
	RunID   contract.RunID  `json:"run_id"`
	Unit    contract.UnitID `json:"unit"`
	Files   []fileAfter     `json:"files"`
}

// fileAfter lists the states of one declared path, oldest first.
type fileAfter struct {
	Path   string      `json:"path"`
	States []fileState `json:"states"`
	// Left is set when a restore left the target because it was neither in its
	// state before the run nor in one of States.
	Left bool `json:"left,omitempty"`
}

// fileState is one state, measured on the finished temporary file. Its fields
// have the form they have in ManifestEntry; a removal has only its kind.
type fileState struct {
	Kind   EntryKind       `json:"kind"`
	Digest contract.Digest `json:"digest,omitempty"`
	Mode   fs.FileMode     `json:"mode,omitempty"`
	UID    int             `json:"uid,omitempty"`
	GID    int             `json:"gid,omitempty"`
	Xattrs []XattrEntry    `json:"xattrs,omitempty"`
	ACL    *FileACL        `json:"acl,omitempty"`
}

func (s fileState) entry(path string) ManifestEntry {
	en := ManifestEntry{Path: path, Kind: s.Kind}
	if s.Kind == KindFile {
		en.Digest, en.Mode, en.UID, en.GID = s.Digest, s.Mode, s.UID, s.GID
		en.XattrsStatus, en.Xattrs = MetadataCaptured, s.Xattrs
		en.ACLStatus, en.ACL = MetadataCaptured, s.ACL
	}
	return en
}

// afterLog holds the recorded states of one run and keeps afterFile current.
type afterLog struct {
	e   *Engine
	mu  sync.Mutex
	rec runAfter
	// ended holds, per path, how many of its states were recorded when its last
	// change took effect. It is not stored: a crash loses it.
	ended map[string]int
	// stored is set when rec was read from afterFile.
	stored bool
}

func (e *Engine) newAfter(m *Manifest) *afterLog {
	return &afterLog{
		e:     e,
		rec:   runAfter{Version: afterVersion, RunID: m.RunID, Unit: m.Unit, Files: []fileAfter{}},
		ended: map[string]int{},
	}
}

func (e *Engine) afterPath(id contract.RunID) string {
	return filepath.Join(e.backupDir(id), afterFile)
}

// readAfter reads the states run m recorded. On an error the states are not
// known; it never guesses.
func (e *Engine) readAfter(m *Manifest) (*afterLog, error) {
	a := e.newAfter(m)
	a.stored = true
	var r runAfter
	data, err := readFileAt(e.afterPath(m.RunID))
	if errors.Is(err, fs.ErrNotExist) {
		return a, fmt.Errorf("%w: %q is missing", ErrCorruptRecord, e.afterPath(m.RunID))
	}
	if err != nil {
		return a, fmt.Errorf("read %q: %w", e.afterPath(m.RunID), err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return a, fmt.Errorf("%w: %q: %w", ErrCorruptRecord, e.afterPath(m.RunID), err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return a, fmt.Errorf("%w: %q has data after the record", ErrCorruptRecord, e.afterPath(m.RunID))
	}
	if r.Version != afterVersion || r.RunID != m.RunID || r.Unit != m.Unit {
		return a, fmt.Errorf("%w: %q has version %d for run %q of %q", ErrCorruptRecord, e.afterPath(m.RunID), r.Version, r.RunID, r.Unit)
	}
	for _, t := range r.Files {
		for _, st := range t.States {
			if st.Kind != KindFile && st.Kind != KindAbsent {
				return a, fmt.Errorf("%w: %q has state %q for %q", ErrCorruptRecord, e.afterPath(m.RunID), st.Kind, t.Path)
			}
		}
	}
	a.rec = r
	return a, nil
}

func (a *afterLog) write(r runAfter) error {
	if err := a.e.writeJSON(a.e.afterPath(r.RunID), r); err != nil {
		return fmt.Errorf("record the state after the change: %w", err)
	}
	return nil
}

// current returns the recorded states that path can be in if only the run
// changed it. A state that a later change replaced is not among them: a file in
// that state was set back by somebody else.
//
// The run itself knows which change took effect last. It returns the state after
// that change, and the state recorded since if its change did not happen. A
// record read after a crash does not say whether the last change happened, so it
// returns the last state and the one before it.
//
// A file that an earlier restore left has none: it holds somebody's edit, and a
// restore that runs again after a crash leaves and names it again.
func (a *afterLog) current(path string) []ManifestEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	if slices.ContainsFunc(a.rec.Files, func(f fileAfter) bool { return f.Path == path && f.Left }) {
		return nil
	}
	states := a.rec.states(path)
	n := len(states)
	ended, known := a.ended[path]
	switch {
	case a.stored && !known:
		return states[max(0, n-2):]
	case ended == 0 || ended == n:
		return states[max(0, n-1):]
	default:
		return []ManifestEntry{states[ended-1], states[n-1]}
	}
}

// done notes that the change to the last recorded state of each path took effect.
// A folder sync that fails afterwards does not undo it, so call done before it.
func (a *afterLog) done(paths ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, path := range paths {
		a.ended[path] = len(a.rec.states(path))
	}
}

func (r runAfter) states(path string) []ManifestEntry {
	var out []ManifestEntry
	for _, t := range r.Files {
		if t.Path != path {
			continue
		}
		for _, st := range t.States {
			out = append(out, st.entry(path))
		}
	}
	return out
}

// target returns the index of path in r, which it adds when it is new.
func (r *runAfter) target(path string) int {
	for i := range r.Files {
		if r.Files[i].Path == path {
			return i
		}
	}
	r.Files = append(r.Files, fileAfter{Path: path, States: []fileState{}})
	return len(r.Files) - 1
}

// add makes states durable. Call it before the change they describe, and done
// after it. A crash between the two leaves a state that was never reached, which
// is harmless. The last recorded state is always the one of the last change, so
// a state that comes back later is listed again.
func (a *afterLog) add(states ...ManifestEntry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	next := a.rec
	next.Files = slices.Clone(a.rec.Files)
	changed := false
	for _, st := range states {
		if all := next.states(st.Path); len(all) > 0 && matchesTarget(all[len(all)-1], st) {
			continue
		}
		t := &next.Files[next.target(st.Path)]
		t.States = append(slices.Clone(t.States), fileState{
			Kind: st.Kind, Digest: st.Digest, Mode: st.Mode, UID: st.UID, GID: st.GID, Xattrs: st.Xattrs, ACL: st.ACL,
		})
		changed = true
	}
	if !changed {
		return nil
	}
	if err := a.write(next); err != nil {
		return err
	}
	a.rec = next
	return nil
}

// markLeft notes that a restore left path alone.
func (a *afterLog) markLeft(path string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	next := a.rec
	next.Files = slices.Clone(a.rec.Files)
	next.Files[next.target(path)].Left = true
	if err := a.write(next); err != nil {
		return err
	}
	a.rec = next
	return nil
}

// known reports whether cur is the state before the run or one that current
// returns.
func (a *afterLog) known(before, cur ManifestEntry) bool {
	return matchesTarget(before, cur) || matchesAny(a.current(before.Path), cur)
}

// track sets the hooks of a write to path: they record the finished temporary
// file before its rename, and note the rename when it took effect.
func (a *afterLog) track(spec *fileSpec, path string) {
	data := spec.data
	spec.staged = func(f *os.File) error {
		en, err := a.e.describeFile(f, path, data)
		if err != nil {
			return err
		}
		return a.add(en)
	}
	spec.renamed = func() { a.done(path) }
}

// watch notes the live state of every target of m and returns a function that
// records what a command changed since. A command that the run starts writes on
// the run's behalf, so its changes count as the run's own. They are recorded
// after the command: a crash before that leaves them unrecorded, and a restore
// then leaves the file and names it.
//
// Only a target that was in a known state before the command is followed: an
// edit made earlier stays foreign, also when the command changes the file
// further. An edit that a person makes while the command runs cannot be told
// apart from the command's own change and counts as the run's.
func (a *afterLog) watch(m *Manifest) func() error {
	var tracked []ManifestEntry
	for _, en := range m.Entries {
		if en.Kind == KindCreated {
			continue
		}
		if cur, err := a.e.liveTarget(en.Path); err == nil && a.known(en, cur) {
			tracked = append(tracked, cur)
		}
	}
	return func() error {
		var changed []ManifestEntry
		var paths []string
		for _, was := range tracked {
			// A target that cannot be read, or that is neither a file nor
			// absent, stays unrecorded: a restore leaves it and names it.
			now, err := a.e.liveTarget(was.Path)
			if err == nil && (now.Kind == KindFile || now.Kind == KindAbsent) && !matchesTarget(was, now) {
				changed = append(changed, now)
				paths = append(paths, now.Path)
			}
		}
		if err := a.add(changed...); err != nil {
			return err
		}
		a.done(paths...)
		return nil
	}
}

// describeFile describes the open regular file f, whose content is data, as a
// state of path.
func (e *Engine) describeFile(f *os.File, path string, data []byte) (ManifestEntry, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return ManifestEntry{}, fmt.Errorf("fstat %q: %w", f.Name(), err)
	}
	meta, err := e.meta().Read(f)
	if err != nil {
		return ManifestEntry{}, fmt.Errorf("read metadata of %q: %w", f.Name(), err)
	}
	return ManifestEntry{
		Path: path, Kind: KindFile, Mode: unixMode(st), UID: int(st.Uid), GID: int(st.Gid), Digest: digest(data),
		XattrsStatus: meta.XattrsStatus, Xattrs: meta.Xattrs, ACLStatus: meta.ACLStatus, ACL: meta.ACL,
	}, nil
}

// liveTarget describes what is at the declared path now.
func (e *Engine) liveTarget(path string) (ManifestEntry, error) {
	p, err := e.openParent(e.real(path))
	if errors.Is(err, fs.ErrNotExist) {
		return ManifestEntry{Path: path, Kind: KindAbsent}, nil
	}
	if err != nil {
		return ManifestEntry{}, err
	}
	defer p.close()
	return e.liveTargetAt(p, path)
}

func (e *Engine) liveTargetAt(p parent, path string) (ManifestEntry, error) {
	st, err := p.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		return ManifestEntry{Path: path, Kind: KindAbsent}, nil
	}
	if err != nil {
		return ManifestEntry{}, err
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		link, err := p.readlink()
		if err != nil {
			return ManifestEntry{}, err
		}
		return ManifestEntry{Path: path, Kind: KindSymlink, Link: link}, nil
	case unix.S_IFREG:
	default:
		return ManifestEntry{Path: path, Kind: kindOther}, nil
	}
	f, fst, err := p.openChecked(st)
	if err != nil {
		return ManifestEntry{}, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return ManifestEntry{}, fmt.Errorf("read %q: %w", path, err)
	}
	if int64(len(data)) != fst.Size {
		return ManifestEntry{}, fmt.Errorf("%w: %q size changed during read", ErrTargetChanged, path)
	}
	return e.describeFile(f, path, data)
}

// matchesTarget reports whether cur has the kind, content, link target, mode,
// owner and captured metadata of want.
func matchesTarget(want, cur ManifestEntry) bool {
	if want.Path != cur.Path || want.Kind != cur.Kind {
		return false
	}
	switch want.Kind {
	case KindAbsent:
		return true
	case KindSymlink:
		return want.Link == cur.Link
	case KindFile:
		return want.Digest == cur.Digest && want.Mode == cur.Mode && want.UID == cur.UID && want.GID == cur.GID &&
			(want.XattrsStatus != MetadataCaptured || equalXattrs(comparedXattrs(want.Xattrs), comparedXattrs(cur.Xattrs))) &&
			(want.ACLStatus != MetadataCaptured || equalACL(want.ACL, cur.ACL))
	default:
		return false
	}
}

func matchesAny(states []ManifestEntry, cur ManifestEntry) bool {
	return slices.ContainsFunc(states, func(want ManifestEntry) bool { return matchesTarget(want, cur) })
}

// comparedXattrs drops the attributes that the system sets by itself. They are
// saved but say nothing about who wrote the file.
func comparedXattrs(in []XattrEntry) []XattrEntry {
	return slices.DeleteFunc(slices.Clone(in), func(x XattrEntry) bool {
		return string(x.Name) == xattrLastUsedDate || bytes.HasPrefix(x.Name, []byte(xattrSecurityPrefix))
	})
}

// checkRestorable returns nil when the live target at p is in one of the after
// states, errTargetBefore when it is as before the run, and errTargetForeign
// otherwise.
func (e *Engine) checkRestorable(p parent, before ManifestEntry, after []ManifestEntry) error {
	cur, err := e.liveTargetAt(p, before.Path)
	switch {
	case errors.Is(err, ErrTargetChanged), errors.Is(err, fs.ErrNotExist), errors.Is(err, ErrProtectedMetadata):
		// Somebody is changing the target at this moment, or protected it.
		return errTargetForeign
	case err != nil:
		return err
	case matchesTarget(before, cur):
		return errTargetBefore
	case matchesAny(after, cur):
		return nil
	default:
		return errTargetForeign
	}
}

// LeftFile is a declared target that a restore left as it is.
type LeftFile struct {
	Path string
	// Saved is the backup of the content before the run. It is empty when
	// there was no file before.
	Saved string
}

// FilesLeftError names the targets that a restore left alone. The other
// targets are restored and the run is closed.
type FilesLeftError struct {
	Files []LeftFile
	// Unknown says why the run's recorded states could not be used, if so.
	Unknown string
	// Checks lists the checks after the restore that did not pass.
	Checks []string
}

func (err *FilesLeftError) Error() string {
	names := make([]string, len(err.Files))
	for i, f := range err.Files {
		names[i] = f.Path + " (there was no file before the run)"
		if f.Saved != "" {
			names[i] = f.Path + " (saved copy from before the run: " + f.Saved + ")"
		}
	}
	text := ErrFilesLeft.Error() + ": " + strings.Join(names, "; ")
	if err.Unknown != "" {
		text += ". What the run wrote is not known: " + err.Unknown
	}
	if len(err.Checks) > 0 {
		text += ". Checks that did not pass afterwards: " + strings.Join(err.Checks, "; ")
	}
	return text
}

func (err *FilesLeftError) Unwrap() error { return ErrFilesLeft }

// orNil returns err as an error, or nil when no target was left.
func (err *FilesLeftError) orNil() error {
	if err == nil || len(err.Files) == 0 {
		return nil
	}
	return err
}
