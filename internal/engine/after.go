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
	afterFile = "after.json"
	// afterVersionFirst has only files. It is what 1.0.0-alpha.1 writes.
	afterVersionFirst = 1
	afterVersion      = 2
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
	// before the run nor proven to be the run's own.
	errTargetForeign = errors.New("the journal does not prove that the run made this")
	// errTargetBefore stops a restore of a target that is already as it was.
	errTargetBefore = errors.New("target is already in its state before the run")
)

// runAfter is the content of afterFile.
type runAfter struct {
	Version int             `json:"version"`
	RunID   contract.RunID  `json:"run_id"`
	Unit    contract.UnitID `json:"unit"`
	Files   []fileAfter     `json:"files"`

	// The rest came with version 2.

	Settings []settingAfter `json:"settings,omitempty"`
	// DependsOn are the units the run's unit needs. Closing a finished run
	// after a crash needs them.
	DependsOn []contract.UnitID `json:"depends_on,omitempty"`
	// Undoes are the runs that an undo returns, and Done the targets it has
	// finished.
	Undoes []contract.RunID `json:"undoes,omitempty"`
	Done   []string         `json:"done,omitempty"`
	// Guarded: the run has a safety timer, so it notes the numbers of its files.
	Guarded bool `json:"guarded,omitempty"`
	// Entries is the number of files and settings, and Checksum the digest of
	// the record without it. A list that lost an entry fits neither.
	Entries  int             `json:"entries"`
	Checksum contract.Digest `json:"checksum,omitempty"`
}

// sum is the checksum that belongs to r.
func (r runAfter) sum() (contract.Digest, error) {
	r.Checksum = ""
	data, err := json.Marshal(r)
	if err != nil {
		return "", fmt.Errorf("encode the record of changes: %w", err)
	}
	return digest(data), nil
}

// stayed reports whether f is a file that the run wrote and that a restore left.
// Version 1 does not say whether the run wrote it, so there every left file counts.
func (r runAfter) stayed(f fileAfter) bool {
	return f.Left && (len(f.States) > 0 || r.Version == afterVersionFirst)
}

// fileAfter lists the states of one declared path, oldest first.
type fileAfter struct {
	Path   string      `json:"path"`
	States []fileState `json:"states"`
	// Placed proves that the last state is the run's own finished work. It is
	// set after the change and the sync of the folder, and taken away before
	// the next change, also before a restore changes the file. Without it
	// nobody can tell who made what is at the path now, but see owns for a run
	// with a safety timer.
	Placed bool `json:"placed,omitempty"`
	// Left is set when a restore left the target because it was neither in its
	// state before the run nor proven to be the run's own. A run also sets it
	// before it edits a file that already held somebody's edit. In version 2, a
	// left file without states is one that the run never wrote.
	Left bool `json:"left,omitempty"`
}

// fileID names one file, not its content. Every write, replacement or change of
// permissions gives another one. It holds only while the kit is working.
type fileID struct {
	ino     uint64
	changed int64
}

func fileIDOf(st unix.Stat_t) fileID { return fileID{ino: st.Ino, changed: st.Ctim.Nano()} }

// settingAfter holds the value of one key before the run, and then every
// value the run was about to write.
type settingAfter struct {
	Provider contract.StateProviderName `json:"provider"`
	Key      contract.StateKey          `json:"key"`
	Values   []string                   `json:"values"`
	// Intermediate lists known in-flight states between the previous and next
	// values of a multi-step write, cleared once the write finishes or rolls back.
	Intermediate []string `json:"intermediate,omitempty"`
	// Placed and Left are as for a file.
	Placed bool `json:"placed,omitempty"`
	Left   bool `json:"left,omitempty"`
}

// label is the name of the setting in messages, receipts and Done.
func (s settingAfter) label() string { return string(s.Provider) + ":" + string(s.Key) }

// owns reports whether the live value now is proven to be the run's own.
func (s settingAfter) owns(now string) bool {
	return s.Placed && !s.Left && now == s.Values[len(s.Values)-1]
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
	// Kept is set for a file that changed while a command ran. It names the copy
	// of this content in the backup folder of the run (see watch).
	Kept string `json:"kept,omitempty"`
	// Inode is the number of the finished temporary file. Only a run with a
	// safety timer notes it (see owns).
	Inode uint64 `json:"inode,omitempty"`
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
}

func (e *Engine) newAfter(m *Manifest) *afterLog {
	return &afterLog{e: e, rec: runAfter{Version: afterVersion, RunID: m.RunID, Unit: m.Unit, Files: []fileAfter{}}}
}

func (e *Engine) afterPath(id contract.RunID) string {
	return filepath.Join(e.backupDir(id), afterFile)
}

// readAfter reads what the interrupted run m recorded. Every recovery starts
// here: without a usable record it changes nothing.
func (e *Engine) readAfter(m *Manifest) (*afterLog, error) {
	r, err := e.loadAfter(m.RunID)
	switch {
	case err != nil:
		return nil, err
	case r == nil:
		return nil, fmt.Errorf("%w: %q is missing", ErrCorruptRecord, e.afterPath(m.RunID))
	case r.Unit != m.Unit:
		return nil, fmt.Errorf("%w: %q belongs to %q, and the run to %q", ErrCorruptRecord, e.afterPath(m.RunID), r.Unit, m.Unit)
	case r.Version == afterVersionFirst && len(m.States) > 0 && e.opts.Scope == contract.ScopeUser:
		return nil, fmt.Errorf("%w: run %s did not record which ones, so nothing was put back and the run stays open", ErrSettingsUnknown, m.RunID)
	}
	return &afterLog{e: e, rec: *r}, nil
}

// loadAfter reads and checks the record of a run. A missing record is nil: a
// build that wrote none made the run, or the file is gone.
func (e *Engine) loadAfter(id contract.RunID) (*runAfter, error) {
	path := e.afterPath(id)
	data, err := readFileAt(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	var r runAfter
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("%w: %q: %w", ErrCorruptRecord, path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: %q has data after the record", ErrCorruptRecord, path)
	}
	if r.Version != afterVersionFirst && r.Version != afterVersion || r.RunID != id || r.Unit == "" || r.Files == nil {
		return nil, fmt.Errorf("%w: %q has version %d for run %q of %q", ErrCorruptRecord, path, r.Version, r.RunID, r.Unit)
	}
	if r.Version != afterVersionFirst {
		if n := len(r.Files) + len(r.Settings); n != r.Entries {
			return nil, fmt.Errorf("%w: %q lists %d of %d entries", ErrCorruptRecord, path, n, r.Entries)
		}
		if sum, err := r.sum(); err != nil || sum != r.Checksum {
			return nil, errors.Join(fmt.Errorf("%w: %q does not fit its checksum", ErrCorruptRecord, path), err)
		}
	}
	seen := map[string]bool{}
	for _, t := range r.Files {
		if seen[t.Path] || !filepath.IsAbs(t.Path) || (len(t.States) == 0 && !t.Left) {
			return nil, fmt.Errorf("%w: %q has an unusable entry for %q", ErrCorruptRecord, path, t.Path)
		}
		seen[t.Path] = true
		for _, st := range t.States {
			if st.Kind != KindAbsent && (st.Kind != KindFile || !validDigest(st.Digest)) {
				return nil, fmt.Errorf("%w: %q has state %q for %q", ErrCorruptRecord, path, st.Kind, t.Path)
			}
			if st.Kept != "" && st.Kept != keptName(st.Digest) {
				return nil, fmt.Errorf("%w: %q names the copy %q for %q", ErrCorruptRecord, path, st.Kept, t.Path)
			}
		}
	}
	for _, s := range r.Settings {
		if seen[s.label()] || s.Provider == "" || s.Key == "" || len(s.Values) == 0 {
			return nil, fmt.Errorf("%w: %q has an unusable entry for %q", ErrCorruptRecord, path, s.label())
		}
		seen[s.label()] = true
	}
	return &r, nil
}

func (a *afterLog) write(r runAfter) error {
	var err error
	if r.Version != afterVersionFirst {
		r.Entries = len(r.Files) + len(r.Settings)
		if r.Checksum, err = r.sum(); err != nil {
			return err
		}
	}
	if err := a.e.writeJSON(a.e.afterPath(r.RunID), r); err != nil {
		return fmt.Errorf("record the state after the change: %w", err)
	}
	return nil
}

// owns reports whether the journal proves that the live target cur is the run's
// own finished work. It is the one rule of every restore: a target that is
// neither owned nor as before the run stays as it is and is named.
//
// A run that was cut off between a change and its mark leaves the kit's own
// file unproven too. That file is then named, because it looks the same as one
// that somebody made or deleted since.
//
// A run with a safety timer has one more proof: the number of its temporary file,
// noted before the rename. That very file is its own when it is also exactly what
// the run was about to write last. The files of such a run can close the way into
// the machine, so its unfinished write must go back as well. The same content in
// another file is somebody else's, and a removal leaves no file, so both keep the
// rule above.
func (a *afterLog) owns(cur ManifestEntry) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := slices.IndexFunc(a.rec.Files, func(f fileAfter) bool { return f.Path == cur.Path })
	if i < 0 {
		return false
	}
	f := a.rec.Files[i]
	if f.Left || len(f.States) == 0 {
		return false
	}
	last := f.States[len(f.States)-1]
	return (f.Placed || last.Inode != 0 && last.Inode == cur.id.ino) && matchesTarget(last.entry(f.Path), cur)
}

// why says why a target that is not as before the run stays.
func (a *afterLog) why(target string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	proven := slices.ContainsFunc(a.rec.Files, func(f fileAfter) bool { return f.Path == target && (f.Placed || f.Left) }) ||
		slices.ContainsFunc(a.rec.Settings, func(s settingAfter) bool { return s.label() == target && (s.Placed || s.Left) })
	if proven {
		return "it changed after the kit wrote it"
	}
	return "the kit was cut off while it worked on it, so it cannot tell whether you changed it since"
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

// inWriteOrder sorts the entries of a backup by the first write of the run, so
// that a restore can go backward through them. An entry that the run did not
// write keeps its place. The first version of the record has no checksum and
// proves no order, so its entries stay as they are.
func (r runAfter) inWriteOrder(entries []ManifestEntry) []ManifestEntry {
	if r.Version == afterVersionFirst {
		return entries
	}
	place := func(en ManifestEntry) int {
		return slices.IndexFunc(r.Files, func(f fileAfter) bool {
			return f.Path == en.Path && len(f.States) > 0 && en.Kind != KindCreated
		})
	}
	var places []int
	var written []ManifestEntry
	for i, en := range entries {
		if place(en) >= 0 {
			places, written = append(places, i), append(written, en)
		}
	}
	slices.SortStableFunc(written, func(a, b ManifestEntry) int { return place(a) - place(b) })
	out := slices.Clone(entries)
	for i, at := range places {
		out[at] = written[i]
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

// add makes states durable. Call it before the change they describe, and place
// after it and the sync of the folder. The last recorded state is always the one
// of the last change, so a state that comes back later is listed again.
func (a *afterLog) add(states ...ManifestEntry) error { return a.list(states, false, nil) }

// place notes that the last recorded state of each target, a path or the label
// of a setting, is in place.
func (a *afterLog) place(targets ...string) error { return a.mark(true, targets) }

// release takes the proof away. A restore calls it before it changes a target,
// so that after a crash nothing at the path counts as the run's own.
func (a *afterLog) release(targets ...string) error { return a.mark(false, targets) }

// proveAgain gives the proof back after a restore of target ended with cause and
// changed nothing, so that the next restore can try again. unchanged reports
// whether the target is still what it was when the proof was taken away. What
// somebody changed in between gets no proof.
func (a *afterLog) proveAgain(cause error, target string, unchanged func() bool) error {
	if cause == nil || errors.Is(cause, errEditedMeanwhile) || errors.Is(cause, errTargetForeign) || !unchanged() {
		return cause
	}
	return errors.Join(cause, a.place(target))
}

// list records states. kept names the saved copy of a state by its path.
func (a *afterLog) list(states []ManifestEntry, placed bool, kept map[string]string) error {
	return a.update(func(next *runAfter) bool {
		changed := false
		for _, st := range states {
			inode := uint64(0)
			if next.Guarded && !placed {
				inode = st.id.ino
			}
			all := next.states(st.Path)
			t := &next.Files[next.target(st.Path)]
			if last := len(all) - 1; last < 0 || !matchesTarget(all[last], st) {
				t.States = append(slices.Clone(t.States), fileState{
					Kind: st.Kind, Digest: st.Digest, Mode: st.Mode, UID: st.UID, GID: st.GID, Xattrs: st.Xattrs, ACL: st.ACL,
					Kept: kept[st.Path], Inode: inode,
				})
			} else if t.States[last].Inode != inode {
				t.States = slices.Clone(t.States)
				t.States[last].Inode = inode
			} else if t.Placed == placed {
				continue
			}
			t.Placed, changed = placed, true
		}
		return changed
	})
}

func (a *afterLog) mark(placed bool, targets []string) error {
	return a.update(func(next *runAfter) bool { return next.mark(placed, targets) })
}

func (r *runAfter) mark(placed bool, targets []string) bool {
	changed := false
	for i := range r.Files {
		if f := &r.Files[i]; f.Placed != placed && len(f.States) > 0 && slices.Contains(targets, f.Path) {
			f.Placed, changed = placed, true
		}
	}
	for i := range r.Settings {
		if s := &r.Settings[i]; s.Placed != placed && slices.Contains(targets, s.label()) {
			s.Placed, changed = placed, true
			if placed {
				s.Intermediate = nil
			}
		}
	}
	return changed
}

// markLeft notes that a restore left target, a path or the label of a setting,
// alone.
func (a *afterLog) markLeft(target string) error {
	return a.update(func(next *runAfter) bool { return next.leave(target) })
}

func (r *runAfter) leave(target string) bool {
	if i := slices.IndexFunc(r.Settings, func(s settingAfter) bool { return s.label() == target }); i >= 0 {
		changed := !r.Settings[i].Left
		r.Settings[i].Left = true
		return changed
	}
	i := r.target(target)
	changed := !r.Files[i].Left
	r.Files[i].Left = true
	return changed
}

// settle notes, in one write, what a restore will leave and what is already as
// before the run. It comes before the first change.
func (a *afterLog) settle(left, before []string) error {
	return a.update(func(next *runAfter) bool {
		changed := next.mark(false, before)
		for _, target := range left {
			changed = next.leave(target) || changed
		}
		return changed
	})
}

// settings lists the settings that the run wrote.
func (a *afterLog) settings() []settingAfter {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.rec.Settings)
}

// update changes the record durably. A change that cannot be stored does not
// happen: change works on a copy, and reports whether there is one to store.
func (a *afterLog) update(change func(next *runAfter) bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	next := a.rec
	next.Files, next.Settings = slices.Clone(a.rec.Files), slices.Clone(a.rec.Settings)
	if !change(&next) {
		return nil
	}
	if err := a.write(next); err != nil {
		return err
	}
	a.rec = next
	return nil
}

// addSetting makes the next value of a key durable, and with the first one the
// value before the run.
func (a *afterLog) addSetting(p contract.StateProviderName, k contract.StateKey, now, next string, intermediate []string) error {
	return a.update(func(r *runAfter) bool {
		label := settingAfter{Provider: p, Key: k}.label()
		i := slices.IndexFunc(r.Settings, func(s settingAfter) bool { return s.label() == label })
		if i < 0 {
			r.Settings = append(r.Settings, settingAfter{Provider: p, Key: k, Values: []string{now, next}, Intermediate: slices.Clone(intermediate)})
			return true
		}
		r.Settings[i].Values, r.Settings[i].Intermediate, r.Settings[i].Placed = append(slices.Clone(r.Settings[i].Values), next), slices.Clone(intermediate), false
		return true
	})
}

// dropSetting takes back the last value of a key when it is failed, the value of
// a write that failed and was reversed. A key that the run then never changed
// is not listed.
func (a *afterLog) dropSetting(label, failed string) error {
	return a.update(func(r *runAfter) bool {
		i := slices.IndexFunc(r.Settings, func(s settingAfter) bool { return s.label() == label })
		if i < 0 {
			return false
		}
		n := len(r.Settings[i].Values)
		if n < 2 || r.Settings[i].Values[n-1] != failed {
			return false
		}
		if n == 2 {
			r.Settings = slices.Delete(r.Settings, i, i+1)
		} else {
			r.Settings[i].Values, r.Settings[i].Intermediate, r.Settings[i].Placed = slices.Clone(r.Settings[i].Values[:n-1]), nil, true
		}
		return true
	})
}

// expectSetting says which value a key must have at its first write. It is
// stored with that write.
func (a *afterLog) expectSetting(p contract.StateProviderName, k contract.StateKey, now string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rec.Settings = append(slices.Clone(a.rec.Settings), settingAfter{Provider: p, Key: k, Values: []string{now}})
}

// lastSetting returns the last value the run wrote to a key, or must find.
func (a *afterLog) lastSetting(label string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, s := range a.rec.Settings {
		if s.label() == label {
			return s.Values[len(s.Values)-1], true
		}
	}
	return "", false
}

// known reports whether cur is as before the run or the run's own.
func (a *afterLog) known(before, cur ManifestEntry) bool {
	return matchesTarget(before, cur) || a.owns(cur)
}

// track sets the hooks of a write to path: they record the finished temporary
// file before its rename, and note that it is in place after the sync of the
// folder.
func (a *afterLog) track(spec *fileSpec, path string) {
	data := spec.data
	spec.staged = func(f *os.File) error {
		en, err := a.e.describeFile(f, path, data)
		if err != nil {
			return err
		}
		return a.add(en)
	}
	spec.synced = func() error { return a.place(path) }
}

// watch notes the live state of every target of m and returns a function that
// records what a command changed since. A command that the run starts writes on
// the run's behalf, so its changes count as the run's own. They are recorded
// after the command: a crash before that leaves them unrecorded, and a restore
// then leaves the file and names it.
//
// Only a target that was in a known state before the command is followed: an
// edit made earlier stays foreign, also when the command changes the file
// further.
//
// An edit that a person makes while the command runs cannot be told apart from
// the command's own change, so later steps can replace or remove it. That is why
// the content is saved in the backup folder of the run before it is recorded as
// the run's own. If it cannot be saved, the file stays unrecorded and the run
// fails, and a restore then leaves the file.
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
		kept := map[string]string{}
		for _, was := range tracked {
			// A target that cannot be read, or that is neither a file nor
			// absent, stays unrecorded: a restore leaves it and names it.
			now, data, err := a.e.readTarget(was.Path)
			if err != nil || (now.Kind != KindFile && now.Kind != KindAbsent) || matchesTarget(was, now) {
				continue
			}
			if now.Kind == KindFile && now.Digest != was.Digest {
				name := keptName(now.Digest)
				if err := a.e.atomicWrite(filepath.Join(a.e.backupDir(a.rec.RunID), name), fileSpec{data: data, perm: newFileMode}); err != nil {
					return fmt.Errorf("save what is in %q after the command: %w", now.Path, err)
				}
				kept[now.Path] = name
			}
			if p, err := a.e.openParent(a.e.real(now.Path)); err == nil {
				err = a.e.syncDir(p)
				p.close()
				if err != nil {
					return err
				}
			}
			changed = append(changed, now)
		}
		return a.list(changed, true, kept)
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
		XattrsStatus: meta.XattrsStatus, Xattrs: meta.Xattrs, ACLStatus: meta.ACLStatus, ACL: meta.ACL, id: fileIDOf(st),
	}, nil
}

// liveTarget describes what is at the declared path now.
func (e *Engine) liveTarget(path string) (ManifestEntry, error) {
	en, _, err := e.readTarget(path)
	return en, err
}

// readTarget is liveTarget with the content of a regular file.
func (e *Engine) readTarget(path string) (ManifestEntry, []byte, error) {
	p, err := e.openParent(e.real(path))
	if errors.Is(err, fs.ErrNotExist) {
		return ManifestEntry{Path: path, Kind: KindAbsent}, nil, nil
	}
	if err != nil {
		return ManifestEntry{}, nil, err
	}
	defer p.close()
	return e.readTargetAt(p, path)
}

func (e *Engine) liveTargetAt(p parent, path string) (ManifestEntry, error) {
	en, _, err := e.readTargetAt(p, path)
	return en, err
}

func (e *Engine) readTargetAt(p parent, path string) (ManifestEntry, []byte, error) {
	st, err := p.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		return ManifestEntry{Path: path, Kind: KindAbsent}, nil, nil
	}
	if err != nil {
		return ManifestEntry{}, nil, err
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		link, err := p.readlink()
		if err != nil {
			return ManifestEntry{}, nil, err
		}
		return ManifestEntry{Path: path, Kind: KindSymlink, Link: link, id: fileIDOf(st)}, nil, p.stillAt(st)
	case unix.S_IFREG:
	default:
		return ManifestEntry{Path: path, Kind: kindOther}, nil, nil
	}
	f, fst, err := p.openChecked(st)
	if err != nil {
		return ManifestEntry{}, nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return ManifestEntry{}, nil, fmt.Errorf("read %q: %w", path, err)
	}
	if int64(len(data)) != fst.Size {
		return ManifestEntry{}, nil, fmt.Errorf("%w: %q size changed during read", ErrTargetChanged, path)
	}
	en, err := e.describeFile(f, path, data)
	if err != nil {
		return ManifestEntry{}, nil, err
	}
	en.id = fileIDOf(fst)
	// A save by rename during the read leaves f open on the old file.
	return en, data, p.stillAt(fst)
}

// stillAt reports ErrTargetChanged unless the name still holds the file that st
// describes, and nobody has written it since.
func (p parent) stillAt(st unix.Stat_t) error {
	now, err := p.lstat()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err != nil || now.Dev != st.Dev || fileIDOf(now) != fileIDOf(st) || now.Size != st.Size {
		return fmt.Errorf("%w: %q was replaced or written during the read", ErrTargetChanged, p.path())
	}
	return nil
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

// comparedXattrs drops the attributes that the system sets by itself. They are
// saved but say nothing about who wrote the file.
func comparedXattrs(in []XattrEntry) []XattrEntry {
	return slices.DeleteFunc(slices.Clone(in), func(x XattrEntry) bool {
		return string(x.Name) == xattrLastUsedDate || bytes.HasPrefix(x.Name, []byte(xattrSecurityPrefix))
	})
}

// checkRestorable returns nil when the live target cur at p is the run's own,
// errTargetBefore when it is as before the run, and errTargetForeign otherwise.
func (e *Engine) checkRestorable(p parent, before ManifestEntry, after *afterLog) (ManifestEntry, error) {
	cur, err := e.liveTargetAt(p, before.Path)
	switch {
	case errors.Is(err, ErrTargetChanged), errors.Is(err, fs.ErrNotExist), errors.Is(err, ErrProtectedMetadata):
		// Somebody is changing the target at this moment, or protected it.
		return cur, errTargetForeign
	case err != nil:
		return cur, err
	case matchesTarget(before, cur):
		return cur, errTargetBefore
	case after.owns(cur):
		return cur, nil
	default:
		return cur, errTargetForeign
	}
}

// LeftFile is a declared target that a restore left as it is.
type LeftFile struct {
	// Path is the path, or the label of a setting.
	Path string
	// Saved is the backup of the content before the run. It is empty when
	// there was no file before.
	Saved string
	// Command is the one shell command that puts a setting back. A file has none.
	Command string
	// ByHand says in words what a person does, such as which saved copy goes where.
	ByHand string
	// Why is set when the target stays because of another one. Then there is no
	// command.
	Why string
}

// hasMetadata says that the file of en had an access list or an extended attribute,
// which a plain copy does not bring back. A security label (security.*) counts too;
// only the date of the last use that macOS sets by itself does not.
func hasMetadata(en ManifestEntry) bool {
	if en.Kind != KindFile {
		return false
	}
	acl := en.ACL != nil && (len(en.ACL.Access) > 0 || len(en.ACL.Default) > 0)
	return acl || slices.ContainsFunc(en.Xattrs, func(x XattrEntry) bool { return string(x.Name) != xattrLastUsedDate })
}

// byHandBack says in words how a person puts a left file back into its state en, whose
// backup is saved, in the words that follow "To go back to how it was before, ". It shows
// no command: the target can change between this text and the moment somebody types a
// command, and a copy brings back neither an access list nor a security label. It
// promises nothing that this version does not do: wskit does not put the file back for
// the person. A copy through a link would overwrite the file that the link points to, so
// the person looks first. It is empty for an entry that has no file to put back.
//
// It is the one place for these words; the recovery of every part, the MCP receipt
// included, uses it. live is the target as it is now: when it is a link, the words give
// no step at all, only the link and its target (linkWords).
func byHandBack(en, live ManifestEntry, saved string) string {
	if live.Kind == KindSymlink {
		return linkWords(en.Path, live.Link)
	}
	// The inspector can see a link only as something other than a file.
	if live.Kind == kindOther {
		if link, err := os.Readlink(en.Path); err == nil {
			return linkWords(en.Path, link)
		}
		if notOrdinary(en.Path) {
			return notFileWords(en.Path)
		}
	}
	switch en.Kind {
	case KindFile:
		text := fmt.Sprintf("look first whether %s is a link or a folder. If it is, stop and copy nothing. Otherwise copy %s to %s, with the owner %d:%d and the mode %04o",
			en.Path, saved, en.Path, en.UID, en.GID, shellMode(en.Mode))
		if hasMetadata(en) {
			text += ", and give it its access list and extended attributes from before, which a copy does not bring back"
		}
		return text + "."
	case KindAbsent:
		return "remove " + en.Path + ", which was not there before."
	default:
		return ""
	}
}

// notOrdinary reports whether something other than an ordinary file or a link
// stands at path now, such as a folder.
func notOrdinary(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && !info.Mode().IsRegular() && info.Mode()&fs.ModeSymlink == 0
}

// notFileWords names a target that is no ordinary file now, such as a folder. A copy
// would go into it, and a removal could take what is in it, so there is no step.
func notFileWords(path string) string {
	return path + " is no ordinary file now, for example a folder. wskit gives no step to copy or remove anything there. Decide yourself what belongs at " + path + "."
}

// linkWords names a target that is a link now, and its target. It gives no step to
// copy or edit: either would change the file that the link points to.
func linkWords(path, target string) string {
	return path + " is a link to " + target + " now. wskit gives no step to copy or change anything through it. Decide yourself what belongs at " + path + "."
}

// shellMode is the number that chmod and install use for m.
func shellMode(m fs.FileMode) uint32 {
	n := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		n |= unix.S_ISUID
	}
	if m&fs.ModeSetgid != 0 {
		n |= unix.S_ISGID
	}
	if m&fs.ModeSticky != 0 {
		n |= unix.S_ISVTX
	}
	return n
}

// settingCommander is a provider that knows the shell command for a value.
type settingCommander interface {
	SetCommand(key contract.StateKey, want contract.State) string
}

// settingEditor is a provider with settings that a person changes in an editor,
// because no shell command can do it safely. ByHand is empty for the others.
type settingEditor interface {
	ByHand(key contract.StateKey, want contract.State) string
}

// settingBack is how a person gives a setting of p the value want: with a command,
// or by hand in the words that follow "To go back to how it was before, ".
func settingBack(p contract.StateProvider, key contract.StateKey, want string) (command, byHand string) {
	if c, ok := p.(settingCommander); ok {
		command = c.SetCommand(key, contract.State{Value: want})
	}
	if ed, ok := p.(settingEditor); ok {
		byHand = ed.ByHand(key, contract.State{Value: want})
	}
	return command, byHand
}

// wayBack says how a person gets the version from before.
func wayBack(saved, command, byHand string) string {
	text := ""
	if saved != "" {
		text = "; the version from before is saved at " + saved
	}
	if command != "" {
		text += "\n    To go back to how it was before, and lose what is there now, run: " + command
	}
	if byHand != "" {
		text += "\n    To go back to how it was before, " + byHand
	}
	return text
}

// FilesLeftError names the targets that a restore left alone. The other
// targets are restored and the run is closed.
type FilesLeftError struct {
	Files []LeftFile
	// Kept are whole sentences about new things that their provider lets stay, such as an
	// account with the files of a person.
	Kept []string
	// Checks lists the checks after the restore that did not pass.
	Checks []string
}

func (err *FilesLeftError) Error() string {
	text := ""
	if len(err.Kept) > 0 {
		text = "everything else that the run changed is put back and the run is closed, but this stays:\n  " + strings.Join(err.Kept, "\n  ")
		if len(err.Files) == 0 {
			return text
		}
		text += "\n"
	}
	text += ErrFilesLeft.Error() + ":"
	for _, f := range err.Files {
		text += "\n  " + f.Path + wayBack(f.Saved, f.Command, f.ByHand)
		if f.Why != "" {
			text += ": " + f.Why
		}
	}
	if len(err.Checks) > 0 {
		text += "\nChecks that did not pass afterwards: " + strings.Join(err.Checks, "; ")
	}
	return text
}

func (err *FilesLeftError) Unwrap() error { return ErrFilesLeft }

func (err *FilesLeftError) paths() []string {
	out := make([]string, 0, len(err.Files))
	for _, f := range err.Files {
		out = append(out, f.Path)
	}
	return out
}

// forScope makes the commands of the files work for the person who runs them. The
// files of an administrator part need sudo.
func (err *FilesLeftError) forScope(scope contract.Scope) {
	if err == nil || scope != contract.ScopeRoot {
		return
	}
	// Only a setting has a command, one program. A file has words only (byHandBack).
	for i, f := range err.Files {
		if f.Command != "" {
			err.Files[i].Command = "sudo " + f.Command
		}
	}
}

// orNil returns err as an error, or nil when no target was left.
func (err *FilesLeftError) orNil() error {
	if err == nil || len(err.Files) == 0 && len(err.Kept) == 0 {
		return nil
	}
	return err
}
