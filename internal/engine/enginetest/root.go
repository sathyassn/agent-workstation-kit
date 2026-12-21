// Package enginetest provides test-only helpers for exercising root-scoped
// engine transactions (StageRootPlan, ApplyRoot, Resume) from external unit
// test packages without running `go test` as UID 0.
package enginetest

import (
	"fmt"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/internal/testroot"
)

// NewRootEngine constructs a ScopeRoot engine rooted under opts.Root that
// simulates effective root privileges for unit tests. It does not bypass root
// approval: direct Apply still fails with engine.ErrRootApprovalRequired, and
// callers must stage plans with StageRootPlan and apply them with ApplyRoot
// using engine.ApprovalPhrase(plan.Digest).
func NewRootEngine(t testing.TB, opts engine.Options) (*engine.Engine, error) {
	t.Helper()
	if !testing.Testing() {
		panic("enginetest.NewRootEngine may only be called under go test")
	}
	if opts.Scope != contract.ScopeRoot {
		return nil, fmt.Errorf("%w: enginetest.NewRootEngine requires ScopeRoot", engine.ErrInvalidOptions)
	}
	if opts.Root == "" {
		return nil, fmt.Errorf("%w: enginetest.NewRootEngine requires opts.Root", engine.ErrInvalidOptions)
	}
	eng, err := engine.NewWithSimulatedRoot(opts, testroot.NewToken())
	if err != nil {
		return nil, fmt.Errorf("new simulated-root engine: %w", err)
	}
	return eng, nil
}
