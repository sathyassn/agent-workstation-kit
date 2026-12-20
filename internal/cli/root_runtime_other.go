//go:build !linux && !darwin

package cli

import (
	"errors"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

func defaultRootJournalPaths() (journalDir, hostLock string) {
	return "", ""
}

func defaultOSContainmentAndInspector() (engine.Containment, engine.ProcessInspector, error) {
	return nil, nil, errors.New("root execution is unsupported on this OS")
}
