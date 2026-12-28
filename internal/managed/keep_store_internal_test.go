package managed

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// narrowedHome is a home folder that has the rights 0755 at the first look and 0700 at every
// later one: its owner closes it while the rollback runs.
type narrowedHome struct {
	reads  int
	writes []string
}

func (*narrowedHome) Name() contract.StateProviderName { return "keeper" }

func (h *narrowedHome) Read(context.Context, contract.StateKey) (contract.State, error) {
	h.reads++
	if h.reads == 1 {
		return contract.State{Value: "0755"}, nil
	}
	return contract.State{Value: "0700"}, nil
}

func (h *narrowedHome) Write(_ context.Context, _ contract.StateKey, st contract.State) error {
	h.writes = append(h.writes, st.Value)
	return nil
}

func (*narrowedHome) Keeps(context.Context, contract.StateKey, error) (platform.Kept, error) {
	return platform.Kept{}, nil
}

func (*narrowedHome) HalfMade(string) bool { return false }

func (*narrowedHome) Released(context.Context, platform.LeftBy, []contract.StateKey, []string) error {
	return nil
}

func (*narrowedHome) Remaining(context.Context) ([]string, error) { return nil, nil }

func (*narrowedHome) LastUndo(context.Context) ([]string, error) { return nil, nil }

// An apply planned 0755 to 0700 and was cut before that write. The rollback decides once that
// the home stays. When its owner closes it afterwards, the rollback puts nothing back, so it
// never opens rights that a person narrowed.
func TestTheRollbackNeverOpensAHomeThatItsOwnerClosed(t *testing.T) {
	t.Parallel()
	home := &narrowedHome{}
	s := newStore(home, func(contract.StateKey) bool { return true })
	data, err := json.Marshal(snapshot{Keys: []plannedKey{{
		Key:    "home:alice",
		Before: value{set: true, text: "0755"},
		Writes: []contract.Digest{value{set: true, text: "0700"}.digest()},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(t.Context(), contract.Snapshot{Provider: s.Name(), Data: data}); err != nil {
		t.Errorf("restore = %v", err)
	}
	if len(home.writes) != 0 || home.reads != 1 {
		t.Errorf("the rollback read %d times and wrote %q", home.reads, home.writes)
	}
}
