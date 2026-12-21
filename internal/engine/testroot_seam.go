package engine

import (
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/internal/testroot"
)

// NewWithSimulatedRoot is an engine-internal seam used exclusively by
// internal/engine/enginetest to construct a ScopeRoot test engine rooted under
// opts.Root without running tests as UID 0. It does not weaken or bypass root
// approval: Apply still requires StageRootPlan and ApplyRoot with a valid
// approval phrase.
func NewWithSimulatedRoot(opts Options, tok testroot.Token) (*Engine, error) {
	if !tok.Allowed() {
		return nil, fmt.Errorf("%w: invalid root test token", ErrInvalidOptions)
	}
	if opts.Scope != contract.ScopeRoot {
		return nil, fmt.Errorf("%w: simulated root requires ScopeRoot", ErrInvalidOptions)
	}
	if opts.Root == "" {
		return nil, fmt.Errorf("%w: simulated root requires a test Root directory", ErrInvalidOptions)
	}
	opts.isRoot = func() bool { return true }
	return New(opts)
}
