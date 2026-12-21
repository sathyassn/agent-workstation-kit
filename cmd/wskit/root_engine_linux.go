//go:build linux

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
)

const (
	linuxRootStateDir = "/var/lib/agent-workstation-kit/state"
	linuxRootRunDir   = "/run/agent-workstation-kit"
	linuxHostLockFile = "privileged-setup.lock"
)

func openDefaultRootEngine(_ context.Context, u *indexing.Unit) (*engine.Engine, error) {
	if os.Geteuid() != 0 {
		return nil, engine.ErrRootApprovalRequired
	}
	if err := os.MkdirAll(linuxRootRunDir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare linux root run dir: %w", err)
	}
	cont, err := linux.NewContainment()
	if err != nil {
		return nil, fmt.Errorf("init linux containment: %w", err)
	}
	eng, err := engine.New(engine.Options{
		JournalDir:  linuxRootStateDir,
		HostLock:    filepath.Join(linuxRootRunDir, linuxHostLockFile),
		Scope:       contract.ScopeRoot,
		Containment: cont,
		Inspector:   linux.NewProcessInspector(),
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderIndexing: u.Provider(),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("open linux root engine: %w", err)
	}
	return eng, nil
}
