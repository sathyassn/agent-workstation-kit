//go:build !darwin

package darwin

import (
	"context"
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

var _ platform.ConnectionReader = ConnectionReader{}

// Running works on macOS only.
func (ConnectionReader) Running(context.Context) ([]platform.RunningProcess, error) {
	return nil, fmt.Errorf("list the processes: %w", errors.ErrUnsupported)
}
