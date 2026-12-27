package platformtest

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// Settings is a provider with its values in memory. It knows a fixed list of
// keys, and a key can be without a value.
type Settings struct {
	name contract.StateProviderName
	keys []contract.StateKey

	mu     sync.Mutex
	values map[contract.StateKey]string
}

var (
	_ contract.StateProvider = (*Settings)(nil)
	_ platform.Unsetter      = (*Settings)(nil)
)

// NewSettings returns a provider that knows keys and has values for some of them.
func NewSettings(name contract.StateProviderName, values map[contract.StateKey]string, keys ...contract.StateKey) *Settings {
	return &Settings{name: name, keys: keys, values: maps.Clone(values)}
}

// Values returns a copy of what is set now.
func (s *Settings) Values() map[contract.StateKey]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.values)
}

func (s *Settings) known(key contract.StateKey) error {
	if !slices.Contains(s.keys, key) {
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
	return nil
}

// Name returns the name of the provider.
func (s *Settings) Name() contract.StateProviderName { return s.name }

// Read returns a value, or platform.ErrStateNotSet.
func (s *Settings) Read(_ context.Context, key contract.StateKey) (contract.State, error) {
	if err := s.known(key); err != nil {
		return contract.State{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.values[key]
	if !ok {
		return contract.State{}, fmt.Errorf("%s: %w", key, platform.ErrStateNotSet)
	}
	return contract.State{Value: v}, nil
}

// Write sets a value, which can be empty.
func (s *Settings) Write(_ context.Context, key contract.StateKey, want contract.State) error {
	if err := s.known(key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = map[contract.StateKey]string{}
	}
	s.values[key] = want.Value
	return nil
}

// Unset takes a value away.
func (s *Settings) Unset(_ context.Context, key contract.StateKey) error {
	if err := s.known(key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, key)
	return nil
}

// Snapshot holds all values.
func (s *Settings) Snapshot(context.Context) (contract.Snapshot, error) {
	data, err := json.Marshal(s.Values())
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", s.name, err)
	}
	return contract.Snapshot{Provider: s.name, Data: data}, nil
}

// Restore sets all values to those of snap.
func (s *Settings) Restore(_ context.Context, snap contract.Snapshot) error {
	var values map[contract.StateKey]string
	if err := json.Unmarshal(snap.Data, &values); err != nil {
		return fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values = values
	return nil
}
