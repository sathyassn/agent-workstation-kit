package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/health"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentplacement"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
	"github.com/sathyassn/agent-workstation-kit/internal/units/runawaywatch"
)

// openedPart is a part of an account that is ready for questions.
type openedPart struct {
	unit contract.Unit
	// verify can be nil. Then what the part should hold depends on options that no
	// journal keeps, and only the comparison with the last apply counts.
	verify func(ctx context.Context) (contract.Result, error)
	// notKnown says what the comparison leaves out. It is empty when that is nothing.
	notKnown string
}

// accountPartHealth is a part of one account for the health check. It is false for
// a part that no command of an account changes in this version.
//
// Whether the kit applied a part comes from its journal. The units cannot say it:
// they call themselves not applied as soon as something differs, so an edit would
// look like a part that nobody applied.
func accountPartHealth(opts Options, id contract.UnitID) (health.Part, bool) {
	open := accountPartOpener(opts, id)
	if open == nil {
		return nil, false
	}
	return accountPartAnswer{opts: opts, id: id, open: open}, true
}

func accountPartOpener(opts Options, id contract.UnitID) func(ctx context.Context) (openedPart, error) {
	if part, ok := findAccountPart(id); ok {
		return func(context.Context) (openedPart, error) { return openSharedPart(opts, part) }
	}
	switch id {
	case contract.UnitAgentPlacement:
		return func(ctx context.Context) (openedPart, error) {
			r, err := readAgentPlacement(ctx, opts, &sharedFlags{}, "", "")
			p := openedPart{unit: r.unit, notKnown: r.notKnown()}
			if err == nil && r.lost == "" {
				p.verify = func(ctx context.Context) (contract.Result, error) { return checkPlacementFiles(ctx, r) }
			}
			return p, err
		}
	case contract.UnitAgentSettings:
		return func(ctx context.Context) (openedPart, error) { return openSettingsPart(ctx, opts) }
	case contract.UnitRunawayWatch:
		return func(ctx context.Context) (openedPart, error) {
			u, err := resolveRunawayWatch(ctx, opts, &sharedFlags{})
			if err != nil {
				return openedPart{}, err
			}
			return openedPart{unit: u, verify: func(ctx context.Context) (contract.Result, error) {
				rep, err := u.Check(ctx)
				return rep.Result(), runawayWatchError(err)
			}}, nil
		}
	case contract.UnitOrca:
		return func(context.Context) (openedPart, error) {
			r, err := resolveOrca(opts, &sharedFlags{}, "")
			return openedPart{unit: r.unit}, err
		}
	}
	return nil
}

// checkPlacementFiles compares the files with the options of the last apply, as verify
// does. The comparison with the journal alone skips a startup file without the hook. The
// running programs are left out: one that started before the apply is no fault.
func checkPlacementFiles(ctx context.Context, r resolvedAgentPlacement) (contract.Result, error) {
	res := contract.Result{Unit: contract.UnitAgentPlacement, Outcome: contract.OutcomeVerified}
	st, err := r.unit.Status(ctx)
	if err != nil {
		return res, mapAgentPlacementError(err)
	}
	for _, path := range st.Drift {
		res.Outcome = contract.OutcomeStale
		res.Checks = append(res.Checks, contract.CheckResult{
			Name: placementFileCheck, Detail: path + " is not as the options of the last apply ask for",
		})
	}
	return res, nil
}

func openSharedPart(opts Options, part accountPart) (openedPart, error) {
	r, err := newPartRun(opts, &sharedFlags{}, part, contract.VerbVerify)
	if err != nil {
		return openedPart{}, err
	}
	return openedPart{unit: r.unit, verify: func(ctx context.Context) (contract.Result, error) {
		p, err := r.unit.Plan(ctx, r.inputs())
		if err != nil {
			return contract.Result{}, fmt.Errorf("plan %s: %w", part.id, err)
		}
		if u, ok := r.unit.(journalUnit); ok {
			return u.VerifyLast(ctx, p)
		}
		return r.unit.Verify(ctx, p)
	}}, nil
}

func openSettingsPart(ctx context.Context, opts Options) (openedPart, error) {
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	r, u, p, err := checkAgentSettings(cmd, opts, &sharedFlags{})
	if err != nil {
		return openedPart{}, err
	}
	return openedPart{unit: u, verify: func(ctx context.Context) (contract.Result, error) {
		res, err := u.Verify(ctx, p)
		if err != nil {
			return res, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if res.Outcome == contract.OutcomeSkipped {
			res.Checks = nil // there is nothing here to check
		}
		if left := r.notSetUp(); len(left) > 0 {
			res.Checks = append(res.Checks, contract.CheckResult{Name: agentsettings.CheckPrograms, Detail: strings.Join(left, " ")})
		}
		return res, nil
	}}, nil
}

// accountPartAnswer asks one part of an account. It changes nothing.
type accountPartAnswer struct {
	opts Options
	id   contract.UnitID
	open func(ctx context.Context) (openedPart, error)
}

func (a accountPartAnswer) ID() contract.UnitID { return a.id }

// Status says from the journal whether the kit applied the part, and what somebody
// changed since. Drift names a file that an undo left, too.
func (a accountPartAnswer) Status(ctx context.Context) (contract.Status, error) {
	st := contract.Status{Unit: a.id, Drift: []string{}}
	if a.opts.effectiveUID() == 0 {
		return st, health.ErrNeedsOtherAccount
	}
	if err := interruptedFirst(ctx, a.opts, a.id, nil); err != nil {
		return st, err
	}
	last, left, err := partRun{opts: a.opts, flags: &sharedFlags{}, part: accountPart{id: a.id}}.lastApply()
	if err != nil || (last == nil && len(left) == 0) {
		return st, err
	}
	p, err := a.open(ctx)
	if err != nil {
		return st, err
	}
	if last != nil && undoneByItsCommand(p.unit, *last) {
		if last = nil; len(left) == 0 {
			return st, nil
		}
	}
	var now contract.Status
	switch u := p.unit.(type) {
	case interface {
		StatusWithJournal(ctx context.Context, last *contract.Receipt, left []string) (contract.Status, error)
	}:
		now, err = u.StatusWithJournal(ctx, last, left)
	case interface {
		StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error)
	}:
		now, err = u.StatusWithReceipt(ctx, last)
	default:
		err = errors.New("the part cannot compare itself with its journal")
	}
	if err != nil {
		return st, fmt.Errorf("status of %s: %w", a.id, err)
	}
	st.Applied, st.LastReceipt, st.Drift = true, last, append(st.Drift, now.Drift...)
	for _, path := range left {
		if !slices.ContainsFunc(st.Drift, func(d string) bool { return strings.Contains(d, path) }) {
			st.Drift = append(st.Drift, "an earlier undo left "+path+", because it was changed after wskit wrote it")
		}
	}
	if len(st.Drift) > 0 && p.notKnown != "" { // otherwise PersonStep says it
		st.Drift = append(st.Drift, p.notKnown)
	}
	return st, nil
}

// undoneByItsCommand says whether last is the undo of a part. The revert commands of
// agent-placement, orca and runaway-watch run as a change of their own, and the journal
// keeps it as a verified run. All other parts are undone by the engine, which marks the
// runs that it took back.
func undoneByItsCommand(unit contract.Unit, last contract.Receipt) bool {
	always := "" // a file that every apply leaves in place
	switch u := unit.(type) {
	case *agentplacement.Unit:
		always = u.WrapperPath()
	case *runawaywatch.Unit:
		always = u.StartFile()
	}
	return isRevertReceipt(last, always)
}

// VerifyCurrent checks the part as its own verify command does without options.
func (a accountPartAnswer) VerifyCurrent(ctx context.Context) (contract.Result, error) {
	p, err := a.open(ctx)
	if err != nil {
		return contract.Result{}, err
	}
	if p.verify == nil {
		return contract.Result{Unit: a.id, Outcome: contract.OutcomeVerified}, nil
	}
	return p.verify(ctx)
}

// PersonStep asks for the options of agent-placement when nothing says which ones the
// last apply had. A file that somebody changed comes first: Status names that.
func (a accountPartAnswer) PersonStep(ctx context.Context) (string, error) {
	if a.id != contract.UnitAgentPlacement {
		return "", nil
	}
	p, err := a.open(ctx)
	if err != nil || p.notKnown == "" {
		return "", err
	}
	if st, err := a.Status(ctx); err != nil || len(st.Drift) > 0 {
		return "", err
	}
	return p.notKnown, nil
}

var (
	_ health.Part          = accountPartAnswer{}
	_ health.PersonStepper = accountPartAnswer{}
)
