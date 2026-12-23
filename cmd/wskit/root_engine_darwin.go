//go:build darwin

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
)

const (
	darwinRootStateDir = "/Library/Application Support/agent-workstation-kit/state"
	darwinRootRunDir   = "/Library/Application Support/agent-workstation-kit/run"
	darwinHostLockFile = "privileged-setup.lock"
	darwinLaunchdDir   = "launchd"
)

func openDefaultRootEngine(_ context.Context, u *indexing.Unit) (*engine.Engine, error) {
	if os.Geteuid() != 0 {
		return nil, engine.ErrRootApprovalRequired
	}
	plistDir := filepath.Join(darwinRootRunDir, darwinLaunchdDir)
	if err := os.MkdirAll(plistDir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare darwin containment dir: %w", err)
	}
	cont, err := darwin.NewContainment(plistDir)
	if err != nil {
		return nil, fmt.Errorf("init darwin containment: %w", err)
	}
	eng, err := engine.New(engine.Options{
		JournalDir:  darwinRootStateDir,
		HostLock:    filepath.Join(darwinRootRunDir, darwinHostLockFile),
		Scope:       contract.ScopeRoot,
		Containment: cont,
		Inspector:   darwin.NewProcessInspector(),
		Providers: map[contract.StateProviderName]contract.StateProvider{
			contract.ProviderIndexing: u.Provider(),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("open darwin root engine: %w", err)
	}
	return eng, nil
}
