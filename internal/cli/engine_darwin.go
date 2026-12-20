//go:build darwin

package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

func newUserEngine(journalDir, hostLock, stateDir string) (*engine.Engine, error) {
	plistDir := filepath.Join(stateDir, "launchd")
	if err := os.MkdirAll(plistDir, 0o700); err != nil {
		return nil, fmt.Errorf("create launchd staging folder: %w", err)
	}
	cont, err := darwin.NewContainment(plistDir)
	if err != nil {
		return nil, fmt.Errorf("prepare macOS containment: %w", err)
	}
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    hostLock,
		Scope:       contract.ScopeUser,
		Containment: cont,
		Inspector:   darwin.NewProcessInspector(),
	})
	if err != nil {
		return nil, fmt.Errorf("open user engine: %w", err)
	}
	return eng, nil
}
