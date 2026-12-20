package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

type resumeResponse struct {
	SchemaVersion int              `json:"schema_version"`
	Applied       bool             `json:"applied"`
	Pending       bool             `json:"pending"`
	RestoreOnly   bool             `json:"restore_only"`
	Action        string           `json:"action"`
	Operation     engine.Operation `json:"operation,omitempty"`
	Unit          contract.UnitID  `json:"unit,omitempty"`
	RunID         contract.RunID   `json:"run_id,omitempty"`
	Status        engine.Status    `json:"status,omitempty"`
}

func newResumeCommand(opts Options, flags *sharedFlags) *cobra.Command {
	var restoreOnly bool
	cmd := &cobra.Command{
		Use:   contract.VerbResume.String(),
		Short: "Resume an interrupted run",
		Args:  cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			out := configRenderer(cmd, flags.json)
			if !flags.apply {
				if !opts.rootEffectivePrivileged() && (opts.RootRuntime == nil || opts.RootRuntime.JournalDir == "") {
					resp := resumeResponse{
						SchemaVersion: configJSONVersion,
						Applied:       false,
						Pending:       false,
						RestoreOnly:   restoreOnly,
						Action:        actionPreview,
					}
					msg := fmt.Sprintf("PREVIEW resume: requires staged root access to inspect root journal. Run: sudo %s resume", stagedExecutable)
					return writeConfigResult(out, resp, msg)
				}
				eng, err := opts.newRootEngineWithSink(newCLIEventSink(out))
				if err != nil {
					return fmt.Errorf("init root engine for resume preview: %w", err)
				}
				rec, err := eng.PendingRecord()
				if err != nil {
					return rootStepError(err)
				}
				if rec == nil {
					resp := resumeResponse{
						SchemaVersion: configJSONVersion,
						Applied:       false,
						Pending:       false,
						RestoreOnly:   restoreOnly,
						Action:        string(engine.ResumeNothing),
					}
					return writeConfigResult(out, resp, "No interrupted run to resume.")
				}
				resp := resumeResponse{
					SchemaVersion: configJSONVersion,
					Applied:       false,
					Pending:       true,
					RestoreOnly:   restoreOnly,
					Action:        actionPreview,
					Operation:     rec.Op,
					Unit:          rec.Unit,
					RunID:         rec.RunID,
					Status:        rec.Status,
				}
				restoreFlag := ""
				if restoreOnly {
					restoreFlag = " --restore-only"
				}
				plain := fmt.Sprintf("PREVIEW resume: pending %s of %s (run %s, status %s)\nRecover with: sudo %s resume%s --apply",
					rec.Op, rec.Unit, rec.RunID, rec.Status, stagedExecutable, restoreFlag)
				return writeConfigResult(out, resp, plain)
			}

			if !opts.rootEffectivePrivileged() && (opts.RootRuntime == nil || opts.RootRuntime.JournalDir == "") {
				return NewError(ClassPersonMustAct, fmt.Errorf("%w: run sudo %s resume --apply", engine.ErrRootApprovalRequired, stagedExecutable))
			}
			eng, err := opts.newRootEngineWithSink(newCLIEventSink(out))
			if err != nil {
				return fmt.Errorf("init root engine for resume: %w", err)
			}
			pending, err := eng.PendingRecord()
			if err != nil {
				return rootStepError(err)
			}
			resolveRoot := func(_ context.Context, id contract.UnitID) (engine.RootUnit, error) {
				if id != contract.UnitResourceLimits {
					return nil, fmt.Errorf("resume does not support root unit %q yet", id)
				}
				var planDigest contract.Digest
				if pending != nil {
					if pending.Op == engine.OpRevert {
						if _, origReceipt, ferr := eng.FindRootRevertByPhrase(engine.ApprovalPhrase(pending.PlanDigest)); ferr == nil {
							planDigest = origReceipt.PlanDigest
						}
					} else {
						planDigest = pending.PlanDigest
					}
				}
				acct, aerr := opts.resolveAccountFromStagedOrConfig(eng, planDigest, flags.config)
				if aerr != nil {
					return nil, aerr
				}
				return opts.newResourceLimitsUnitForAccount("", false, acct, eng), nil
			}
			res, err := eng.Resume(cmd.Context(), nil, engine.ResumeOptions{
				RestoreOnly:     restoreOnly,
				ResolveRootUnit: resolveRoot,
			})
			if err != nil {
				return rootStepError(err)
			}
			resp := resumeResponse{
				SchemaVersion: configJSONVersion,
				Applied:       res.Action != engine.ResumeNothing,
				Pending:       false,
				RestoreOnly:   restoreOnly,
				Action:        string(res.Action),
				RunID:         res.RunID,
			}
			if pending != nil {
				resp.Operation = pending.Op
				resp.Unit = pending.Unit
			}
			plain := "No interrupted run to resume."
			if res.Action != engine.ResumeNothing {
				plain = fmt.Sprintf("RESUMED %s (run %s)", res.Action, res.RunID)
			}
			return writeConfigResult(out, resp, plain)
		}),
	}
	cmd.Flags().BoolVar(&restoreOnly, flagRestore, false, "finish restoring the interrupted step without reapplying it")
	return cmd
}
