//go:build darwin

package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

func userContainment(stateDir string) (engine.Containment, error) {
	plistDir := filepath.Join(stateDir, "launchd")
	if err := os.MkdirAll(plistDir, 0o700); err != nil {
		return nil, fmt.Errorf("create launchd staging folder: %w", err)
	}
	cont, err := darwin.NewContainment(plistDir)
	if err != nil {
		return nil, fmt.Errorf("prepare macOS containment: %w", err)
	}
	return cont, nil
}

// programStarter only says whether a program of this account can start. It needs no
// folder, so a preview changes nothing.
func programStarter() engine.Containment {
	return &darwin.Containment{Runner: platform.OSCommandRunner{}, UID: os.Getuid()}
}

func userProcessInspector() (engine.ProcessInspector, error) {
	return darwin.NewProcessInspector(), nil
}
