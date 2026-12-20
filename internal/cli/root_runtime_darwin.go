//go:build darwin

package cli

import (
	"fmt"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

func defaultRootJournalPaths() (journalDir, hostLock string) {
	return "/Library/Application Support/agent-workstation-kit/state",
		"/Library/Application Support/agent-workstation-kit/run/host.lock"
}

func defaultOSContainmentAndInspector() (engine.Containment, engine.ProcessInspector, error) {
	journalDir, _ := defaultRootJournalPaths()
	cont, err := darwin.NewContainment(filepath.Join(journalDir, "launchd"))
	if err != nil {
		return nil, nil, fmt.Errorf("init darwin containment: %w", err)
	}
	return cont, darwin.NewProcessInspector(), nil
}
