package cli

import (
	"context"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/units/meshvpn"
)

// meshVPNPart turns on the service of the private network. It needs no safety
// timer: the apply only turns the service on, and the undo waits until a person has
// ended the connection.
func meshVPNPart(guard.Guard) machinePart {
	return machinePart{id: contract.UnitMeshVPN, root: connectMeshVPN(meshVPNWith(meshvpn.Options{}), meshvpn.Reader{})}
}

func meshVPNWith(o meshvpn.Options) managedPart {
	return managedPart{
		id:  contract.UnitMeshVPN,
		new: func() (*managed.Unit, error) { return meshvpn.New(o) },
	}
}

// connectMeshVPN adds to the shared commands what only this part knows: whether a
// person has signed in, and what the undo leaves.
func connectMeshVPN(p managedPart, r meshvpn.Reader) RootPart {
	root := p.connect()
	notes, verify := root.UndoNotes, root.Verify
	root.UndoNotes = func(ctx context.Context, u engine.RootUnit, p contract.Plan) ([]string, error) {
		lines, err := notes(ctx, u, p)
		if err != nil {
			return nil, err
		}
		return append(lines, "  Tailscale stays installed. If a person signed this machine in, it stays in the list of the private network, and that person removes it there."), nil
	}
	root.Verify = func(ctx context.Context, u engine.RootUnit) (contract.Result, error) {
		res, err := verify(ctx, u)
		if err != nil {
			return res, err
		}
		return withConnection(ctx, r, res), nil
	}
	root.ForDoctor = func(p health.Part) health.Part { return meshVPNAnswer{Part: p, reader: r} }
	return root
}

// withConnection adds to res whether this machine is connected.
func withConnection(ctx context.Context, r meshvpn.Reader, res contract.Result) contract.Result {
	check := meshvpn.Connected(ctx, r)
	res.Checks = append(res.Checks, check)
	if !check.OK {
		res.Outcome = contract.OutcomeFailed
	}
	return res
}

// meshVPNAnswer is the part as doctor asks it: the service can run without a person who
// signed in. It changes nothing.
type meshVPNAnswer struct {
	health.Part
	reader meshvpn.Reader
}

// VerifyCurrent checks what the verify command checks.
func (a meshVPNAnswer) VerifyCurrent(ctx context.Context) (contract.Result, error) {
	res, err := a.Part.VerifyCurrent(ctx)
	if err != nil {
		return res, fmt.Errorf("check %s: %w", a.ID(), err)
	}
	return withConnection(ctx, a.reader, res), nil
}

// PersonStep is the open step. When nobody can say how the network is, the error makes
// the part unknown. A setting that somebody changed comes first: Status names that.
func (a meshVPNAnswer) PersonStep(ctx context.Context) (string, error) {
	st, err := a.Status(ctx)
	if err != nil {
		return "", fmt.Errorf("status of %s: %w", a.ID(), err)
	}
	if len(st.Drift) > 0 {
		return "", nil
	}
	step, err := meshvpn.PersonStep(ctx, a.reader)
	if err != nil {
		return "", fmt.Errorf("ask about the private network: %w", err)
	}
	return step, nil
}

var _ health.PersonStepper = meshVPNAnswer{}
