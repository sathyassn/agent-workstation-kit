package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/units/indexing"
)

const (
	flagWorkspace  = "workspace"
	flagControlDir = "control-dir"
)

func newExplainCommand(flags *sharedFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   contract.VerbExplain.String() + " [subject]",
		Short: "Explain a unit or a configuration field",
		Args:  cobra.MaximumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			subject := ""
			if len(args) > 0 {
				subject = strings.TrimSpace(args[0])
			}
			if isIndexingExplainSubject(subject) {
				return renderIndexingExplain(cmd, flags, subject)
			}
			return NewError(ClassNotImplemented, fmt.Errorf("%s: %w", cmd.CommandPath(), ErrNotImplemented))
		}),
	}
	return cmd
}

func isIndexingExplainSubject(subject string) bool {
	switch subject {
	case string(contract.UnitIndexing),
		string(indexing.KeyMacOSDevelopmentVolumes),
		string(indexing.KeyKeepSpotlight):
		return true
	default:
		return false
	}
}

func renderIndexingExplain(cmd *cobra.Command, flags *sharedFlags, subject string) error {
	exp, err := indexing.Explain(subject)
	if err != nil {
		return NewError(ClassUsage, err)
	}
	text := make([]byte, 0, 1024)
	text = fmt.Appendf(text, "%s\nWhat: %s\nWhy: %s\nRisk: %s\nUndo: %s\nManual: %s\n",
		exp.Subject, exp.What, exp.Why, exp.Risk, exp.Undo, exp.ManualEquivalent)
	for _, opt := range exp.Options {
		text = fmt.Appendf(text, "  - %s\n", opt)
	}
	for _, src := range exp.Sources {
		text = fmt.Appendf(text, "Source: %s (%s)\n", src.URL, src.Purpose)
	}
	out := configRenderer(cmd, flags.json)
	if err := out.WriteResult(exp, strings.TrimSuffix(string(text), "\n")); err != nil {
		return fmt.Errorf("write explain: %w", err)
	}
	return nil
}

// NewIndexingRootRevertResolver returns a RootRevertStep resolver that opens
// the root engine via open and looks up the staged indexing revert bundle
// matching the caller's --approve-plan phrase (H15).
func NewIndexingRootRevertResolver(
	open func(context.Context, *indexing.Unit) (*engine.Engine, error),
	idxOpts indexing.Options,
) func(context.Context, RootSelection) (*RootRevertStep, error) {
	return func(ctx context.Context, sel RootSelection) (*RootRevertStep, error) {
		if len(sel.Units) != 1 || sel.Units[0] != contract.UnitIndexing {
			return nil, nil
		}
		if open == nil {
			return nil, NewError(ClassPersonMustAct, fmt.Errorf(
				"indexing revert requires staged root approval: run `sudo %s indexing revert --apply --approve-plan SHORT-DIGEST`",
				stagedExecutable,
			))
		}
		u := buildIndexingUnit(Options{IndexingOptions: idxOpts}, "")
		eng, err := open(ctx, u)
		if err != nil {
			return nil, rootStepError(err)
		}
		if eng == nil {
			return nil, NewError(ClassPersonMustAct, errors.New("root engine is not available for indexing revert"))
		}
		plan, found, err := eng.FindStagedRootPlanByPhrase(contract.UnitIndexing, engine.OpRevert, sel.ApprovePlan)
		if err != nil {
			return nil, rootStepError(err)
		}
		if !found {
			// Return an empty plan for contract.UnitIndexing so Engine.RevertRoot
			// records a blocked hand-over in the journal and exits 3 with zero mutations.
			plan = contract.Plan{Unit: contract.UnitIndexing}
		}
		return &RootRevertStep{Engine: eng, Unit: u, Plan: plan}, nil
	}
}

func buildIndexingUnit(opts Options, controlDir string) *indexing.Unit {
	uOpts := opts.IndexingOptions
	if controlDir != "" {
		uOpts.ControlDir = controlDir
	}
	if uOpts.Owner == (contract.Owner{}) {
		uOpts.Owner = contract.Owner{UID: os.Geteuid(), GID: os.Getegid()}
	}
	return indexing.New(uOpts)
}

func wireIndexingUnitCommands(unitCmd *cobra.Command, opts Options, flags *sharedFlags) {
	if cmd := findChild(unitCmd, contract.VerbExplain.String()); cmd != nil {
		cmd.Args = cobra.MaximumNArgs(1)
		cmd.RunE = runE(func(cmd *cobra.Command, args []string) error {
			subject := string(contract.UnitIndexing)
			if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
				subject = strings.TrimSpace(args[0])
			}
			return renderIndexingExplain(cmd, flags, subject)
		})
	}

	if cmd := findChild(unitCmd, contract.VerbVerify.String()); cmd != nil {
		var workspace, controlDir string
		cmd.Args = cobra.NoArgs
		cmd.Flags().StringVar(&workspace, flagWorkspace, "", "verify Spotlight exclusion on a workspace directory (AC-6 hand-over probe)")
		cmd.Flags().StringVar(&controlDir, flagControlDir, "", "indexed control directory for Spotlight probe readiness")
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			if flags.apply {
				return NewRefusal("verify-is-read-only", errors.New("verify does not accept --apply"))
			}
			u := buildIndexingUnit(opts, controlDir)
			res, err := u.VerifyCurrent(cmd.Context(), workspace)
			if err != nil {
				if errors.Is(err, indexing.ErrInvalidConfig) {
					return NewError(ClassUsage, err)
				}
				return NewError(ClassFailed, err)
			}
			text := make([]byte, 0, 512)
			text = fmt.Appendf(text, "indexing verify: %s\n", res.Outcome)
			for _, ch := range res.Checks {
				status := statusLabelPass
				if !ch.OK {
					status = statusLabelFail
				}
				text = fmt.Appendf(text, "  %s %s: %s\n", status, ch.Name, ch.Detail)
			}
			out := configRenderer(cmd, flags.json)
			if err := out.WriteResult(res, strings.TrimSuffix(string(text), "\n")); err != nil {
				return fmt.Errorf("write verify result: %w", err)
			}
			if res.Outcome == contract.OutcomeFailed {
				return NewError(ClassFailed, errors.New("indexing verification failed"))
			}
			return nil
		})
	}

	if cmd := findChild(unitCmd, contract.VerbStatus.String()); cmd != nil {
		cmd.Args = cobra.NoArgs
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			if flags.apply {
				return NewRefusal("status-is-read-only", errors.New("status does not accept --apply"))
			}
			u := buildIndexingUnit(opts, "")
			st, err := u.Status(cmd.Context())
			if err != nil {
				return NewError(ClassFailed, err)
			}
			text := make([]byte, 0, 256)
			text = fmt.Appendf(text, "indexing applied=%t drift=%d\n", st.Applied, len(st.Drift))
			for _, d := range st.Drift {
				text = fmt.Appendf(text, "  DRIFT: %s\n", d)
			}
			out := configRenderer(cmd, flags.json)
			if err := out.WriteResult(st, strings.TrimSuffix(string(text), "\n")); err != nil {
				return fmt.Errorf("write status: %w", err)
			}
			if len(st.Drift) > 0 {
				return NewError(ClassDrift, errors.New("indexing drift detected"))
			}
			return nil
		})
	}

	if cmd := findChild(unitCmd, contract.VerbRevert.String()); cmd != nil {
		cmd.Args = cobra.NoArgs
		cmd.RunE = runE(func(cmd *cobra.Command, _ []string) error {
			if flags.apply {
				resolve := opts.ResolveRootRevertStep
				if resolve == nil && opts.OpenRootEngine != nil {
					resolve = NewIndexingRootRevertResolver(opts.OpenRootEngine, opts.IndexingOptions)
				}
				if resolve == nil {
					return NewError(ClassPersonMustAct, fmt.Errorf(
						"indexing revert requires staged root approval: run `sudo %s indexing revert --apply --approve-plan SHORT-DIGEST`",
						stagedExecutable,
					))
				}
				step, err := resolve(cmd.Context(), RootSelection{
					Units:       []contract.UnitID{contract.UnitIndexing},
					Config:      flags.config,
					ApprovePlan: flags.approvePlan,
				})
				if err != nil {
					return err
				}
				if step == nil || step.Engine == nil || step.Unit == nil {
					return NewError(ClassPersonMustAct, errors.New("indexing revert requires a staged root revert plan and --approve-plan SHORT-DIGEST"))
				}
				if err := step.Engine.RevertRoot(cmd.Context(), step.Unit, step.Plan, flags.approvePlan); err != nil {
					return rootStepError(err)
				}
				msg := "Reverted indexing settings to pre-first-apply state."
				out := configRenderer(cmd, flags.json)
				payload := struct {
					Unit     contract.UnitID `json:"unit"`
					Reverted bool            `json:"reverted"`
					Message  string          `json:"message"`
				}{Unit: contract.UnitIndexing, Reverted: true, Message: msg}
				if err := out.WriteResult(payload, msg); err != nil {
					return fmt.Errorf("write revert result: %w", err)
				}
				return nil
			}

			u := buildIndexingUnit(opts, "")
			rec, exists, err := u.ReadFirstReceipt()
			if err != nil {
				return NewError(ClassFailed, err)
			}
			if !exists {
				msg := fmt.Sprintf("No indexing first-apply receipt found at %s; nothing to revert.", u.FirstReceiptPath())
				out := configRenderer(cmd, flags.json)
				payload := struct {
					Unit    contract.UnitID `json:"unit"`
					Applied bool            `json:"applied"`
					Message string          `json:"message"`
				}{Unit: contract.UnitIndexing, Applied: false, Message: msg}
				if err := out.WriteResult(payload, msg); err != nil {
					return fmt.Errorf("write revert preview: %w", err)
				}
				return nil
			}

			// When a root engine is available (running as root via the staged
			// binary or in root-harness tests), stage the revert bundle through
			// Engine.StageRootRevert and display its digest and 12-char phrase (H15).
			var stagedPlan *contract.Plan
			if opts.OpenRootEngine != nil {
				eng, openErr := opts.OpenRootEngine(cmd.Context(), u)
				if openErr != nil {
					if !errors.Is(openErr, engine.ErrRootApprovalRequired) {
						return rootStepError(openErr)
					}
				} else if eng != nil {
					if err := eng.VerifyLiveJournaledFiles(contract.UnitIndexing); err != nil {
						return rootStepError(err)
					}
					verifiedRec, foundRec, recErr := eng.LatestVerifiedReceipt(contract.UnitIndexing)
					if recErr != nil {
						return NewError(ClassFailed, recErr)
					}
					if foundRec {
						p, stageErr := eng.StageRootRevert(cmd.Context(), u, verifiedRec, "")
						if stageErr != nil {
							if !errors.Is(stageErr, engine.ErrRootApprovalRequired) {
								return rootStepError(stageErr)
							}
						} else {
							stagedPlan = &p
						}
					}
				}
			}

			var msg string
			payload := struct {
				Unit           contract.UnitID   `json:"unit"`
				Preview        bool              `json:"preview"`
				Staged         bool              `json:"staged,omitempty"`
				Mode           indexing.PlanMode `json:"mode"`
				ReceiptPath    string            `json:"receipt_path"`
				PlanID         contract.PlanID   `json:"plan_id,omitempty"`
				PlanDigest     contract.Digest   `json:"plan_digest,omitempty"`
				ApprovalPhrase string            `json:"approval_phrase,omitempty"`
				Changes        []contract.Change `json:"changes,omitempty"`
				CannotUndo     []string          `json:"cannot_undo,omitempty"`
			}{
				Unit:        contract.UnitIndexing,
				Preview:     true,
				Mode:        rec.Mode,
				ReceiptPath: u.FirstReceiptPath(),
				CannotUndo:  rec.CannotUndo,
			}
			if stagedPlan != nil {
				phrase := engine.ApprovalPhrase(stagedPlan.Digest)
				payload.Staged = true
				payload.PlanID = stagedPlan.ID
				payload.PlanDigest = stagedPlan.Digest
				payload.ApprovalPhrase = phrase
				payload.Changes = stagedPlan.Changes
				payload.CannotUndo = stagedPlan.CannotUndo
				if rec.Mode == indexing.ModeNoVolumeHandover {
					msg = fmt.Sprintf(
						"Preview: would remove verified kit-created .noindex markers recorded in %s.\nDigest: %s\nApproval phrase: %s\nRun: sudo %s indexing revert --apply --approve-plan %s",
						u.FirstReceiptPath(), stagedPlan.Digest, phrase, stagedExecutable, phrase,
					)
				} else {
					msg = fmt.Sprintf(
						"Preview: would revert indexing (%s) on %s from first-apply receipt %s.\nDigest: %s\nApproval phrase: %s\nRun: sudo %s indexing revert --apply --approve-plan %s",
						rec.Mode, rec.VolumeIdentity.Volume, u.FirstReceiptPath(), stagedPlan.Digest, phrase, stagedExecutable, phrase,
					)
				}
			} else {
				msg = fmt.Sprintf("Preview: would revert indexing (%s) on %s from first-apply receipt %s (stage as root with `sudo %s indexing revert`, then apply with `--apply --approve-plan SHORT-DIGEST`).",
					rec.Mode, rec.VolumeIdentity.Volume, u.FirstReceiptPath(), stagedExecutable)
				if rec.Mode == indexing.ModeNoVolumeHandover {
					msg = fmt.Sprintf("Preview: would remove verified kit-created .noindex markers recorded in %s (stage as root with `sudo %s indexing revert`, then apply with `--apply --approve-plan SHORT-DIGEST`).",
						u.FirstReceiptPath(), stagedExecutable)
				}
			}
			out := configRenderer(cmd, flags.json)
			if err := out.WriteResult(payload, msg); err != nil {
				return fmt.Errorf("write revert preview: %w", err)
			}
			return nil
		})
	}
}
