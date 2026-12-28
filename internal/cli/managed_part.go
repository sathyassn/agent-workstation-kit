package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/guard"
	"github.com/sathyassn/agent-workstation-kit/internal/managed"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const rulePartChanged = "changed-by-somebody"

// managedPart connects a unit of package managed to the shared path.
type managedPart struct {
	id  contract.UnitID
	new func() (*managed.Unit, error)
	// keys are the options that the part takes from --config. The first half of a
	// key is the TOML table: "ssh.port" is port in [ssh].
	keys []contract.ConfigKey
	// settings are the options that follow from the plan of the machine, such as
	// whether it takes incoming access. An option of the person wins. It can be
	// nil.
	settings func(planner.Settings) map[contract.ConfigKey]string
	// accounts gives the part the names of the accounts from the plan of the
	// machine, under accounts.agent, accounts.admin and accounts.people.
	accounts bool
	// check reports an option that is missing or not valid, before the part looks
	// at the machine. The command then ends with status 2. It can be nil.
	check func(contract.Inputs) error
	// needs is RootPart.Needs.
	needs []contract.UnitID
	// planDependsOnLogin says that the plan is another one for each way in which the
	// person is connected, so after an undo only the check of the part counts.
	planDependsOnLogin bool
	// sel names another machine only in tests.
	sel planner.Selectors
}

func (p managedPart) connect() RootPart {
	return RootPart{
		New: func() (engine.RootUnit, error) {
			u, err := p.new()
			if err != nil {
				return nil, fmt.Errorf("set up %s: %w", p.id, err)
			}
			return u, nil
		},
		Inputs: p.inputs,
		Needs:  p.needs,
		Again:  p.again,
		Notes: func(_ context.Context, u engine.RootUnit, _ contract.Inputs, p contract.Plan) ([]string, error) {
			return withManaged(u, func(m *managed.Unit) ([]string, error) { return m.PlanNotes(p) })
		},
		UndoNotes: func(ctx context.Context, u engine.RootUnit, p contract.Plan) ([]string, error) {
			return withManaged(u, func(m *managed.Unit) ([]string, error) {
				if p.ID == "" { // a person does something first, so there is no plan to approve
					return m.UndoNotes(ctx)
				}
				return m.UndoPlanNotes(p)
			})
		},
		Ways: func(ctx context.Context, u engine.RootUnit, in contract.Inputs) ([]guard.Way, error) {
			return withManaged(u, func(m *managed.Unit) ([]guard.Way, error) { return m.Ways(ctx, in) })
		},
		UndoWays: func(_ context.Context, u engine.RootUnit) ([]guard.Way, error) {
			return withManaged(u, func(m *managed.Unit) ([]guard.Way, error) { return m.UndoWays() })
		},
		Explain: func(err error) error { return managedError(p.id, err) },
		UndoStep: func(ctx context.Context, u engine.RootUnit) (string, error) {
			return withManaged(u, func(m *managed.Unit) (string, error) { return m.UndoStep(ctx) })
		},
		UndoLeft: func(u engine.RootUnit) []string {
			if m, ok := u.(*managed.Unit); ok {
				return m.UndoLeft()
			}
			return nil
		},
		// The preview shows the present value of a setting that somebody changed,
		// and the plan no longer fits when one changes after it.
		Drift: engine.DriftReapply,
		Verify: func(ctx context.Context, u engine.RootUnit) (contract.Result, error) {
			return withManaged(u, func(m *managed.Unit) (contract.Result, error) { return m.VerifyCurrent(ctx) })
		},
		Status: func(ctx context.Context, u engine.RootUnit) (contract.Status, string, error) {
			st, err := withManaged(u, func(m *managed.Unit) (contract.Status, error) { return m.Status(ctx) })
			line := p.id.String() + " is not applied."
			if st.Applied {
				line = p.id.String() + " is applied."
			}
			if err != nil {
				return st, line, err
			}
			left, err := withManaged(u, func(m *managed.Unit) ([]string, error) { return m.Remaining(ctx) })
			for _, text := range left {
				line += "\n" + text
			}
			return st, line, err
		},
		Remembered: func(u engine.RootUnit) (map[contract.ConfigKey]string, error) {
			return withManaged(u, func(m *managed.Unit) (map[contract.ConfigKey]string, error) {
				last, found, err := m.Remembered()
				if err != nil || !found {
					return nil, err //nolint:wrapcheck // it names the part already
				}
				options := map[contract.ConfigKey]string{} // not nil, also when it had none
				maps.Copy(options, last.Config)
				return options, nil
			})
		},
	}
}

// again plans the part with the options of its last apply. The plan names what the part
// needs from others and does not find, and what it would write in another way now, such
// as a file with the name that the machine had before the undo.
func (p managedPart) again(ctx context.Context, u engine.RootUnit) ([]string, error) {
	if p.planDependsOnLogin {
		return nil, nil
	}
	in, err := p.inputs(ctx, "")
	if err != nil {
		return nil, err
	}
	plan, err := u.Plan(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("look at %s again: %w", p.id, err)
	}
	if plan.Outcome != nil && *plan.Outcome == contract.OutcomeSkipped {
		return nil, nil
	}
	out := slices.Clone(plan.BlockedBy)
	for _, ch := range plan.Changes {
		if ch.Action != contract.ActionNone && !isRecord(u, ch.Target) {
			out = append(out, "the part would now set this in another way: "+string(ch.Action)+" "+ch.Target)
		}
	}
	return out, nil
}

// isRecord says that target is the record in which the kit keeps what the part changed.
// A person never looks at it, and it only follows the other changes.
func isRecord(u engine.RootUnit, target string) bool {
	m, ok := u.(*managed.Unit)
	return ok && strings.HasSuffix(target, m.RecordPath())
}

func withManaged[T any](u engine.RootUnit, do func(*managed.Unit) (T, error)) (T, error) {
	m, ok := u.(*managed.Unit)
	if !ok {
		var none T
		return none, fmt.Errorf("%T is not a managed unit", u)
	}
	out, err := do(m)
	return out, managedError(m.ID(), err)
}

// managedError gives the errors of package managed their exit codes.
func managedError(id contract.UnitID, err error) error {
	switch {
	case errors.Is(err, managed.ErrChangedByOthers):
		return NewRefusal(rulePartChanged, err)
	case errors.Is(err, managed.ErrNeedsAdministrator):
		return NewError(ClassPersonMustAct, fmt.Errorf("this needs an administrator. Run: %s", rootCommand(id, contract.VerbStatus)))
	case errors.Is(err, managed.ErrPersonFirst), errors.Is(err, platform.ErrAccountStays):
		// Something changed after the preview, which names this step itself. Or an undo was
		// cut off, and only a person knows whose account or home is there now.
		return NewError(ClassPersonMustAct, err)
	default:
		return err
	}
}

// inputs are the options of the person in the file config. Without a file they
// are those of the last apply, so nobody repeats them.
func (p managedPart) inputs(ctx context.Context, config string) (contract.Inputs, error) {
	planned, err := planPart(ctx, config, p.id, p.sel)
	if err != nil {
		return contract.Inputs{}, err
	}
	if config == "" {
		u, err := p.new()
		if err != nil {
			return contract.Inputs{}, fmt.Errorf("set up %s: %w", p.id, err)
		}
		last, found, err := u.Remembered()
		if err != nil {
			return contract.Inputs{}, managedError(p.id, err)
		}
		if found {
			last.Platform = planned.inputs.Platform
			return last, nil
		}
	}
	in, err := planned.admitted()
	if err != nil {
		return contract.Inputs{}, err
	}
	if p.settings != nil {
		maps.Copy(in.Config, p.settings(planned.settings))
	}
	if p.accounts {
		maps.Copy(in.Config, planned.accounts)
	}
	for _, key := range p.keys {
		if value, ok := planned.options[key]; ok {
			in.Config[key] = value
		}
	}
	if p.check != nil {
		err := p.check(in)
		if err != nil && config == "" {
			err = fmt.Errorf("%w. Put the options of %s into a file and name it with --%s", err, p.id, flagConfig)
		}
		if err != nil {
			return contract.Inputs{}, NewError(ClassUsage, err)
		}
	}
	return in, nil
}
