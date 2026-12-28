//go:build linux

package cli

import (
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

func userContainment(string) (engine.Containment, error) {
	cont, err := linux.NewContainment()
	if err != nil {
		return nil, fmt.Errorf("prepare Linux containment: %w", err)
	}
	return cont, nil
}

// programStarter only says whether a program of this account can start. It is nil when
// something is wrong with systemd, because that is for the engine to say.
func programStarter() engine.Containment {
	cont, err := linux.NewContainment()
	if err != nil {
		return nil
	}
	return cont
}

func userProcessInspector() (engine.ProcessInspector, error) {
	return linux.NewProcessInspector(), nil
}
