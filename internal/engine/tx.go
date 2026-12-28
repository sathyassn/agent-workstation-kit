package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

// State key prefixes for the typed operations, as the contract fakes use.
const (
	keyPackage    = "package:"
	keyService    = "service:"
	keyUserGroup  = "user-group:"
	stateOpPrefix = "state-op-"
	newFileMode   = fs.FileMode(0o600)
	systemPath    = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	// rootPath leaves out /usr/local: on an Intel Mac Homebrew's account owns
	// /usr/local/bin, so a tool found there would run that account's program as root.
	rootPath = "/usr/sbin:/usr/bin:/sbin:/bin"
)

// passEnv is the tool environment allowlist (SPC-001 "Interfaces and
// formats"), passed through when set. PATH is fixed instead.
func passEnv() []string {
	return []string{"HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TERM", "TMPDIR"}
}

// errReporter is a sink that reports a failed event write (TSK-009's event
// log). A step fails closed when it reports one.
type errReporter interface{ Err() error }

// tx is the contract.Tx a unit gets for one apply.
type tx struct {
	e              *Engine
	l              *locks
	desc           contract.Description
	m              *Manifest
	paths          map[string]bool
	keys           map[contract.StateKey]bool
	env            map[string]bool
	protectedPaths map[string]bool
	keptDriftPaths map[string]bool
	log            io.Writer // set before the unit enters a step
	after          *afterLog // the states this run leaves, for a restore
	// staged is set for a root revert and for a step back to a restore point.
	// They compare the targets with their own staged inputs, so lastLook does
	// not apply.
	staged bool
	// partial says that the check at the end of the apply could not look at everything.
	partial bool

	// opMu serialises mutating calls; mu guards the fields below it.
	opMu         sync.Mutex
	mu           sync.Mutex
	rec          *Record
	changes      []contract.AppliedChange
	events       []contract.Event
	droppedNoted map[string]bool
	stateOpSeq   int
	failed       error
}

var (
	_ contract.Tx     = (*tx)(nil)
	_ contract.FileTx = (*tx)(nil)
)

// RunID is the number of the run that this transaction belongs to. A part that
// needs the safety timer compares it with the run that the timer guards.
func (t *tx) RunID() contract.RunID { return t.rec.RunID }

func newTx(e *Engine, l *locks, rec *Record, desc contract.Description, m *Manifest) *tx {
	t := &tx{
		e: e, l: l, rec: rec, desc: desc, m: m,
		paths:        map[string]bool{},
		keys:         map[contract.StateKey]bool{},
		env:          map[string]bool{},
		droppedNoted: map[string]bool{},
		after:        e.newAfter(m),
	}
	t.after.rec.DependsOn = desc.DependsOn
	for _, en := range m.Entries {
		t.paths[en.Path] = true
	}
	for _, k := range desc.OwnedStateKeys {
		t.keys[k] = true
	}
	for _, k := range desc.DeclaredEnv {
		t.env[k] = true
	}
	return t
}

// Changes returns the changes recorded for the receipt.
func (t *tx) Changes() []contract.AppliedChange {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]contract.AppliedChange(nil), t.changes...)
}

// Events returns the events emitted so far.
func (t *tx) Events() []contract.Event {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]contract.Event(nil), t.events...)
}

// sinkErr returns every failure that must stop the step: a failed event
// write and the latched failure (such as ErrEmptinessUnknown), joined. One
// never replaces the other, so a failing event log cannot hide a
// containment that was not proven empty.
func (t *tx) sinkErr() error {
	var sinkErr error
	if r, ok := t.e.opts.Sink.(errReporter); ok {
		if err := r.Err(); err != nil {
			sinkErr = fmt.Errorf("%w: %w", ErrEventLog, err)
		}
	}
	t.mu.Lock()
	failed := t.failed
	t.mu.Unlock()
	return errors.Join(sinkErr, failed)
}

// begin checks that a mutation may start: the target is declared, is not
// protected by an active revert's protected-access closure or drift-keep
// policy, the step is not cancelled, and no earlier event or journal write has
// failed.
func (t *tx) begin(ctx context.Context, path string) (ManifestEntry, error) {
	en, ok := t.m.entry(path)
	if !ok || !t.paths[path] {
		return ManifestEntry{}, &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: path}
	}
	if t.protectedPaths[path] {
		if t.keptDriftPaths[path] {
			return ManifestEntry{}, fmt.Errorf("%w: path %q is preserved by drift-keep policy", ErrDriftFound, path)
		}
		return ManifestEntry{}, fmt.Errorf("%w: path %q is in the protected-access closure", ErrProtectedAccessBroken, path)
	}
	if err := ctx.Err(); err != nil {
		return ManifestEntry{}, fmt.Errorf("tx: %w", err)
	}
	return en, t.sinkErr()
}

// firstLook returns the live target at p, which must be as before the run or as
// the run left it. It comes before the next state is recorded.
func (t *tx) firstLook(p parent, en ManifestEntry) (ManifestEntry, error) {
	if t.unlooked(en) {
		return ManifestEntry{}, nil
	}
	cur, err := t.e.lookAt(p, en.Path)
	if err == nil && !t.after.known(en, cur) {
		err = fmt.Errorf("%w: %q", errEditedMeanwhile, en.Path)
	}
	return cur, err
}

// unlooked is for changes that need no comparison here: staged ones, and the
// run's own created file, which its entry identifies.
func (t *tx) unlooked(en ManifestEntry) bool { return t.staged || en.Kind == KindCreated }

// lastLook compares the live target at p directly before its rename or removal
// with read, what the change was made from, so that a person's edit is not
// replaced. free reports that nothing is at the name.
//
// What is left is the moment between this comparison and the change: no file
// system offers a replace that depends on the content.
func (t *tx) lastLook(p parent, en, read ManifestEntry) (free bool, err error) {
	if t.unlooked(en) {
		return false, nil
	}
	cur, err := t.e.lookAt(p, en.Path)
	if err != nil {
		return false, err
	}
	if !matchesTarget(read, cur) {
		return false, fmt.Errorf("%w: %q", errEditedMeanwhile, en.Path)
	}
	return cur.Kind == KindAbsent, nil
}

// lookLast makes lastLook the last step of a write.
func (t *tx) lookLast(spec *fileSpec, p parent, en, read ManifestEntry) {
	spec.create = new(bool)
	spec.beforeRename = func() (err error) {
		*spec.create, err = t.lastLook(p, en, read)
		return err
	}
}

// remove records the removal of the target at p, looks once more and unlinks.
// A file that holds somebody's edit is never removed.
func (t *tx) remove(p parent, en ManifestEntry) error {
	read, err := t.firstLook(p, en)
	if err != nil {
		return err
	}
	if err := t.after.add(ManifestEntry{Path: en.Path, Kind: KindAbsent}); err != nil {
		return err
	}
	if _, err := t.lastLook(p, en, read); err != nil {
		return err
	}
	if err := unix.Unlinkat(p.fd(), p.name, 0); err != nil {
		return fmt.Errorf("remove %q: %w", en.Path, err)
	}
	if err := t.e.syncDir(p); err != nil {
		return err
	}
	return t.after.place(en.Path)
}

// selfRestorer is a provider whose Restore takes back only what the run made,
// and refuses when somebody has worked with it since. What it is told to write
// is an instruction, such as a list of repositories to clone, so no live value
// can be compared with it.
type selfRestorer interface {
	RestoresOnlyItsOwnWork()
}

// byKey reports whether the values of p are recorded and put back one key at a
// time. The others go back as a whole, from the snapshot. guarded says that the
// run has a safety timer.
func (e *Engine) byKey(p contract.StateProvider, guarded bool) bool {
	_, whole := p.(selfRestorer)
	return !whole && (guarded || e.opts.Scope == contract.ScopeUser)
}

// readSetting returns the value of key. In an administrator part, a key without a
// value reads as "", and writing "" takes the value away. A file that is not there
// is such a key.
func (e *Engine) readSetting(ctx context.Context, p contract.StateProvider, key contract.StateKey) (string, error) {
	live, err := p.Read(ctx, key)
	if e.opts.Scope == contract.ScopeRoot && noValue(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", settingAfter{Provider: p.Name(), Key: key}.label(), err)
	}
	return live.Value, nil
}

func noValue(err error) bool {
	return errors.Is(err, platform.ErrStateKeyNotFound) || errors.Is(err, fs.ErrNotExist)
}

// intermediateStates is an optional provider interface for writes that pass
// through intermediate live states (such as enabling a service before starting
// it), so recovery recognises a cut between steps as the kit's own write.
type intermediateStates interface {
	IntermediateStates(key contract.StateKey, from, to string) []string
}

func intermediateOf(p contract.StateProvider, key contract.StateKey, from, to string) []string {
	if m, ok := p.(intermediateStates); ok {
		return m.IntermediateStates(key, from, to)
	}
	return nil
}

// recordSetting makes the next value of a key durable and then compares the
// key with now, the value that was just read.
func (t *tx) recordSetting(ctx context.Context, p contract.StateProvider, key contract.StateKey, now, next string) error {
	if !t.e.byKey(p, t.after.rec.Guarded) {
		if t.after.rec.Guarded {
			return fmt.Errorf("%w: a take-back cannot return the settings of %q", ErrUndoNotAvailable, p.Name())
		}
		return nil // its undo is not built on this record
	}
	label := settingAfter{Provider: p.Name(), Key: key}.label()
	if last, ok := t.after.lastSetting(label); ok && last != now {
		return fmt.Errorf("%w: %s", errEditedMeanwhile, label)
	}
	if err := t.after.addSetting(p.Name(), key, now, next, intermediateOf(p, key, now, next)); err != nil {
		return err
	}
	live, err := t.e.readSetting(ctx, p, key)
	if err != nil {
		return fmt.Errorf("directly before the write: %w", err)
	}
	if live != now {
		return fmt.Errorf("%w: %s", errEditedMeanwhile, label)
	}
	return nil
}

// takeBack gives key its earlier value now again after the write of failed did
// not succeed. It writes only this key, and only while the key has the value
// failed or a declared intermediate state of that write. Any other value, and
// every other setting of the provider, can be a person's and stays.
func (t *tx) takeBack(ctx context.Context, p contract.StateProvider, key contract.StateKey, now, failed string) error {
	label := settingAfter{Provider: p.Name(), Key: key}.label()
	live, err := t.e.readSetting(ctx, p, key)
	inter := intermediateOf(p, key, now, failed)
	isOwn := live == failed || slices.Contains(inter, live)
	if err == nil && isOwn && live != now {
		// The value afterwards decides: a write that reports a failure can
		// still have changed the setting.
		writeErr := t.e.writeBack(ctx, p, key, live, now)
		if live, err = t.e.readSetting(ctx, p, key); err != nil || live == failed || slices.Contains(inter, live) {
			err = errors.Join(errNotTaken, writeErr, err)
		}
	}
	if err != nil {
		return fmt.Errorf("%w for %q: %w", ErrStateRestoreFailed, key, err)
	}
	if live != now {
		return fmt.Errorf("%w: %s", errEditedMeanwhile, label)
	}
	// The key has its earlier value again, which a second try must find.
	return t.after.dropSetting(label, failed)
}

func (t *tx) record(en ManifestEntry, action contract.ChangeAction, after contract.Digest) {
	ref := contract.BackupRef(string(t.m.RunID) + ":" + en.Path)
	ch := contract.AppliedChange{
		Change: contract.Change{Target: en.Path, Action: action, Before: en.Digest, After: after, Risk: contract.RiskLow},
		Backup: ref,
	}
	var newDrops []string
	t.mu.Lock()
	t.changes = append(t.changes, ch)
	for _, attr := range en.DroppedXattrs {
		key := en.Path + "\x00" + attr
		if t.droppedNoted[key] {
			continue
		}
		t.droppedNoted[key] = true
		newDrops = append(newDrops, attr)
		t.changes = append(t.changes, contract.AppliedChange{
			Change: contract.Change{
				Target: en.Path + "#xattr:" + attr,
				Action: contract.ActionRemove,
				Risk:   contract.RiskMedium,
			},
			Backup: ref,
		})
	}
	t.mu.Unlock()
	t.Emit(contract.Event{Kind: contract.EventChange, Data: map[contract.DataKey]string{
		contract.DataPath: en.Path, contract.DataAction: string(action), contract.DataDigest: string(after),
	}})
	if len(newDrops) > 0 {
		t.Emit(contract.Event{
			Kind: contract.EventWarning,
			Text: fmt.Sprintf("replaced %s: dropped OS-protected extended attribute %s (per-app grant cannot be re-set)", en.Path, strings.Join(newDrops, ", ")),
			Data: map[contract.DataKey]string{
				contract.DataPath:   en.Path,
				contract.DataAction: string(action),
			},
		})
	}
	t.e.fault(PointMutation)
}

// WriteFile replaces path with data atomically.
func (t *tx) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	if t.e.isClient() && owner.UID != -1 && owner.UID != os.Geteuid() {
		return ErrClientScope
	}
	t.opMu.Lock()
	defer t.opMu.Unlock()
	en, err := t.begin(ctx, path)
	if err != nil {
		return err
	}
	p, err := t.e.openParent(t.e.real(path))
	if err != nil {
		return err
	}
	defer p.close()
	if err := p.refuseUnsafeTarget(); err != nil {
		return err
	}
	read, err := t.firstLook(p, en)
	if err != nil {
		return err
	}
	spec := fileSpec{run: t.m.RunID, data: data, perm: perm, owner: &owner}
	t.after.track(&spec, path)
	t.lookLast(&spec, p, en, read)
	if err := t.e.atomicWriteAt(p, spec); err != nil {
		return err
	}
	action := contract.ActionReplace
	if en.Kind == KindAbsent {
		action = contract.ActionCreate
	}
	t.record(en, action, digest(data))
	return nil
}

// EnsureBlock puts block b into path, keeping everything outside it.
func (t *tx) EnsureBlock(ctx context.Context, path string, b contract.ManagedBlock) error {
	return t.editBlock(ctx, path, func(s string) (string, error) { return ensureBlock(s, b) })
}

// RemoveBlock removes block id from path, keeping everything outside it.
func (t *tx) RemoveBlock(ctx context.Context, path string, id contract.BlockID) error {
	return t.editBlock(ctx, path, func(s string) (string, error) { return removeBlock(s, id) })
}

func (t *tx) editBlock(ctx context.Context, path string, edit func(string) (string, error)) error {
	return t.editFile(ctx, path, false, func(cur []byte, _ ManifestEntry) ([]byte, error) {
		next, err := edit(string(cur))
		if next == string(cur) {
			return cur, err
		}
		return []byte(next), err
	})
}

// ReplaceFile applies an approved file change while preserving existing metadata.
func (t *tx) ReplaceFile(ctx context.Context, path string, before contract.Digest, data []byte) error {
	return t.editFile(ctx, path, data != nil, func(cur []byte, en ManifestEntry) ([]byte, error) {
		var live contract.Digest
		if cur != nil {
			live = digest(cur)
		}
		if before != live || before != en.Digest {
			return nil, ErrTargetChanged
		}
		return data, nil
	})
}

func (t *tx) editFile(
	ctx context.Context, path string, createParents bool, edit func([]byte, ManifestEntry) ([]byte, error),
) error {
	t.opMu.Lock()
	defer t.opMu.Unlock()
	en, err := t.begin(ctx, path)
	if err != nil {
		return err
	}
	real := t.e.real(path)
	p, err := t.e.openParent(real)
	if errors.Is(err, fs.ErrNotExist) {
		next, editErr := edit(nil, en)
		if editErr != nil {
			return fmt.Errorf("edit %q: %w", path, editErr)
		}
		if next == nil {
			return nil
		}
		if createParents {
			if err := t.e.createTargetParents(filepath.Dir(real)); err != nil {
				return err
			}
			p, err = t.e.openParent(real)
		}
	}
	if err != nil {
		return err
	}
	defer p.close()
	cur, spec, err := t.readEditableFile(p)
	if err != nil {
		return err
	}
	next, err := edit(cur, en)
	if err != nil {
		return fmt.Errorf("edit %q: %w", path, err)
	}
	if (next == nil) == (cur == nil) && bytes.Equal(next, cur) {
		return nil
	}
	read := currentEntry(path, cur, spec)
	if next == nil {
		if err := t.remove(p, en); err != nil {
			return err
		}
		t.record(en, contract.ActionRemove, "")
		return nil
	}
	spec.data = next
	if !t.after.known(en, read) {
		// The file holds somebody's edit made since the backup, and so will
		// the result. With this mark a restore keeps it, and an undo names it.
		if err := t.after.markLeft(path); err != nil {
			return err
		}
	}
	t.after.track(&spec, path)
	t.lookLast(&spec, p, en, read)
	if err := t.e.atomicWriteAt(p, spec); err != nil {
		return err
	}
	action := contract.ActionReplace
	if cur == nil && createParents {
		action = contract.ActionCreate
	}
	t.record(en, action, digest(next))
	return nil
}

// currentEntry describes what readEditableFile read from path.
func currentEntry(path string, cur []byte, spec fileSpec) ManifestEntry {
	if spec.owner == nil || spec.meta == nil {
		return ManifestEntry{Path: path, Kind: KindAbsent}
	}
	return ManifestEntry{
		Path: path, Kind: KindFile, Mode: spec.perm, UID: spec.owner.UID, GID: spec.owner.GID, Digest: digest(cur),
		XattrsStatus: spec.meta.XattrsStatus, Xattrs: spec.meta.Xattrs, ACLStatus: spec.meta.ACLStatus, ACL: spec.meta.ACL,
	}
}

func (t *tx) readEditableFile(p parent) ([]byte, fileSpec, error) {
	spec := fileSpec{run: t.m.RunID, perm: newFileMode}
	st, err := p.lstat()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, spec, nil
	case err != nil:
		return nil, spec, err
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return nil, spec, fmt.Errorf("%w: %q is not a regular file", ErrUnsupportedTarget, p.path())
	}
	f, fst, err := p.openChecked(st)
	if err != nil {
		return nil, spec, err
	}
	defer func() { _ = f.Close() }()
	if fst.Nlink > 1 {
		return nil, spec, fmt.Errorf("%w: %q has %d links", ErrHardLinkTarget, p.path(), fst.Nlink)
	}
	if err := t.e.checkPackageDBStat(fst, p.path()); err != nil {
		return nil, spec, err
	}
	spec.perm = unixMode(fst)
	spec.owner = &contract.Owner{UID: int(fst.Uid), GID: int(fst.Gid)}
	meta, err := t.e.meta().Read(f)
	if err != nil {
		return nil, spec, fmt.Errorf("read metadata of %q: %w", p.path(), err)
	}
	spec.meta = &meta
	cur, err := io.ReadAll(f)
	if err != nil {
		return nil, spec, fmt.Errorf("read %q: %w", p.path(), err)
	}
	if int64(len(cur)) != fst.Size {
		return nil, spec, fmt.Errorf("%w: %q size changed during read", ErrTargetChanged, p.path())
	}
	return cur, spec, nil
}

// Backup returns the raw bytes of a prior journal state backup identified by
// ref ("<runID>:<fileName>") for a unit's Revert step. Invalid run IDs or
// relative/traversal file names are refused.
func (t *tx) Backup(ref contract.BackupRef) ([]byte, bool) {
	runID, fileName, ok := strings.Cut(string(ref), ":")
	if !ok || fileName == "" || fileName == "." || fileName == ".." || strings.ContainsAny(fileName, "/\\") {
		return nil, false
	}
	if platform.ValidateRunID(contract.RunID(runID)) != nil {
		return nil, false
	}
	data, err := readFileAt(filepath.Join(t.e.backupDir(contract.RunID(runID)), fileName))
	if err != nil {
		return nil, false
	}
	return data, true
}

// ReadBackup exposes only declared file backups of a verified run of this unit.
func (t *tx) ReadBackup(ctx context.Context, id contract.RunID, path string) ([]byte, error) {
	if _, err := t.begin(ctx, path); err != nil {
		return nil, err
	}
	return t.e.readVerifiedBackup(t.desc.Unit, id, path)
}

// Remove deletes path. A missing path is no change.
func (t *tx) Remove(ctx context.Context, path string) error {
	t.opMu.Lock()
	defer t.opMu.Unlock()
	en, err := t.begin(ctx, path)
	if err != nil {
		return err
	}
	p, err := t.e.openParent(t.e.real(path))
	if err != nil {
		return err
	}
	defer p.close()
	if _, err := p.lstat(); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := p.refuseUnsafeTarget(); err != nil {
		return err
	}
	if err := t.remove(p, en); err != nil {
		return err
	}
	t.record(en, contract.ActionRemove, "")
	return nil
}

// sameProvider reports whether a and b refer to the exact same provider
// instance without panicking on uncomparable concrete types.
func sameProvider(a, b contract.StateProvider) bool {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if !va.IsValid() || !vb.IsValid() || va.Type() != vb.Type() || !va.Type().Comparable() {
		return false
	}
	return a == b
}

// SetState updates one declared state key through p in SPC-001's exact order:
// refuse an undeclared key or unregistered provider before any provider call,
// take a Snapshot as the durable backup, call Write, and only then record the
// receipt row. After a failed Write a root run restores the snapshot, and a
// user run gives only this key its earlier value again (see takeBack). Both use
// an uncancelled, bounded context and record no receipt row; a failure of it is
// joined as ErrStateRestoreFailed. One lock covers the whole sequence.
func (t *tx) SetState(ctx context.Context, p contract.StateProvider, key contract.StateKey, want contract.State) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("set state %q: %w", key, err)
	}
	if p == nil {
		return ErrNilStateProvider
	}
	t.opMu.Lock()
	defer t.opMu.Unlock()
	if !t.keys[key] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	name := p.Name()
	reg, ok := t.e.lookupProvider(name)
	if !ok || !sameProvider(reg, p) {
		return fmt.Errorf("%w: %q", ErrUnregisteredProvider, name)
	}
	target := string(name) + ":" + string(key)
	return t.setStateLocked(ctx, p, key, target, want, contract.ActionSet, contract.RiskMedium)
}

func (t *tx) setStateLocked(
	ctx context.Context,
	p contract.StateProvider,
	key contract.StateKey,
	target string,
	want contract.State,
	action contract.ChangeAction,
	risk contract.Risk,
) error {
	if !t.keys[key] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("set state %q: %w", key, err)
	}
	if err := t.sinkErr(); err != nil {
		return err
	}
	name := p.Name()
	snap, err := p.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("snapshot %s before set state %q: %w", name, key, err)
	}
	if snap.Provider != name {
		return fmt.Errorf("%w: provider %q returned snapshot for %q", platform.ErrSnapshotProviderMismatch, name, snap.Provider)
	}

	var before contract.Digest
	prev, readErr := p.Read(ctx, key)
	switch {
	case readErr == nil:
		before = digest([]byte(prev.Value))
	case noValue(readErr):
		// Key absent before this write; before digest stays empty.
		if t.e.opts.Scope == contract.ScopeUser {
			return fmt.Errorf("%w: %s has no value yet, and the journal could not take it back", platform.ErrStateKeyNotFound, target)
		}
	default:
		return fmt.Errorf("read %s key %q before write: %w", name, key, readErr)
	}

	t.stateOpSeq++
	fileName := stateOpPrefix + strconv.Itoa(t.stateOpSeq)
	dir := t.e.backupDir(t.m.RunID)
	if err := t.e.atomicWrite(filepath.Join(dir, fileName), fileSpec{data: snap.Data, perm: 0o600}); err != nil {
		return err
	}
	if !t.m.hasState(name) {
		t.m.States = append(t.m.States, ManifestState{
			Provider: name,
			Digest:   digest(snap.Data),
			Data:     fileName,
		})
		if err := t.e.writeJSON(filepath.Join(dir, manifestFile), t.m); err != nil {
			return err
		}
	}

	t.e.fault(PointStateBackup)

	if readErr == nil || t.after.rec.Guarded { // prev is empty for a key without a value
		if err := t.recordSetting(ctx, p, key, prev.Value, want.Value); err != nil {
			return err
		}
	}
	pkgTxn := name == contract.ProviderPackages
	writeCtx := platform.WithCommandRunner(ctx, t.containedRunner(pkgTxn))
	if err := p.Write(writeCtx, key, want); err != nil {
		writeErr := fmt.Errorf("write state %q: %w", key, err)
		if sinkErr := t.sinkErr(); errors.Is(sinkErr, ErrEmptinessUnknown) {
			return errors.Join(writeErr, sinkErr)
		}
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.e.opts.StateRestoreTimeout)
		defer cancel()
		restoreCtx = platform.WithCommandRunner(restoreCtx, t.containedRunner(pkgTxn))
		if t.e.byKey(p, t.after.rec.Guarded) {
			return errors.Join(writeErr, t.takeBack(restoreCtx, p, key, prev.Value, want.Value))
		}
		if restoreErr := p.Restore(restoreCtx, snap); restoreErr != nil {
			return errors.Join(writeErr, fmt.Errorf("%w for %q: %w", ErrStateRestoreFailed, key, restoreErr))
		}
		return writeErr
	}
	if sinkErr := t.sinkErr(); sinkErr != nil {
		return sinkErr
	}
	if err := t.after.place(settingAfter{Provider: name, Key: key}.label()); err != nil {
		return err
	}
	t.e.fault(PointStateWrite)

	ref := contract.BackupRef(string(t.m.RunID) + ":" + fileName)
	after := digest([]byte(want.Value))
	ch := contract.AppliedChange{
		Change: contract.Change{
			Target: target,
			Action: action,
			Before: before,
			After:  after,
			Risk:   risk,
		},
		Backup: ref,
	}
	t.mu.Lock()
	t.changes = append(t.changes, ch)
	t.mu.Unlock()
	t.Emit(contract.Event{Kind: contract.EventChange, Data: map[contract.DataKey]string{
		contract.DataPath: target, contract.DataAction: string(action), contract.DataDigest: string(after),
	}})
	t.e.fault(PointMutation)
	return nil
}

// containedCommandRunner adapts the engine's recorded containment to
// platform.CommandRunner so OS commands run by a StateProvider during SetState
// or recovery Restore are tracked in the intent record and drained before any
// subsequent restore.
type containedCommandRunner struct {
	e       *Engine
	l       *locks
	rec     *Record
	pkgTxn  bool
	log     io.Writer
	lock    *sync.Mutex // serialises commands when Verify calls the runner directly
	onFail  func(error)
	sinkErr func() error
	emit    func(contract.Event)
	// mu guards rec when invoked from a tx; nil during single-threaded recovery.
	mu *sync.Mutex
	// watch, when set, is called before the command; the function it returns
	// records what the command changed at declared paths.
	watch func() func() error
}

func (e *Engine) containedStateRunner(
	l *locks,
	rec *Record,
	pkgTxn bool,
	log io.Writer,
	onFail func(error),
	sinkErr func() error,
	emit func(contract.Event),
) containedCommandRunner {
	return containedCommandRunner{
		e: e, l: l, rec: rec, pkgTxn: pkgTxn, log: log,
		onFail: onFail, sinkErr: sinkErr, emit: emit,
	}
}

func (t *tx) containedRunner(pkgTxn bool) containedCommandRunner {
	return containedCommandRunner{
		e: t.e, l: t.l, rec: t.rec, pkgTxn: pkgTxn,
		onFail: t.fail, sinkErr: t.sinkErr, emit: t.Emit, mu: &t.mu, log: t.log,
		watch: t.watchTargets,
	}
}

// watchTargets returns a function that records what a command, started after
// this call, changed at declared paths.
func (t *tx) watchTargets() func() error { return t.after.watch(t.m) }

func (r containedCommandRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	if r.lock != nil {
		r.lock.Lock()
		defer r.lock.Unlock()
	}
	if len(spec.Argv) == 0 {
		return platform.ExecResult{}, platform.ErrCommandEmpty
	}
	if err := ctx.Err(); err != nil {
		return platform.ExecResult{}, fmt.Errorf("state command %s: %w", spec.Argv[0], err)
	}
	if r.sinkErr != nil {
		if err := r.sinkErr(); err != nil {
			return platform.ExecResult{}, err
		}
	}
	var outBuf, errBuf platform.SyncBuffer
	changed := func() error { return nil }
	if r.watch != nil {
		changed = r.watch()
	}
	res, err := r.e.runContained(ctx, r.l, r.rec, r.mu, spec.Argv, spec.Env, spec.Dir, 0, r.pkgTxn, &outBuf, &errBuf, r.onFail, r.sinkErr, r.emit, r.log)
	if recErr := changed(); recErr != nil {
		err = errors.Join(err, recErr)
	}
	return platform.ExecResult{
		ExitCode: res.ExitCode,
		Stdout:   outBuf.String(),
		Stderr:   errBuf.String(),
		Duration: res.Duration,
	}, err
}

// Run starts c inside a new containment of this run. The containment name is
// durable in the record before the tool starts, and the tool's identity
// after the launch acknowledgement. A package-manager transaction runs with
// a context that neither cancel nor its timeout can end.
func (t *tx) Run(ctx context.Context, c contract.Command) (contract.CommandResult, error) {
	if t.e.isClient() && c.PackageTransaction {
		return contract.CommandResult{}, ErrClientScope
	}
	for _, k := range c.EnvKeys {
		if !t.env[k] {
			return contract.CommandResult{}, &contract.UndeclaredTargetError{Kind: contract.TargetEnvKey, Target: k}
		}
		if platform.ForbiddenEnvKey(k) {
			return contract.CommandResult{}, fmt.Errorf("%w: declared key %s (LD_*, DYLD_* and SYSTEMD_* are refused)", platform.ErrForbiddenEnv, k)
		}
	}
	if len(c.Argv) == 0 {
		return contract.CommandResult{}, platform.ErrCommandEmpty
	}
	t.opMu.Lock()
	defer t.opMu.Unlock()
	if err := ctx.Err(); err != nil {
		return contract.CommandResult{}, fmt.Errorf("run: %w", err)
	}
	if err := t.sinkErr(); err != nil {
		return contract.CommandResult{}, err
	}
	changed := t.watchTargets()
	res, err := t.e.runContained(ctx, t.l, t.rec, &t.mu, c.Argv, t.toolEnv(c.EnvKeys), c.Dir, c.Timeout, c.PackageTransaction, nil, nil, t.fail, t.sinkErr, t.Emit, t.log)
	if recErr := changed(); recErr != nil {
		err = errors.Join(err, recErr)
	}
	return res, err
}

func (e *Engine) nextCmdSeq(rec *Record, mu *sync.Mutex) int {
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	rec.CmdSeq++
	return rec.CmdSeq
}

func (e *Engine) setRecordCommand(ctx context.Context, l *locks, rec *Record, mu *sync.Mutex, cmd *CommandRecord) error {
	var snap Record
	if mu != nil {
		mu.Lock()
		rec.Command = cmd
		snap = *rec
		mu.Unlock()
	} else {
		rec.Command = cmd
		snap = *rec
	}
	return l.withJournal(ctx, func() error { return e.writeRecord(&snap) })
}

func (e *Engine) runContained(
	ctx context.Context,
	l *locks,
	rec *Record,
	mu *sync.Mutex,
	argv, env []string,
	dir string,
	timeout time.Duration,
	pkgTxn bool,
	output, stderr io.Writer,
	onFail func(error),
	sinkErr func() error,
	emit func(contract.Event),
	log io.Writer,
) (contract.CommandResult, error) {
	bk := context.WithoutCancel(ctx)
	seq := e.nextCmdSeq(rec, mu)
	name, err := e.opts.Containment.NameFor(rec.RunID, seq)
	if err != nil {
		return contract.CommandResult{}, fmt.Errorf("containment name: %w", err)
	}
	if err := e.setRecordCommand(bk, l, rec, mu, &CommandRecord{Name: name, PackageTransaction: pkgTxn}); err != nil {
		return contract.CommandResult{}, err
	}
	e.fault(PointLaunch)

	var sup platform.ProcessIdentity
	runCtx, cancel := ctx, context.CancelFunc(func() {})
	switch {
	case pkgTxn:
		// Waited for, never killed: no cancel, grace or timeout ends it.
		runCtx = bk
	case timeout > 0:
		runCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	if emit != nil {
		emit(contract.Event{Kind: contract.EventCommand, Data: map[contract.DataKey]string{contract.DataArgv0: argv[0]}})
	}
	var stdoutLog, stderrLog *redact.Writer
	if log != nil {
		shared := &commandLog{dst: log}
		stdoutLog, stderrLog = redact.NewWriter(shared), redact.NewWriter(shared)
		output, stderr = commandOutput(output, stdoutLog), commandOutput(stderr, stderrLog)
	}
	res, err := e.opts.Containment.Run(runCtx, platform.LaunchSpec{
		Name: name, Scope: e.opts.Scope, Argv: argv, Env: env, Dir: dir,
		PackageTransaction: pkgTxn, Output: output, Stderr: stderr,
	}, func(ack platform.LaunchAck) error {
		// The supervisor waits at its gate until this is durable.
		sup = ack.Supervisor
		if err := e.setRecordCommand(bk, l, rec, mu, &CommandRecord{Name: name, PackageTransaction: pkgTxn, Supervisor: sup}); err != nil {
			return err
		}
		e.fault(PointLaunchAck)
		return nil
	})
	if stdoutLog != nil {
		if logErr := errors.Join(stdoutLog.Close(), stderrLog.Close()); logErr != nil {
			logErr = fmt.Errorf("%w: %w", ErrToolLog, logErr)
			if onFail != nil {
				onFail(logErr)
			}
			err = errors.Join(err, logErr)
		}
	}
	e.fault(PointCommandDone)
	if err != nil && pkgTxn {
		err = fmt.Errorf("%w: %w", errPackageCommand, err)
	}
	if err != nil {
		err = fmt.Errorf("run %s: %w", argv[0], err)
	}
	// Prove the containment empty before moving on, whether the tool
	// succeeded, failed or was cancelled: a tool can leave descendants.
	// A package transaction's containment is only waited for.
	if emptyErr := e.empty(bk, name, sup, pkgTxn, 0); emptyErr != nil {
		blocked := fmt.Errorf("%w: command %s: %w", ErrEmptinessUnknown, argv[0], emptyErr)
		if onFail != nil {
			onFail(blocked)
		}
		return res, errors.Join(err, blocked)
	}
	if markErr := e.setRecordCommand(bk, l, rec, mu, &CommandRecord{Name: name, PackageTransaction: pkgTxn, Supervisor: sup, Finished: true}); markErr != nil {
		if onFail != nil {
			onFail(markErr)
		}
		return res, errors.Join(err, markErr)
	}
	e.fault(PointCommandEmptied)
	if err == nil && runCtx.Err() != nil {
		err = fmt.Errorf("run %s: %w", argv[0], runCtx.Err())
	}
	if sinkErr != nil {
		if failErr := sinkErr(); failErr != nil {
			err = errors.Join(err, failErr)
		}
	}
	if emit != nil {
		emit(contract.Event{Kind: contract.EventCommand, Data: map[contract.DataKey]string{
			contract.DataArgv0: argv[0], contract.DataExitCode: strconv.Itoa(res.ExitCode),
		}})
	}
	return res, err
}

// commandOutput preserves the raw stream only for in-process state providers.
func commandOutput(raw, log io.Writer) io.Writer {
	if raw == nil {
		return log
	}
	return io.MultiWriter(raw, log)
}

func (t *tx) fail(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failed == nil {
		t.failed = err
	} else if errors.Is(err, ErrEmptinessUnknown) && !errors.Is(t.failed, ErrEmptinessUnknown) {
		t.failed = errors.Join(t.failed, err)
	}
}

func (t *tx) toolEnv(keys []string) []string {
	path := systemPath
	if t.desc.Scope == contract.ScopeRoot || (t.e.opts.isRoot != nil && t.e.opts.isRoot()) {
		path = rootPath
	}
	env := []string{"PATH=" + path}
	if runtime.GOOS == "linux" {
		env = append(env, "DEBIAN_FRONTEND=noninteractive")
	}
	for _, k := range append(passEnv(), keys...) {
		if v, ok := t.e.opts.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// Emit numbers e, stamps it with the run, and delivers it. Progress events
// never wait on a slow non-progress log write (SPC-001 "Events").
func (t *tx) Emit(ev contract.Event) {
	if ev.Time.IsZero() {
		ev.Time = t.e.opts.Now().UTC()
	}
	ev.RunID, ev.Unit = t.m.RunID, t.desc.Unit
	if ev.Step == "" {
		ev.Step = t.rec.Step
		if ev.Step == "" {
			ev.Step = contract.StepApply
		}
	}
	ev = t.e.deliver(ev)
	t.mu.Lock()
	t.events = append(t.events, ev)
	t.mu.Unlock()
}

// RenderTemplate is not provided yet; the path check still runs first.
func (t *tx) RenderTemplate(ctx context.Context, path string, _ contract.TemplateID, _ contract.TemplateVars, _ fs.FileMode, _ contract.Owner) error {
	if _, err := t.begin(ctx, path); err != nil {
		return err
	}
	return fmt.Errorf("%w: RenderTemplate", ErrUnsupported)
}

// Package changes one declared package through the registered packages
// StateProvider (package manager only, never package-database files).
func (t *tx) Package(ctx context.Context, want contract.PackageState) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("package %q: %w", want.Name, err)
	}
	key := contract.StateKey(keyPackage + want.Name)
	t.opMu.Lock()
	defer t.opMu.Unlock()
	if !t.keys[key] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	p, ok := t.e.lookupProvider(contract.ProviderPackages)
	if !ok {
		return fmt.Errorf("%w: state key %q", ErrUnsupported, key)
	}
	raw, err := json.Marshal(want)
	if err != nil {
		return fmt.Errorf("encode package %q: %w", want.Name, err)
	}
	action := contract.ActionCreate
	if !want.Present {
		action = contract.ActionRemove
	}
	return t.setStateLocked(ctx, p, key, string(key), contract.State{Value: string(raw)}, action, contract.RiskLow)
}

// Service is not provided yet; the declared-key check still runs first.
func (t *tx) Service(ctx context.Context, want contract.ServiceState) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("service %q: %w", want.Name, err)
	}
	key := contract.StateKey(keyService + want.Name)
	t.opMu.Lock()
	defer t.opMu.Unlock()
	if !t.keys[key] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	return fmt.Errorf("%w: state key %q", ErrUnsupported, key)
}

// UserGroup is not provided yet; the declared-key check still runs first.
func (t *tx) UserGroup(ctx context.Context, want contract.UserGroupState) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("user-group %s:%s: %w", want.User, want.Group, err)
	}
	key := contract.StateKey(keyUserGroup + want.User + ":" + want.Group)
	t.opMu.Lock()
	defer t.opMu.Unlock()
	if !t.keys[key] {
		return &contract.UndeclaredTargetError{Kind: contract.TargetStateKey, Target: string(key)}
	}
	return fmt.Errorf("%w: state key %q", ErrUnsupported, key)
}

// Check is not provided yet.
func (t *tx) Check(_ context.Context, c contract.CheckSpec) (contract.CheckResult, error) {
	return contract.CheckResult{Name: c.Name}, fmt.Errorf("%w: Check", ErrUnsupported)
}

// RecordCreatedFile durably records a file proven created via a no-replace
// operation in the run's backup manifest so rollback and crash recovery only
// ever unlink that exact file identity. When tempName is non-empty, rollback
// also tracks that staging link in the same parent directory across a crash
// between Linkat and temp cleanup without weakening foreign-link protection (B6, M9).
func (t *tx) RecordCreatedFile(ctx context.Context, path, tempName string, parentDev, parentIno, fileDev, fileIno uint64, size int64, sum contract.Digest) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("record created file %q: %w", path, err)
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("%w: created file path %q must be absolute", ErrInvalidOptions, path)
	}
	if !validCreatedTempName(tempName, filepath.Base(clean)) {
		return fmt.Errorf("%w: invalid created file temp name %q", ErrInvalidOptions, tempName)
	}
	if isPackageDBPath(clean) {
		return fmt.Errorf("%w: %q", ErrPackageDBPath, clean)
	}
	t.opMu.Lock()
	defer t.opMu.Unlock()
	if err := t.sinkErr(); err != nil {
		return err
	}
	en := ManifestEntry{
		Path:      clean,
		Kind:      KindCreated,
		ParentDev: parentDev,
		ParentIno: parentIno,
		FileDev:   fileDev,
		FileIno:   fileIno,
		Size:      size,
		Digest:    sum,
		TempName:  tempName,
	}
	replaced := false
	for i := range t.m.Entries {
		if t.m.Entries[i].Path == clean && t.m.Entries[i].Kind == KindCreated {
			t.m.Entries[i] = en
			replaced = true
			break
		}
	}
	if !replaced {
		t.m.Entries = append(t.m.Entries, en)
	}
	dir := t.e.backupDir(t.m.RunID)
	return t.e.writeJSON(filepath.Join(dir, manifestFile), t.m)
}

// UnrecordCreatedFile removes a previously recorded KindCreated entry from the
// manifest when a no-replace link lost a race (EEXIST) and did not create path.
func (t *tx) UnrecordCreatedFile(ctx context.Context, path string, fileDev, fileIno uint64) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("unrecord created file %q: %w", path, err)
	}
	clean := filepath.Clean(path)
	t.opMu.Lock()
	defer t.opMu.Unlock()
	filtered := t.m.Entries[:0]
	changed := false
	for _, en := range t.m.Entries {
		if en.Path == clean && en.Kind == KindCreated && en.FileDev == fileDev && en.FileIno == fileIno {
			changed = true
			continue
		}
		filtered = append(filtered, en)
	}
	t.m.Entries = filtered
	if !changed {
		return nil
	}
	dir := t.e.backupDir(t.m.RunID)
	return t.e.writeJSON(filepath.Join(dir, manifestFile), t.m)
}

// CompletedSteps returns a copy of the durable completed step names recorded on
// the active journal record (SPC-001 lines 192-198).
func (t *tx) CompletedSteps() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.rec.CompletedSteps)
}

// CompleteStep durably appends step to the journal record's completed steps
// under the journal lock so an interrupted revert resumes at the first
// incomplete step (SPC-001 lines 192-198).
func (t *tx) CompleteStep(ctx context.Context, step string) error {
	if step == "" {
		return nil
	}
	t.opMu.Lock()
	defer t.opMu.Unlock()
	if err := t.sinkErr(); err != nil {
		return err
	}
	t.mu.Lock()
	if slices.Contains(t.rec.CompletedSteps, step) {
		t.mu.Unlock()
		return nil
	}
	t.rec.CompletedSteps = append(t.rec.CompletedSteps, step)
	snap := *t.rec
	snap.CompletedSteps = slices.Clone(t.rec.CompletedSteps)
	t.mu.Unlock()
	bk := context.WithoutCancel(ctx)
	if err := t.l.withJournal(bk, func() error { return t.e.writeRecord(&snap) }); err != nil {
		t.fail(err)
		return err
	}
	t.e.fault(PointMutation)
	return nil
}
