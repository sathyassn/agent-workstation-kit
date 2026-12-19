package cli

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

const (
	flagOS              = "os"
	flagPID             = "pid"
	flagCgroupFile      = "cgroup-file"
	flagQoS             = "qos"
	flagMinNice         = "min-nice"
	cmdVerifyTerminal   = "verify-terminal"
	cmdCheckPressure    = "check-pressure"
	resourcePlanVersion = 1
	statusPass          = "PASS"
	statusFail          = "FAIL"
)

// ResourceCLIOptions injects fakes or host overrides for resource-limits CLI
// commands during tests. Zero values use the running host defaults.
type ResourceCLIOptions struct {
	OS         string
	Root       string
	Runner     platform.CommandRunner
	CgroupPath string
	Taskinfo   string
	PS         string
	HostOwner  *contract.Owner
}

type resourcePlanJSON struct {
	SchemaVersion  int                            `json:"schema_version"`
	Plan           contract.Plan                  `json:"plan"`
	OS             string                         `json:"os"`
	AppliedLimits  []resourcelimits.AppliedLimit  `json:"applied_limits"`
	Derivations    []string                       `json:"derivations"`
	CapabilityGaps []resourcelimits.CapabilityGap `json:"capability_gaps"`
	Handover       *contract.Handover             `json:"handover,omitempty"`
}

func wireResourceLimitsCommands(unitCmd *cobra.Command, opts Options, shared *sharedFlags) {
	if planCmd := findChild(unitCmd, contract.VerbPlan.String()); planCmd != nil {
		configureResourcePlanCmd(planCmd, opts, shared)
	}
	if applyCmd := findChild(unitCmd, contract.VerbApply.String()); applyCmd != nil {
		configureResourceApplyCmd(applyCmd, opts, shared)
	}
	if verifyCmd := findChild(unitCmd, contract.VerbVerify.String()); verifyCmd != nil {
		configureResourceVerifyCmd(verifyCmd, opts, shared)
	}
	if statusCmd := findChild(unitCmd, contract.VerbStatus.String()); statusCmd != nil {
		configureResourceStatusCmd(statusCmd, opts, shared)
	}
	if explainCmd := findChild(unitCmd, contract.VerbExplain.String()); explainCmd != nil {
		configureResourceExplainCmd(explainCmd, shared)
	}

	unitCmd.AddCommand(
		newVerifyTerminalCommand(opts, shared),
		newCheckPressureCommand(opts, shared),
	)
}

func configureResourcePlanCmd(cmd *cobra.Command, opts Options, shared *sharedFlags) {
	var osFlag string
	var sets []string
	cmd.Flags().StringVar(&osFlag, flagOS, "", "target OS for preview (linux or darwin)")
	cmd.Flags().StringArrayVar(&sets, flagSet, nil, "override a resource configuration value as KEY=VALUE (repeatable)")
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		if shared.apply {
			return NewRefusal("plan-is-read-only", errors.New("plan does not accept --apply"))
		}
		return runResourcePlan(cmd, opts, shared, osFlag, sets)
	})
}

func configureResourceApplyCmd(cmd *cobra.Command, opts Options, shared *sharedFlags) {
	var osFlag string
	var sets []string
	cmd.Flags().StringVar(&osFlag, flagOS, "", "target OS for preview (linux or darwin)")
	cmd.Flags().StringArrayVar(&sets, flagSet, nil, "override a resource configuration value as KEY=VALUE (repeatable)")
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		if !shared.apply {
			return runResourcePlan(cmd, opts, shared, osFlag, sets)
		}
		return &Error{Class: ClassNotImplemented, Err: fmt.Errorf("%s --apply requires staged root execution: %w", cmd.CommandPath(), ErrNotImplemented)}
	})
	wireRootApply(cmd, opts, shared, func() RootSelection {
		return RootSelection{Units: []contract.UnitID{contract.UnitResourceLimits}, Config: shared.config}
	})
}

func configureResourceVerifyCmd(cmd *cobra.Command, opts Options, shared *sharedFlags) {
	var osFlag string
	var sets []string
	cmd.Flags().StringVar(&osFlag, flagOS, "", "target OS (linux or darwin)")
	cmd.Flags().StringArrayVar(&sets, flagSet, nil, "override a resource configuration value as KEY=VALUE (repeatable)")
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		u := buildResourceUnit(opts)
		targetOS := resolveResourceOS(osFlag, shared.platform, opts.Resources)
		cfgMap, err := loadResourceConfigMap(opts, shared.config, sets)
		if err != nil {
			return err
		}
		plan, err := u.Plan(cmd.Context(), contract.Inputs{
			Platform: contract.PlatformFacts{OS: targetOS, Arch: runtime.GOARCH},
			Config:   cfgMap,
		})
		if err != nil {
			return mapResourceError(err)
		}
		res, err := u.Verify(cmd.Context(), plan)
		if err != nil {
			return mapResourceError(err)
		}
		var plain bytes.Buffer
		appendf(&plain, "Unit: %s (%s)\n", res.Unit, res.Outcome)
		for _, ch := range res.Checks {
			status := statusPass
			if !ch.OK {
				status = statusFail
			}
			appendf(&plain, "  %s %s: %s\n", status, ch.Name, ch.Detail)
		}
		out := configRenderer(cmd, shared.json)
		if werr := out.WriteResult(res, strings.TrimSuffix(plain.String(), "\n")); werr != nil {
			return fmt.Errorf("write verify result: %w", werr)
		}
		if res.Outcome != contract.OutcomeVerified {
			return NewError(ClassFailed, errors.New("resource-limits verification failed"))
		}
		return nil
	})
}

func configureResourceStatusCmd(cmd *cobra.Command, opts Options, shared *sharedFlags) {
	cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
		u := buildResourceUnit(opts)
		st, err := u.Status(cmd.Context())
		if err != nil {
			return mapResourceError(err)
		}
		plain := fmt.Sprintf("Unit: %s applied=%t", st.Unit, st.Applied)
		if len(st.Drift) > 0 {
			plain += " drift=" + strings.Join(st.Drift, ", ")
		}
		out := configRenderer(cmd, shared.json)
		if werr := out.WriteResult(st, plain); werr != nil {
			return fmt.Errorf("write status result: %w", werr)
		}
		if len(st.Drift) > 0 {
			return NewError(ClassDrift, errors.New("resource-limits drift detected"))
		}
		return nil
	})
}

func configureResourceExplainCmd(cmd *cobra.Command, shared *sharedFlags) {
	var sourcesOnly bool
	cmd.Use = contract.VerbExplain.String() + " [SETTING]"
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Flags().BoolVar(&sourcesOnly, flagSources, false, "list only curated primary sources from registry/sources.toml")
	cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
		subject := contract.UnitResourceLimits.String()
		if len(args) == 1 {
			subject = args[0]
		}
		return runExplain(cmd, shared.json, sourcesOnly, subject)
	})
}

func newVerifyTerminalCommand(opts Options, shared *sharedFlags) *cobra.Command {
	var (
		osFlag     string
		pid        int
		cgroupFile string
		qosFlag    string
		minNice    int
	)
	cmd := &cobra.Command{
		Use:   cmdVerifyTerminal,
		Short: "Verify that an agent terminal runs inside the resource ceiling",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			targetOS := resolveResourceOS(osFlag, "", opts.Resources)
			vOpts := resourcelimits.VerifyTerminalOptions{
				OS:         targetOS,
				CgroupPath: cgroupFile,
				PID:        pid,
				WantQoS:    darwin.QoSClass(qosFlag),
			}
			if cmd.Flags().Changed(flagMinNice) {
				vOpts.MinNice = resourcelimits.IntPtr(minNice)
			}
			if opts.Resources != nil {
				if vOpts.CgroupPath == "" {
					vOpts.CgroupPath = opts.Resources.CgroupPath
				}
				vOpts.Runner = opts.Resources.Runner
				vOpts.Taskinfo = opts.Resources.Taskinfo
				vOpts.PS = opts.Resources.PS
			}
			res, err := resourcelimits.VerifyTerminal(cmd.Context(), vOpts)
			if err != nil {
				return mapResourceError(err)
			}
			prefix := statusPass
			if !res.OK {
				prefix = statusFail
			}
			plain := fmt.Sprintf("%s %s: %s", prefix, res.OS, res.Detail)
			out := configRenderer(cmd, shared.json)
			if werr := out.WriteResult(res, plain); werr != nil {
				return fmt.Errorf("write verify-terminal result: %w", werr)
			}
			if !res.OK {
				return NewError(ClassFailed, errors.New(res.Detail))
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&osFlag, flagOS, "", "target OS (linux or darwin; defaults to host OS)")
	cmd.Flags().IntVar(&pid, flagPID, 0, "process ID to inspect on macOS (defaults to current PID)")
	cmd.Flags().StringVar(&cgroupFile, flagCgroupFile, "", "cgroup file path on Linux (defaults to /proc/self/cgroup)")
	cmd.Flags().StringVar(&qosFlag, flagQoS, "", "required macOS QoS class (default utility)")
	cmd.Flags().IntVar(&minNice, flagMinNice, 5, "required minimum nice value on macOS")
	return cmd
}

func newCheckPressureCommand(opts Options, shared *sharedFlags) *cobra.Command {
	var sets []string
	cmd := &cobra.Command{
		Use:   cmdCheckPressure,
		Short: "Read macOS memory pressure and report the runner admission/stop decision",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			u := buildResourceUnit(opts)
			cfgMap, err := loadResourceConfigMap(opts, shared.config, sets)
			if err != nil {
				return err
			}
			dec, err := u.CheckPressure(cmd.Context(), cfgMap)
			if err != nil {
				return mapResourceError(err)
			}
			plain := fmt.Sprintf("pressure=%s admit_heavy=%t admit_light=%t stop_newest_heavy=%t: %s",
				dec.Level, dec.AdmitHeavy, dec.AdmitLight, dec.StopNewestHeavy, dec.Reason)
			out := configRenderer(cmd, shared.json)
			if werr := out.WriteResult(dec, plain); werr != nil {
				return fmt.Errorf("write check-pressure result: %w", werr)
			}
			return nil
		}),
	}
	cmd.Flags().StringArrayVar(&sets, flagSet, nil, "override a resource configuration value as KEY=VALUE (repeatable)")
	return cmd
}

func runResourcePlan(cmd *cobra.Command, opts Options, shared *sharedFlags, osFlag string, sets []string) error {
	u := buildResourceUnit(opts)
	targetOS := resolveResourceOS(osFlag, shared.platform, opts.Resources)
	cfgMap, err := loadResourceConfigMap(opts, shared.config, sets)
	if err != nil {
		return err
	}
	plan, detail, err := u.PlanDetailed(cmd.Context(), contract.Inputs{
		Platform: contract.PlatformFacts{OS: targetOS, Arch: runtime.GOARCH},
		Config:   cfgMap,
	})
	if err != nil {
		return mapResourceError(err)
	}
	resp := resourcePlanJSON{
		SchemaVersion:  resourcePlanVersion,
		Plan:           plan,
		OS:             detail.OS,
		AppliedLimits:  detail.AppliedLimits,
		Derivations:    detail.Derivations,
		CapabilityGaps: detail.CapabilityGaps,
		Handover:       detail.Handover,
	}
	out := configRenderer(cmd, shared.json)
	if werr := out.WriteResult(resp, strings.TrimSuffix(resourcelimits.FormatPlanPlain(plan, detail), "\n")); werr != nil {
		return fmt.Errorf("write resource-limits plan: %w", werr)
	}
	return nil
}

func buildResourceUnit(opts Options) *resourcelimits.Unit {
	uOpts := resourcelimits.Options{}
	if opts.Resources != nil {
		uOpts.Root = opts.Resources.Root
		uOpts.Runner = opts.Resources.Runner
		uOpts.HostOwner = opts.Resources.HostOwner
	}
	return resourcelimits.New(uOpts)
}

func resolveResourceOS(osFlag, platformFlag string, resOpts *ResourceCLIOptions) string {
	if strings.TrimSpace(osFlag) != "" {
		return strings.TrimSpace(osFlag)
	}
	if strings.TrimSpace(platformFlag) != "" {
		return strings.TrimSpace(platformFlag)
	}
	if resOpts != nil && strings.TrimSpace(resOpts.OS) != "" {
		return strings.TrimSpace(resOpts.OS)
	}
	return runtime.GOOS
}

func loadResourceConfigMap(opts Options, configPath string, sets []string) (map[contract.ConfigKey]string, error) {
	out := map[contract.ConfigKey]string{}
	if configPath != "" {
		raw, err := schema.LoadRawFile(configPath)
		if err != nil {
			return nil, mapSchemaError(err)
		}
		resOpts := schema.ResolveOptions{
			Getenv:  opts.Getenv,
			Machine: &schema.LayerSource{Path: configPath, Data: raw},
		}
		resolved, err := schema.Resolve(resOpts)
		if err != nil {
			return nil, mapSchemaError(err)
		}
		for _, item := range resolved.All() {
			out[contract.ConfigKey(item.Key)] = fmt.Sprint(item.Value)
		}
	}
	for _, expr := range sets {
		k, v, ok := strings.Cut(expr, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, &Error{
				Class: ClassUsage,
				Err:   fmt.Errorf("%w: --set %q must be KEY=VALUE", ErrUsage, expr),
			}
		}
		out[contract.ConfigKey(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out, nil
}

func mapResourceError(err error) error {
	if errors.Is(err, resourcelimits.ErrInvalidInput) || errors.Is(err, resourcelimits.ErrUnsupportedOS) || errors.Is(err, darwin.ErrInvalidResourceConfig) {
		return &Error{Class: ClassUsage, Err: fmt.Errorf("%w: %w", ErrUsage, err)}
	}
	if errors.Is(err, resourcelimits.ErrPlanDrifted) {
		return NewError(ClassDrift, err)
	}
	return &Error{Class: ClassFailed, Err: err}
}
