package managed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// setMark stands before a value on its way through the engine. Without it, an
// empty value and no value would be the same text.
const setMark = "="

// Some systems return from a write before the value can be read. scutil reads two of
// the names of a Mac from a store that macOS brings up to date a moment later.
const (
	lookFor   = 5 * time.Second
	lookEvery = 250 * time.Millisecond
)

// value is a setting or a file as it is, or as it shall be. No value and an empty
// value are two things.
type value struct {
	set  bool
	text string
}

func (v value) encode() string {
	if !v.set {
		return ""
	}
	return setMark + v.text
}

func decodeValue(text string) (value, error) {
	if text == "" {
		return value{}, nil
	}
	rest, ok := strings.CutPrefix(text, setMark)
	if !ok {
		return value{}, fmt.Errorf("%w: a value starts with %q", platform.ErrInvalidStateValue, setMark)
	}
	return value{set: true, text: rest}, nil
}

// digest is "" for no value.
func (v value) digest() contract.Digest {
	if !v.set {
		return ""
	}
	return digest([]byte(v.encode()))
}

func (v value) String() string {
	switch {
	case !v.set:
		return "no value"
	case v.text == "":
		return "an empty value"
	default:
		return v.text
	}
}

// MarshalJSON writes no value as null.
func (v value) MarshalJSON() ([]byte, error) {
	if !v.set {
		return []byte("null"), nil
	}
	data, err := json.Marshal(v.text)
	if err != nil {
		return nil, fmt.Errorf("encode a value: %w", err)
	}
	return data, nil
}

// UnmarshalJSON reads null as no value.
func (v *value) UnmarshalJSON(data []byte) error {
	*v = value{}
	if bytes.Equal(data, []byte("null")) {
		return nil
	}
	if err := json.Unmarshal(data, &v.text); err != nil {
		return fmt.Errorf("decode a value: %w", err)
	}
	v.set = true
	return nil
}

// step is one write of a run: key goes from one value to the next.
type step struct {
	store    *store
	key      contract.StateKey
	from, to value
}

// plannedKey is a key that a run writes, and the digest of every value that the
// run gives it.
type plannedKey struct {
	Key    contract.StateKey `json:"key"`
	Before value             `json:"before"`
	Writes []contract.Digest `json:"writes"`
}

// snapshot is the state of the keys that a run writes, in the order of the
// writes. The engine keeps it before the first write, so another process can
// tell what the run wrote from what a person did.
type snapshot struct {
	Keys []plannedKey `json:"keys"`
	// Token is the one of the new files of the run.
	Token string `json:"token,omitempty"`
}

// store stands between the engine and one provider. It knows what the run writes.
// So it compares each value with the expected one directly before the write, and
// it puts a value back only while that value is the work of the run. A provider
// that restored everything would undo what a person did in the meantime.
type store struct {
	inner values
	// owns says whether a key belongs to the part. Another part can use a provider
	// with the same name, so its snapshots look the same.
	owns func(contract.StateKey) bool

	// fileStays is Options.FileStays for the store of files, or nil.
	fileStays func(ctx context.Context, path string) (string, error)

	mu      sync.Mutex
	planned []plannedKey
	expect  map[contract.StateKey]contract.Digest
}

var _ contract.StateProvider = (*store)(nil)

// values are the methods of a contract.StateProvider that a store uses.
type values interface {
	Name() contract.StateProviderName
	Read(ctx context.Context, key contract.StateKey) (contract.State, error)
}

func newStore(p values, owns func(contract.StateKey) bool) *store {
	return &store{inner: p, owns: owns, expect: map[contract.StateKey]contract.Digest{}}
}

// comparer is a provider that compares and writes in one go.
type comparer interface {
	writeIf(ctx context.Context, key contract.StateKey, next value, was contract.Digest) error
}

// Name is the name of the provider.
func (s *store) Name() contract.StateProviderName { return s.inner.Name() }

// begin says what the run is about to write.
func (s *store) begin(steps []step) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.planned = nil
	for _, st := range steps {
		if st.store != s {
			continue
		}
		i := slices.IndexFunc(s.planned, func(k plannedKey) bool { return k.Key == st.key })
		if i < 0 {
			i = len(s.planned)
			s.planned = append(s.planned, plannedKey{Key: st.key})
		}
		s.planned[i].Writes = append(s.planned[i].Writes, st.to.digest())
		if m, ok := s.inner.(intermediateProvider); ok {
			for _, inter := range m.IntermediateStates(st.key, st.from.text, st.to.text) {
				s.planned[i].Writes = append(s.planned[i].Writes, (value{set: true, text: inter}).digest())
			}
		}
	}
}

// keys are the keys that the run writes.
func (s *store) keys() []contract.StateKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]contract.StateKey, 0, len(s.planned))
	for _, k := range s.planned {
		out = append(out, k.Key)
	}
	return out
}

// now reads a key. A key that the provider does not know is an error, because
// the part was put together for another provider or another machine.
func (s *store) now(ctx context.Context, key contract.StateKey) (value, error) {
	st, err := s.inner.Read(ctx, key)
	switch {
	case errors.Is(err, platform.ErrStateNotSet):
		return value{}, nil
	case errors.Is(err, platform.ErrStateKeyNotFound):
		return value{}, fmt.Errorf("%w: %s does not know the setting %s", ErrPart, s.Name(), key)
	case err != nil:
		return value{}, fmt.Errorf("read %s: %w", key, err)
	}
	return value{set: true, text: st.Value}, nil
}

// Read returns the value for the engine.
func (s *store) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	v, err := s.now(ctx, key)
	if err != nil {
		return contract.State{}, err
	}
	if !v.set {
		return contract.State{}, fmt.Errorf("%s: %w", key, platform.ErrStateNotSet)
	}
	return contract.State{Value: v.encode()}, nil
}

// canUnset reports whether a value can be taken away.
func (s *store) canUnset() bool {
	_, ok := s.inner.(platform.Unsetter)
	return ok
}

// write makes one step inside the transaction.
func (st step) write(ctx context.Context, tx contract.Tx) error {
	st.store.mu.Lock()
	st.store.expect[st.key] = st.from.digest()
	st.store.mu.Unlock()
	if err := tx.SetState(ctx, st.store, st.key, contract.State{Value: st.to.encode()}); err != nil {
		return fmt.Errorf("write %s: %w", st.key, err)
	}
	return nil
}

// Write sets a key, if it still has the value that the step was made from.
func (s *store) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	next, err := decodeValue(want.Value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	was, ok := s.expect[key]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("%w: %s is written without a step", ErrPart, key)
	}
	return s.put(ctx, key, next, was)
}

// put looks at the value directly before the write and again after it. The
// text of the package names the moment that is left between the look and the write.
func (s *store) put(ctx context.Context, key contract.StateKey, next value, was contract.Digest) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	if c, ok := s.inner.(comparer); ok {
		return c.writeIf(ctx, key, next, was)
	}
	now, err := s.now(ctx, key)
	if err != nil {
		return err
	}
	if now.digest() != was {
		return changedMeanwhile(key)
	}
	err = fmt.Errorf("%w: %s cannot do this", ErrPart, s.Name())
	if u, ok := s.inner.(platform.Unsetter); ok && !next.set {
		err = u.Unset(ctx, key)
	}
	if p, ok := s.inner.(contract.StateProvider); ok && next.set {
		err = p.Write(ctx, key, contract.State{Value: next.text})
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	now, err = s.after(ctx, key, next)
	switch {
	case err != nil:
		return fmt.Errorf("look at %s after the write: %w", key, err)
	case now == next:
		return nil
	case now.digest() == was:
		return fmt.Errorf("%w: wskit set %s to %s, and it is still %s", ErrNotInPlace, key, next, now)
	default:
		return fmt.Errorf("%w: wskit set %s to %s, and after that it is %s", ErrEditedMeanwhile, key, next, now)
	}
}

// after returns the value of key as soon as it is want, or what is there after
// lookFor.
func (s *store) after(ctx context.Context, key contract.StateKey, want value) (value, error) {
	for end := time.Now().Add(lookFor); ; {
		now, err := s.now(ctx, key)
		if err != nil || now == want || !time.Now().Before(end) {
			return now, err
		}
		select {
		case <-ctx.Done():
			return value{}, fmt.Errorf("wait for %s: %w", key, ctx.Err())
		case <-time.After(lookEvery):
		}
	}
}

func changedMeanwhile(key contract.StateKey) error {
	return fmt.Errorf("%w: %s changed directly before wskit wrote it", ErrPlanChanged, key)
}

// Snapshot holds the keys that the run writes.
func (s *store) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	s.mu.Lock()
	snap := snapshot{Keys: append([]plannedKey{}, s.planned...)}
	if files, ok := s.inner.(*fileStore); ok {
		snap.Token = files.token
	}
	s.mu.Unlock()
	for i := range snap.Keys {
		now, err := s.now(ctx, snap.Keys[i].Key)
		if err != nil {
			return contract.Snapshot{}, err
		}
		snap.Keys[i].Before = now
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("keep the values of %s: %w", s.Name(), err)
	}
	return contract.Snapshot{Provider: s.Name(), Data: data}, nil
}

// Restore puts back what the run wrote, from the last write to the first. A value
// that is neither the earlier one nor one of the run belongs to a person. It
// stays, and the error says what the person can do. The same call goes on after
// that. A platform.KeptError says that everything is put back except for something new
// that its provider lets stay.
func (s *store) Restore(ctx context.Context, from contract.Snapshot) error {
	snap, err := s.decode(from)
	if err != nil {
		return err
	}
	keys := make([]contract.StateKey, 0, len(snap.Keys))
	s.mu.Lock()
	s.planned = make([]plannedKey, len(snap.Keys))
	for i, k := range snap.Keys {
		s.planned[i] = plannedKey{Key: k.Key, Writes: k.Writes}
		keys = append(keys, k.Key)
	}
	s.mu.Unlock()
	var errs []error
	if files, ok := s.inner.(*fileStore); ok {
		files.token = snap.Token
		errs = append(errs, files.clean(keys))
	}
	var kept platform.KeptError
	var others []plannedKey
	for _, k := range slices.Backward(snap.Keys) {
		stays, keep, err := s.takeAway(ctx, k)
		if err == nil && !keep {
			others = append(others, k)
			err = s.restoreKey(ctx, k)
		}
		kept.Kept = append(kept.Kept, stays...)
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil || len(kept.Kept) == 0 {
		return err
	}
	// The engine compares the whole snapshot when nothing stays. So look here at the rest.
	for _, k := range others {
		now, err := s.now(ctx, k.Key)
		if err != nil {
			return err
		}
		if now.digest() != k.Before.digest() {
			return fmt.Errorf("%w: %s is %s, and before wskit it was %s", ErrNotInPlace, k.Key, now, k.Before)
		}
	}
	return &kept
}

// made returns the keeper of k when the run made k and it is still there.
func (s *store) made(ctx context.Context, k plannedKey) (platform.Keeper, value, error) {
	keeper, ok := s.inner.(platform.Keeper)
	if !ok || k.Before.set {
		return nil, value{}, nil
	}
	now, err := s.now(ctx, k.Key)
	if err != nil || !now.set || (!slices.Contains(k.Writes, now.digest()) && !keeper.HalfMade(now.text)) {
		return nil, value{}, err
	}
	return keeper, now, nil
}

// takeAway removes what the run made at k, unless it stays. keep says that k stays as it is,
// with or without a sentence; then nothing is put back at k. The decision is made once, with
// one read, so a value that changes after it is not put back either.
func (s *store) takeAway(ctx context.Context, k plannedKey) (stays []string, keep bool, err error) {
	said, keep, err := s.staying(ctx, k)
	if err != nil || said == "" {
		return nil, keep, err
	}
	out := []string{said}
	// What stays is remembered, so that the status names it after the run is closed. A list
	// that cannot be written does not keep the run open.
	if r, ok := s.inner.(platform.Releaser); ok {
		if err := r.Released(ctx, platform.LeftByRollback, []contract.StateKey{k.Key}, nil); err != nil {
			out = append(out, "The list for the status is not written: "+err.Error()+".")
		}
	}
	return out, true, nil
}

// staying decides first whether k stays, and only then puts back a value. A platform.Releaser
// keeps every key of the run as it is, and so does a file of Options.FileStays. Each of them
// is named while it differs from before. keep is true when nothing more is put back at k.
func (s *store) staying(ctx context.Context, k plannedKey) (stays string, keep bool, err error) {
	if stays, all, err := s.keepsAll(ctx, k); all || err != nil {
		return stays, all, err
	}
	keeper, now, err := s.made(ctx, k)
	if err != nil || keeper == nil {
		return "", false, err
	}
	kept, err := keeper.Keeps(ctx, k.Key, nil)
	if err != nil {
		return "", true, err //nolint:wrapcheck // it names the account
	}
	if kept.Stays == "" {
		refused := s.put(ctx, k.Key, k.Before, now.digest())
		if refused == nil {
			return "", true, nil
		}
		if kept, err = keeper.Keeps(ctx, k.Key, refused); err != nil || kept.Stays == "" {
			return "", true, errors.Join(refused, err)
		}
	}
	return kept.Stays, true, nil
}

// keepsAll says what stays of k for a platform.Releaser and for a file of Options.FileStays,
// without a write. all is false for every other key.
func (s *store) keepsAll(ctx context.Context, k plannedKey) (stays string, all bool, err error) {
	_, releaser := s.inner.(platform.Releaser)
	if !releaser && s.fileStays == nil {
		return "", false, nil
	}
	now, err := s.now(ctx, k.Key)
	if err != nil || now.digest() == k.Before.digest() {
		return "", true, err
	}
	if !releaser {
		stays, err = s.fileStays(ctx, string(k.Key))
		return stays, stays != "", err
	}
	var kept platform.Kept
	if keeper, ok := s.inner.(platform.Keeper); ok {
		if kept, err = keeper.Keeps(ctx, k.Key, nil); err != nil {
			return "", true, err //nolint:wrapcheck // it names the account
		}
	}
	if kept.Stays == "" {
		kept.Stays = string(k.Key) + " stays as it is."
	}
	return kept.Stays, true, nil
}

// WouldKeep says what Restore of from would leave now, for a preview.
func (s *store) WouldKeep(ctx context.Context, from contract.Snapshot) ([]platform.Kept, error) {
	snap, err := s.decode(from)
	if err != nil {
		return nil, err
	}
	var out []platform.Kept
	for _, k := range slices.Backward(snap.Keys) {
		if stays, all, err := s.keepsAll(ctx, k); err != nil {
			return nil, err
		} else if all {
			if stays != "" {
				out = append(out, platform.Kept{Stays: stays})
			}
			continue
		}
		keeper, _, err := s.made(ctx, k)
		if err != nil {
			return nil, err
		}
		if keeper == nil {
			continue
		}
		kept, err := keeper.Keeps(ctx, k.Key, nil)
		if err != nil {
			return nil, err //nolint:wrapcheck // it names the account
		}
		if kept.Stays != "" {
			out = append(out, kept)
		}
	}
	return out, nil
}

func (s *store) restoreKey(ctx context.Context, k plannedKey) error {
	now, err := s.now(ctx, k.Key)
	if err != nil {
		return err
	}
	_, files := s.inner.(*fileStore)
	switch {
	case now.digest() == k.Before.digest():
		return nil
	// Nothing is lost when a file comes back that is not there.
	case slices.Contains(k.Writes, now.digest()), files && !now.set:
		return s.put(ctx, k.Key, k.Before, now.digest())
	case files:
		return fmt.Errorf("%w: %s. Keep what you need from it in another place, remove %s and run the same command again. The file from before then comes back",
			ErrEditedMeanwhile, k.Key, k.Key)
	default:
		return fmt.Errorf("%w: %s is %s, and before wskit it was %s. Set it back to that and run the same command again",
			ErrEditedMeanwhile, k.Key, now, k.Before)
	}
}
