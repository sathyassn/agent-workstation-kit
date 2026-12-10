//go:build darwin

package cli

import (
	"fmt"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	defaultRootJournalDir = "/Library/Application Support/agent-workstation-kit/journal"
	defaultRootHostLock   = "/Library/Application Support/agent-workstation-kit/host.lock"
)

func defaultRootEnginePaths() (string, string) {
	return defaultRootJournalDir, defaultRootHostLock
}

func defaultRootEnginePlatform(journalDir string) (engine.Containment, engine.ProcessInspector, error) {
	cont, err := darwin.NewContainment(filepath.Join(journalDir, "launchd"))
	if err != nil {
		return nil, nil, fmt.Errorf("initialise darwin containment: %w", err)
	}
	return cont, darwin.NewProcessInspector(), nil
}
