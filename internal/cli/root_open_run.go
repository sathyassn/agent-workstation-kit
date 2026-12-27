package cli

import (
	"context"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// checkOpenRun is the check that no run of an administrator part is open.
const checkOpenRun contract.CheckName = "open_run"

// namingOpenRun returns part with a status and a verify that say when a run of an
// administrator part was interrupted, and which command goes on. The files alone
// can look as if nothing had been started, or as if the run had ended. It leaves
// out what the part leaves out.
func (r RootParts) namingOpenRun(part RootPart) RootPart {
	if status := part.Status; status != nil {
		part.Status = func(ctx context.Context, u engine.RootUnit) (contract.Status, string, error) {
			st, line, err := status(ctx, u)
			if err != nil {
				return st, line, err
			}
			st, line = statusWithOpenRun(st, line, r.OpenRun(ctx, u))
			return st, line, nil
		}
	}
	if verify := part.Verify; verify != nil {
		part.Verify = func(ctx context.Context, u engine.RootUnit) (contract.Result, error) {
			res, err := verify(ctx, u)
			if err != nil {
				return res, err
			}
			return resultWithOpenRun(res, r.OpenRun(ctx, u)), nil
		}
	}
	return part
}

// statusWithOpenRun names the open run in a status and in its first line. open is
// the answer of OpenRun.
func statusWithOpenRun(st contract.Status, line, open string) (contract.Status, string) {
	if open == "" {
		return st, line
	}
	st.Applied, st.Drift = false, append([]string{open}, st.Drift...)
	return st, "A change of an administrator part is not closed."
}

// resultWithOpenRun lets a verify fail while a run is open.
func resultWithOpenRun(res contract.Result, open string) contract.Result {
	if open == "" {
		return res
	}
	res.Outcome = contract.OutcomeFailed
	res.Checks = append(res.Checks, contract.CheckResult{Name: checkOpenRun, Detail: open})
	return res
}

// OpenRun says which run is open and how to go on. It is empty when there is none,
// and for an account that may not read the journal. It creates nothing on a fresh
// machine.
func (r RootParts) OpenRun(ctx context.Context, u engine.RootUnit) string {
	eng, _, err := r.openToRead(ctx, u)
	if err == nil && eng == nil {
		return ""
	}
	if err == nil {
		err = finishUndoFirst(eng, engine.ErrRecoveryPending)
	}
	if err == nil {
		_, _, err = closeFirst(ctx, eng, "") // no part has this name, so every open run is an error
	}
	if err != nil {
		return err.Error()
	}
	return ""
}
