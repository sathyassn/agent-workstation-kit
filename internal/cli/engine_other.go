//go:build !darwin && !linux

package cli

import (
	"fmt"
	"runtime"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

func userContainment(string) (engine.Containment, error) {
	return nil, fmt.Errorf("%w: %s is not supported", platform.ErrUnsupported, runtime.GOOS)
}

func programStarter() engine.Containment { return nil }

func userProcessInspector() (engine.ProcessInspector, error) {
	return nil, fmt.Errorf("%w: %s is not supported", platform.ErrUnsupported, runtime.GOOS)
}
