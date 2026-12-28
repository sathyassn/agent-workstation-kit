package auditagent

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Options of the part.
const (
	// ConfigKeyAgentAccount is the account of the agents. Its value comes from the
	// names of the accounts, so a person does not give it a second time.
	ConfigKeyAgentAccount contract.ConfigKey = "accounts.agent"
	// ConfigKeyRequireChecks are the parts to ask, as text with commas.
	ConfigKeyRequireChecks contract.ConfigKey = "audit_agent.require_checks"
)

// Errors of the part.
var (
	// ErrInvalidConfig reports an option that the part cannot use.
	ErrInvalidConfig = errors.New("audit-agent: this option cannot be used")
	// ErrAnswers reports that not every part gave exactly one answer.
	ErrAnswers = errors.New("audit-agent: not every part gave exactly one answer")
)

// AllParts are the parts that the check can ask, in the order of their names.
func AllParts() []contract.UnitID {
	return []contract.UnitID{contract.UnitAgentSettings, contract.UnitMCP, contract.UnitShell, contract.UnitTools}
}

// ParseParts reads the value of ConfigKeyRequireChecks.
func ParseParts(text string) ([]contract.UnitID, error) {
	var parts []contract.UnitID
	for name := range strings.SplitSeq(text, ",") {
		id := contract.UnitID(strings.TrimSpace(name))
		if !slices.Contains(AllParts(), id) {
			return nil, fmt.Errorf("%w: %s names %q. It takes one or more of %s", ErrInvalidConfig, ConfigKeyRequireChecks, id, names(AllParts()))
		}
		parts = append(parts, id)
	}
	slices.Sort(parts)
	return slices.Compact(parts), nil
}

func names(parts []contract.UnitID) string {
	out := make([]string, len(parts))
	for i, id := range parts {
		out[i] = id.String()
	}
	return strings.Join(out, ", ")
}
