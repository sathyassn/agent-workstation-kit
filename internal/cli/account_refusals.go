package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

// commandUnit is a unit that says whether an apply of p starts programs. They run
// under the service manager of the account on Ubuntu, and in its session at the screen
// on a Mac.
type commandUnit interface {
	StartsPrograms(p contract.Plan) bool
}

// noServiceManager returns the reason why p cannot be applied when it starts programs
// and the account has no place for them. The engine finds that out only after it has
// opened the run.
func (r partRun) noServiceManager(ctx context.Context, p contract.Plan) string {
	u, ok := r.unit.(commandUnit)
	if !ok || !u.StartsPrograms(p) {
		return ""
	}
	cont := programStarter()
	if r.opts.userEngine != nil {
		cont = r.opts.userEngine.containment
	}
	switch m := cont.(type) {
	case interface{ HasUserManager(context.Context) bool }:
		if !m.HasUserManager(ctx) {
			return "the service manager of this account does not run, and " + r.part.id.String() + " starts its programs under it. " +
				"It runs while the account is signed in: sign in as this account, with ssh or at the machine, and start again. A shell from `sudo -u` or `su` is no sign-in"
		}
	case interface {
		SignedIn(context.Context) (bool, error)
	}:
		// An unclear answer, as in a sandbox, is no proof. Then the start itself says it.
		if in, err := m.SignedIn(ctx); err == nil && !in {
			return darwin.ErrNoSession.Error()
		}
	}
	return ""
}

// changedSince returns the reason why the engine would refuse an apply because of
// what an earlier one wrote. The engine asks again under its lock.
func (r partRun) changedSince(ctx context.Context) (string, error) {
	journals, err := recoverySelection{opts: r.opts, flags: r.flags, part: r.part.id}.journals()
	if err != nil {
		return "", err
	}
	dir := "" // no journal yet
	if len(journals) > 0 {
		dir = journals[0].dir
	}
	details, err := engine.LiveDrift(ctx, dir, r.unit)
	if err != nil {
		return "", fmt.Errorf("compare %s with its last apply: %w", r.part.id, err)
	}
	if len(details) == 0 {
		return "", nil
	}
	return r.driftReason(details), nil
}

// driftReason says what is different and which command leads on.
func (r partRun) driftReason(details []string) string {
	return "what an earlier apply wrote is different now: " + strings.Join(details, "; ") + ". " +
		r.part.revertCommand() + " shows what can be taken back, or why nothing can"
}
