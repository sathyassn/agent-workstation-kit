package resourcelimits

import (
	"fmt"
	"strings"
)

// ResearchNotePath is the repository path to the cited oomd and freezer
// hang-risk research note required before pressure-based freeze can be enabled.
const ResearchNotePath = "docs/research/softer-memory-oomd-and-freezer.md"

// FreezeOffReason explains in `plan` why pressure-based freezing of the largest
// job scope is off by default.
const FreezeOffReason = "off (default): cgroup.freeze does not release memory and carries hang/deadlock risks for tasks holding shared filesystem, IPC, or D-Bus locks or stalled in kernel reclaim; see " + ResearchNotePath

// ValidateFreezeResearchNote verifies that content is a non-empty research note
// documenting cgroup v2 freezer hang risks with primary-source citations.
func ValidateFreezeResearchNote(content []byte) error {
	text := strings.ToLower(string(content))
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: %s is missing or empty", ErrFreezeResearchRequired, ResearchNotePath)
	}
	hasFreeze := strings.Contains(text, "cgroup.freeze") || strings.Contains(text, "freezer")
	hasHangRisk := strings.Contains(text, "hang") && (strings.Contains(text, "deadlock") || strings.Contains(text, "lock"))
	hasCitation := strings.Contains(text, "https://")
	if !hasFreeze || !hasHangRisk || !hasCitation {
		return fmt.Errorf("%w: %s must record cgroup.freeze hang/deadlock risks with cited primary sources", ErrFreezeResearchRequired, ResearchNotePath)
	}
	return nil
}
