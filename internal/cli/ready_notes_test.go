package cli

import (
	"slices"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/managed"
)

// A note that holds only after an apply stays out of a preview whose plan is blocked, also
// when only a wait for a check blocks it. The other notes stay.
func TestABlockedPreviewPromisesNothingAfterAnApply(t *testing.T) {
	t.Parallel()
	try := managed.ReadyNote + "try it as agent-01: podman run --rm quay.io/podman/hello"
	notes := []string{"  agent-01 is not in the group docker.", try}
	if got := readyNotes(slices.Clone(notes), nil); !slices.Equal(got, notes) {
		t.Errorf("without a block = %q", got)
	}
	for name, blocked := range map[string][]string{
		"a block of the part": {"agent-01 has no range of 65536 numbers for its containers in /etc/subuid."},
		"a wait for a check":  {"workloads waits, because accounts was undone after it was applied."},
	} {
		if got := readyNotes(slices.Clone(notes), blocked); !slices.Equal(got, notes[:1]) {
			t.Errorf("%s: notes = %q", name, got)
		}
	}
}
