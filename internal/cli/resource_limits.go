package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	wskit "github.com/sathyassn/agent-workstation-kit"
	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/planner"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
	"github.com/sathyassn/agent-workstation-kit/internal/schema"
	"github.com/sathyassn/agent-workstation-kit/internal/units/agentsettings"
	"github.com/sathyassn/agent-workstation-kit/internal/units/resourcelimits"
)

const (
	cmdResourceRestart = "restart"
	cmdResourceRunJob  = "run-job"
	flagJobScope       = "scope-name"
	ruleResourceLimits = "resource-limits"
	actionPreview      = "preview"
)

type resourceLimitsPlanResponse struct {
	SchemaVersion int                       `json:"schema_version"`
	Plan          contract.Plan             `json:"plan"`
	Report        resourcelimits.PlanReport `json:"report"`
}

type resourceLimitsApplyPreviewResponse struct {
	SchemaVersion  int                       `json:"schema_version"`
	Applied        bool                      `json:"applied"`
	Staged         bool                      `json:"staged"`
	ApprovalPhrase string                    `json:"approval_phrase,omitempty"`
	Plan           contract.Plan             `json:"plan"`
	Report         resourcelimits.PlanReport `json:"report"`
}

type resourceLimitsRevertPreviewResponse struct {
	SchemaVersion  int            `json:"schema_version"`
	Applied        bool           `json:"applied"`
	Staged         bool           `json:"staged"`
	HasReceipt     bool           `json:"has_receipt"`
	ReceiptRunID   contract.RunID `json:"receipt_run_id,omitempty"`
	ApprovalPhrase string         `json:"approval_phrase,omitempty"`
	Plan           *contract.Plan `json:"plan,omitempty"`
}

type resourceLimitsRestartResponse struct {
	SchemaVersion int    `json:"schema_version"`
	Service       string `json:"service"`
	Applied       bool   `json:"applied"`
	Action        string `json:"action"`
}

func wireResourceLimitsCommands(unit *cobra.Command, opts Options, flags *sharedFlags) {
	if cmd := findChild(unit, contract.VerbPlan.String()); cmd != nil {
		cmd.Args = cobra.NoArgs
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			if flags.apply {
				return NewRefusal("plan-is-read-only", errors.New("resource-limits plan does not accept --apply"))
			}
			targetOS, targetArch, previewOnly, err := resolveResourceLimitsPlatform(cmd.Context(), flags.platform)
			if err != nil {
				return err
			}
			cfgMap, err := loadResourceLimitsConfig(flags.config, opts.Getenv)
			if err != nil {
				return err
			}
			acct, err := opts.resolveTargetAccount(cfgMap[cfgKeyTargetAccount])
			if err != nil {
				return err
			}
			var eng *engine.Engine
			if opts.rootEffectivePrivileged() || (opts.RootRuntime != nil && opts.RootRuntime.JournalDir != "") {
				eng, _ = opts.newRootEngine()
			}
			u := opts.newResourceLimitsUnitForAccount(targetOS, previewOnly, acct, eng)
			plan, rep, err := u.PlanDetail(cmd.Context(), contract.Inputs{
				Platform: contract.PlatformFacts{OS: targetOS, Arch: targetArch},
				Config:   cfgMap,
			})
			if err != nil {
				return mapResourceLimitsError(err)
			}
			out := configRenderer(cmd, flags.json)
			resp := resourceLimitsPlanResponse{SchemaVersion: configJSONVersion, Plan: plan, Report: rep}
			return writeConfigResult(out, resp, formatResourceLimitsPlan(plan, rep, "", acct.Name))
		})
	}

	if cmd := findChild(unit, contract.VerbApply.String()); cmd != nil {
		cmd.Args = cobra.NoArgs
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			out := configRenderer(cmd, flags.json)
			if flags.apply {
				sel := RootSelection{
					Units:       []contract.UnitID{contract.UnitResourceLimits},
					Config:      flags.config,
					Verb:        contract.VerbApply,
					ApprovePlan: flags.approvePlan,
					Sink:        newCLIEventSink(out),
				}
				step, err := opts.ResolveRootStep(cmd.Context(), sel)
				if err != nil {
					return err
				}
				if step == nil || step.Engine == nil || step.Unit == nil {
					return NewError(ClassFailed, errors.New("root apply step is missing its engine or unit"))
				}
				if err := step.Engine.ApplyRoot(cmd.Context(), step.Unit, step.Plan, flags.approvePlan); err != nil {
					return rootStepError(err)
				}
				resp := resourceLimitsApplyPreviewResponse{
					SchemaVersion:  configJSONVersion,
					Applied:        true,
					Staged:         true,
					ApprovalPhrase: engine.ApprovalPhrase(step.Plan.Digest),
					Plan:           step.Plan,
				}
				return writeConfigResult(out, resp, fmt.Sprintf("APPLIED resource-limits (plan %s)", step.Plan.ID))
			}

			cfgMap, rawFiles, err := loadResourceLimitsConfigWithFiles(flags.config, opts.Getenv)
			if err != nil {
				return err
			}
			acct, err := opts.resolveTargetAccount(cfgMap[cfgKeyTargetAccount])
			if err != nil {
				return err
			}
			bindTargetAccountToConfig(cfgMap, acct)
			targetOS := runtime.GOOS
			if opts.RootRuntime != nil && opts.RootRuntime.OS != "" {
				targetOS = opts.RootRuntime.OS
			}
			var eng *engine.Engine
			if opts.rootEffectivePrivileged() {
				eng, err = opts.newRootEngineWithSink(newCLIEventSink(out))
				if err != nil {
					return fmt.Errorf("init root engine for staging: %w", err)
				}
			}
			u := opts.newResourceLimitsUnitForAccount(targetOS, false, acct, eng)
			in := contract.Inputs{
				Platform: contract.PlatformFacts{OS: targetOS, Arch: runtime.GOARCH},
				Config:   cfgMap,
				Files:    rawFiles,
			}
			plan, rep, err := u.PlanDetail(cmd.Context(), in)
			if err != nil {
				return mapResourceLimitsError(err)
			}
			var staged bool
			var phrase string
			if eng != nil {
				stagedPlan, err := eng.StageRootPlan(cmd.Context(), u, in, "")
				if err != nil {
					return rootStepError(err)
				}
				plan = stagedPlan
				staged = true
				phrase = engine.ApprovalPhrase(stagedPlan.Digest)
			}
			var b bytes.Buffer
			b.WriteString(formatResourceLimitsPlan(plan, rep, "", acct.Name))
			b.WriteByte('\n')
			if staged {
				appendf(&b, "Staged root plan digest: %s\n", plan.Digest)
				appendf(&b, "Approve with: sudo %s resource-limits apply --apply --approve-plan %s", stagedExecutable, phrase)
			} else {
				appendf(&b, "Preview only (not staged as root). Stage and apply with: sudo %s resource-limits apply", stagedExecutable)
			}
			resp := resourceLimitsApplyPreviewResponse{
				SchemaVersion:  configJSONVersion,
				Applied:        false,
				Staged:         staged,
				ApprovalPhrase: phrase,
				Plan:           plan,
				Report:         rep,
			}
			return writeConfigResult(out, resp, b.String())
		})
	}

	if cmd := findChild(unit, contract.VerbRevert.String()); cmd != nil {
		cmd.Args = cobra.NoArgs
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			out := configRenderer(cmd, flags.json)
			if flags.apply {
				sel := RootSelection{
					Units:       []contract.UnitID{contract.UnitResourceLimits},
					Config:      flags.config,
					Verb:        contract.VerbRevert,
					ApprovePlan: flags.approvePlan,
					Sink:        newCLIEventSink(out),
				}
				step, err := opts.ResolveRootStep(cmd.Context(), sel)
				if err != nil {
					return err
				}
				if step == nil || step.Engine == nil || step.Unit == nil || step.Receipt == nil {
					return NewError(ClassFailed, errors.New("root revert step is missing its engine, unit or receipt"))
				}
				if err := step.Engine.RevertRoot(cmd.Context(), step.Unit, step.Plan, *step.Receipt, flags.approvePlan); err != nil {
					return rootStepError(err)
				}
				resp := resourceLimitsRevertPreviewResponse{
					SchemaVersion:  configJSONVersion,
					Applied:        true,
					Staged:         true,
					HasReceipt:     true,
					ReceiptRunID:   step.Receipt.RunID,
					ApprovalPhrase: engine.ApprovalPhrase(step.Plan.Digest),
					Plan:           &step.Plan,
				}
				return writeConfigResult(out, resp, fmt.Sprintf("REVERTED resource-limits (receipt %s)", step.Receipt.RunID))
			}

			if !opts.rootEffectivePrivileged() {
				resp := resourceLimitsRevertPreviewResponse{SchemaVersion: configJSONVersion, Applied: false, Staged: false}
				msg := fmt.Sprintf("PREVIEW resource-limits revert: requires staged root access to inspect root receipts. Run: sudo %s resource-limits revert", stagedExecutable)
				return writeConfigResult(out, resp, msg)
			}
			eng, err := opts.newRootEngineWithSink(newCLIEventSink(out))
			if err != nil {
				return fmt.Errorf("init root engine for revert preview: %w", err)
			}
			receipt, err := eng.LatestRevertibleReceipt(contract.UnitResourceLimits)
			if err != nil {
				return rootStepError(err)
			}
			if receipt == nil {
				resp := resourceLimitsRevertPreviewResponse{SchemaVersion: configJSONVersion, Applied: false, Staged: false, HasReceipt: false}
				return writeConfigResult(out, resp, "No applied resource-limits receipt to revert.")
			}
			acct, err := opts.resolveAccountFromStagedOrConfig(eng, receipt.PlanDigest, flags.config)
			if err != nil {
				return err
			}
			u := opts.newResourceLimitsUnitForAccount("", false, acct, eng)
			revPlan, err := eng.StageRootRevert(cmd.Context(), u, *receipt)
			if err != nil {
				return rootStepError(err)
			}
			phrase := engine.ApprovalPhrase(revPlan.Digest)
			var b bytes.Buffer
			appendf(&b, "PREVIEW resource-limits revert (receipt %s, plan %s)\n", receipt.RunID, revPlan.ID)
			for _, ch := range revPlan.Changes {
				appendf(&b, "  %s %s\n", ch.Action, ch.Target)
			}
			appendf(&b, "Staged root revert digest: %s\n", revPlan.Digest)
			appendf(&b, "Revert with: sudo %s resource-limits revert --apply --approve-plan %s", stagedExecutable, phrase)
			resp := resourceLimitsRevertPreviewResponse{
				SchemaVersion:  configJSONVersion,
				Applied:        false,
				Staged:         true,
				HasReceipt:     true,
				ReceiptRunID:   receipt.RunID,
				ApprovalPhrase: phrase,
				Plan:           &revPlan,
			}
			return writeConfigResult(out, resp, b.String())
		})
	}

	if cmd := findChild(unit, contract.VerbExplain.String()); cmd != nil {
		cmd.Args = cobra.NoArgs
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			defs, err := resourcelimits.LoadDefaults()
			if err != nil {
				return fmt.Errorf("load resource-limits defaults: %w", err)
			}
			var b bytes.Buffer
			b.WriteString("Unit: resource-limits\n")
			appendf(&b, "desktop_service_ceilings = %t (default)\n", defs.DesktopServiceCeilings)
			appendf(&b, "agent_jobs_in_ceiling = %t (default)\n", defs.AgentJobsInCeiling)
			appendf(&b, "macos_agent_qos = %s (default)\n", defs.MacOSAgentQoS)
			appendf(&b, "macos_container_vm_memory_gib = %d (default)\n", defs.MacOSContainerVMMemoryGiB)
			b.WriteString("Desktop helpers:\n")
			for _, svc := range defs.DesktopServices {
				appendf(&b, "  %s: MemoryHigh=%s MemoryMax=%s CPUQuota=%s Restart=%s (%s)\n",
					svc.Unit, svc.MemoryHigh, svc.MemoryMax, svc.CPUQuota, svc.Restart, svc.Reason)
			}
			b.WriteString("Container runtimes:\n")
			for _, svc := range defs.ContainerServices {
				appendf(&b, "  %s (%s): Slice=%s (%s)\n", svc.Unit, svc.Runtime, svc.Slice, svc.Reason)
			}
			b.WriteString("Prerequisite: Linux agent-work.slice is provisioned by TSK-030.\n")
			out := configRenderer(cmd, flags.json)
			return writeConfigResult(out, defs, strings.TrimSuffix(b.String(), "\n"))
		})
	}

	if cmd := findChild(unit, contract.VerbStatus.String()); cmd != nil {
		cmd.Args = cobra.NoArgs
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			var cfgAccount string
			if flags.config != "" {
				cfgMap, err := loadResourceLimitsConfig(flags.config, opts.Getenv)
				if err != nil {
					return err
				}
				cfgAccount = cfgMap[cfgKeyTargetAccount]
			}
			acct, err := opts.resolveTargetAccount(cfgAccount)
			if err != nil {
				return err
			}
			u := opts.newResourceLimitsUnitForAccount("", false, acct, nil)
			st, err := u.Status(cmd.Context())
			if err != nil {
				return mapResourceLimitsError(err)
			}
			line := fmt.Sprintf("resource-limits applied=%t drift=%d", st.Applied, len(st.Drift))
			if len(st.Drift) > 0 {
				line += " (" + strings.Join(st.Drift, ", ") + ")"
			}
			return writeConfigResult(configRenderer(cmd, flags.json), st, line)
		})
	}

	if cmd := findChild(unit, contract.VerbVerify.String()); cmd != nil {
		cmd.Args = cobra.NoArgs
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			cfgMap, layers, err := loadResourceLimitsConfigWithLayers(flags.config, opts.Getenv)
			if err != nil {
				return err
			}
			targetOS := runtime.GOOS
			if opts.RootRuntime != nil && opts.RootRuntime.OS != "" {
				targetOS = opts.RootRuntime.OS
			}
			var (
				eng               *engine.Engine
				receiptPlanDigest contract.Digest
				stagedLoaded      bool
				stagedErr         error
			)
			if opts.rootEffectivePrivileged() {
				e, eerr := opts.newRootEngine()
				if eerr != nil {
					stagedErr = fmt.Errorf("open root journal: %w", eerr)
				} else {
					eng = e
					r, rerr := eng.LatestRevertibleReceipt(contract.UnitResourceLimits)
					if rerr != nil {
						stagedErr = fmt.Errorf("read latest resource-limits receipt: %w", rerr)
					} else if r != nil {
						if r.PlanDigest == "" {
							stagedErr = errors.New("latest resource-limits receipt has no staged plan digest")
						} else {
							receiptPlanDigest = r.PlanDigest
							if flags.config == "" {
								stagedIn, serr := eng.ReadRootPlanInputs(receiptPlanDigest)
								switch {
								case serr != nil:
									stagedErr = fmt.Errorf("read staged resource-limits config for %s: %w", receiptPlanDigest, serr)
								case len(stagedIn.Config) == 0:
									stagedErr = fmt.Errorf("staged resource-limits config for %s is empty", receiptPlanDigest)
								default:
									merged := make(map[contract.ConfigKey]string, len(stagedIn.Config))
									for k, v := range stagedIn.Config {
										merged[k] = v
									}
									for k, v := range cfgMap {
										if layers[k] == schema.LayerEnv {
											merged[k] = v
										}
									}
									cfgMap = merged
									stagedLoaded = true
								}
							}
						}
					}
				}
			}
			if targetOS == platform.Darwin && flags.config == "" && !stagedLoaded {
				explicitDarwinEnv := layers[resourcelimits.KeyMacOSContainerVMMemoryGiB] == schema.LayerEnv ||
					(layers[resourcelimits.KeyAgentJobsInCeiling] == schema.LayerEnv &&
						strings.EqualFold(strings.TrimSpace(cfgMap[resourcelimits.KeyAgentJobsInCeiling]), "false"))
				var deferReason string
				switch {
				case stagedErr != nil:
					deferReason = fmt.Sprintf("intended resource-limits configuration could not be established from the root journal (%v); re-run with --config FILE or repair the staged root receipt", stagedErr)
				case !opts.rootEffectivePrivileged() && !explicitDarwinEnv:
					deferReason = fmt.Sprintf("intended resource-limits configuration cannot be read from the root journal without root privileges; re-run with --config FILE or via `sudo %s resource-limits verify`", stagedExecutable)
				case !explicitDarwinEnv:
					deferReason = "no applied resource-limits receipt found in the root journal to establish the intended macOS container VM memory cap; apply first or re-run with --config FILE"
				}
				if deferReason != "" {
					checkName := resourcelimits.CheckMacOSContainerVMCaps
					res := contract.Result{
						Unit:    contract.UnitResourceLimits,
						Outcome: contract.OutcomeDeferred,
						Checks: []contract.CheckResult{
							{Name: checkName, OK: false, Detail: deferReason},
						},
					}
					var b bytes.Buffer
					appendf(&b, "resource-limits verify: %s\n", res.Outcome)
					appendf(&b, "  FAIL %s: %s\n", checkName, deferReason)
					if err := writeConfigResult(configRenderer(cmd, flags.json), res, strings.TrimSuffix(b.String(), "\n")); err != nil {
						return err
					}
					return NewError(ClassPersonMustAct, fmt.Errorf("resource-limits verification cannot establish intended configuration"))
				}
			}
			acct, err := opts.resolveAccountFromStagedOrConfig(eng, receiptPlanDigest, flags.config)
			if err != nil {
				return err
			}
			u := opts.newResourceLimitsUnitForAccount(targetOS, false, acct, eng)
			in := contract.Inputs{
				Platform: contract.PlatformFacts{OS: targetOS, Arch: runtime.GOARCH},
				Config:   cfgMap,
			}
			plan, err := u.Plan(cmd.Context(), in)
			if err != nil {
				return mapResourceLimitsError(err)
			}
			res, err := u.Verify(cmd.Context(), plan)
			if err != nil {
				return mapResourceLimitsError(err)
			}
			if targetOS != platform.Darwin && flags.config == "" && !stagedLoaded {
				switch {
				case stagedErr != nil:
					res.Checks = append(res.Checks, contract.CheckResult{
						Name:   resourcelimits.CheckIntendedConfig,
						OK:     false,
						Detail: fmt.Sprintf("intended resource-limits configuration could not be established from the root journal (%v); live checks ran against defaults; re-run with --config FILE or repair the staged root receipt", stagedErr),
					})
					if res.Outcome == contract.OutcomeVerified {
						res.Outcome = contract.OutcomeDeferred
					}
				case !opts.rootEffectivePrivileged():
					res.Checks = append(res.Checks, contract.CheckResult{
						Name:   resourcelimits.CheckIntendedConfig,
						OK:     true,
						Detail: fmt.Sprintf("root journal is not readable without root privileges; live checks ran against defaults (re-run with --config FILE or via `sudo %s resource-limits verify` to verify against applied overrides)", stagedExecutable),
					})
				}
			}
			var b bytes.Buffer
			appendf(&b, "resource-limits verify: %s\n", res.Outcome)
			for _, ch := range res.Checks {
				status := "PASS"
				if !ch.OK {
					status = "FAIL"
				}
				appendf(&b, "  %s %s: %s\n", status, ch.Name, ch.Detail)
			}
			if err := writeConfigResult(configRenderer(cmd, flags.json), res, strings.TrimSuffix(b.String(), "\n")); err != nil {
				return err
			}
			if res.Outcome == contract.OutcomeDeferred {
				return NewError(ClassPersonMustAct, fmt.Errorf("resource-limits verification has pending manual steps"))
			}
			if res.Outcome != contract.OutcomeVerified {
				return NewError(ClassFailed, fmt.Errorf("resource-limits verification reported %s", res.Outcome))
			}
			return nil
		})
	}

	restartCmd := &cobra.Command{
		Use:   cmdResourceRestart + " SERVICE",
		Short: "Restart an allowlisted restart-safe user service (previews unless --apply is given)",
		Args:  cobra.ExactArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			service := args[0]
			targetOS := runtime.GOOS
			if opts.RootRuntime != nil && opts.RootRuntime.OS != "" {
				targetOS = opts.RootRuntime.OS
			}
			if err := validateRestartAllowlistTarget(targetOS, service); err != nil {
				return mapResourceLimitsError(err)
			}
			out := configRenderer(cmd, flags.json)
			if !flags.apply {
				resp := resourceLimitsRestartResponse{
					SchemaVersion: configJSONVersion,
					Service:       service,
					Applied:       false,
					Action:        actionPreview,
				}
				return writeConfigResult(out, resp, fmt.Sprintf("PREVIEW restart %s (pass --apply to trigger restart)", service))
			}
			var cfgAccount string
			if flags.config != "" {
				cfgMap, err := loadResourceLimitsConfig(flags.config, opts.Getenv)
				if err != nil {
					return err
				}
				cfgAccount = cfgMap[cfgKeyTargetAccount]
			}
			acct, err := opts.resolveTargetAccount(cfgAccount)
			if err != nil {
				return err
			}
			u := opts.newResourceLimitsUnitForAccount(targetOS, false, acct, nil)
			if err := u.RestartService(cmd.Context(), nil, resourcelimits.RestartRequest{
				Service:           service,
				TriggeredByPerson: true,
			}); err != nil {
				return mapResourceLimitsError(err)
			}
			resp := resourceLimitsRestartResponse{
				SchemaVersion: configJSONVersion,
				Service:       service,
				Applied:       true,
				Action:        "restart",
			}
			return writeConfigResult(out, resp, fmt.Sprintf("RESTARTED %s", service))
		}),
	}
	unit.AddCommand(restartCmd)

	var scopeName, settingsFile string
	runJobCmd := &cobra.Command{
		Use:   cmdResourceRunJob + " -- COMMAND [ARGS...]",
		Short: "Launch a command through the capped agent job runner (previews unless --apply is given)",
		Args:  cobra.MinimumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			if err := refuseJSON(flags, cmd); err != nil {
				return err
			}
			cfgMap, err := resolveRunJobConfig(flags.config, settingsFile, opts.Getenv)
			if err != nil {
				return err
			}
			acct, err := opts.resolveTargetAccount(cfgMap[cfgKeyTargetAccount])
			if err != nil {
				return err
			}
			targetOS := runtime.GOOS
			if opts.RootRuntime != nil && opts.RootRuntime.OS != "" {
				targetOS = opts.RootRuntime.OS
			}
			u := opts.newResourceLimitsUnitForAccount(targetOS, false, acct, nil)
			inputs := contract.Inputs{
				Platform: contract.PlatformFacts{OS: targetOS, Arch: runtime.GOARCH},
				Config:   cfgMap,
			}
			if !flags.apply {
				prev, err := u.PreviewAgentJob(cmd.Context(), inputs, resourcelimits.JobRequest{
					ScopeName: scopeName,
					Command:   args,
				})
				if err != nil {
					return mapResourceLimitsError(err)
				}
				line := fmt.Sprintf("PREVIEW run-job: %s (pass --apply to execute)\n", strings.Join(prev.Argv, " "))
				if _, werr := cmd.OutOrStdout().Write([]byte(line)); werr != nil {
					return fmt.Errorf("write job preview: %w", werr)
				}
				return nil
			}
			res, err := u.RunAgentJob(cmd.Context(), inputs, resourcelimits.JobRequest{
				ScopeName: scopeName,
				Command:   args,
				Env:       agentJobEnv(targetOS, acct, opts),
				Stdin:     cmd.InOrStdin(),
				Stdout:    cmd.OutOrStdout(),
				Stderr:    cmd.ErrOrStderr(),
				DirectIO:  true,
			})
			if err != nil {
				return mapResourceLimitsError(err)
			}
			if res.Exec.Stdout != "" {
				if _, werr := cmd.OutOrStdout().Write([]byte(res.Exec.Stdout)); werr != nil {
					return fmt.Errorf("write job output: %w", werr)
				}
			}
			if res.Exec.Stderr != "" {
				if _, werr := cmd.ErrOrStderr().Write([]byte(res.Exec.Stderr)); werr != nil {
					return fmt.Errorf("write job stderr: %w", werr)
				}
			}
			if res.Exec.ExitCode != 0 {
				return NewError(ClassFailed, fmt.Errorf("job exited with code %d", res.Exec.ExitCode))
			}
			return nil
		}),
	}
	runJobCmd.Flags().StringVar(&scopeName, flagJobScope, "", "optional transient systemd scope name on Linux")
	runJobCmd.Flags().StringVar(&settingsFile, flagAgentSettingsFile, "", "path to rendered agent settings.json bundle")
	unit.AddCommand(runJobCmd)
}

func validateRestartAllowlistTarget(osName, service string) error {
	defs, err := resourcelimits.LoadDefaults()
	if err != nil {
		return fmt.Errorf("load restart allowlist defaults: %w", err)
	}
	switch osName {
	case platform.Linux:
		allowlist := make([]string, 0, len(defs.DesktopServices))
		for _, svc := range defs.DesktopServices {
			if svc.RestartSafe {
				allowlist = append(allowlist, svc.Unit)
			}
		}
		if err := linux.ValidateUserServiceName(service); err != nil {
			return fmt.Errorf("validate restart target %q: %w", service, err)
		}
		if !slices.Contains(allowlist, service) {
			return fmt.Errorf("%w: %s", linux.ErrServiceNotAllowlisted, service)
		}
		return nil
	case platform.Darwin:
		allowlist := make([]string, 0, len(defs.MacOSRestartAllowlist))
		for _, ag := range defs.MacOSRestartAllowlist {
			allowlist = append(allowlist, ag.Label)
		}
		if !slices.Contains(allowlist, service) {
			return fmt.Errorf("%w: %s", darwin.ErrAgentNotAllowlisted, service)
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported OS %q", resourcelimits.ErrInvalidConfig, osName)
	}
}

func resolveResourceLimitsPlatform(ctx context.Context, selector string) (osName, arch string, previewOnly bool, err error) {
	if selector == "" {
		return runtime.GOOS, runtime.GOARCH, false, nil
	}
	data, rerr := fs.ReadFile(wskit.RegistryFS(), "registry/platforms.toml")
	if rerr != nil {
		return "", "", false, fmt.Errorf("read platforms registry: %w", rerr)
	}
	reg, rerr := platform.ReadRegistry(data)
	if rerr != nil {
		return "", "", false, fmt.Errorf("parse platforms registry: %w", rerr)
	}
	target, rerr := reg.Resolve(ctx, selector)
	if rerr != nil {
		return "", "", false, planningError(rerr)
	}
	return target.OS, target.Arch, true, nil
}

func loadOptionalAgentSettings(explicitPath, configPath string, getenv func(string) string) ([]byte, bool, error) {
	if p := strings.TrimSpace(explicitPath); p != "" {
		raw, err := os.ReadFile(p) //nolint:gosec // operator-supplied agent settings file
		if err != nil {
			return nil, false, fmt.Errorf("read agent settings %s: %w", p, err)
		}
		return raw, true, nil
	}
	if configPath != "" || strings.TrimSpace(getenv("WSKIT_RESOURCES_AGENT_JOBS_IN_CEILING")) != "" {
		return nil, false, nil
	}
	if p := strings.TrimSpace(getenv(envAgentSettingsPath)); p != "" {
		raw, err := os.ReadFile(p) //nolint:gosec // operator-configured agent settings path
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("read agent settings %s: %w", p, err)
		}
		return raw, true, nil
	}
	var path string
	if dir := strings.TrimSpace(getenv(envClaudeConfigDir)); dir != "" {
		path = filepath.Join(dir, "settings.json")
	} else if home := strings.TrimSpace(getenv("HOME")); home != "" {
		path = filepath.Join(home, ".claude", "settings.json")
	}
	if path == "" {
		return nil, false, nil
	}
	raw, err := os.ReadFile(path) //nolint:gosec // user-scoped agent settings path
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("read agent settings %s: %w", path, err)
	}
	// Only treat an auto-discovered ~/.claude/settings.json as authoritative
	// when it carries kit runner or opt-out keys; otherwise keep the default.
	if !bytes.Contains(raw, []byte(agentsettings.EnvResourceRunner)) &&
		!bytes.Contains(raw, []byte(agentsettings.EnvAgentJobsInCeiling)) {
		return nil, false, nil
	}
	return raw, true, nil
}

func loadResourceLimitsConfig(path string, getenv func(string) string) (map[contract.ConfigKey]string, error) {
	cfg, _, err := loadResourceLimitsConfigWithLayers(path, getenv)
	return cfg, err
}

func loadResourceLimitsConfigWithLayers(path string, getenv func(string) string) (map[contract.ConfigKey]string, map[contract.ConfigKey]schema.Layer, error) {
	cfg := map[contract.ConfigKey]string{}
	layers := map[contract.ConfigKey]schema.Layer{}
	resOpts := schema.ResolveOptions{Getenv: getenv}
	if path != "" {
		raw, err := schema.LoadRawFile(path)
		if err != nil {
			return nil, nil, mapSchemaError(err)
		}
		// Accept either a full Schema 3 profile or a planning/partial config with [resources] / [accounts],
		// routing every supplied section through schema.Resolve so schema/validate.go enforces all rules.
		_, hasSchemaVersion := raw["schema_version"]
		_, hasMachine := raw["machine"]
		_, hasDeployment := raw["deployment"]
		_, hasResources := raw["resources"]
		_, hasAccounts := raw["accounts"]
		switch {
		case hasSchemaVersion || hasMachine || hasDeployment:
			resOpts.Machine = &schema.LayerSource{Path: path, Data: raw}
		case hasResources || hasAccounts:
			userLayer := map[string]any{}
			if hasResources {
				userLayer["resources"] = raw["resources"]
			}
			if hasAccounts {
				userLayer["accounts"] = raw["accounts"]
			}
			resOpts.User = &schema.LayerSource{Path: path, Data: userLayer}
		default:
			resOpts.Machine = &schema.LayerSource{Path: path, Data: raw}
		}
	}
	resolved, err := schema.Resolve(resOpts)
	if err != nil {
		return nil, nil, mapSchemaError(err)
	}
	if v, ok := resolved.Get(schema.KeyAccountsAgent); ok {
		if issues := schema.ValidateFieldValue(schema.KeyAccountsAgent, v.Value); len(issues) > 0 {
			return nil, nil, NewRefusal(ruleResourceLimits, fmt.Errorf("%s: %s", issues[0].Path, issues[0].Message))
		}
		cfg[cfgKeyTargetAccount] = fmt.Sprint(v.Value)
		layers[cfgKeyTargetAccount] = v.Layer
	}
	if v, ok := resolved.Get(schema.KeyResourcesDesktopServiceCeilings); ok {
		cfg[resourcelimits.KeyDesktopServiceCeilings] = fmt.Sprint(v.Value)
		layers[resourcelimits.KeyDesktopServiceCeilings] = v.Layer
	}
	if v, ok := resolved.Get(schema.KeyResourcesAgentJobsInCeiling); ok {
		cfg[resourcelimits.KeyAgentJobsInCeiling] = fmt.Sprint(v.Value)
		layers[resourcelimits.KeyAgentJobsInCeiling] = v.Layer
	}
	if v, ok := resolved.Get(schema.KeyResourcesMacOSAgentQos); ok {
		cfg[resourcelimits.KeyMacOSAgentQoS] = fmt.Sprint(v.Value)
		layers[resourcelimits.KeyMacOSAgentQoS] = v.Layer
	}
	if v, ok := resolved.Get(schema.KeyResourcesMacOSContainerVmMemoryGiB); ok {
		cfg[resourcelimits.KeyMacOSContainerVMMemoryGiB] = fmt.Sprint(v.Value)
		layers[resourcelimits.KeyMacOSContainerVMMemoryGiB] = v.Layer
	}
	if v, ok := resolved.Get(schema.KeyResourcesDesktopServiceOverrides); ok {
		switch ov := v.Value.(type) {
		case map[string]string:
			for k, val := range ov {
				ck := contract.ConfigKey(resourcelimits.KeyDesktopServicePrefix + k)
				cfg[ck] = val
				layers[ck] = v.Layer
			}
		case map[string]any:
			for k, val := range ov {
				ck := contract.ConfigKey(resourcelimits.KeyDesktopServicePrefix + k)
				cfg[ck] = fmt.Sprint(val)
				layers[ck] = v.Layer
			}
		}
	}
	return cfg, layers, nil
}

func resolveRunJobConfig(configPath, settingsFile string, getenv func(string) string) (map[contract.ConfigKey]string, error) {
	cfgMap, layers, err := loadResourceLimitsConfigWithLayers(configPath, getenv)
	if err != nil {
		return nil, err
	}
	settingsJSON, hasSettings, err := loadOptionalAgentSettings(settingsFile, configPath, getenv)
	if err != nil {
		return nil, err
	}
	if hasSettings {
		spec, perr := agentsettings.ParseResourceRunner(settingsJSON)
		if perr != nil {
			return nil, fmt.Errorf("parse agent settings resource runner: %w", perr)
		}
		if l := layers[resourcelimits.KeyAgentJobsInCeiling]; l == "" || l == schema.LayerKitDefault {
			cfgMap[resourcelimits.KeyAgentJobsInCeiling] = strconv.FormatBool(spec.Enabled)
		}
		if spec.MacOSQoS != "" {
			if l := layers[resourcelimits.KeyMacOSAgentQoS]; l == "" || l == schema.LayerKitDefault {
				cfgMap[resourcelimits.KeyMacOSAgentQoS] = spec.MacOSQoS
			}
		}
	}
	return cfgMap, nil
}

func agentJobEnv(targetOS string, acct TargetAccount, opts Options) []string {
	if opts.ResourceLimitsRunner != nil {
		return nil
	}
	env := os.Environ()
	if targetOS == platform.Linux {
		runUserRoot := ""
		if opts.RootRuntime != nil {
			runUserRoot = opts.RootRuntime.RunUserRoot
		}
		sysd := &linux.UserSystemd{UID: acct.UID, RunUserRoot: runUserRoot}
		bus := sysd.TargetBusEnv()
		for _, key := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
			if !hasEnvKey(env, key) {
				env = append(env, key+"="+bus[key])
			}
		}
	}
	return env
}

func hasEnvKey(env []string, key string) bool {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	return false
}

func loadResourceLimitsConfigWithFiles(path string, getenv func(string) string) (map[contract.ConfigKey]string, map[string][]byte, error) {
	cfg, err := loadResourceLimitsConfig(path, getenv)
	if err != nil {
		return nil, nil, err
	}
	files := map[string][]byte{}
	if path != "" {
		raw, rerr := os.ReadFile(path) //nolint:gosec // operator-supplied read-only config file
		if rerr != nil {
			return nil, nil, fmt.Errorf("read config file: %w", rerr)
		}
		files[path] = raw
	}
	return cfg, files, nil
}

func resourceConfigMapFromPlanner(res planner.ResourceSettings) map[contract.ConfigKey]string {
	cfg := map[contract.ConfigKey]string{
		resourcelimits.KeyDesktopServiceCeilings:    strconv.FormatBool(res.DesktopServiceCeilings),
		resourcelimits.KeyAgentJobsInCeiling:        strconv.FormatBool(res.AgentJobsInCeiling),
		resourcelimits.KeyMacOSAgentQoS:             res.MacOSAgentQoS,
		resourcelimits.KeyMacOSContainerVMMemoryGiB: strconv.Itoa(res.MacOSContainerVMMemoryGiB),
	}
	for k, v := range res.DesktopServiceOverrides {
		cfg[contract.ConfigKey(resourcelimits.KeyDesktopServicePrefix+k)] = v
	}
	return cfg
}

func renderResourceLimitsSummaryForPlan(ctx context.Context, opts Options, _ *sharedFlags, p planner.Plan) (string, error) {
	cfgMap := resourceConfigMapFromPlanner(p.EffectiveResources())
	previewOnly := p.PreviewOnly || p.Target.OS != runtime.GOOS
	acct, err := opts.resolveTargetAccount("")
	if err != nil {
		acct = TargetAccount{UID: os.Getuid()}
	}
	if p.Accounts.Agent != "" {
		if resolved, rerr := opts.resolveTargetAccount(p.Accounts.Agent); rerr == nil {
			acct = resolved
		} else {
			acct.Name = p.Accounts.Agent
		}
	}
	uOpts := resourcelimits.Options{
		OS:            p.Target.OS,
		Scope:         contract.ScopeRoot,
		UID:           acct.UID,
		Machine:       p.Target.ID,
		Account:       acct.Name,
		UserHome:      acct.Home,
		XDGConfigHome: acct.XDGConfigHome,
		Runner:        opts.ResourceLimitsRunner,
		PreviewOnly:   previewOnly,
	}
	if opts.RootRuntime != nil {
		rt := opts.RootRuntime
		uOpts.FSRoot = rt.FSRoot
		if uOpts.UserHome == "" {
			uOpts.UserHome = rt.UserHome
		}
		if rt.XDGConfigHome != "" {
			uOpts.XDGConfigHome = rt.XDGConfigHome
		}
		uOpts.UserUnitDir = rt.UserUnitDir
		uOpts.DockerConfigPath = rt.DockerConfigPath
		uOpts.PodmanConfDir = rt.PodmanConfDir
		uOpts.ProcRoot = rt.ProcRoot
		uOpts.CgroupRoot = rt.CgroupRoot
		uOpts.RunUserRoot = rt.RunUserRoot
	}
	u := resourcelimits.New(uOpts)
	unitPlan, rep, err := u.PlanDetail(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: p.Target.OS, Arch: p.Target.Arch},
		Config:   cfgMap,
	})
	if err != nil {
		return "", mapResourceLimitsError(err)
	}
	return formatResourceLimitsPlan(unitPlan, rep, p.Target.ID, p.Accounts.Agent), nil
}

// LaunchAgentJobFromSettings launches command using the resource runner wired
// into a rendered agent settings JSON bundle (SPC-001 standard and full tiers).
// When the settings bundle enables WSKIT_RESOURCE_RUNNER, the job enters the
// ceiling through the resource-limits job runner; when opted out or absent (for
// example minimal tier), command runs directly without the ceiling.
func LaunchAgentJobFromSettings(ctx context.Context, opts Options, settingsJSON []byte, scopeName string, command []string) error {
	opts = opts.withDefaults()
	if len(command) == 0 {
		return mapResourceLimitsError(platform.ErrCommandEmpty)
	}
	spec, err := agentsettings.ParseResourceRunner(settingsJSON)
	if err != nil {
		return fmt.Errorf("parse agent settings resource runner: %w", err)
	}
	cfgMap, layers, err := loadResourceLimitsConfigWithLayers("", opts.Getenv)
	if err != nil {
		return err
	}
	if l := layers[resourcelimits.KeyAgentJobsInCeiling]; l == "" || l == schema.LayerKitDefault {
		cfgMap[resourcelimits.KeyAgentJobsInCeiling] = strconv.FormatBool(spec.Enabled)
	}
	if spec.MacOSQoS != "" {
		if l := layers[resourcelimits.KeyMacOSAgentQoS]; l == "" || l == schema.LayerKitDefault {
			cfgMap[resourcelimits.KeyMacOSAgentQoS] = spec.MacOSQoS
		}
	}
	targetOS := runtime.GOOS
	if opts.RootRuntime != nil && opts.RootRuntime.OS != "" {
		targetOS = opts.RootRuntime.OS
	}
	acct, err := opts.resolveTargetAccount(cfgMap[cfgKeyTargetAccount])
	if err != nil {
		return err
	}
	u := opts.newResourceLimitsUnitForAccount(targetOS, false, acct, nil)
	res, err := u.RunAgentJob(ctx, contract.Inputs{
		Platform: contract.PlatformFacts{OS: targetOS, Arch: runtime.GOARCH},
		Config:   cfgMap,
	}, resourcelimits.JobRequest{
		ScopeName: scopeName,
		Command:   command,
		Env:       agentJobEnv(targetOS, acct, opts),
		Stdin:     opts.Stdin,
		Stdout:    opts.Stdout,
		Stderr:    opts.Stderr,
		DirectIO:  true,
	})
	if err != nil {
		return mapResourceLimitsError(err)
	}
	if res.Exec.Stdout != "" && opts.Stdout != nil {
		if _, werr := opts.Stdout.Write([]byte(res.Exec.Stdout)); werr != nil {
			return fmt.Errorf("write job output: %w", werr)
		}
	}
	if res.Exec.Stderr != "" && opts.Stderr != nil {
		if _, werr := opts.Stderr.Write([]byte(res.Exec.Stderr)); werr != nil {
			return fmt.Errorf("write job stderr: %w", werr)
		}
	}
	if res.Exec.ExitCode != 0 {
		return NewError(ClassFailed, fmt.Errorf("job exited with code %d", res.Exec.ExitCode))
	}
	return nil
}

func formatResourceLimitsPlan(plan contract.Plan, rep resourcelimits.PlanReport, machine, account string) string {
	var b bytes.Buffer
	appendf(&b, "Resource limits (%s, plan %s)\n", rep.OS, plan.ID)
	appendf(&b, "  desktop_service_ceilings = %t\n", rep.DesktopCeilingsEnabled)
	appendf(&b, "  agent_jobs_in_ceiling = %t\n", rep.AgentJobsInCeiling)
	if rep.OS == platform.Linux {
		if rep.SlicePrerequisiteNote != "" {
			appendf(&b, "  Prerequisite: %s\n", rep.SlicePrerequisiteNote)
		}
		if len(rep.DesktopServices) > 0 {
			b.WriteString("  Desktop helpers:\n")
			for _, svc := range rep.DesktopServices {
				overrideTag := ""
				if svc.Overridden {
					overrideTag = " [override]"
				}
				appendf(&b, "    %s: MemoryHigh=%s MemoryMax=%s CPUQuota=%s Restart=%s (normal: %s)%s\n",
					svc.Unit, svc.MemoryHigh, svc.MemoryMax, svc.CPUQuota, svc.Restart, svc.NormalUse, overrideTag)
			}
		}
		if len(rep.ContainerServices) > 0 {
			b.WriteString("  Container runtimes:\n")
			for _, svc := range rep.ContainerServices {
				appendf(&b, "    %s -> Slice=%s (config: %s)\n", svc.Unit, svc.Slice, svc.ConfigPath)
				if svc.TransitionNote != "" {
					appendf(&b, "      Transition: %s\n", svc.TransitionNote)
				}
			}
		}
		var optOutChanges []contract.Change
		for _, ch := range plan.Changes {
			if ch.Action == contract.ActionRemove || (!rep.AgentJobsInCeiling && ch.Action == contract.ActionReplace) {
				optOutChanges = append(optOutChanges, ch)
			}
		}
		if len(optOutChanges) > 0 {
			b.WriteString("  Planned removals / cleanups:\n")
			for _, ch := range optOutChanges {
				appendf(&b, "    %s %s\n", ch.Action, ch.Target)
			}
		}
	} else {
		appendf(&b, "  macos_agent_qos = %s\n", rep.MacOSAgentQoS)
		appendf(&b, "  macos_container_vm_memory_gib = %s\n", strconv.Itoa(rep.MacOSVMMemoryGiB))
		for _, note := range rep.MacOSNotes {
			appendf(&b, "  Platform gap: %s\n", note)
		}
		if len(rep.ManualSteps) > 0 {
			b.WriteString(resourcelimits.FormatManualSteps(machine, account, rep.ManualSteps))
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func mapResourceLimitsError(err error) error {
	switch {
	case errors.Is(err, resourcelimits.ErrInvalidConfig),
		errors.Is(err, linux.ErrInvalidUnitName),
		errors.Is(err, linux.ErrInvalidCeilingValue),
		errors.Is(err, linux.ErrInvalidSliceName),
		errors.Is(err, linux.ErrConflictingCgroupParent),
		errors.Is(err, linux.ErrRestartNotTriggered),
		errors.Is(err, linux.ErrServiceNotAllowlisted),
		errors.Is(err, linux.ErrSystemDaemonRefused),
		errors.Is(err, darwin.ErrInvalidQoS),
		errors.Is(err, darwin.ErrRestartNotTriggered),
		errors.Is(err, darwin.ErrAgentNotAllowlisted),
		errors.Is(err, darwin.ErrSystemDaemonRefused),
		errors.Is(err, platform.ErrCommandEmpty),
		errors.Is(err, platform.ErrUntrustedBinary),
		errors.Is(err, platform.ErrInvalidContainmentName):
		return NewRefusal(ruleResourceLimits, err)
	default:
		return err
	}
}
