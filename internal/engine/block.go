package engine

import (
	"github.com/sathyassn/agent-workstation-kit/internal/block"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// The parts edit managed blocks with the same functions (internal/block), so the
// preview of a part and the change of the engine cannot differ.

func validateBlock(b contract.ManagedBlock) error {
	return block.Validate(b) //nolint:wrapcheck // ErrBlockMarkers is the same error
}

func markerLines(lines []string, id contract.BlockID) []int { return block.MarkerLines(lines, id) }

func ensureBlock(content string, b contract.ManagedBlock) (string, error) {
	return block.Ensure(content, b) //nolint:wrapcheck // ErrBlockMarkers is the same error
}

func removeBlock(content string, id contract.BlockID) (string, error) {
	return block.Remove(content, id) //nolint:wrapcheck // ErrBlockMarkers is the same error
}
