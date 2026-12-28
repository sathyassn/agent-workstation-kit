package block_test

import (
	"errors"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/block"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

func TestEnsureFindRemove(t *testing.T) {
	t.Parallel()
	b := contract.ManagedBlock{ID: "wskit-lab", Begin: "# begin wskit-lab", End: "# end wskit-lab", Body: "one"}
	const mine = "mine\n"
	text, err := block.Ensure(mine, b)
	if err != nil || text != mine+block.Text(b) {
		t.Fatalf("Ensure = %q, %v", text, err)
	}
	if again, err := block.Ensure(text+"after\n", b); err != nil || again != text+"after\n" {
		t.Errorf("a second Ensure = %q, %v", again, err)
	}
	if found, err := block.Find(text, b.ID); err != nil || found != block.Text(b) {
		t.Errorf("Find = %q, %v", found, err)
	}
	if found, err := block.Find(mine, b.ID); err != nil || found != "" {
		t.Errorf("Find without a block = %q, %v", found, err)
	}
	if back, err := block.Remove(text+"after\n", b.ID); err != nil || back != mine+"after\n" {
		t.Errorf("Remove = %q, %v", back, err)
	}
	if _, err := block.Find("# begin wskit-lab\n", b.ID); !errors.Is(err, block.ErrMarkers) {
		t.Errorf("Find with one marker = %v, want %v", err, block.ErrMarkers)
	}
}
