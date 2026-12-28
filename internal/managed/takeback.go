package managed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// The safety timer runs in a program of its own and puts a change back one value at
// a time. It knows no step of the run, so Write would refuse it. The engine uses
// these two methods of a provider that has them.

// intermediateProvider is an optional provider interface for writes that pass
// through known intermediate live states between two values.
type intermediateProvider interface {
	IntermediateStates(key contract.StateKey, from, to string) []string
}

// IntermediateStates forwards intermediate states declared by the wrapped
// provider, decoding from/to and re-encoding each returned state in the
// store's own representation so engine take-back recognises in-flight cuts.
func (s *store) IntermediateStates(key contract.StateKey, from, to string) []string {
	m, ok := s.inner.(intermediateProvider)
	if !ok || !s.owns(key) {
		return nil
	}
	fromVal, err := decodeValue(from)
	if err != nil {
		return nil
	}
	toVal, err := decodeValue(to)
	if err != nil {
		return nil
	}
	raw := m.IntermediateStates(key, fromVal.text, toVal.text)
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, st := range raw {
		out = append(out, (value{set: true, text: st}).encode())
	}
	return out
}

// WriteFrom sets key to next, if it still has the value was directly before the
// write.
func (s *store) WriteFrom(ctx context.Context, key contract.StateKey, was, next contract.State) error {
	if !s.owns(key) {
		return s.notOwned(key)
	}
	from, err := decodeValue(was.Value)
	if err != nil {
		return err
	}
	to, err := decodeValue(next.Value)
	if err != nil {
		return err
	}
	return s.put(ctx, key, to, from.digest())
}

// RemoveUnfinished removes the new files that the run of this snapshot did not
// give their names any more. Every other file stays. A snapshot of another part is
// refused as a whole.
func (s *store) RemoveUnfinished(from contract.Snapshot) error {
	files, ok := s.inner.(*fileStore)
	if !ok {
		return nil
	}
	snap, err := s.decode(from)
	if err != nil {
		return err
	}
	keys := make([]contract.StateKey, 0, len(snap.Keys))
	for _, k := range snap.Keys {
		keys = append(keys, k.Key)
	}
	return (&fileStore{host: files.host, paths: files.paths, token: snap.Token}).clean(keys)
}

func (s *store) notOwned(key contract.StateKey) error {
	return fmt.Errorf("%w: %s %s does not belong to this part", ErrPart, s.Name(), key)
}

// decode refuses a snapshot that names a key of another part.
func (s *store) decode(from contract.Snapshot) (snapshot, error) {
	var snap snapshot
	if from.Provider != s.Name() {
		return snap, fmt.Errorf("%w: %q", platform.ErrSnapshotProviderMismatch, from.Provider)
	}
	dec := json.NewDecoder(bytes.NewReader(from.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return snap, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	for _, k := range snap.Keys {
		if !s.owns(k.Key) {
			return snapshot{}, s.notOwned(k.Key)
		}
	}
	return snap, nil
}
