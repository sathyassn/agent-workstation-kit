package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/baseline"
)

// osMacOS is the name of macOS in contract.PlatformFacts.
const osMacOS = "macos"

// NewBaselinePart connects the baseline. options builds the configuration of
// its unit for this machine.
func NewBaselinePart(options func() (baseline.Options, error)) RootPart {
	return RootPart{
		New: func() (engine.RootUnit, error) {
			o, err := options()
			if err != nil {
				return nil, err
			}
			u, err := baseline.New(o)
			if err != nil {
				return nil, fmt.Errorf("set up the baseline: %w", err)
			}
			return u, nil
		},
		Inputs: baselineInputs(options, func(ctx context.Context, config string) (contract.Inputs, error) {
			return RootPartInputs(ctx, config, contract.UnitBaseline)
		}),
		Notes: baselineNotes,
		Verify: func(ctx context.Context, u engine.RootUnit) (contract.Result, error) {
			b, err := asBaseline(u)
			if err != nil {
				return contract.Result{}, err
			}
			res, err := b.VerifyCurrent(ctx)
			if err != nil {
				return contract.Result{}, fmt.Errorf("check the baseline: %w", err)
			}
			return res, nil
		},
		Status: baselineStatus,
	}
}

// baselineInputs returns next behind a look at the two files. One without the other
// stops the plan in the engine too, but the engine knows no way on.
func baselineInputs(options func() (baseline.Options, error), next func(context.Context, string) (contract.Inputs, error)) func(context.Context, string) (contract.Inputs, error) {
	return func(ctx context.Context, config string) (contract.Inputs, error) {
		o, err := options()
		if err != nil {
			return contract.Inputs{}, err
		}
		u, err := baseline.New(o)
		if err != nil {
			return contract.Inputs{}, fmt.Errorf("set up the baseline: %w", err)
		}
		if err := refuseLoneFile(ctx, u); err != nil {
			return contract.Inputs{}, err
		}
		return next(ctx, config)
	}
}

// refuseLoneFile refuses while one of the two files is there without the other.
func refuseLoneFile(ctx context.Context, u *baseline.Unit) error {
	lone, err := u.LoneFile(ctx)
	if err != nil {
		return NewError(ClassFailed, fmt.Errorf("look at the files of the baseline: %w", err))
	}
	switch {
	case lone == nil:
		return nil
	case errors.Is(lone, baseline.ErrReceiptWithoutRecord):
		return NewRefusal("receipt-without-record", lone)
	default:
		return NewRefusal("record-without-receipt", lone)
	}
}

// BaselineOptions returns options with the answers of the journal. What a person
// does about a lone file depends on them.
func (r RootParts) BaselineOptions(options func() (baseline.Options, error)) func() (baseline.Options, error) {
	return func() (baseline.Options, error) {
		o, err := options()
		if err != nil {
			return o, err
		}
		u, err := baseline.New(o)
		if err != nil {
			return o, fmt.Errorf("set up the baseline: %w", err)
		}
		o.Journal = func(ctx context.Context) (baseline.JournalState, error) {
			if r.OpenRun(ctx, u) != "" {
				return baseline.JournalOpen, nil
			}
			eng, fresh, err := r.openToRead(ctx, u)
			if err != nil || fresh {
				return baseline.JournalNothing, err
			}
			if eng == nil {
				return baseline.JournalNothing, fmt.Errorf("read the journal: %w", fs.ErrPermission)
			}
			_, applied, err := eng.LatestVerifiedReceipt(u.ID())
			if err != nil {
				return baseline.JournalNothing, rootStepError(err)
			}
			if applied {
				return baseline.JournalApplied, nil
			}
			return baseline.JournalNothing, nil
		}
		return o, nil
	}
}

// BaselineRevertStep returns next, which stands for a RootParts.RevertResolver. When
// the preview of the undo has nothing to undo, or stops at a missing file, it names a
// lone file and the way on.
func BaselineRevertStep(next func(context.Context, RootSelection) (*RootRevertStep, error)) func(context.Context, RootSelection) (*RootRevertStep, error) {
	return func(ctx context.Context, sel RootSelection) (*RootRevertStep, error) {
		step, err := next(ctx, sel)
		if step == nil || sel.Purpose != RootPreview {
			return step, err
		}
		u, ok := step.Unit.(*baseline.Unit)
		if !ok {
			return step, err
		}
		if err == nil {
			if doc, ok := step.Report.Document.(rootChangeDocument); ok && doc.Saved {
				return step, nil
			}
		} else if !errors.Is(err, engine.ErrRootInputsChanged) && !errors.Is(err, baseline.ErrNothingToUndo) {
			return step, err
		}
		if lone := refuseLoneFile(ctx, u); lone != nil {
			return nil, lone
		}
		return step, err
	}
}

func asBaseline(u engine.RootUnit) (*baseline.Unit, error) {
	b, ok := u.(*baseline.Unit)
	if !ok {
		return nil, fmt.Errorf("%T is not the baseline unit", u)
	}
	return b, nil
}

// plannedPart is what the planner says about one administrator part on this
// machine.
type plannedPart struct {
	unit     planner.Unit
	inputs   contract.Inputs
	alwaysOn bool
	settings planner.Settings
	// options are those of every part in the file of --config.
	options map[contract.ConfigKey]string
	// accounts are the names of the accounts, under the keys keyAgent, keyAdmin and
	// keyPeople.
	accounts map[contract.ConfigKey]string
}

// The names of the accounts as every part gets them that asks for them. A list has
// commas.
const (
	keyAgent  contract.ConfigKey = "accounts.agent"
	keyAdmin  contract.ConfigKey = "accounts.admin"
	keyPeople contract.ConfigKey = "accounts.people"
)

// plannedAccounts are the names in the plan. The planner makes up a name for the
// account that sets the machine up when the file names none. That one is left out.
func plannedAccounts(cfg planner.Config, a planner.Accounts) map[contract.ConfigKey]string {
	out := map[contract.ConfigKey]string{}
	for key, names := range map[contract.ConfigKey][]string{keyAgent: {a.Agent}, keyAdmin: {a.Admin}, keyPeople: a.People} {
		if cfg.Accounts.Setup == "" {
			names = slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == a.ConductorBefore })
		}
		if len(names) > 0 {
			out[key] = strings.Join(names, ",")
		}
	}
	return out
}

// planPart resolves the platform of this machine through the planner, so only
// a listed release is admitted and the configuration can leave unit out. sel
// names another machine only in tests.
func planPart(ctx context.Context, config string, unit contract.UnitID, sel planner.Selectors) (plannedPart, error) {
	cfg, err := readPlanningConfig(config)
	if err != nil {
		return plannedPart{}, err
	}
	sel.Units = []contract.UnitID{unit}
	p, err := planner.Build(ctx, cfg, sel)
	if err != nil {
		return plannedPart{}, planningError(err)
	}
	facts := p.Target.PlatformFacts
	if facts.OS == platform.Darwin {
		facts.OS = osMacOS
	}
	for _, planned := range p.Units {
		if planned.ID == unit {
			return plannedPart{
				unit:     planned,
				inputs:   contract.Inputs{Platform: facts, FormFactor: p.FormFactor, Topology: p.Topology, Config: map[contract.ConfigKey]string{}},
				alwaysOn: p.Settings.AlwaysOnServices,
				settings: p.Settings,
				options:  cfg.Options,
				accounts: plannedAccounts(cfg, p.Accounts),
			}, nil
		}
	}
	return plannedPart{}, NewError(ClassFailed, fmt.Errorf("the plan does not name %s", unit))
}

// admitted refuses a part that the plan leaves out on this machine.
func (p plannedPart) admitted() (contract.Inputs, error) {
	if p.unit.Outcome != nil {
		return contract.Inputs{}, NewRefusal("left-out-by-plan", fmt.Errorf(
			"%s is %s on this machine: %s", p.unit.ID, *p.unit.Outcome, p.unit.Reason))
	}
	return p.inputs, nil
}

// RootPartInputs returns the inputs of unit on this machine. It refuses a unit
// that the plan leaves out.
func RootPartInputs(ctx context.Context, config string, unit contract.UnitID) (contract.Inputs, error) {
	p, err := planPart(ctx, config, unit, planner.Selectors{})
	if err != nil {
		return contract.Inputs{}, err
	}
	return p.admitted()
}

func baselineNotes(_ context.Context, u engine.RootUnit, _ contract.Inputs, p contract.Plan) ([]string, error) {
	b, err := asBaseline(u)
	if err != nil {
		return nil, err
	}
	record, ok := b.Planned(p.ID)
	if !ok {
		return nil, nil
	}
	if !record.CapturedAt.IsZero() {
		return []string{"The baseline was recorded on " + record.CapturedAt.UTC().Format(time.RFC3339) + ". It is never overwritten."}, nil
	}
	s := record.State
	notes := []string{fmt.Sprintf(
		"It records how this machine is now: %d packages, %d accounts, %d groups, %d services, %d files, the names of the machine, the firewall and remote login.",
		len(s.Packages), len(s.Accounts), len(s.Groups), len(s.Services), len(s.Files))}
	if record.Label == contract.BaselineLabelAsFound {
		return append(notes, "Label: as-found, because an earlier setup already changed this machine: "+strings.Join(record.AsFoundReasons, ", ")), nil
	}
	return append(notes, "Label: pre-kit, because no sign of an earlier setup was found."), nil
}

func baselineStatus(ctx context.Context, u engine.RootUnit) (contract.Status, string, error) {
	b, err := asBaseline(u)
	if err != nil {
		return contract.Status{}, "", err
	}
	st, err := b.Status(ctx)
	if errors.Is(err, fs.ErrPermission) {
		return contract.Status{}, "", hiddenBaseline(ctx, b)
	}
	if err != nil {
		return contract.Status{}, "", fmt.Errorf("read the baseline: %w", err)
	}
	export, found, err := b.PublicReceipt(ctx)
	if err != nil && !errors.Is(err, baseline.ErrCorruptBaseline) {
		return contract.Status{}, "", fmt.Errorf("read the baseline: %w", err)
	}
	switch {
	case found && st.Applied:
		return st, fmt.Sprintf("The baseline was recorded on %s (%s).", export.CapturedAt.UTC().Format(time.RFC3339), export.Label), nil
	case st.Applied || len(st.Drift) > 0:
		return st, "The baseline is damaged.", nil
	default:
		return st, "This machine has no baseline.", nil
	}
}

// hiddenBaseline says what the account can see, and which command can tell the rest.
// One of the files alone says nothing about the other one.
func hiddenBaseline(ctx context.Context, b *baseline.Unit) error {
	seen := "This account sees no public receipt"
	export, found, err := b.PublicReceipt(ctx)
	switch {
	case found:
		seen = fmt.Sprintf("This account sees only a public receipt of %s (%s)", export.CapturedAt.UTC().Format(time.RFC3339), export.Label)
	case err != nil:
		seen = "This account cannot use the public receipt: " + err.Error()
	}
	return NewError(ClassPersonMustAct, fmt.Errorf(
		"this needs an administrator, because only an administrator can read both files of the baseline. %s. To see whether this machine has a baseline, run: %s",
		seen, rootCommand(contract.UnitBaseline, contract.VerbStatus)))
}
