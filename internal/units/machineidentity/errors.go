package machineidentity

import (
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// ErrInvalidConfig reports an option that is missing or not valid.
var ErrInvalidConfig = errors.New("an option of machine-identity is not valid")

// ValidationError names the option and what is wrong with it.
type ValidationError struct {
	Field   contract.ConfigKey
	Message string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

func (e *ValidationError) Unwrap() error { return ErrInvalidConfig }
