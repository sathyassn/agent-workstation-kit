//go:build linux

package cli

import (
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

const (
	defaultRootJournalDir = "/var/lib/agent-workstation-kit/journal"
	defaultRootHostLock   = "/var/lib/agent-workstation-kit/host.lock"
)

func defaultRootEnginePaths() (string, string) {
	return defaultRootJournalDir, defaultRootHostLock
}

func defaultRootEnginePlatform(_ string) (engine.Containment, engine.ProcessInspector, error) {
	cont, err := linux.NewContainment()
	if err != nil {
		return nil, nil, fmt.Errorf("initialise linux containment: %w", err)
	}
	return cont, linux.NewProcessInspector(), nil
}
