//go:build linux

package cli

import (
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

func defaultRootJournalPaths() (journalDir, hostLock string) {
	return "/var/lib/agent-workstation-kit/state", "/run/agent-workstation-kit/host.lock"
}

func defaultOSContainmentAndInspector() (engine.Containment, engine.ProcessInspector, error) {
	cont, err := linux.NewContainment()
	if err != nil {
		return nil, nil, fmt.Errorf("init linux containment: %w", err)
	}
	return cont, linux.NewProcessInspector(), nil
}
