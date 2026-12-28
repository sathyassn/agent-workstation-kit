package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/conductor"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/ui"
	"github.com/sathyassn/agent-workstation-kit/internal/units/orca"
)

const (
	ruleSupportedPlatform = "supported-platform"

	flagPurpose    = "purpose"
	flagTier       = "tier"
	flagTopology   = "topology"
	flagExportPlan = "export-plan"
)

var errNextReported = errors.New("next action already written")

func checkPreviewSelectors(root, cmd *cobra.Command, f *sharedFlags) error {
	flags := root.PersistentFlags()
	if !flags.Changed(flagPlatform) && !flags.Changed(flagFormFactor) {
		return nil
	}
	if f.apply || cmd.Name() == contract.VerbApply.String() {
		return NewRefusal("preview-selectors", errors.New("--platform and --form-factor cannot be used with apply"))
	}
	if cmd.Parent() != root || cmd.Name() != contract.VerbPlan.String() {
		return NewError(ClassUsage, errors.New("--platform and --form-factor are preview selectors for plan"))
	}
	for _, flag := range []string{flagPlatform, flagFormFactor} {
		if flags.Changed(flag) && flags.Lookup(flag).Value.String() == "" {
			return NewError(ClassUsage, fmt.Errorf("--%s needs a value", flag))
		}
	}
	return nil
}

func newPlanCommand(opts Options, f *sharedFlags) *cobra.Command {
	var purpose, tier, topology, export, planFile string
	cmd := &cobra.Command{
		Use:   contract.VerbPlan.String(),
		Short: "Show the resolved setup plan",
		Args:  cobra.NoArgs,
	}
	flags := cmd.Flags()
	flags.StringVar(&purpose, flagPurpose, "", "select developer or agent-host")
	flags.StringVar(&tier, flagTier, "", "select minimal, standard or full")
	flags.StringVar(&topology, flagTopology, "", "select single or separate accounts")
	flags.StringVar(&export, flagExportPlan, "", "write the plan JSON to a new private file outside the kit checkout")
	flags.StringVar(&planFile, flagPlanFile, "", "show an exported plan")
	addUnitFlag(cmd)
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		if f.apply {
			return NewRefusal("plan-is-read-only", errors.New("plan does not accept --apply"))
		}
		if planFile != "" {
			for _, flag := range []string{flagConfig, flagPlatform, flagFormFactor, flagPurpose, flagTier, flagTopology, flagUnit, flagStage, flagExportPlan} {
				if cmd.Flags().Changed(flag) {
					return NewError(ClassUsage, fmt.Errorf("--plan-file cannot be combined with --%s", flag))
				}
			}
			p, err := readPlan(planFile)
			if err != nil {
				return err
			}
			return printPlan(configRenderer(cmd, f.json), p, opts)
		}
		c, err := readPlanningConfig(f.config)
		if err != nil {
			return err
		}
		if purpose != "" {
			c.Purpose = planner.Purpose(purpose)
		}
		if tier != "" {
			c.Tier = planner.Tier(tier)
		}
		if topology != "" {
			c.Topology = contract.Topology(topology)
		}
		for _, flag := range []string{flagPurpose, flagTier, flagTopology, flagExportPlan, flagPlanFile} {
			if flags.Changed(flag) && flags.Lookup(flag).Value.String() == "" {
				return NewError(ClassUsage, fmt.Errorf("--%s needs a value", flag))
			}
		}
		selection := planner.Selectors{Platform: f.platform, FormFactor: contract.FormFactor(f.formFactor), Stage: f.stage.stage}
		selection.Units = flags.Lookup(flagUnit).Value.(*unitListValue).units
		p, err := planner.Build(cmd.Context(), c, selection)
		if err != nil {
			return planningError(err)
		}
		if _, err := renderWorkflowAgentPlacement(p, opts); err != nil {
			return err
		}
		if export != "" {
			note, err := exportPlan(opts, export, p)
			if err != nil {
				return err
			}
			if note != "" {
				cmd.PrintErrln(note)
			}
		}
		return printPlan(configRenderer(cmd, f.json), p, opts)
	})
	return cmd
}

func newNextCommand(opts Options, f *sharedFlags) *cobra.Command {
	var planFile string
	cmd := &cobra.Command{
		Use:   contract.VerbNext.String(),
		Short: "Show the next action for the conductor",
		Args:  cobra.NoArgs,
	}
	cmd.Flags().StringVar(&planFile, flagPlanFile, "", "read an exported setup plan")
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		if f.apply || f.stage.stage != "" {
			return NewError(ClassUsage, errors.New("next reads the whole plan and accepts neither --stage nor --apply"))
		}
		explicitPlan := cmd.Flags().Changed(flagPlanFile)
		if explicitPlan && (planFile == "" || f.config != "") {
			return NewError(ClassUsage, errors.New("--plan-file needs a value and cannot be combined with --config"))
		}
		path := planFile
		var err error
		if path == "" && f.config == "" {
			path, err = lastExport(opts)
			if err != nil {
				return err
			}
		}
		var p planner.Plan
		if path != "" {
			path, err = filepath.Abs(path)
			if err != nil {
				return fmt.Errorf("resolve exported plan path: %w", err)
			}
			p, err = readPlan(path)
			if !explicitPlan && errors.Is(err, os.ErrNotExist) {
				path = ""
			}
		}
		if path == "" {
			var c planner.Config
			c, err = readPlanningConfig(f.config)
			if err == nil {
				p, err = planner.Build(cmd.Context(), c, planner.Selectors{})
			}
		}
		if err != nil {
			return planningError(err)
		}
		config := f.config
		if config != "" { // a person may type the command in another folder
			if config, err = filepath.Abs(config); err != nil {
				return fmt.Errorf("find the configuration: %w", err)
			}
		}
		source := conductor.Source{PlanFile: path, ConfigFile: config}
		if path != "" && !p.PreviewOnly {
			if err := p.CheckHost(cmd.Context()); err != nil {
				if !errors.Is(err, platform.ErrUnsupported) {
					return fmt.Errorf("check export against the host: %w", err)
				}
				source.PreviewOnly = true
			}
		}
		n := conductor.Next(p, conductor.Progress{}, source)
		out := configRenderer(cmd, f.json)
		if err := out.WriteResult(n, conductor.Explain(n)); err != nil {
			return fmt.Errorf("write next action: %w", err)
		}
		if n.Handover != nil {
			return NewError(ClassPersonMustAct, errNextReported)
		}
		return nil
	})
	return cmd
}

func planningError(err error) error {
	switch {
	case errors.Is(err, platform.ErrUnsupported):
		return NewRefusal(ruleSupportedPlatform, err)
	case errors.Is(err, planner.ErrInput):
		return NewError(ClassUsage, err)
	default:
		return err
	}
}

func readPlanningConfig(path string) (planner.Config, error) {
	if path == "" {
		return planner.Config{}, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // the operator supplies this read-only config file
	if err != nil {
		return planner.Config{}, fmt.Errorf("read planning config: %w", err)
	}
	c, err := planner.ReadConfigWith(data, partKeys())
	if err != nil {
		return c, planningError(err)
	}
	if err := orca.CheckPin(c.Orca.Version, c.Orca.SHA256); err != nil {
		return planner.Config{}, NewError(ClassUsage, err)
	}
	return c, nil
}

func readPlan(path string) (planner.Plan, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the operator selects the export, which Decode validates
	if err != nil {
		return planner.Plan{}, fmt.Errorf("read exported plan: %w", err)
	}
	p, err := planner.Decode(data)
	return p, planningError(err)
}

func printPlan(out ui.Renderer, p planner.Plan, opts Options) error {
	text := make([]byte, 0, 4096)
	text = fmt.Appendf(text, "Plan %s\nPlatform %s/%s (%s)\nPreset %s/%s (%s accounts)\n",
		p.Digest, p.Target.ID, p.Target.Arch, p.FormFactor, p.Purpose, p.Tier, p.Topology)
	for _, item := range []struct {
		setting planner.Setting
		value   any
	}{
		{planner.SettingPower, p.Settings.AlwaysOnServices},
		{planner.SettingRoaming, p.Settings.RoamingFirewall},
		{planner.SettingRemote, p.Settings.RemoteAccess},
		{planner.SettingEncryption, p.Settings.DiskEncryption},
		{planner.SettingBackups, p.Settings.SleepAwareBackups},
	} {
		text = fmt.Appendf(text, "%s = %v. %s\n", item.setting, item.value, p.Settings.Reasons[item.setting])
	}
	apText, err := renderWorkflowAgentPlacement(p, opts)
	if err != nil {
		return err
	}
	text = append(text, apText...)
	text = fmt.Appendf(text, "Accounts admin=%s people=%v agent=%s package-owner=%s\n",
		p.Accounts.Admin, p.Accounts.People, p.Accounts.Agent, p.Accounts.PackageOwner)
	text = fmt.Appendf(text, "Conductor %s to %s. Resource boundary %s. Account removal %s.\n",
		p.Accounts.ConductorBefore, p.Accounts.ConductorAfter, p.Accounts.ResourceBoundary, p.Accounts.Removal)
	for _, phase := range p.Phases {
		if phase.Gate != nil {
			text = fmt.Appendf(text, "  gate %s", *phase.Gate)
		} else {
			text = fmt.Appendf(text, "  stage %s", *phase.Stage)
		}
		switch {
		case phase.Outcome != nil:
			text = fmt.Appendf(text, " %s. %s\n", *phase.Outcome, phase.Reason)
		case phase.Gate != nil:
			text = fmt.Appendf(text, ". %s\n", phase.Reason)
		default:
			text = fmt.Appendf(text, " %v\n", phase.Units)
		}
	}
	selected := make(map[contract.UnitID]bool, len(p.Units))
	for _, unit := range p.Units {
		selected[unit.ID] = unit.Outcome == nil
		switch {
		case unit.Outcome != nil:
			text = fmt.Appendf(text, "  %s %s. %s\n", unit.ID, *unit.Outcome, unit.Reason)
		case len(unit.Depends) != 0 && unit.Reason != "":
			text = fmt.Appendf(text, "  %s depends on %v. %s\n", unit.ID, unit.Depends, unit.Reason)
		case len(unit.Depends) != 0:
			text = fmt.Appendf(text, "  %s depends on %v\n", unit.ID, unit.Depends)
		case unit.Reason != "":
			text = fmt.Appendf(text, "  %s. %s\n", unit.ID, unit.Reason)
		}
	}
	for _, gap := range p.Gaps {
		if selected[gap.Unit] {
			text = fmt.Appendf(text, "Gap %s. %s\n", gap.Unit, gap.Reason)
		}
	}
	for _, warning := range p.Warnings {
		text = fmt.Appendf(text, "Warning. %s\n", warning)
	}
	if err := out.WriteResult(p, strings.TrimSuffix(string(text), "\n")); err != nil {
		return fmt.Errorf("write plan: %w", err)
	}
	return nil
}
