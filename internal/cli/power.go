package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
	"github.com/sathyassn/agent-workstation-kit/internal/units/power"
)

const (
	powerSchemaVersion = 1
	cmdComeback        = "comeback"
	rulePowerMacOnly   = "macos-only"
	rulePowerChanged   = "power-changed-by-others"
)

// PowerHooks connects the power commands that change nothing to the host.
// Tests replace every part of it; the zero value reads the real Mac.
type PowerHooks struct {
	// OS overrides runtime.GOOS.
	OS string
	// Platform and FormFactor override what the planner detects.
	Platform   string
	FormFactor contract.FormFactor
	// Unit configures the power unit.
	Unit power.Options
	// Now overrides time.Now.
	Now func() time.Time
}

type powerSettingDocument struct {
	power.SettingState
	Command     string `json:"command,omitempty"`
	UndoCommand string `json:"undo_command,omitempty"`
}

type powerPlanDocument struct {
	SchemaVersion int                    `json:"schema_version"`
	Unit          contract.UnitID        `json:"unit"`
	Outcome       *contract.Outcome      `json:"outcome"`
	Reason        string                 `json:"reason,omitempty"`
	Settings      []powerSettingDocument `json:"settings"`
	Notes         []string               `json:"notes"`
	RecordPath    string                 `json:"record_path"`
}

type powerVerifyDocument struct {
	SchemaVersion int                    `json:"schema_version"`
	Unit          contract.UnitID        `json:"unit"`
	Outcome       contract.Outcome       `json:"outcome"`
	Reason        string                 `json:"reason,omitempty"`
	Checks        []contract.CheckResult `json:"checks"`
}

type powerComebackDocument struct {
	SchemaVersion int             `json:"schema_version"`
	Unit          contract.UnitID `json:"unit"`
	power.ComebackReport
}

// powerCommand holds what one power command works with.
type powerCommand struct {
	hooks PowerHooks
	flags *sharedFlags
	unit  *power.Unit
	// openRun is Options.OpenRootRun, for this unit. It is empty when no run is open.
	openRun func(context.Context) string
}

func newPowerCommand(opts Options, flags *sharedFlags) powerCommand {
	hooks := PowerHooks{}
	if opts.Power != nil {
		hooks = *opts.Power
	}
	if hooks.OS == "" {
		hooks.OS = runtime.GOOS
	}
	if hooks.Now == nil {
		hooks.Now = time.Now
	}
	unit := power.New(hooks.Unit)
	return powerCommand{hooks: hooks, flags: flags, unit: unit, openRun: func(ctx context.Context) string {
		if opts.OpenRootRun == nil {
			return ""
		}
		return opts.OpenRootRun(ctx, unit)
	}}
}

// wirePowerUnit adds the power commands. apply and revert use the shared path
// of the administrator parts; the others change nothing.
func wirePowerUnit(unitCmd *cobra.Command, opts Options, flags *sharedFlags) {
	add := func(use, short string, run func(powerCommand, *cobra.Command) error) {
		unitCmd.AddCommand(&cobra.Command{
			Use: use, Short: short, Args: cobra.NoArgs,
			RunE: runE(func(cmd *cobra.Command, _ []string) error {
				if flags.apply {
					return NewRefusal(apReadOnlyRule, fmt.Errorf("power %s does not accept --apply", use))
				}
				return run(newPowerCommand(opts, flags), cmd)
			}),
		})
	}
	add(contract.VerbPlan.String(), "plan the power unit", powerCommand.preview)
	add(contract.VerbVerify.String(), "verify the power unit", powerCommand.verify)
	add(contract.VerbStatus.String(), "status the power unit", powerCommand.status)
	add(contract.VerbExplain.String(), "explain the power unit", powerCommand.explain)
	add(cmdComeback, "check whether this Mac comes back after a power cut (changes nothing)", powerCommand.comeback)

	selection := func() RootSelection {
		return RootSelection{Units: []contract.UnitID{contract.UnitPower}, Config: flags.config, ApprovePlan: flags.approvePlan}
	}
	apply := newStubCommand(contract.VerbApply.String(), "apply the power unit")
	wireRootApply(apply, opts, flags, selection)
	revert := newStubCommand(contract.VerbRevert.String(), "revert the power unit")
	wireRootRevert(revert, opts, flags, selection)
	unitCmd.AddCommand(apply, revert)
}

// NewPowerPart connects power to the shared path of the administrator parts.
func NewPowerPart(options power.Options) RootPart {
	return newPowerPart(options, planner.Selectors{})
}

// newPowerPart takes selectors, so a test can name another Mac.
func newPowerPart(options power.Options, sel planner.Selectors) RootPart {
	return RootPart{
		New: func() (engine.RootUnit, error) {
			o := options
			if o.Provider == nil && runtime.GOOS == platform.Darwin {
				provider, err := darwin.NewPowerProvider()
				if err != nil {
					return nil, fmt.Errorf("set up power: %w", err)
				}
				o.Provider = provider
			}
			return power.New(o), nil
		},
		Inputs: func(ctx context.Context, config string) (contract.Inputs, error) {
			p, err := planPower(ctx, config, sel)
			if err != nil {
				return contract.Inputs{}, err
			}
			return p.admitted()
		},
		Notes:     powerNotes,
		UndoNotes: powerUndoNotes,
		Drift:     engine.DriftReapply,
		Explain: func(err error) error {
			for _, own := range []error{power.ErrChangedByOthers, power.ErrNeedsAdministrator, power.ErrInvalidConfig} {
				if errors.Is(err, own) {
					return powerError(err)
				}
			}
			return err
		},
	}
}

func asPower(u engine.RootUnit) (*power.Unit, error) {
	p, ok := u.(*power.Unit)
	if !ok {
		return nil, fmt.Errorf("%T is not the power unit", u)
	}
	return p, nil
}

// powerNotes shows the values before and after, and the commands by hand. The
// reason of a skipped unit is already in the plan.
func powerNotes(_ context.Context, u engine.RootUnit, _ contract.Inputs, p contract.Plan) ([]string, error) {
	unit, planned, err := plannedPower(u, p)
	if err != nil {
		return nil, err
	}
	a := planned.Assessment
	if a.Skip != "" {
		return nil, nil
	}
	view, err := newPowerView(a, unit.RecordPath())
	if err != nil {
		return nil, powerError(err)
	}
	return append(view.lines, view.byHand...), nil
}

// plannedPower returns what p was made from.
func plannedPower(u engine.RootUnit, p contract.Plan) (*power.Unit, power.Planned, error) {
	unit, err := asPower(u)
	if err != nil {
		return nil, power.Planned{}, err
	}
	planned, ok := unit.Planned(p.ID)
	if !ok {
		return nil, power.Planned{}, fmt.Errorf("the plan %s was not made by this command", p.ID)
	}
	return unit, planned, nil
}

// powerUndoNotes shows the values that the undo puts back.
func powerUndoNotes(_ context.Context, u engine.RootUnit, p contract.Plan) ([]string, error) {
	_, planned, err := plannedPower(u, p)
	if err != nil {
		return nil, err
	}
	lines := []string{"Undo puts back the values from before the kit:"}
	for _, s := range planned.Undo {
		if s.Done {
			lines = append(lines, "  "+s.Label+": "+s.Current+", already as before")
			continue
		}
		lines = append(lines, "  "+s.Label+": "+s.Current+" becomes "+s.Earlier)
	}
	return lines, nil
}

// planPower resolves the settings through the planner, so the presets and the
// person's configuration decide in one place.
func planPower(ctx context.Context, config string, sel planner.Selectors) (plannedPart, error) {
	p, err := planPart(ctx, config, contract.UnitPower, sel)
	if err != nil {
		return plannedPart{}, err
	}
	p.inputs.Config[power.KeyAlwaysOn] = strconv.FormatBool(p.alwaysOn)
	return p, nil
}

// inputs returns the inputs of the unit. A non-empty reason means that the
// unit does nothing on this machine.
func (p powerCommand) inputs(ctx context.Context) (contract.Inputs, string, error) {
	planned, err := planPower(ctx, p.flags.config, planner.Selectors{Platform: p.hooks.Platform, FormFactor: p.hooks.FormFactor})
	if err != nil {
		return contract.Inputs{}, "", err
	}
	if planned.unit.Outcome != nil {
		return planned.inputs, planned.unit.Reason, nil
	}
	return planned.inputs, "", nil
}

// powerView is an assessment for a person and for --json.
type powerView struct {
	settings []powerSettingDocument
	lines    []string
	// byHand holds the same change and its undo as commands. It is empty when
	// there is nothing to change.
	byHand []string
}

func newPowerView(a power.Assessment, recordPath string) (powerView, error) {
	v := powerView{settings: []powerSettingDocument{}, lines: []string{"Power settings of this Mac on wall power:"}}
	var commands, undo []string
	for _, s := range a.Settings {
		item := powerSettingDocument{SettingState: s}
		switch {
		case !s.Known:
			v.lines = append(v.lines, "  "+s.Label+": not known to this Mac, stays as it is")
		case !s.Change:
			v.lines = append(v.lines, "  "+s.Label+": "+s.Value+", no change")
		default:
			v.lines = append(v.lines, "  "+s.Label+": "+s.Value+" becomes "+s.Wanted)
			var err error
			if item.Command, err = darwin.PowerCommand(s.Key, s.Wanted); err != nil {
				return powerView{}, fmt.Errorf("show the change by hand: %w", err)
			}
			if item.UndoCommand, err = darwin.PowerCommand(s.Key, s.Value); err != nil {
				return powerView{}, fmt.Errorf("show the undo by hand: %w", err)
			}
			commands = append(commands, "  "+item.Command)
			undo = append(undo, "  "+item.UndoCommand)
		}
		v.settings = append(v.settings, item)
	}
	for _, note := range a.Notes {
		v.lines = append(v.lines, "Note: "+note)
	}
	if len(commands) == 0 {
		return v, nil
	}
	v.lines = append(v.lines, "The earlier values are recorded in "+recordPath+" before the first change.")
	v.byHand = append(v.byHand, "The same change by hand:")
	v.byHand = append(v.byHand, commands...)
	v.byHand = append(v.byHand, "To go back by hand:")
	v.byHand = append(v.byHand, undo...)
	return v, nil
}

func (p powerCommand) write(cmd *cobra.Command, doc any, text string) error {
	if err := configRenderer(cmd, p.flags.json).WriteResult(doc, strings.TrimSuffix(text, "\n")); err != nil {
		return fmt.Errorf("write power result: %w", err)
	}
	return nil
}

func (p powerCommand) preview(cmd *cobra.Command) error {
	ctx := cmd.Context()
	in, reason, err := p.inputs(ctx)
	if err != nil {
		return err
	}
	doc := powerPlanDocument{
		SchemaVersion: powerSchemaVersion, Unit: contract.UnitPower,
		Settings: []powerSettingDocument{}, Notes: []string{}, RecordPath: p.unit.RecordPath(),
	}
	var a power.Assessment
	if reason == "" {
		if a, err = p.unit.Assess(ctx, in); err != nil {
			return powerError(err)
		}
		reason = a.Skip
	}
	if reason != "" {
		skipped := contract.OutcomeSkipped
		doc.Outcome, doc.Reason = &skipped, reason
		return p.write(cmd, doc, "power skipped. "+reason)
	}

	view, err := newPowerView(a, doc.RecordPath)
	if err != nil {
		return powerError(err)
	}
	doc.Settings = view.settings
	doc.Notes = append(doc.Notes, a.Notes...)
	lines := view.lines
	if len(view.byHand) == 0 {
		lines = append(lines, "Nothing to change.")
	} else {
		lines = append(lines, "Preview only. An administrator prepares the change with: "+rootCommand(contract.UnitPower, contract.VerbApply))
		lines = append(lines, view.byHand...)
	}
	return p.write(cmd, doc, strings.Join(lines, "\n"))
}

func (p powerCommand) verify(cmd *cobra.Command) error {
	in, reason, err := p.inputs(cmd.Context())
	if err != nil {
		return err
	}
	doc := powerVerifyDocument{SchemaVersion: powerSchemaVersion, Unit: contract.UnitPower, Outcome: contract.OutcomeSkipped, Reason: reason, Checks: []contract.CheckResult{}}
	if reason == "" {
		res, skip, err := p.unit.VerifyCurrent(cmd.Context(), in)
		if err != nil {
			return powerError(err)
		}
		res = resultWithOpenRun(res, p.openRun(cmd.Context()))
		doc.Outcome, doc.Reason, doc.Checks = res.Outcome, skip, res.Checks
	}
	var b strings.Builder
	b.WriteString("power verify: " + string(doc.Outcome) + "\n")
	if doc.Reason != "" {
		b.WriteString("  " + doc.Reason + "\n")
	}
	for _, c := range doc.Checks {
		label := statusLabelPass
		if !c.OK {
			label = statusLabelFail
		}
		b.WriteString("  " + label + " " + string(c.Name) + ": " + c.Detail + "\n")
	}
	if err := p.write(cmd, doc, b.String()); err != nil {
		return err
	}
	if doc.Outcome == contract.OutcomeFailed {
		return NewError(ClassFailed, errResultReported)
	}
	return nil
}

func (p powerCommand) status(cmd *cobra.Command) error {
	st, err := p.unit.Status(cmd.Context())
	if err != nil {
		return powerError(err)
	}
	line := "The kit has not changed a power setting on this Mac."
	if st.Applied {
		line = "The kit changed power settings on this Mac."
	}
	st, line = statusWithOpenRun(st, line, p.openRun(cmd.Context()))
	var b strings.Builder
	b.WriteString(line + "\n")
	for _, d := range st.Drift {
		b.WriteString("  DRIFT " + d + "\n")
	}
	if err := p.write(cmd, unitStatusDocument{SchemaVersion: powerSchemaVersion, Unit: st.Unit, Applied: st.Applied, Drift: st.Drift}, b.String()); err != nil {
		return err
	}
	if len(st.Drift) > 0 {
		return NewError(ClassDrift, errResultReported)
	}
	return nil
}

func (p powerCommand) comeback(cmd *cobra.Command) error {
	if p.hooks.OS != platform.Darwin {
		return NewRefusal(rulePowerMacOnly, errors.New("power comeback checks a Mac only"))
	}
	cfg, err := readPlanningConfig(p.flags.config)
	if err != nil {
		return err
	}
	if err := cfg.Power.Validate(); err != nil {
		return planningError(err)
	}
	report, err := p.unit.Comeback(cmd.Context(), power.ComebackInput{
		People:             namedPeople(cfg),
		ColdStartConfirmed: cfg.Power.ColdStartConfirmed,
		Now:                p.hooks.Now(),
	})
	if err != nil {
		return powerError(err)
	}
	var b strings.Builder
	b.WriteString("Does this Mac come back after a power cut?\n")
	for _, f := range report.Facts {
		b.WriteString("  " + strings.ToUpper(string(f.Answer)) + "  " + f.Question + " " + f.Detail + "\n")
	}
	b.WriteString(report.PersonMust + "\n")
	if err := p.write(cmd, powerComebackDocument{SchemaVersion: powerSchemaVersion, Unit: contract.UnitPower, ComebackReport: report}, b.String()); err != nil {
		return err
	}
	switch {
	case report.Any(power.AnswerNo):
		return NewError(ClassFailed, errResultReported)
	case !report.All(power.AnswerYes):
		return NewError(ClassPersonMustAct, errResultReported)
	}
	return nil
}

// namedPeople returns the accounts of people in the configuration. The agent
// account is never one of them.
func namedPeople(cfg planner.Config) []string {
	names := slices.Clone(cfg.Accounts.People)
	for _, name := range []string{cfg.Accounts.Admin, cfg.Accounts.Setup} {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if cfg.Topology == contract.TopologySingle {
		return names
	}
	return slices.DeleteFunc(names, func(name string) bool { return name == cfg.Accounts.Agent })
}

func (p powerCommand) explain(cmd *cobra.Command) error {
	sources, err := registry.LoadEmbeddedSources()
	if err != nil {
		return NewError(ClassFailed, fmt.Errorf("load sources: %w", err))
	}
	exp := contract.Explain{
		SchemaVersion: powerSchemaVersion,
		Subject:       contract.UnitPower.String(),
		What:          "Turns off sleep on wall power and turns on starting again after a power failure, on a Mac that stands in one place.",
		Why:           "A Mac that sleeps or stays off after a power cut stops the agents that run on it.",
		Options: []string{
			"always_on_services=true (default on a fixed workstation): set both values",
			"always_on_services=false: change nothing",
			"a portable Mac: change nothing, whatever the setting is",
		},
		Default:          json.RawMessage(`true`),
		Risk:             "The Mac uses more energy because it never sleeps. The display setting is not changed. With disk encryption on, a person must still unlock the disk and sign in after each power cut.",
		Undo:             "Run `" + rootCommand(contract.UnitPower, contract.VerbRevert) + "` and approve the preview. Undo puts back the exact earlier values and refuses when somebody changed one since.",
		ManualEquivalent: "sudo pmset -c sleep 0 && sudo pmset -c autorestart 1",
		Sources:          registry.SourcesForUnit(sources, contract.UnitPower),
	}
	text := fmt.Sprintf("%s\nWhat: %s\nWhy: %s\nRisk: %s\nUndo: %s\nManual: %s\n",
		exp.Subject, exp.What, exp.Why, exp.Risk, exp.Undo, exp.ManualEquivalent)
	for _, o := range exp.Options {
		text += "  - " + o + "\n"
	}
	for _, s := range exp.Sources {
		text += "Source: " + s.URL + " (" + s.Purpose + ")\n"
	}
	return p.write(cmd, exp, text)
}

func powerError(err error) error {
	switch {
	case errors.Is(err, power.ErrChangedByOthers):
		return NewRefusal(rulePowerChanged, err)
	case errors.Is(err, power.ErrNeedsAdministrator):
		return NewError(ClassPersonMustAct, fmt.Errorf("%w; run the command with sudo", err))
	case errors.Is(err, power.ErrInvalidConfig):
		return NewError(ClassUsage, err)
	case errors.Is(err, context.Canceled):
		return NewError(ClassCancelled, err)
	default:
		return NewError(ClassFailed, err)
	}
}
