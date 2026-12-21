//go:build linux

package cli

import (
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

func newUserEngine(journalDir, hostLock, _ string) (*engine.Engine, error) {
	cont, err := linux.NewContainment()
	if err != nil {
		return nil, fmt.Errorf("prepare Linux containment: %w", err)
	}
	eng, err := engine.New(engine.Options{
		JournalDir:  journalDir,
		HostLock:    hostLock,
		Scope:       contract.ScopeUser,
		Containment: cont,
		Inspector:   linux.NewProcessInspector(),
	})
	if err != nil {
		return nil, fmt.Errorf("open user engine: %w", err)
	}
	return eng, nil
}
