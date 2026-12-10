package firewall

import (
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Sentinel errors enforcing the EPC-015 approval, console-recovery and
// dead-man rollback rules before any firewall mutation or revert runs.
var (
	ErrApprovalRequired = errors.New("firewall mutation refused: reviewed plan approval digest required")
	ErrRecoveryRequired = errors.New("firewall mutation refused: tested console recovery confirmation required")
	ErrDeadManNotArmed  = errors.New("firewall mutation refused: dead-man rollback timer must be armed")
)

// MutationGuard captures the EPC-015 safety preconditions required before the
// firewall unit may apply or revert any change on Linux or macOS.
type MutationGuard struct {
	// ApprovedPlanDigest must match the plan digest being applied (or the
	// receipt's plan digest being reverted).
	ApprovedPlanDigest contract.Digest
	// RecoveryConfirmed attests that out-of-band or local console recovery has
	// been tested before touching the firewall.
	RecoveryConfirmed bool
	// RemoteAccess indicates whether remote access is enabled on the host.
	// When true, DeadManArmed must be true; when false, ConsoleProofConfirmed
	// must be true.
	RemoteAccess bool
	// DeadManArmed attests that the EPC-015 dead-man rollback timer is armed.
	DeadManArmed bool
	// ConsoleProofConfirmed attests local console proof when remote access is off.
	ConsoleProofConfirmed bool
}

// Check verifies every EPC-015 precondition and fails closed on the first
// missing requirement. When RemoteAccess is true, the dead-man rollback timer
// must be armed. When RemoteAccess is false, local console proof is required
// (an armed timer flag alone never substitutes for console proof).
func (g MutationGuard) Check(expectedDigest contract.Digest) error {
	if expectedDigest == "" || g.ApprovedPlanDigest != expectedDigest {
		return fmt.Errorf("%w: got %q, want %q", ErrApprovalRequired, g.ApprovedPlanDigest, expectedDigest)
	}
	if !g.RecoveryConfirmed {
		return ErrRecoveryRequired
	}
	if g.RemoteAccess {
		if !g.DeadManArmed {
			return ErrDeadManNotArmed
		}
		return nil
	}
	if !g.ConsoleProofConfirmed {
		return fmt.Errorf("%w: local console proof required when remote access is off", ErrDeadManNotArmed)
	}
	return nil
}
