package managed

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// ErrAccess reports a machine of which nobody says whether it takes incoming access.
var ErrAccess = errors.New("nobody says whether this machine takes incoming access")

// The values that the plan of a machine writes.
const (
	accessOn, accessOff   = "on", "off"
	accessYes, accessNone = "true", "false"
)

// Access is the value that says whether a machine takes incoming access.
func Access(on bool) string {
	if on {
		return accessOn
	}
	return accessOff
}

// TakesAccess reads whether the machine takes incoming access. Every part that asks
// uses it, so all of them give the same answer. It knows only the values that the plan
// of a machine writes. For any other value, also none, the error is ErrAccess: a guess
// could open a machine that should be closed, or shut a person out.
func TakesAccess(config map[contract.ConfigKey]string, key contract.ConfigKey) (bool, error) {
	switch text := config[key]; text {
	case accessOn, accessYes:
		return true, nil
	case accessOff, accessNone:
		return false, nil
	default:
		return false, fmt.Errorf("%w: %s is %s. Write remote_access = true or remote_access = false into the file for --config, and name that file again",
			ErrAccess, key, strconv.Quote(text))
	}
}
