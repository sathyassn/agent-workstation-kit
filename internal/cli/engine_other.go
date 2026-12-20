//go:build !darwin && !linux

package cli

import (
	"fmt"
	"runtime"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func newUserEngine(_, _, _ string) (*engine.Engine, error) {
	return nil, fmt.Errorf("%w: %s is not supported", platform.ErrUnsupported, runtime.GOOS)
}
