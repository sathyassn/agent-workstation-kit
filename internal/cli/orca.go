package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/units/orca"
)

const (
	statusLabelUnknown = "UNKNOWN"
	lineBlocked        = "Blocked. "
	orcaChoiceFile     = "orca.json"

	orcaSourcesCheckedOn = "2026-12-23"
)

type orcaChoice struct {
	SchemaVersion int            `json:"schema_version"`
	RunID         contract.RunID `json:"run_id"`
	StartAtLogin  bool           `json:"start_at_login"`
}

func saveOrcaChoice(stateDir string, runID contract.RunID, startAtLogin bool) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("create the state folder: %w", err)
	}
	data, err := json.MarshalIndent(orcaChoice{SchemaVersion: apSchemaVersion, RunID: runID, StartAtLogin: startAtLogin}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the orca choice: %w", err)
	}
	if err := engine.ReplaceFilePreservingMetadata(filepath.Join(stateDir, orcaChoiceFile), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("save the orca choice: %w", err)
	}
	return nil
}

type orcaChoiceState int

const (
	orcaChoiceMissing orcaChoiceState = iota
	orcaChoiceNoRunID
	orcaChoiceOK
)

func readOrcaChoice(stateDir string) (orcaChoice, orcaChoiceState, error) {
	data, err := os.ReadFile(filepath.Join(stateDir, orcaChoiceFile)) //nolint:gosec // the state folder of this account
	if errors.Is(err, os.ErrNotExist) {
		return orcaChoice{}, orcaChoiceMissing, nil
	}
	if err != nil {
		return orcaChoice{}, orcaChoiceMissing, fmt.Errorf("read the orca choice: %w", err)
	}
	var c orcaChoice
	if err := json.Unmarshal(data, &c); err != nil || c.SchemaVersion != apSchemaVersion {
		return orcaChoice{}, orcaChoiceMissing, nil
	}
	if c.RunID == "" {
		return c, orcaChoiceNoRunID, nil
	}
	return c, orcaChoiceOK, nil
}

func removeOrcaChoice(stateDir string) error {
	if err := os.Remove(filepath.Join(stateDir, orcaChoiceFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the orca choice: %w", err)
	}
	return nil
}

// OrcaHooks replaces the host access of the orca unit in tests, so that no
// test downloads, installs or starts anything. Empty fields use the real one.
type OrcaHooks struct {
	Home         string
	OS           string
	Arch         string
	UID          *int
	SystemFolder string
	Tools        orca.Tools
}

type resolvedOrca struct {
	opts     Options
	unit     *orca.Unit
	inputs   contract.Inputs
	account  string
	stateDir string
}

// journal is the journal of this part alone, as for every other part.
func (r resolvedOrca) journal() recoveryJournal {
	return recoveryJournal{
		unit: contract.UnitOrca, dir: partJournalDir(r.stateDir, contract.UnitOrca),
		hostLock: filepath.Join(r.stateDir, hostLockFileName), stateDir: r.stateDir,
	}
}

func (r resolvedOrca) engine(ctx context.Context, onApplied func(contract.RunID)) (*engine.Engine, error) {
	j := r.journal()
	j.applied = onApplied
	eng, err := newUserEngine(ctx, r.opts, j)
	if err != nil {
		return nil, err
	}
	return eng, refuseInterrupted(ctx, r.opts, j)
}

// run makes the changes of step. An edit that somebody made since the last run
// is refused, so it stays.
func (r resolvedOrca) run(ctx context.Context, eng *engine.Engine, step contract.Unit, p contract.Plan) error {
	if err := eng.RecordAccountBaseline(ctx, step); err != nil {
		return orcaError(partChangeError(r.journal(), err))
	}
	return orcaError(partChangeError(r.journal(), eng.Apply(ctx, step, p)))
}

func (r resolvedOrca) stepsText(steps []orca.Step) string {
	return r.unit.StepsText(apMachineLabel, r.account, steps)
}

type orcaApplyDocument struct {
	SchemaVersion int              `json:"schema_version"`
	Unit          contract.UnitID  `json:"unit"`
	Applied       bool             `json:"applied"`
	Plan          unitPlanDocument `json:"plan"`
	Report        orca.Report      `json:"report"`
	Steps         []orca.Step      `json:"steps"`
}

type orcaVerifyDocument struct {
	SchemaVersion int              `json:"schema_version"`
	Unit          contract.UnitID  `json:"unit"`
	Outcome       contract.Outcome `json:"outcome"`
	Report        orca.Report      `json:"report"`
	Steps         []orca.Step      `json:"steps"`
}

type orcaRevertDocument struct {
	SchemaVersion int             `json:"schema_version"`
	Unit          contract.UnitID `json:"unit"`
	Applied       bool            `json:"applied"`
	Targets       []string        `json:"targets"`
	RemovesApp    string          `json:"removes_app"`
	BlockedBy     []string        `json:"blocked_by"`
	Steps         []orca.Step     `json:"steps"`
}

func wireOrcaUnit(unitCmd *cobra.Command, opts Options, flags *sharedFlags) {
	var topology string
	unitCmd.PersistentFlags().StringVar(&topology, flagTopology, "", "select single or separate accounts")
	for _, v := range []struct {
		verb    contract.Verb
		changes bool
		run     func(*cobra.Command, *sharedFlags, resolvedOrca) error
	}{
		{contract.VerbPlan, false, runOrcaPlan},
		{contract.VerbApply, true, runOrcaApply},
		{contract.VerbVerify, false, runOrcaVerify},
		{contract.VerbRevert, true, runOrcaRevert},
		{contract.VerbStatus, false, runOrcaStatus},
		{contract.VerbExplain, false, runOrcaExplain},
	} {
		unitCmd.AddCommand(&cobra.Command{
			Use:   v.verb.String(),
			Short: v.verb.String() + " the orca unit",
			Args:  cobra.NoArgs,
			RunE: runE(func(cmd *cobra.Command, _ []string) error {
				if flags.apply && !v.changes {
					return NewRefusal(apReadOnlyRule, fmt.Errorf("orca %s does not accept --apply", v.verb))
				}
				r, err := resolveOrca(opts, flags, topology)
				if err != nil {
					return err
				}
				return v.run(cmd, flags, r)
			}),
		})
	}
}

func resolveOrca(opts Options, flags *sharedFlags, topologyFlag string) (resolvedOrca, error) {
	return resolveOrcaWithStart(opts, flags, topologyFlag, nil)
}

func resolveOrcaWithStart(opts Options, flags *sharedFlags, topologyFlag string, startOverride *bool) (resolvedOrca, error) {
	cfg, err := readPlanningConfig(flags.config)
	if err != nil {
		return resolvedOrca{}, err
	}
	topology, err := accountTopology(cfg, topologyFlag)
	if err != nil {
		return resolvedOrca{}, err
	}
	hooks := OrcaHooks{}
	if opts.Orca != nil {
		hooks = *opts.Orca
	}
	home := hooks.Home
	if home == "" {
		home, err = systemAccountHome(opts)
		if err != nil {
			return resolvedOrca{}, err
		}
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	osName := hooks.OS
	if osName == "" {
		osName = runtime.GOOS
	}
	uid := os.Getuid()
	if hooks.UID != nil {
		uid = *hooks.UID
	}
	// Refuse before the state folder is created or anything is downloaded.
	if osName != platform.Darwin {
		return resolvedOrca{}, NewRefusal(ruleSupportedPlatform, errors.New("the orca unit sets up Orca on a Mac only"))
	}
	if uid == 0 {
		return resolvedOrca{}, NewRefusal(rulePartAccount, errors.New("run wskit orca as the account that uses Orca, without sudo"))
	}
	stateDir, err := accountStateDir(opts, "", home, false)
	if err != nil {
		return resolvedOrca{}, fmt.Errorf("orca: %w", err)
	}
	startAtLogin := cfg.Orca.StartAtLogin
	if startOverride != nil {
		startAtLogin = startOverride
	}
	u, err := orca.New(orca.Options{
		Home: home, StateDir: stateDir, OS: osName, Arch: hooks.Arch, Topology: topology,
		Version: cfg.Orca.Version, SHA256: cfg.Orca.SHA256, StartAtLogin: startAtLogin,
		Arguments: orcaArguments(flags.config, topologyFlag), UID: &uid, SystemFolder: hooks.SystemFolder, Tools: hooks.Tools,
	})
	if err != nil {
		return resolvedOrca{}, orcaError(err)
	}
	return resolvedOrca{
		opts:     opts,
		unit:     u,
		inputs:   contract.Inputs{Platform: contract.PlatformFacts{OS: osName}, Topology: topology},
		account:  resolveAccountName(opts, cfg, nil),
		stateDir: stateDir,
	}, nil
}

// orcaArguments repeats the flags that make up the request, quoted for a
// shell, so that a printed command means the same request.
func orcaArguments(config, topology string) string {
	args := ""
	if config != "" {
		if abs, err := filepath.Abs(config); err == nil {
			config = abs
		}
		args += " --" + flagConfig + " '" + strings.ReplaceAll(config, "'", `'\''`) + "'"
	}
	if topology != "" {
		args += " --" + flagTopology + " " + topology
	}
	return args
}

// orcaError gives an error of the unit, or of the engine that ran it, its
// exit code.
func orcaError(err error) error {
	var known *Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &known):
		return err
	case errors.Is(err, orca.ErrRunning):
		return NewError(ClassPersonMustAct, err)
	case errors.Is(err, orca.ErrDrift):
		return NewError(ClassDrift, err)
	case errors.Is(err, orca.ErrConfig):
		return NewError(ClassUsage, err)
	case errors.Is(err, platform.ErrUnsupported):
		return NewRefusal(ruleSupportedPlatform, err)
	}
	return rootStepError(err)
}

func orcaPlanText(r resolvedOrca, p contract.Plan) string {
	var text strings.Builder
	text.WriteString(r.unit.PlanText())
	for _, b := range p.BlockedBy {
		text.WriteString(lineBlocked + b + "\n")
	}
	text.WriteString("Changes:\n" + formatPlanChanges(p.Changes))
	return text.String()
}

func runOrcaPlan(cmd *cobra.Command, flags *sharedFlags, r resolvedOrca) error {
	p, err := r.unit.Plan(cmd.Context(), r.inputs)
	if err != nil {
		return orcaError(err)
	}
	doc, err := makeUnitPlanDocument(p)
	if err != nil {
		return err
	}
	return writeOrca(cmd, flags, doc, orcaPlanText(r, p))
}

func runOrcaApply(cmd *cobra.Command, flags *sharedFlags, r resolvedOrca) error {
	ctx := cmd.Context()
	p, err := r.unit.Plan(ctx, r.inputs)
	if err != nil {
		return orcaError(err)
	}
	applied := false
	if flags.apply && len(p.BlockedBy) == 0 {
		if err := refuseInterrupted(ctx, r.opts, r.journal()); err != nil {
			return err
		}
		needsApply := planChanges(p)
		recordChoiceOnly := false
		if !needsApply {
			choice, state, cerr := readOrcaChoice(r.stateDir)
			if cerr != nil {
				return orcaError(cerr)
			}
			recordChoiceOnly = state != orcaChoiceOK || choice.StartAtLogin != r.unit.StartAtLogin()
			if !recordChoiceOnly {
				if last, found, lerr := latestApplyReceipt(r.journal().dir, contract.UnitOrca, ""); lerr != nil {
					return lerr
				} else if !found || choice.RunID != last.RunID {
					recordChoiceOnly = true
				}
			}
		}
		if needsApply || recordChoiceOnly {
			if p, err = applyOrca(cmd, flags, r, p); err != nil {
				return err
			}
			applied = needsApply
		}
		if err := r.unit.Clean(); err != nil {
			return orcaError(err)
		}
	}
	doc, err := makeUnitPlanDocument(p)
	if err != nil {
		return err
	}
	report, err := r.unit.Check(ctx)
	if err != nil {
		return orcaError(err)
	}
	steps := r.unit.Steps(report)

	text := orcaPlanText(r, p)
	switch {
	case applied:
		text += "Applied orca (plan " + string(doc.ID) + ").\n"
	case flags.apply:
		text += "Nothing was changed.\n"
	default:
		if r.unit.NeedsDownload(ctx, p) {
			text += "Applying downloads " + r.unit.DownloadAddress() + " (several hundred megabytes).\n"
		}
		text += apPreviewNotice + "\n"
	}
	text += orcaReportText(report) + "\n" + r.stepsText(steps)
	if err := writeOrca(cmd, flags, orcaApplyDocument{
		SchemaVersion: apSchemaVersion, Unit: contract.UnitOrca, Applied: applied, Plan: doc, Report: report, Steps: steps,
	}, text); err != nil {
		return err
	}
	if flags.apply && len(p.BlockedBy) > 0 {
		return NewError(ClassPersonMustAct, errNextReported)
	}
	return nil
}

func planChanges(p contract.Plan) bool {
	for _, ch := range p.Changes {
		if ch.Action != contract.ActionNone {
			return true
		}
	}
	return false
}

// applyOrca downloads and checks the app first, because that can take long
// and can be repeated at will, and only then opens a run of the engine. The
// sign-in choice is saved inside the engine's Applied hook under this run's own
// RunID while the execution lock is still held.
func applyOrca(cmd *cobra.Command, flags *sharedFlags, r resolvedOrca, p contract.Plan) (contract.Plan, error) {
	ctx := cmd.Context()
	if err := os.MkdirAll(r.stateDir, 0o700); err != nil {
		return p, fmt.Errorf("create the state folder: %w", err)
	}
	eng, err := r.engine(ctx, func(run contract.RunID) {
		if saveErr := saveOrcaChoice(r.stateDir, run, r.unit.StartAtLogin()); saveErr != nil {
			cmd.PrintErrln("The change is made, but doctor needs another apply to remember Orca's sign-in choice: " + saveErr.Error())
		}
	})
	if err != nil {
		return p, err
	}
	if r.unit.NeedsDownload(ctx, p) {
		if err := configRenderer(cmd, flags.json).WriteDiagnostic("Downloading " + r.unit.DownloadAddress()); err != nil {
			return p, fmt.Errorf("write download notice: %w", err)
		}
	}
	if err := r.unit.Prepare(ctx, p); err != nil {
		return p, orcaError(err)
	}
	ep, err := eng.Plan(ctx, r.unit, r.inputs)
	if err != nil {
		return p, orcaError(err)
	}
	if err := r.run(ctx, eng, r.unit, ep); err != nil {
		return p, err
	}
	return ep, nil
}

func orcaReportText(report orca.Report) string {
	var text strings.Builder
	text.WriteString("Checks:\n")
	for _, c := range report.Checks {
		mark := statusLabelUnknown
		switch c.State {
		case orca.StatePass:
			mark = statusLabelPass
		case orca.StateFail:
			mark = statusLabelFail
		case orca.StateUnknown:
		}
		text.WriteString("  " + mark + " " + string(c.Name) + ": " + c.Detail + "\n")
	}
	return text.String()
}

func runOrcaVerify(cmd *cobra.Command, flags *sharedFlags, r resolvedOrca) error {
	report, err := r.unit.Check(cmd.Context())
	if err != nil {
		return orcaError(err)
	}
	outcome := report.Outcome()
	steps := []orca.Step{}
	text := "Verify orca: " + string(outcome) + "\n" + orcaReportText(report)
	if outcome != contract.OutcomeVerified {
		steps = r.unit.Steps(report)
		text += "\n" + r.stepsText(steps)
	}
	if err := writeOrca(cmd, flags, orcaVerifyDocument{
		SchemaVersion: apSchemaVersion, Unit: contract.UnitOrca, Outcome: outcome, Report: report, Steps: steps,
	}, text); err != nil {
		return err
	}
	switch outcome {
	case contract.OutcomeVerified:
		return nil
	case contract.OutcomeStale:
		return NewError(ClassDrift, errNextReported)
	default:
		return NewError(ClassPersonMustAct, errNextReported)
	}
}

func runOrcaStatus(cmd *cobra.Command, flags *sharedFlags, r resolvedOrca) error {
	st, err := r.unit.Status(cmd.Context())
	if err != nil {
		return orcaError(err)
	}
	doc := unitStatusDocument{
		SchemaVersion: apSchemaVersion, Unit: contract.UnitOrca, Applied: st.Applied, Drift: st.Drift,
	}
	last, found, err := latestApplyReceipt(r.journal().dir, contract.UnitOrca, "")
	if err != nil {
		return err
	}
	if found {
		doc.LastReceipt = &last
	}
	text := "Status orca: as requested\n"
	if !st.Applied {
		text = "Status orca: differs from the request\n"
	}
	for _, path := range st.Drift {
		text += lineDrift + path + "\n"
	}
	return writeOrca(cmd, flags, doc, text)
}

type orcaRevertStep struct {
	*orca.Unit
	receipts []contract.Receipt
}

func (s orcaRevertStep) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	if err := s.RevertReceipts(ctx, tx, s.receipts); err != nil {
		return fmt.Errorf("revert orca: %w", err)
	}
	return nil
}

func (s orcaRevertStep) Verify(ctx context.Context, _ contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeFailed}, fmt.Errorf("verify orca revert: %w", err)
	}
	return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeVerified}, nil
}

func runOrcaRevert(cmd *cobra.Command, flags *sharedFlags, r resolvedOrca) error {
	ctx := cmd.Context()
	active, err := activeReceipts(r.journal().dir, contract.UnitOrca, "")
	if err != nil {
		return err
	}
	targets := uniqueActiveRevertTargets(active)
	if len(targets) == 0 {
		return NewRefusal(apNoReceiptRule, errors.New("no verified orca receipt found in the journal: the kit has nothing to undo"))
	}
	app, err := r.unit.Removes(ctx)
	if err != nil {
		return orcaError(err)
	}
	doc := orcaRevertDocument{
		SchemaVersion: apSchemaVersion, Unit: contract.UnitOrca, Applied: flags.apply,
		Targets: targets, RemovesApp: app, BlockedBy: []string{}, Steps: r.unit.RevertSteps(),
	}
	word := lineRestore
	text := "Revert orca:\n"
	if flags.apply {
		if err := revertOrca(ctx, r, active); err != nil {
			return err
		}
		if err := removeOrcaChoice(r.stateDir); err != nil {
			return orcaError(err)
		}
		word, text = lineRestored, "Reverted orca.\n"
	} else if app != "" {
		if err := r.unit.CheckRemoval(ctx, app); err != nil {
			doc.BlockedBy = append(doc.BlockedBy, err.Error())
			text += lineBlocked + err.Error() + "\n"
		}
	}
	for _, target := range targets {
		text += word + target + "\n"
	}
	if app != "" {
		text += "  remove the app the kit installed: " + app + "\n"
	}
	text += "  Orca's own data, its sign-in and its pairings stay as they are.\n"
	if !flags.apply {
		text += apRevertPreview + "\n\n" + r.stepsText(doc.Steps)
	}
	return writeOrca(cmd, flags, doc, text)
}

func revertOrca(ctx context.Context, r resolvedOrca, active []contract.Receipt) error {
	eng, err := r.engine(ctx, nil)
	if err != nil {
		return err
	}
	if err := r.unit.Clean(); err != nil {
		return orcaError(err)
	}
	if err := r.run(ctx, eng, orcaRevertStep{Unit: r.unit, receipts: active}, contract.Plan{Unit: r.unit.ID()}); err != nil {
		return err
	}
	return orcaError(r.unit.Clean())
}

func runOrcaExplain(cmd *cobra.Command, flags *sharedFlags, r resolvedOrca) error {
	settings := r.unit.Settings()
	options := make([]string, 0, len(settings))
	defaults := make(map[string]string, len(settings))
	for _, s := range settings {
		options = append(options, string(s.Key)+"="+s.Value)
		defaults[string(s.Key)] = s.Value
	}
	rawDefault, err := json.Marshal(defaults)
	if err != nil {
		return fmt.Errorf("encode orca defaults: %w", err)
	}
	explain := contract.Explain{
		SchemaVersion: apSchemaVersion,
		Subject:       contract.UnitOrca.String(),
		What:          "Installs the Orca desktop app for this account in the version the profile names, starts it at sign-in, and checks whether its terminals run through agent-work-shell.",
		Why:           "Agents in Orca's terminals should run below the work of a person, while Orca itself runs at normal priority.",
		Options:       options,
		Default:       rawDefault,
		Risk:          string(contract.RiskLow),
		Undo:          "wskit orca revert --apply removes the start entry and the app the kit installed. Orca's own data stays.",
		ManualEquivalent: "Download the .zip of the version from " + orca.ReleasePage + "VERSION, compare its SHA-256, " +
			"move Orca.app to ~/Applications, and add it under System Settings, General, Login Items & Extensions.",
		Sources: []contract.ExplainSource{
			{URL: "https://orca.dev/docs/install", Purpose: "Downloads, signature and the oldest macOS version", LastVerified: orcaSourcesCheckedOn},
			{URL: "https://orca.dev/docs/settings", Purpose: "The terminal's default shell and its arguments", LastVerified: orcaSourcesCheckedOn},
			{URL: "https://orca.dev/docs/remote-servers", Purpose: "Pairing two computers", LastVerified: orcaSourcesCheckedOn},
		},
	}
	report, err := r.unit.Check(cmd.Context())
	if err != nil {
		return orcaError(err)
	}
	return writeOrca(cmd, flags, explain, explain.What+"\n"+r.unit.PlanText()+"\n"+r.stepsText(r.unit.Steps(report)))
}

func writeOrca(cmd *cobra.Command, flags *sharedFlags, doc any, text string) error {
	if err := configRenderer(cmd, flags.json).WriteResult(doc, strings.TrimSuffix(text, "\n")); err != nil {
		return fmt.Errorf("write orca result: %w", err)
	}
	return nil
}
